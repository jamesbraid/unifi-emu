package inform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Session is the device-side inform protocol state machine. It holds the
// mutable adoption state and reports the inform payload; it does no I/O and
// runs no goroutine. A consumer (the emulator, a bridge for real hardware, or
// a C port) drives it: build a payload, POST it, feed the reply to Apply,
// repeat.
//
// A Session is safe for concurrent use. Every method takes the session lock
// for its whole run, so a payload is built from one consistent state and a
// reply is applied all at once. The lock is held while the payload is built,
// including the call to SessionOptions.Payload. It is not held while
// SessionOptions.OnChange runs, nor while EncodeInform encrypts.
type Session struct {
	mu sync.Mutex

	desc      Descriptor
	macHeader [6]byte

	// st is everything the controller gave the device that must survive
	// a restart. State hands out a copy, and OnChange is told whenever it
	// changes.
	st       SessionState
	locating bool
	bootTime time.Time
	// cmdReply is the answer to a command that wants one, held until the
	// next inform carries it. Most commands are acknowledged by the state
	// the controller reads back; a few are answered by a notification.
	cmdReply map[string]any
	// lastPayload is the payload EncodeInform last encrypted, kept so a
	// consumer can record what was sent without building it again.
	lastPayload []byte

	// Set once by NewSessionWith.
	provider PayloadProvider
	onChange func(SessionState) error
	deferCfg bool

	// gen counts state changes, under mu. saveMu serializes OnChange
	// calls, and savedGen is the newest change OnChange has been given,
	// so a slow call for an older state never lands after a newer one.
	gen      uint64
	saveMu   sync.Mutex
	savedGen uint64
}

// NewSession starts a device on the default adoption key, pending, informing at
// informURL. now seeds the uptime clock (uptime = later now - bootTime).
func NewSession(desc Descriptor, informURL string, now time.Time) *Session {
	return NewSessionWith(desc, informURL, now, SessionOptions{})
}

func (s *Session) AuthKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Key
}

func (s *Session) InformURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.InformURL
}

func (s *Session) Adopted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Adopted
}

func (s *Session) UseAESGCM() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.UseAESGCM
}

func (s *Session) Locating() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.locating
}

// EncodeInform builds the current payload and encrypts it in the negotiated
// mode (AES-GCM once the controller enabled it, AES-CBC before). The payload
// is built once, and LastPayload returns it.
func (s *Session) EncodeInform(now time.Time) ([]byte, error) {
	s.mu.Lock()
	payload := s.buildPayload(now)
	s.lastPayload = payload
	key, gcm := s.st.Key, s.st.UseAESGCM
	s.mu.Unlock()
	pkt := &Packet{MAC: s.macHeader, Payload: payload}
	if gcm {
		return pkt.EncodeGCM(key)
	}
	return pkt.Encode(key)
}

// LastPayload returns the payload EncodeInform last encrypted, byte for byte,
// or nil before the first. Use it to record what was sent: a second
// BuildPayload is not the same payload, because building one consumes a
// pending command answer, which goes out on one inform only.
func (s *Session) LastPayload() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.lastPayload)
}

// BuildPayload renders the inform payload for the session's current state: a
// sparse pending shape before adoption, the full per-type shape after, with any
// provisioned config received via setstate merged over the top. now supplies
// uptime and the wall-clock timestamp so the output is deterministic for a
// fixed clock.
//
// Each call is an inform's worth of building: it consumes a pending command
// answer and calls the PayloadProvider. To record what an inform carried, use
// LastPayload instead.
func (s *Session) BuildPayload(now time.Time) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildPayload(now)
}

