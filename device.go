// Package emu emulates UniFi devices (UAP/USW/UGW) against a real
// UniFi controller using the inform protocol.
package emu

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jamesbraid/unifi-emu/catalog"
	"github.com/jamesbraid/unifi-emu/inform"
	"gopkg.in/yaml.v3"
)

// DefaultKey is the inform authkey of unadopted devices.
const DefaultKey = inform.DefaultKey

// DeviceState is the adoption state of an emulated device.
type DeviceState int

const (
	StatePending DeviceState = iota
	StateAdopting
	StateConnected
)

func (s DeviceState) String() string {
	switch s {
	case StatePending:
		return "PENDING"
	case StateAdopting:
		return "ADOPTING"
	case StateConnected:
		return "CONNECTED"
	}
	return "UNKNOWN"
}

// DeviceSpec describes one emulated device. Type, ModelDisplay and Version
// default from the model profile when empty; Name defaults to "UBNT".
// An explicit Type must equal the profile's: the profile drives the
// payload shape, so a mismatched Type would describe an incoherent
// device and is an error, not an override.
//
// The json/yaml tags are the fleet-file contract (unifi-emu -devices,
// SIM_DEVICES); keep the two families identical so either format names
// the same keys.
type DeviceSpec struct {
	MAC string `json:"mac" yaml:"mac"`
	// Serial is the reported serial number. Empty derives it from the MAC
	// the way the emulator always has. It exists because a caller that
	// allocates identities up front (the device-container herder) has
	// already chosen the serial and has to see the same one come back:
	// a MAC-derived serial would silently disagree with its own records.
	// At most 12 characters: Network 11 stores the serial in a
	// varchar(12) column, and one longer record halts the console's
	// upgrade migration.
	Serial       string `json:"serial" yaml:"serial"`
	Type         string `json:"type" yaml:"type"`
	Model        string `json:"model" yaml:"model"`
	ModelDisplay string `json:"modeldisplay" yaml:"modeldisplay"`
	Version      string `json:"version" yaml:"version"`
	Name         string `json:"name" yaml:"name"`
	IP           string `json:"ip" yaml:"ip"`
	Ports        int    `json:"ports" yaml:"ports"` // overrides the profile port layout when > 0
	// Outlets overrides the profile outlet layout when > 0, the way Ports
	// does for the port layout. Only meaningful for a model the catalogue
	// gives outlets; it synthesizes a switched, metered AC bank.
	Outlets int `json:"outlets" yaml:"outlets"`
	// SSIDs opts the AP into emitting vaps. Empty by default: this
	// controller build rejects default vaps with log noise until a
	// setstate provisions real WLAN config (the setstate echo path
	// overlays vap_table), so devices inform with an empty vap_table.
	SSIDs []string `json:"ssids" yaml:"ssids"`
	// FWCaps overrides the firmware capability bitmap. Every device
	// reports the same fw_caps today, and the value is a placeholder: the
	// controller tests 22 distinct bits against fw_caps and not one of
	// them is a bit the default sets, so what ships is a claim to nothing
	// rather than a conservative claim. This exists to measure what a
	// faithful value would change before any is adopted as a default.
	// Nil leaves the built-in alone; 0 reports the key as zero.
	FWCaps *int `json:"fwcaps" yaml:"fwcaps"`
	// Resume starts the device from a state an earlier run saved, so a
	// device the controller already adopted informs with the key it was
	// given instead of reappearing pending. The saved inform URL is not
	// used: the device informs the URL this fleet was built with, because
	// a controller restored from a snapshot rarely keeps its old address.
	// Not a fleet-file key; WithStateDir is the file-based way in.
	Resume *inform.SessionState `json:"-" yaml:"-"`
}

// deviceSpecKeys is the set of accepted fleet-file keys. A mapping entry
// with any other key is rejected, preserving the strictness the JSON loader
// had via DisallowUnknownFields (a custom UnmarshalYAML bypasses the outer
// decoder's KnownFields, so the check lives here).
var deviceSpecKeys = map[string]bool{
	"mac": true, "serial": true, "type": true, "model": true,
	"modeldisplay": true, "version": true, "name": true, "ip": true,
	"ports": true, "ssids": true, "fwcaps": true, "outlets": true,
}

