package inform

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// The zero options must give exactly NewSession's payload, pending and
// adopted, so moving to NewSessionWith changes nothing on the wire.
func TestNewSessionWithZeroOptionsIsNewSession(t *testing.T) {
	for name, desc := range map[string]Descriptor{"usw": uswDesc(), "uap": uapDesc(), "ugw": ugwDesc(), "pdu": pduDesc()} {
		t.Run(name, func(t *testing.T) {
			a := NewSession(desc, testInformURL, testClock)
			b := NewSessionWith(desc, testInformURL, testClock, SessionOptions{})
			for _, step := range []string{"", `{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `"}`} {
				if step != "" {
					a.Apply(testClock, []byte(step))
					b.Apply(testClock, []byte(step))
				}
				if pa, pb := a.BuildPayload(testClock), b.BuildPayload(testClock); !bytes.Equal(pa, pb) {
					t.Fatalf("payloads differ after %q:\n%s\n%s", step, pa, pb)
				}
			}
		})
	}
}

func TestResume(t *testing.T) {
	cases := []struct {
		name   string
		resume SessionState
		want   map[string]any // payload keys
	}{
		{
			name:   "empty state is factory default",
			resume: SessionState{},
			want:   map[string]any{"x_authkey": DefaultKey, "cfgversion": "0", "inform_url": testInformURL, "default": true, "version": "1.2.3"},
		},
		{
			name: "adopted state",
			resume: SessionState{
				Key: adoptKey, CfgVersion: "c0ffee", Adopted: true, UseAESGCM: true,
				InformURL: adoptURI, Firmware: "7.6.11.17272",
			},
			want: map[string]any{"x_authkey": adoptKey, "cfgversion": "c0ffee", "inform_url": adoptURI, "default": false, "state": float64(4), "version": "7.6.11.17272"},
		},
		{
			name:   "provisioned tables are echoed",
			resume: SessionState{Key: adoptKey, Adopted: true, Provisioned: map[string]json.RawMessage{"port_overrides": json.RawMessage(`[{"port_idx":1}]`)}},
			want:   map[string]any{"cfgversion": "0", "port_overrides": []any{map[string]any{"port_idx": float64(1)}}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewSessionWith(uswDesc(), testInformURL, testClock, SessionOptions{Resume: &c.resume})
			m := decode(t, s)
			for k, v := range c.want {
				if !reflect.DeepEqual(m[k], v) {
					t.Errorf("%s = %#v, want %#v", k, m[k], v)
				}
			}
			if s.UseAESGCM() != c.resume.UseAESGCM {
				t.Errorf("UseAESGCM = %v, want %v", s.UseAESGCM(), c.resume.UseAESGCM)
			}
		})
	}
}

// The session copies the resumed state; the caller's copy is not aliased.
func TestResumeDoesNotAlias(t *testing.T) {
	st := SessionState{Key: adoptKey, Adopted: true, BlockedSTA: []string{"02:00:00:00:b1:01"}, BlockedSTAKnown: true}
	s := NewSessionWith(uswDesc(), testInformURL, testClock, SessionOptions{Resume: &st})
	st.BlockedSTA[0] = "changed"
	if got := s.State().BlockedSTA[0]; got != "02:00:00:00:b1:01" {
		t.Errorf("session state followed the caller's slice: %q", got)
	}
	got := s.State()
	got.BlockedSTA[0] = "changed"
	if s.State().BlockedSTA[0] != "02:00:00:00:b1:01" {
		t.Error("State returned the session's own slice")
	}
}