// buildPayload is BuildPayload under the lock. The order is the contract
// PayloadProvider documents: the Descriptor's payload, then the setstate echo,
// then the provider, then the lifecycle keys.
func (s *Session) buildPayload(now time.Time) []byte {
	uptime := int64(now.Sub(s.bootTime).Seconds())
	m := map[string]any{
		"mac":            s.desc.MAC,
		"serial":         s.desc.Serial,
		"model":          s.desc.Model,
		"model_display":  s.desc.ModelDisplay,
		"version":        s.desc.Version,
		"ip":             s.desc.IP,
		"hostname":       s.desc.Hostname,
		"uptime":         uptime,
		"time":           now.Unix(),
		"fw_caps":        s.desc.FWCaps,
		"isolated":       false,
		"locating":       s.locating,
		"selfrun_beacon": true,
	}
	// A device that runs the UDAPI config plane reports its schema version
	// and capability bitmap on every inform, adopted or not. Both keys go
	// out together, from the one condition: for a device on firmware
	// >= 4.1.0 that reports no udapi_version the controller skips its
	// entire capability-update pass ("Skip updating capability for device
	// [..] due to empty udapi_version" in server.log) and stores none of
	// fw_caps, hw_caps, switch_caps or udapi_caps — so a bitmap sent alone
	// is silently dropped and the device looks less capable than before.
	//
	// Which models have it is a per-model fact from Ubiquiti's published
	// matrix, carried by the caller in Descriptor.UDAPIVersion/UDAPICaps,
	// not a property of the type: of the gateways that adopt by inform only
	// UXG-Enterprise has UDAPI routing, and the USG line has no UDAPI at
	// all. The controller offers every claimed capability against the
	// device, so claiming one it cannot service is the worse lie.
	if s.desc.UDAPIVersion != "" {
		m["udapi_version"] = map[string]any{"version": s.desc.UDAPIVersion}
		m["udapi_caps"] = s.desc.UDAPICaps
	}
	// What the device physically has. It is read on every path, not
	// only the power devices': the outlet bit is what makes a controller
	// keep an outlet table, and a gateway's screen or a switch's RPS port
	// live here too. Omitted when zero, which the controller reads the
	// same way.
	if s.desc.HWCaps != 0 {
		m["hw_caps"] = s.desc.HWCaps
	}
	if s.st.Adopted {
		m["bootrom_version"] = "unknown"
		m["sys_stats"] = map[string]any{
			"cpu": 1.5, "mem_total": 134217728, "mem_used": 67108864, "mem_buffer": 16777216,
		}
		switch s.desc.Type {
		case "ugw", "uxg":
			// Whole numbers: these three must parse as decimal
			// integers, so "1.5" is stored as 0 and the gateway
			// looks idle.
			m["system-stats"] = map[string]any{
				"cpu": "2", "mem": "50", "uptime": strconv.FormatInt(uptime, 10),
			}
			// Mandatory. With config_network_wan absent the
			// controller logs the missing key and skips WAN
			// processing entirely, so the WAN never bootstraps.
			m["config_network_wan"] = configNetworkWAN()
			m["netmask"] = "255.255.255.0"
			m["if_table"] = ifTable(s.desc)
			m["network_table"] = networkTable(s.desc)
			// usg_caps and the has_* booleans say the same thing twice, as
			// a real gateway does: the stored bitmap carries a feature
			// claimed either way, so the two must not disagree.
			if s.desc.USGCaps != 0 {
				m["usg_caps"] = s.desc.USGCaps
				m["has_default_route_distance"] = s.desc.USGCaps&USGCapDefaultRouteDistance != 0
				m["has_ssh_disable"] = s.desc.USGCaps&USGCapSSHDisable != 0
			}
			// uplink is the *name* of an interface in if_table, not
			// an object: the controller looks the name up and builds
			// its own uplink record from the entry it finds. An
			// object here is silently discarded, and the device ends
			// up with no uplink at all.
			m["uplink"] = uplinkName(s.desc)
		case "usw", "usp":
			// usp is the battery-backed power devices. They report the
			// same wired shape a switch does -- a management port and
			// its ethernet entry -- and carry their outlets and battery
			// state on top, below.
			m["port_table"] = portTable(s.desc)
			m["ethernet_table"] = ethernetTable(s.desc)
			// Same shape as the gateway uplink: the name of an interface
			// in if_table, which the controller resolves to build the
			// device's parent and uplink record. Without it the device
			// adopts and reports fine but hangs off nothing, showing no
			// uplink and no parent.
			m["if_table"] = ifTable(s.desc)
			m["uplink"] = uplinkName(s.desc)
		case "uap":
			// The radio tables go out even when empty: a smart plug
			// reports as an AP with no radios of its own, and a real one
			// sends them empty rather than leaving them out. It sends no
			// port or ethernet table, having no wired port to describe.
			m["radio_table"] = radioTable(s.desc)
			m["radio_table_stats"] = radioTableStats(s.desc)
			m["vap_table"] = vapTable(s.desc)
			if len(s.desc.Ports) > 0 {
				m["ethernet_table"] = ethernetTable(s.desc)
				m["port_table"] = portTable(s.desc)
			}
		}
		// Power devices are not one device type: rack PDUs and RPS
		// units report as switches, smart plugs as access points, and
		// only the newer battery-backed models have a type of their
		// own. So the power tables hang off what the device actually
		// has, not off its type.
		if len(s.desc.Outlets) > 0 {
			m["outlet_table"] = s.outletTableWithOverrides()
			m["outlet_enabled"] = true
		}
		if len(s.desc.PSUs) > 0 {
			m["psu_table"] = psuTable(s.desc)
		}
		if s.desc.SmartPowerCaps != 0 {
			m["smart_power_caps"] = s.desc.SmartPowerCaps
		}
		// The bit that makes the controller treat the device as a UPS
		// rather than a plain power strip.
		if s.desc.SmartPowerCaps&SmartPowerCapNUTInformationAccess != 0 {
			m["vbms_table"] = vbmsTable(s.desc)
		}
	}
	// Echo back provisioned config the controller pushed via setstate.
	for k, v := range s.st.Provisioned {
		m[k] = v
	}
	if s.provider != nil {
		s.provider.Fill(m, now, s.st.clone())
	}
	// The lifecycle keys go last, so neither the setstate echo nor a
	// provider can report an adoption state the session does not hold.
	m["inform_url"] = s.st.InformURL
	m["cfgversion"] = s.st.CfgVersion
	m["x_authkey"] = s.st.Key
	m["default"] = !s.st.Adopted
	m["_default_key"] = !s.st.Adopted
	m["state"] = 1
	if s.st.Adopted {
		// Device-side state 4 means managed/adopted; it is not the same
		// state enum as stat/device. OpenUniFi sends 4 for every adopted
		// inform, and newer UOS requires it to finish post-upgrade
		// provisioning. The controller's REST document settles at state 1.
		m["state"] = 4
	}
	// A command's answer rides the next inform as a notification, once.
	// A lost inform loses the answer, and the controller asks again.
	if s.cmdReply != nil {
		m["inform_as_notif"] = true
		m["notif_reason"] = "cmd"
		m["notif_payload"] = s.cmdReply
		s.cmdReply = nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil // unreachable: only JSON-safe values above
	}
	return b
}