// UnmarshalYAML lets a fleet-list entry be a bare model string ("U7PRO") or
// a full mapping. A scalar becomes {Model: scalar}; a mapping decodes the
// known keys and rejects any other. JSON files parse through the same YAML
// decoder, so both formats get this behaviour.
func (d *DeviceSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		d.Model = node.Value
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("device entry: want a model string or mapping, got yaml kind %d", node.Kind)
	}
	for i := 0; i < len(node.Content); i += 2 {
		if key := node.Content[i].Value; !deviceSpecKeys[key] {
			return fmt.Errorf("device entry: unknown key %q", key)
		}
	}
	// Decode into an alias to avoid recursing into this method.
	type raw DeviceSpec
	var r raw
	if err := node.Decode(&r); err != nil {
		return err
	}
	*d = DeviceSpec(r)
	return nil
}

// device is the mutable runtime of one emulated device: a protocol session plus
// the loop/HTTP concerns around it.
type device struct {
	spec    DeviceSpec
	session *inform.Session

	mu       sync.Mutex
	state    DeviceState
	interval time.Duration
	// client sends the informs; set once in newDevice, before run.
	client *http.Client
	// capture records the exchange when SIM_CAPTURE is set, nil otherwise.
	capture *captureSink

	// Inform HTTP-status tracking for transition logging: lastStatus is
	// the previous inform's status (0 = none yet), statusRun the count of
	// consecutive informs answered with it, and lastStatusLog the time the
	// status was last written to the log -- a long run is relogged on the
	// informStatusHeartbeat interval so a stuck device stays visible.
	lastStatus    int
	statusRun     int
	lastStatusLog time.Time

	// lastMgmt is the previous mgmt_cfg body, so repeats are not relogged.
	lastMgmt string

	// save persists the session state whenever it changes, nil when the
	// fleet has no state directory. Set before run starts.
	save func(inform.SessionState) error
}

// SerialMax is the longest serial a device may report. A real UniFi serial
// is 12 characters (the MAC's hex digits), and Network 11 stores it in a
// varchar(12) column.
const SerialMax = 12

func newDevice(spec DeviceSpec, informURL string) (*device, error) {
	profile, ok := catalog.Profile(spec.Model)
	if !ok {
		return nil, fmt.Errorf("unknown model %q", spec.Model)
	}
	hw, err := net.ParseMAC(spec.MAC)
	if err != nil {
		return nil, fmt.Errorf("bad MAC %q: %w", spec.MAC, err)
	}
	if len(hw) != 6 {
		return nil, fmt.Errorf("bad MAC %q: want a 6-byte address, got %d bytes", spec.MAC, len(hw))
	}
	if len(spec.Serial) > SerialMax {
		// Network 10 stores a longer serial without complaint, so the
		// device adopts and works; Network 11 then refuses the record and
		// halts the console's upgrade on it. Refuse it here, where the
		// caller can still fix it.
		return nil, fmt.Errorf("bad serial %q: %d characters, want at most %d", spec.Serial, len(spec.Serial), SerialMax)
	}
	if spec.Type == "" {
		spec.Type = profile.Type
	} else if spec.Type != profile.Type {
		// An explicit type that contradicts the profile builds an
		// incoherent device: model identity says one thing, the payload
		// tables another. Fail loudly instead of informing nonsense.
		return nil, fmt.Errorf("type %q does not match model %q (profile type %q)",
			spec.Type, spec.Model, profile.Type)
	}
	if spec.ModelDisplay == "" {
		spec.ModelDisplay = profile.ModelDisplay
	}
	if spec.Version == "" {
		spec.Version = profile.Version
	}
	if spec.Name == "" {
		spec.Name = "UBNT"
	}
	d := &device{
		spec:     spec,
		state:    StatePending,
		interval: 10 * time.Second,
		client:   &http.Client{Timeout: informTimeout},
		capture:  captureTo(),
	}
	var resume *inform.SessionState
	if spec.Resume != nil {
		st := *spec.Resume
		st.InformURL = "" // take informURL instead; see DeviceSpec.Resume
		resume = &st
	}
	d.session = inform.NewSessionWith(buildDescriptor(spec, profile), informURL, time.Now(), inform.SessionOptions{
		Resume: resume,
		OnChange: func(st inform.SessionState) error {
			if d.save == nil {
				return nil
			}
			return d.save(st)
		},
	})
	// A resumed adopted device is where set-adopt leaves a fresh one: it
	// holds a key the controller has not yet answered on. The first reply
	// to an inform on that key makes it CONNECTED, the same as after a
	// live adoption, so CONNECTED still means the controller agreed.
	if d.session.Adopted() {
		d.state = StateAdopting
	}
	return d, nil
}

