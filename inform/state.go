package inform

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

// SessionState is everything the controller has given a device that must
// survive a restart. Losing Key after adoption is the expensive case: the
// controller no longer recognizes the device's informs, and an operator has
// to forget and re-adopt it.
//
// The JSON tags are the on-disk format, and are stable. They match the state
// file disunified already writes, so its files load as they are.
type SessionState struct {
	// Key is the inform key, DefaultKey until the controller hands out
	// another.
	Key string `json:"authkey"`
	// CfgVersion is the configuration version the device reports. With
	// SessionOptions.DeferCfgVersion it is the version of the last push
	// MarkApplied confirmed.
	CfgVersion string `json:"cfgversion"`
	Adopted    bool   `json:"adopted"`
	UseAESGCM  bool   `json:"use_aes_gcm"`
	InformURL  string `json:"inform_url"`
	// Provisioned holds the setstate tables the device echoes back.
	Provisioned map[string]json.RawMessage `json:"provisioned,omitempty"`

	// SystemCfg is the system_cfg the device runs, and CfgVersion is its
	// version. With DeferCfgVersion, a newer push waits in
	// PendingCfgVersion and PendingSystemCfg until MarkApplied.
	SystemCfg         string `json:"system_cfg,omitempty"`
	PendingCfgVersion string `json:"pending_cfgversion,omitempty"`
	PendingSystemCfg  string `json:"pending_system_cfg,omitempty"`

	// Firmware is the version the controller last upgraded the device to.
	// A resumed session reports it in place of Descriptor.Version, so a
	// restart does not look like a downgrade.
	Firmware string `json:"firmware,omitempty"`

	// BlockedSTA is the controller's client block list, lowercase and
	// sorted. BlockedSTAKnown says a setparam has carried one: until then
	// the device does not know the list, even an empty one.
	BlockedSTA      []string `json:"blocked_sta,omitempty"`
	BlockedSTAKnown bool     `json:"blocked_sta_known,omitempty"`

	// OutletRelay is the relay state the controller pushed for each
	// outlet, keyed by 1-based outlet index.
	OutletRelay map[int]bool `json:"outlet_relay,omitempty"`
}

func (st SessionState) clone() SessionState {
	c := st
	c.Provisioned = maps.Clone(st.Provisioned)
	c.BlockedSTA = slices.Clone(st.BlockedSTA)
	c.OutletRelay = maps.Clone(st.OutletRelay)
	return c
}

func (st SessionState) equal(o SessionState) bool {
	return st.Key == o.Key && st.CfgVersion == o.CfgVersion && st.Adopted == o.Adopted &&
		st.UseAESGCM == o.UseAESGCM && st.InformURL == o.InformURL &&
		maps.EqualFunc(st.Provisioned, o.Provisioned, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) &&
		st.SystemCfg == o.SystemCfg && st.PendingCfgVersion == o.PendingCfgVersion &&
		st.PendingSystemCfg == o.PendingSystemCfg && st.Firmware == o.Firmware &&
		slices.Equal(st.BlockedSTA, o.BlockedSTA) && st.BlockedSTAKnown == o.BlockedSTAKnown &&
		maps.Equal(st.OutletRelay, o.OutletRelay)
}

// PayloadProvider adds a device's own fields to each inform payload. A bridge
// for real hardware uses it to report the hardware's ports, counters and
// health in place of the Descriptor's fixed tables.
//
// The session calls Fill once per inform, from EncodeInform or BuildPayload,
// with the session lock held. Fill must not call the Session's methods, which
// would deadlock; st is a copy of the state it may need. m already holds the
// payload the session would send for its Descriptor, with the setstate echo
// over it. Fill may add, replace or delete any key. After it returns, the
// session writes the lifecycle keys, which reflect adoption state Fill does
// not own: inform_url, cfgversion, x_authkey, default, _default_key and
// state, and, when a command answer is due, inform_as_notif, notif_reason and
// notif_payload. A value Fill puts under one of those keys is overwritten.
//
// Values must be JSON-encodable. Values are encoded as soon as Fill returns,
// so Fill may reuse its own buffers on the next call.
type PayloadProvider interface {
	Fill(m map[string]any, now time.Time, st SessionState)
}

// PayloadFunc adapts a function to a PayloadProvider.
type PayloadFunc func(m map[string]any, now time.Time, st SessionState)