// informResponse is the controller's reply to an inform. mgmt_cfg is a single
// string of newline-separated k=v pairs, not a JSON object.
type informResponse struct {
	Type      string `json:"_type"`
	Cmd       string `json:"cmd"`
	Key       string `json:"key"`
	URI       string `json:"uri"`
	Interval  int    `json:"interval"`
	MgmtCfg   string `json:"mgmt_cfg"`
	SystemCfg string `json:"system_cfg"` // device config file, one key=value per line
	// Command arguments. Port is the target of power-cycle,
	// port-recovery and rps-port-recovery; SourceInterface is the
	// speed-test source, which the controller sends in the literal
	// "if!<ifname>" form. PortIdx is port-recovery's fallback when port
	// is absent: the UI posts port_idx to the controller, which sends it
	// on to the device as port (Network 11.0.99).
	Port            int    `json:"port"`
	PortIdx         int    `json:"port_idx"`
	UnitID          int    `json:"unit_id"`
	SourceInterface string `json:"source_interface"`
	// OutletTable is relayctl's selection list: the controller names the
	// outlets to act on, carrying only their index. One variant of the
	// command omits it entirely, so an absent list is valid and means the
	// device applies the command to itself.
	OutletTable []struct {
		Index int `json:"index"`
	} `json:"outlet_table"`
	Cfgversion string `json:"cfgversion"`
	Version    string `json:"version"` // upgrade target firmware version
	// RequestID identifies a command that expects an answer; the answer
	// echoes it so the controller can pair the two.
	RequestID string `json:"request_id"`
	// BlockedSTA is the client block list a setparam carries:
	// newline-separated MACs, "" for none. A pointer, because an absent
	// field leaves the list alone while an empty one clears it.
	BlockedSTA *string `json:"blocked_sta"`
	// MAC is the client block-sta and unblock-sta act on.
	MAC string `json:"mac"`
}