func TestOnChangeFiresOnlyOnChange(t *testing.T) {
	steps := []struct {
		body   string
		change bool
	}{
		{`{"_type":"noop","interval":10}`, false},
		{`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `","uri":"` + adoptURI + `"}`, true},
		{`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `","uri":"` + adoptURI + `"}`, false},
		{`{"_type":"setparam","mgmt_cfg":"cfgversion=abc\nuse_aes_gcm=true\n"}`, true},
		{`{"_type":"setparam","mgmt_cfg":"cfgversion=abc\nuse_aes_gcm=true\n"}`, false},
		{`{"_type":"setparam","blocked_sta":""}`, true},
		{`{"_type":"setparam","blocked_sta":""}`, false},
		{`{"_type":"cmd","cmd":"reboot"}`, false},
		{`{"_type":"cmd","cmd":"set-locate"}`, false},
		{`{"_type":"upgrade","version":"9.9.9"}`, true},
		{`{"_type":"upgrade","version":"9.9.9"}`, false},
		{`not json`, false},
		{`{"_type":"setdefault"}`, true},
	}
	var calls []SessionState
	s := NewSessionWith(uswDesc(), testInformURL, testClock, SessionOptions{
		OnChange: func(st SessionState) error { calls = append(calls, st); return nil },
	})
	for i, st := range steps {
		n := len(calls)
		s.Apply(testClock, []byte(st.body))
		if got := len(calls) > n; got != st.change {
			t.Errorf("step %d %s: OnChange called = %v, want %v", i, st.body, got, st.change)
		}
		if len(calls) > n && !reflect.DeepEqual(calls[len(calls)-1], s.State()) {
			t.Errorf("step %d: OnChange got %+v, State is %+v", i, calls[len(calls)-1], s.State())
		}
	}
}

func TestOnChangeErrorIsReported(t *testing.T) {
	s := NewSessionWith(uswDesc(), testInformURL, testClock, SessionOptions{
		OnChange: func(SessionState) error { return errors.New("disk full") },
	})
	fx := s.Apply(testClock, []byte(`{"_type":"cmd","cmd":"set-adopt","key":"`+adoptKey+`"}`))
	if len(fx) != 2 || fx[0].Kind != EffectAdoptingViaSetAdopt || fx[1].Kind != EffectStateSaveFailed || fx[1].Text != "disk full" {
		t.Fatalf("effects = %+v, want [AdoptingViaSetAdopt, StateSaveFailed disk full]", fx)
	}
	if s.AuthKey() != adoptKey {
		t.Error("a failed save undid the change")
	}
}

// With DeferCfgVersion a push waits until the caller has applied it, and the
// device keeps reporting the old version meanwhile.
func TestDeferCfgVersion(t *testing.T) {
	push := func(v, cfg string) string {
		return `{"_type":"setparam","cfgversion":"` + v + `","mgmt_cfg":"cfgversion=mgmt\n","system_cfg":"` + cfg + `"}`
	}
	const cfgA, cfgB = `outlet.2.relay_state=disabled\n`, `outlet.2.relay_state=enabled\n`
	type step struct {
		name        string
		body        string // reply to apply, or ""
		mark        string // MarkApplied argument, if body is ""
		wantPending string // pending cfgversion, "" for none
		wantCfg     string // reported cfgversion
		wantFx      bool   // an EffectCfgPending
	}
	steps := []step{
		{name: "push A waits", body: push("A", cfgA), wantPending: "A", wantCfg: "0", wantFx: true},
		{name: "repeat of A is quiet", body: push("A", cfgA), wantPending: "A", wantCfg: "0"},
		{name: "marking another version does nothing", mark: "B", wantPending: "A", wantCfg: "0"},
		{name: "marking A applies it", mark: "A", wantCfg: "A"},
		{name: "repeat of the applied push is quiet", body: push("A", cfgA), wantCfg: "A"},
		{name: "push B waits", body: push("B", cfgB), wantPending: "B", wantCfg: "A", wantFx: true},
		{name: "push B superseded by C", body: push("C", cfgA+`x=1\n`), wantPending: "C", wantCfg: "A", wantFx: true},
		{name: "controller back on A drops C", body: push("A", cfgA), wantCfg: "A"},
		{name: "mgmt_cfg alone still applies at once", body: `{"_type":"setparam","mgmt_cfg":"cfgversion=M\n"}`, wantCfg: "M"},
	}
	var saves int
	s := NewSessionWith(pduDesc(), testInformURL, testClock, SessionOptions{
		DeferCfgVersion: true,
		OnChange:        func(SessionState) error { saves++; return nil },
	})
	s.Apply(testClock, []byte(`{"_type":"cmd","cmd":"set-adopt","key":"`+adoptKey+`"}`))
	for _, st := range steps {
		var gotFx bool
		if st.body != "" {
			for _, e := range s.Apply(testClock, []byte(st.body)) {
				if e.Kind == EffectCfgPending {
					gotFx = e.Text == st.wantPending
				}
			}
		} else if err := s.MarkApplied(st.mark); err != nil {
			t.Fatalf("%s: MarkApplied: %v", st.name, err)
		}
		if gotFx != st.wantFx {
			t.Errorf("%s: EffectCfgPending = %v, want %v", st.name, gotFx, st.wantFx)
		}
		v, _, ok := s.Pending()
		if ok != (st.wantPending != "") || v != st.wantPending {
			t.Errorf("%s: Pending = %q %v, want %q", st.name, v, ok, st.wantPending)
		}
		if got := decode(t, s)["cfgversion"]; got != st.wantCfg {
			t.Errorf("%s: reported cfgversion = %v, want %s", st.name, got, st.wantCfg)
		}
	}
	if saves == 0 {
		t.Error("OnChange never ran")
	}
}

// A deferred push's relay states are configuration like the rest of it: they
// show in the outlet table once the push is applied, not before.
func TestDeferredRelayStateWaitsForMarkApplied(t *testing.T) {
	s := NewSessionWith(pduDesc(), testInformURL, testClock, SessionOptions{DeferCfgVersion: true})
	adopt(s)
	relay := func() any {
		return decode(t, s)["outlet_table"].([]any)[1].(map[string]any)["relay_state"]
	}
	s.Apply(testClock, []byte(`{"_type":"setparam","cfgversion":"A","system_cfg":"outlet.2.relay_state=disabled\n"}`))
	if got := relay(); got != true {
		t.Errorf("outlet 2 relay_state = %v before MarkApplied, want the old true", got)
	}
	if err := s.MarkApplied("A"); err != nil {
		t.Fatal(err)
	}
	if got := relay(); got != false {
		t.Errorf("outlet 2 relay_state = %v after MarkApplied, want false", got)
	}
}

func TestPendingWithoutDeferIsEmpty(t *testing.T) {
	s := NewSession(uswDesc(), testInformURL, testClock)
	adopt(s)
	s.Apply(testClock, []byte(`{"_type":"setparam","cfgversion":"A","system_cfg":"switch.stp.priority=4096\n"}`))
	if _, _, ok := s.Pending(); ok {
		t.Error("Pending reported a push without DeferCfgVersion")
	}
	if st := s.State(); st.CfgVersion != "A" || st.SystemCfg != "switch.stp.priority=4096\n" {
		t.Errorf("state = %q %q, want the push applied at once", st.CfgVersion, st.SystemCfg)
	}
}

// The provider sees the Descriptor's payload with the setstate echo, may change
// any of it, and cannot touch the lifecycle keys. It runs once per inform.
func TestPayloadProvider(t *testing.T) {
	var calls int
	var sawEcho, sawState bool
	p := PayloadFunc(func(m map[string]any, now time.Time, st SessionState) {
		calls++
		_, sawEcho = m["port_overrides"]
		sawState = st.Adopted && st.Provisioned["port_overrides"] != nil
		m["port_table"] = []map[string]any{{"port_idx": 1, "name": "from provider"}}
		delete(m, "selfrun_beacon")
		for _, k := range []string{"inform_url", "cfgversion", "x_authkey", "default", "_default_key", "state", "notif_reason"} {
			m[k] = "provider"
		}
	})
	s := NewSessionWith(ugwDesc(), testInformURL, testClock, SessionOptions{Payload: p})
	s.Apply(testClock, []byte(`{"_type":"cmd","cmd":"set-adopt","key":"`+adoptKey+`"}`))
	s.Apply(testClock, []byte(`{"_type":"setstate","port_overrides":[{"port_idx":1}]}`))
	s.Apply(testClock, []byte(`{"_type":"cmd","cmd":"wg-genkeypair","request_id":"r1"}`))
	if _, err := s.EncodeInform(testClock); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("provider called %d times for one inform, want 1", calls)
	}
	if !sawEcho || !sawState {
		t.Errorf("provider did not see the setstate echo (payload %v, state %v)", sawEcho, sawState)
	}
	var m map[string]any
	if err := json.Unmarshal(s.LastPayload(), &m); err != nil {
		t.Fatal(err)
	}
	if pt := m["port_table"].([]any); pt[0].(map[string]any)["name"] != "from provider" {
		t.Errorf("port_table = %v, want the provider's", pt)
	}
	if _, ok := m["selfrun_beacon"]; ok {
		t.Error("provider could not delete a key")
	}
	want := map[string]any{
		"inform_url": testInformURL, "cfgversion": "0", "x_authkey": adoptKey,
		"default": false, "_default_key": false, "state": float64(4), "notif_reason": "cmd",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("lifecycle key %s = %v, want %v", k, m[k], v)
		}
	}
}