// Fill calls f.
func (f PayloadFunc) Fill(m map[string]any, now time.Time, st SessionState) { f(m, now, st) }

// SessionOptions configures a Session beyond what NewSession sets. The zero
// value gives NewSession's behaviour.
type SessionOptions struct {
	// Payload, if set, adds the device's own fields to every inform.
	Payload PayloadProvider
	// Resume starts the session from a saved state instead of factory
	// defaults. Empty Key, CfgVersion and InformURL take the defaults
	// NewSession uses: DefaultKey, "0" and the informURL argument. A
	// non-empty Firmware replaces Descriptor.Version. Locate state and
	// uptime are not part of the state; they start afresh, as after a
	// real reboot.
	Resume *SessionState
	// OnChange, if set, is called with a copy of the new state whenever
	// Apply or MarkApplied changed it, and not otherwise. Its error is
	// reported back but does not undo the change. Calls never overlap,
	// and a call never carries an older state than one before it. It runs
	// without the session lock, so it may read the session, but it must
	// not call Apply or MarkApplied.
	OnChange func(SessionState) error
	// DeferCfgVersion holds each system_cfg push until the caller has
	// applied it. The session keeps reporting the old cfgversion, so the
	// controller keeps re-sending the push instead of believing a device
	// that has not taken it. Pending returns the push and MarkApplied
	// reports it done. Relay states in a deferred push take effect at
	// MarkApplied too. Without it, a push's cfgversion is reported at once.
	DeferCfgVersion bool
}

// NewSessionWith starts a device as NewSession does, configured by o.
func NewSessionWith(desc Descriptor, informURL string, now time.Time, o SessionOptions) *Session {
	var st SessionState
	if o.Resume != nil {
		st = o.Resume.clone()
	}
	if st.Key == "" {
		st.Key = DefaultKey
	}
	if st.CfgVersion == "" {
		st.CfgVersion = "0"
	}
	if st.InformURL == "" {
		st.InformURL = informURL
	}
	if st.Firmware != "" {
		desc.Version = st.Firmware
	}
	return &Session{
		desc:      desc,
		macHeader: macHeader(desc.MAC),
		st:        st,
		bootTime:  now,
		provider:  o.Payload,
		onChange:  o.OnChange,
		deferCfg:  o.DeferCfgVersion,
	}
}

// State returns a copy of the session's state, ready to save.
func (s *Session) State() SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.clone()
}

// Pending returns the config push waiting to be applied, if any. Only a
// session with DeferCfgVersion, or one resumed from a state that had a push
// pending, has one.
func (s *Session) Pending() (cfgversion, systemCfg string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.PendingCfgVersion, s.st.PendingSystemCfg, s.st.PendingSystemCfg != ""
}

// MarkApplied records that the pending push with this cfgversion is live on
// the device. From the next inform the session reports that cfgversion, and
// the controller stops re-sending the push. If cfgversion is not the pending
// push's, because a newer push has replaced it or there is none, MarkApplied
// does nothing and returns nil. The error is OnChange's.
func (s *Session) MarkApplied(cfgversion string) error {
	s.mu.Lock()
	if s.st.PendingSystemCfg == "" || s.st.PendingCfgVersion != cfgversion {
		s.mu.Unlock()
		return nil
	}
	before, track := s.snapshot()
	if cfgversion != "" {
		s.st.CfgVersion = cfgversion
	}
	s.st.SystemCfg = s.st.PendingSystemCfg
	s.st.PendingCfgVersion, s.st.PendingSystemCfg = "", ""
	s.applySystemCfg(s.st.SystemCfg)
	return s.commit(before, track)
}

// snapshot copies the state before a change, when OnChange will need to
// compare against it. Called with s.mu held.
func (s *Session) snapshot() (SessionState, bool) {
	if s.onChange == nil {
		return SessionState{}, false
	}
	return s.st.clone(), true
}

// commit releases s.mu and, if the state changed since before, hands the new
// state to OnChange. Calls are serialized by saveMu, and one whose change is
// older than a change already handed over is dropped, so OnChange never sees
// the state go backwards.
func (s *Session) commit(before SessionState, track bool) error {
	if !track || s.st.equal(before) {
		s.mu.Unlock()
		return nil
	}
	s.gen++
	gen, st := s.gen, s.st.clone()
	s.mu.Unlock()

	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if gen <= s.savedGen {
		return nil
	}
	s.savedGen = gen
	return s.onChange(st)
}