// EffectKind names what Apply did, so a runtime can drive its own state and
// logging without re-parsing the reply.
type EffectKind int

const (
	EffectAdoptingViaSetAdopt EffectKind = iota // Text = new inform URL (may be "")
	EffectAdoptingViaMgmtCfg
	EffectFactoryReset
	EffectRebooted
	EffectUpgraded    // Text = target version, "" if none
	EffectInterval    // Interval carries the new inform interval
	EffectMgmtCfg     // Text = raw mgmt_cfg body
	EffectUnknownCmd  // Text = the ignored cmd
	EffectUnknownType // Text = the ignored _type
	EffectDecodeError // Text = the decode error
	// Appended at the end so the existing values never shift.
	EffectOutletState      // Text = "outlet <n> on|off", from a config push
	EffectPowerCycle       // Text = the port being cycled
	EffectRelayCtl         // relay control command, no argument
	EffectRPSPortRecovery  // Text = the RPS port being recovered
	EffectSpeedTest        // Text = the source interface, "" if none
	EffectWireGuardKeypair // Text = the request id being answered
	EffectLocate           // Text = "on" or "off": the locate LED state the controller asked for
	EffectPortRecovery     // Text = the port whose error-disabled state is to be cleared
	EffectBlockedSTA       // Text = the blocked client MACs, comma-separated, "" for none
	EffectCfgPending       // Text = the cfgversion of a config push now waiting for MarkApplied
	EffectStateSaveFailed  // Text = the error SessionOptions.OnChange returned
)

// Effect is one thing Apply did. Text and Interval carry the kind's payload.
type Effect struct {
	Kind     EffectKind
	Text     string
	Interval time.Duration
}

// Apply advances the session by one controller reply and returns what changed.
// The key-rotation rule: a mgmt_cfg.authkey is adopted only while the device
// still holds the default key; once it holds a real key, later mgmt_cfg
// authkeys are ignored (the classic stuck-adopt-loop bug). A set-adopt command
// is authoritative and rotates unconditionally.
//
// When the reply changed the SessionState and SessionOptions.OnChange is set,
// Apply calls it before returning. An error from it is reported as an
// EffectStateSaveFailed; the change itself stands.
func (s *Session) Apply(now time.Time, body []byte) []Effect {
	var r informResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return []Effect{{Kind: EffectDecodeError, Text: err.Error()}}
	}
	s.mu.Lock()
	before, track := s.snapshot()
	effects := s.apply(now, body, r)
	if err := s.commit(before, track); err != nil {
		effects = append(effects, Effect{Kind: EffectStateSaveFailed, Text: err.Error()})
	}
	return effects
}