// The JSON names are the on-disk format; renaming one loses every saved state.
func TestSessionStateJSON(t *testing.T) {
	st := SessionState{
		Key: adoptKey, CfgVersion: "c", Adopted: true, UseAESGCM: true, InformURL: adoptURI,
		Provisioned:       map[string]json.RawMessage{"vap_table": json.RawMessage(`[]`)},
		SystemCfg:         "a=1",
		PendingCfgVersion: "d", PendingSystemCfg: "a=2", Firmware: "9.9.9",
		BlockedSTA: []string{"02:00:00:00:b1:01"}, BlockedSTAKnown: true,
		OutletRelay: map[int]bool{2: false},
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"authkey":"aa03d5cfcc0d08eaf66e1cb798b07522","cfgversion":"c","adopted":true,"use_aes_gcm":true,"inform_url":"http://172.30.0.2:8080/inform","provisioned":{"vap_table":[]},"system_cfg":"a=1","pending_cfgversion":"d","pending_system_cfg":"a=2","firmware":"9.9.9","blocked_sta":["02:00:00:00:b1:01"],"blocked_sta_known":true,"outlet_relay":{"2":false}}`
	if string(b) != want {
		t.Errorf("encoded state:\n%s\nwant\n%s", b, want)
	}
	var back SessionState
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, st) {
		t.Errorf("round trip: %+v, want %+v", back, st)
	}
}

// Run under -race: informs, replies, reads and MarkApplied from several
// goroutines at once. OnChange calls never overlap and never go backwards,
// and the last one carries the final state.
func TestSessionConcurrentUse(t *testing.T) {
	var mu sync.Mutex
	var inCall bool
	var last SessionState
	var saves int
	s := NewSessionWith(pduDesc(), testInformURL, testClock, SessionOptions{
		DeferCfgVersion: true,
		Payload:         PayloadFunc(func(m map[string]any, _ time.Time, _ SessionState) { m["extra"] = 1 }),
		OnChange: func(st SessionState) error {
			mu.Lock()
			if inCall {
				t.Error("OnChange calls overlap")
			}
			inCall = true
			mu.Unlock()
			time.Sleep(time.Microsecond)
			mu.Lock()
			inCall = false
			last = st
			saves++
			mu.Unlock()
			return nil
		},
	})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				v := strings.Repeat("v", g+1) + string(rune('a'+i%26))
				s.Apply(testClock, []byte(`{"_type":"setparam","cfgversion":"`+v+`","system_cfg":"outlet.1.relay_state=enabled\n`+v+`=1"}`))
				if cv, _, ok := s.Pending(); ok {
					_ = s.MarkApplied(cv)
				}
				if _, err := s.EncodeInform(testClock); err != nil {
					t.Error(err)
				}
				_ = s.State()
				_ = s.LastPayload()
			}
		}()
	}
	wg.Wait()
	// A save dropped as stale was overtaken by a newer one, so the last
	// save is the final state.
	mu.Lock()
	defer mu.Unlock()
	if saves == 0 || !reflect.DeepEqual(last, s.State()) {
		t.Errorf("last OnChange state %+v, final State %+v (saves %d)", last, s.State(), saves)
	}
}