// applyResponse feeds one controller reply to the session and reflects the
// result in the device's observable state and logs. Logging happens after the
// lock is released, so log I/O never stalls a State reader. Apply runs
// before the lock is taken for the same reason: it saves the state file
// when a state directory is set. The session has its own lock.
func (d *device) applyResponse(body []byte) {
	effects := d.session.Apply(time.Now(), body)
	d.mu.Lock()
	var logs []string
	for _, e := range effects {
		switch e.Kind {
		case inform.EffectAdoptingViaSetAdopt:
			d.state = StateAdopting
			logs = append(logs, fmt.Sprintf("%s: set-adopt received, key rotated, informing %s, now ADOPTING", d.spec.MAC, e.Text))
		case inform.EffectAdoptingViaMgmtCfg:
			d.state = StateAdopting
			logs = append(logs, fmt.Sprintf("%s: authkey adopted from mgmt_cfg, now ADOPTING", d.spec.MAC))
		case inform.EffectFactoryReset:
			d.state = StatePending
			logs = append(logs, fmt.Sprintf("%s: setdefault received, factory reset, back to PENDING", d.spec.MAC))
		case inform.EffectRebooted:
			logs = append(logs, fmt.Sprintf("%s: reboot requested (emulated reboot)", d.spec.MAC))
		case inform.EffectUpgraded:
			if e.Text != "" {
				logs = append(logs, fmt.Sprintf("%s: upgrade to %s applied (emulated reboot)", d.spec.MAC, e.Text))
			} else {
				logs = append(logs, fmt.Sprintf("%s: upgrade requested without a target version (emulated reboot)", d.spec.MAC))
			}
		case inform.EffectInterval:
			d.interval = e.Interval
		case inform.EffectMgmtCfg:
			if e.Text != d.lastMgmt {
				d.lastMgmt = e.Text
				logs = append(logs, fmt.Sprintf("%s: mgmt_cfg: %q", d.spec.MAC, e.Text))
			}
		case inform.EffectLocate:
			logs = append(logs, fmt.Sprintf("%s: locate LED %s", d.spec.MAC, e.Text))
		case inform.EffectUnknownCmd:
			logs = append(logs, fmt.Sprintf("%s: ignoring cmd %q", d.spec.MAC, e.Text))
		case inform.EffectUnknownType:
			logs = append(logs, fmt.Sprintf("%s: ignoring unknown response _type %q", d.spec.MAC, e.Text))
		case inform.EffectDecodeError:
			logs = append(logs, fmt.Sprintf("%s: ignoring undecodable response: %s", d.spec.MAC, e.Text))
		case inform.EffectOutletState:
			logs = append(logs, fmt.Sprintf("%s: %s (config push)", d.spec.MAC, e.Text))
		case inform.EffectPowerCycle:
			logs = append(logs, fmt.Sprintf("%s: power-cycle requested for port %s (emulated)", d.spec.MAC, e.Text))
		case inform.EffectRelayCtl:
			if e.Text != "" {
				logs = append(logs, fmt.Sprintf("%s: relayctl for outlets %s (emulated)", d.spec.MAC, e.Text))
			} else {
				logs = append(logs, fmt.Sprintf("%s: relayctl with no outlet selection (emulated)", d.spec.MAC))
			}
		case inform.EffectRPSPortRecovery:
			logs = append(logs, fmt.Sprintf("%s: RPS port %s recovery requested (emulated)", d.spec.MAC, e.Text))
		case inform.EffectPortRecovery:
			logs = append(logs, fmt.Sprintf("%s: port %s recovery requested (emulated)", d.spec.MAC, e.Text))
		case inform.EffectBlockedSTA:
			if e.Text != "" {
				logs = append(logs, fmt.Sprintf("%s: blocked clients now %s", d.spec.MAC, e.Text))
			} else {
				logs = append(logs, fmt.Sprintf("%s: no clients blocked", d.spec.MAC))
			}
		case inform.EffectWireGuardKeypair:
			logs = append(logs, fmt.Sprintf("%s: WireGuard keypair requested (%s), answering on the next inform", d.spec.MAC, e.Text))
		case inform.EffectStateSaveFailed:
			logs = append(logs, fmt.Sprintf("%s: save state: %s", d.spec.MAC, e.Text))
		case inform.EffectSpeedTest:
			if e.Text != "" {
				logs = append(logs, fmt.Sprintf("%s: speed-test requested via %s (emulated)", d.spec.MAC, e.Text))
			} else {
				logs = append(logs, fmt.Sprintf("%s: speed-test requested (emulated)", d.spec.MAC))
			}
		}
	}
	d.mu.Unlock()
	for _, l := range logs {
		log.Print(l)
	}
}