func (s *Session) apply(now time.Time, body []byte, r informResponse) []Effect {
	switch r.Type {
	case "cmd":
		return s.applyCmd(now, r)
	case "setparam":
		return s.applySetparam(r)
	case "setstate":
		return s.applySetstate(body, r.Cfgversion)
	case "reboot", "setdefault":
		// Both also arrive as envelopes of their own rather than as a
		// cmd: the UI's Restart as {"_type":"reboot","reboot_type":"soft"}
		// (Network 10.6.106) and a Forget of a connected device as
		// {"_type":"setdefault"} (Network 11.0.99). They mean what the
		// commands mean.
		return s.applyCmd(now, informResponse{Cmd: r.Type})
	case "noop":
		if r.Interval > 0 {
			return []Effect{{Kind: EffectInterval, Interval: time.Duration(r.Interval) * time.Second}}
		}
		return nil
	case "upgrade", "upgrade2":
		return s.applyUpgrade(now, r.Version)
	default:
		return []Effect{{Kind: EffectUnknownType, Text: r.Type}}
	}
}

// applyUpgrade emulates a flash-and-reboot: adopt the target version and
// restart uptime, so the next inform completes the controller-held upgrade.
// upgrade2 is handled the same way.
func (s *Session) applyUpgrade(now time.Time, version string) []Effect {
	if version != "" {
		s.desc.Version = version
		s.st.Firmware = version
	}
	s.bootTime = now
	return []Effect{{Kind: EffectUpgraded, Text: version}}
}

func (s *Session) applyCmd(now time.Time, r informResponse) []Effect {
	switch r.Cmd {
	case "set-adopt", "adopt":
		if r.Key != "" {
			s.st.Key = r.Key
		}
		if r.URI != "" {
			s.st.InformURL = r.URI
		}
		s.st.Adopted = true
		return []Effect{{Kind: EffectAdoptingViaSetAdopt, Text: r.URI}}
	case "setdefault":
		s.st.Adopted = false
		s.st.Key = DefaultKey
		s.st.CfgVersion = "0"
		s.st.UseAESGCM = false
		s.st.Provisioned = nil
		s.st.OutletRelay = nil
		s.cmdReply = nil
		s.locating = false
		s.st.BlockedSTA, s.st.BlockedSTAKnown = nil, false
		s.st.SystemCfg, s.st.PendingCfgVersion, s.st.PendingSystemCfg = "", "", ""
		return []Effect{{Kind: EffectFactoryReset}}
	case "reboot":
		s.bootTime = now
		return []Effect{{Kind: EffectRebooted}}
	case "power-cycle":
		// Sent for a PoE port that is powering a device, and for a
		// switched outlet on a power device. The port comes back as the
		// effect text so a consumer can act on the specific port.
		return []Effect{{Kind: EffectPowerCycle, Text: strconv.Itoa(r.Port)}}
	case "relayctl":
		// The controller picks the outlets to act on and sends them as a
		// selection list carrying nothing but each index. A second form
		// of the command carries no list at all, so an empty selection
		// is valid rather than a malformed reply.
		idx := make([]string, 0, len(r.OutletTable))
		for _, o := range r.OutletTable {
			idx = append(idx, strconv.Itoa(o.Index))
		}
		return []Effect{{Kind: EffectRelayCtl, Text: strings.Join(idx, ",")}}
	case "upgrade", "upgrade2":
		return s.applyUpgrade(now, r.Version)
	case "port-recovery":
		// The UI's Re-enable on a port that BPDU guard or loop
		// protection has shut. The device clears the port's
		// error-disabled state and reports it on the next inform.
		port := r.Port
		if port == 0 {
			port = r.PortIdx
		}
		return []Effect{{Kind: EffectPortRecovery, Text: strconv.Itoa(port)}}
	case "block-sta", "unblock-sta":
		return s.applyBlockCmd(r)
	case "rps-port-recovery":
		return []Effect{{Kind: EffectRPSPortRecovery, Text: strconv.Itoa(r.Port)}}
	case "speed-test":
		return []Effect{{Kind: EffectSpeedTest, Text: r.SourceInterface}}
	case "wg-genkeypair":
		// Sent to an adopted gateway about once a minute until it is
		// answered, and the gateway stays unprovisioned meanwhile. The
		// answer is a fresh WireGuard keypair, carried as a notification
		// on the next inform.
		priv, pub, err := wireGuardKeypair()
		if err != nil {
			return []Effect{{Kind: EffectDecodeError, Text: "wg-genkeypair: " + err.Error()}}
		}
		s.cmdReply = map[string]any{
			"event_string": r.Cmd,
			"request_id":   r.RequestID,
			"params":       map[string]any{"private_key": priv, "public_key": pub},
		}
		return []Effect{{Kind: EffectWireGuardKeypair, Text: r.RequestID}}
	case "set-locate", "locate":
		// The UI's "Locate" toggle. Network 10.6 sends set-locate/unset-locate;
		// older builds used locate/unlocate. The device reports the state back
		// as "locating" on its next inform, which is what the UI watches.
		s.locating = true
		return []Effect{{Kind: EffectLocate, Text: "on"}}
	case "unset-locate", "unlocate":
		s.locating = false
		return []Effect{{Kind: EffectLocate, Text: "off"}}
	default:
		return []Effect{{Kind: EffectUnknownCmd, Text: r.Cmd}}
	}
}

func (s *Session) applySetparam(r informResponse) []Effect {
	effects := []Effect{{Kind: EffectMgmtCfg, Text: r.MgmtCfg}}

	var cfgvers, authkey, useAESGCM string
	for _, line := range strings.Split(r.MgmtCfg, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "cfgversion":
			cfgvers = v
		case "authkey":
			authkey = v
		case "use_aes_gcm":
			useAESGCM = v
		}
	}
	// A config push carries its own version at the top level, next to
	// system_cfg, and that is the one the controller expects back.
	if r.SystemCfg != "" && r.Cfgversion != "" {
		cfgvers = r.Cfgversion
	}
	deferred := r.SystemCfg != "" && s.deferCfg
	if cfgvers != "" && !deferred {
		s.st.CfgVersion = cfgvers
	}
	// Rotate to the mgmt_cfg authkey only while still on the default key.
	if authkey != "" && authkey != DefaultKey && s.st.Key == DefaultKey {
		s.st.Key = authkey
		s.st.Adopted = true
		effects = append(effects, Effect{Kind: EffectAdoptingViaMgmtCfg})
	}
	if useAESGCM != "" {
		if enabled, err := strconv.ParseBool(useAESGCM); err == nil {
			s.st.UseAESGCM = enabled
		}
	}
	switch {
	case deferred:
		effects = append(effects, s.deferSystemCfg(cfgvers, r.SystemCfg)...)
	case r.SystemCfg != "":
		s.st.SystemCfg = r.SystemCfg
		effects = append(effects, s.applySystemCfg(r.SystemCfg)...)
	}
	if r.BlockedSTA != nil {
		macs := parseBlockedSTA(*r.BlockedSTA)
		if !s.st.BlockedSTAKnown || !slices.Equal(macs, s.st.BlockedSTA) {
			s.st.BlockedSTA, s.st.BlockedSTAKnown = macs, true
			effects = append(effects, Effect{Kind: EffectBlockedSTA, Text: strings.Join(macs, ",")})
		}
	}
	return effects
}

// deferSystemCfg holds a config push until MarkApplied says it is live. The
// controller re-sends a push on every inform until the device reports its
// cfgversion, so a repeat of the pending push changes nothing, and a repeat
// of the applied one means the controller has gone back to it: whatever was
// pending is dropped.
func (s *Session) deferSystemCfg(cfgversion, cfg string) []Effect {
	switch {
	case cfgversion == s.st.CfgVersion && cfg == s.st.SystemCfg:
		s.st.PendingCfgVersion, s.st.PendingSystemCfg = "", ""
		return nil
	case cfgversion == s.st.PendingCfgVersion && cfg == s.st.PendingSystemCfg:
		return nil
	}
	s.st.PendingCfgVersion, s.st.PendingSystemCfg = cfgversion, cfg
	return []Effect{{Kind: EffectCfgPending, Text: cfgversion}}
}

// parseBlockedSTA reads a setparam's blocked_sta: newline-separated MACs,
// returned lowercase, colon-separated, sorted and without duplicates.
// Commas and other whitespace separate too, and a token that is not a MAC
// is dropped.
func parseBlockedSTA(v string) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == ';' || unicode.IsSpace(r)
	}) {
		hw, err := net.ParseMAC(tok)
		if err != nil || len(hw) != 6 {
			continue
		}
		out = append(out, hw.String())
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// applyBlockCmd applies block-sta or unblock-sta. The controller sends one
// to each switch as soon as a client is blocked or unblocked, and follows up
// within a few informs with a setparam whose blocked_sta is the whole list,
// which stays the authority. A command is applied only onto a list a
// setparam has already given: before that, one MAC says nothing about the
// rest.
func (s *Session) applyBlockCmd(r informResponse) []Effect {
	hw, err := net.ParseMAC(r.MAC)
	if err != nil || len(hw) != 6 || !s.st.BlockedSTAKnown {
		return nil
	}
	mac := hw.String()
	macs := slices.DeleteFunc(slices.Clone(s.st.BlockedSTA), func(m string) bool { return m == mac })
	if r.Cmd == "block-sta" {
		macs = append(macs, mac)
		slices.Sort(macs)
	}
	if slices.Equal(macs, s.st.BlockedSTA) {
		return nil
	}
	s.st.BlockedSTA = macs
	return []Effect{{Kind: EffectBlockedSTA, Text: strings.Join(macs, ",")}}
}

// applySystemCfg reads the device configuration file the controller pushes
// alongside mgmt_cfg. Only the outlet relay lines are interpreted: they are how
// outlet switching reaches the device, and the controller re-sends the whole
// file on every inform until the device reports the new state back.
func (s *Session) applySystemCfg(cfg string) []Effect {
	if cfg == "" {
		return nil
	}
	var effects []Effect
	for _, line := range strings.Split(cfg, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		// outlet.<n>.relay_state=enabled|disabled
		rest, found := strings.CutPrefix(k, "outlet.")
		if !found {
			continue
		}
		idxStr, field, ok := strings.Cut(rest, ".")
		if !ok || field != "relay_state" {
			continue
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx <= 0 {
			continue
		}
		on := v == "enabled"
		if s.st.OutletRelay == nil {
			s.st.OutletRelay = make(map[int]bool)
		}
		s.st.OutletRelay[idx] = on
		state := "off"
		if on {
			state = "on"
		}
		effects = append(effects, Effect{
			Kind: EffectOutletState,
			Text: fmt.Sprintf("outlet %d %s", idx, state),
		})
	}
	return effects
}

// outletTableWithOverrides reports the outlet layout with any relay state the
// controller pushed applied over the default. Reporting the pushed state back
// is what stops the controller re-sending the same configuration on every
// inform.
func (s *Session) outletTableWithOverrides() []map[string]any {
	table := outletTable(s.desc)
	for _, entry := range table {
		idx, _ := entry["index"].(int)
		if on, ok := s.st.OutletRelay[idx]; ok {
			entry["relay_state"] = on
		}
	}
	return table
}

func (s *Session) applySetstate(body []byte, cfgversion string) []Effect {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return []Effect{{Kind: EffectDecodeError, Text: err.Error()}}
	}
	if cfgversion != "" {
		s.st.CfgVersion = cfgversion
	}
	if s.st.Provisioned == nil {
		s.st.Provisioned = map[string]json.RawMessage{}
	}
	for _, k := range []string{"radio_table", "vap_table", "port_table", "port_overrides"} {
		if v, ok := raw[k]; ok {
			s.st.Provisioned[k] = v
		}
	}
	return nil
}
