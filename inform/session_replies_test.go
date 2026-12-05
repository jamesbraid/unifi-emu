package inform

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// uptimeAt reads the uptime an inform built at now would report.
func uptimeAt(t *testing.T, s *Session, now time.Time) float64 {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(s.BuildPayload(now), &m); err != nil {
		t.Fatalf("BuildPayload is not valid JSON: %v", err)
	}
	return m["uptime"].(float64)
}

// reboot, setdefault and upgrade arrive as envelopes of their own, not only
// as commands. The reboot and setdefault bodies are as captured (disunified's
// reply logs: reboot from Network 10.6.106, setdefault from 11.0.99, ids
// scrubbed). upgrade2 is handled as upgrade in either form.
func TestReplyEnvelopesActLikeTheirCommands(t *testing.T) {
	later := testClock.Add(time.Hour)
	cases := []struct {
		name     string
		body     string
		wantKind EffectKind
		check    func(t *testing.T, s *Session)
	}{
		{
			name:     "reboot envelope",
			body:     `{"_type": "reboot", "datetime": "2026-10-28T00:30:09Z", "device_id": "00000000000000000000000000000006", "reboot_type": "soft", "server_time_in_utc": "1793147418939", "time": 1793147409959}`,
			wantKind: EffectRebooted,
			check: func(t *testing.T, s *Session) {
				if up := uptimeAt(t, s, later); up != 0 {
					t.Errorf("uptime = %v after reboot, want 0", up)
				}
				if !s.Adopted() || s.AuthKey() != adoptKey {
					t.Errorf("reboot disturbed adoption: adopted=%v key=%q", s.Adopted(), s.AuthKey())
				}
			},
		},
		{
			name:     "setdefault envelope",
			body:     `{"_type": "setdefault", "server_time_in_utc": "1794863021093"}`,
			wantKind: EffectFactoryReset,
			check: func(t *testing.T, s *Session) {
				if s.Adopted() || s.AuthKey() != DefaultKey || s.UseAESGCM() {
					t.Errorf("not reset: adopted=%v key=%q gcm=%v", s.Adopted(), s.AuthKey(), s.UseAESGCM())
				}
				if m := decode(t, s); m["cfgversion"] != "0" || m["default"] != true {
					t.Errorf("payload not factory-default: cfgversion=%v default=%v", m["cfgversion"], m["default"])
				}
			},
		},
		{
			name:     "upgrade2 envelope",
			body:     `{"_type":"upgrade2","version":"7.6.11.17272","url":"http://fw/fw.bin"}`,
			wantKind: EffectUpgraded,
			check: func(t *testing.T, s *Session) {
				if m := decode(t, s); m["version"] != "7.6.11.17272" {
					t.Errorf("version = %v, want the upgrade target", m["version"])
				}
				if up := uptimeAt(t, s, later); up != 0 {
					t.Errorf("uptime = %v after upgrade, want 0", up)
				}
			},
		},
		{
			name:     "upgrade2 cmd",
			body:     `{"_type":"cmd","cmd":"upgrade2","version":"7.6.11.17272"}`,
			wantKind: EffectUpgraded,
			check: func(t *testing.T, s *Session) {
				if m := decode(t, s); m["version"] != "7.6.11.17272" {
					t.Errorf("version = %v, want the upgrade target", m["version"])
				}
			},
		},
		{
			name:     "upgrade cmd",
			body:     `{"_type":"cmd","cmd":"upgrade","version":"7.6.11.17272"}`,
			wantKind: EffectUpgraded,
			check: func(t *testing.T, s *Session) {
				if m := decode(t, s); m["version"] != "7.6.11.17272" {
					t.Errorf("version = %v, want the upgrade target", m["version"])
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewSession(uswDesc(), testInformURL, testClock)
			s.Apply(testClock, []byte(`{"_type":"setparam","mgmt_cfg":"cfgversion=abc123\nauthkey=`+adoptKey+`\nuse_aes_gcm=true\n"}`))
			fx := s.Apply(later, []byte(c.body))
			if len(fx) != 1 || fx[0].Kind != c.wantKind {
				t.Fatalf("effects = %+v, want one %v", fx, c.wantKind)
			}
			c.check(t, s)
		})
	}
}

func TestPortRecoveryNamesThePort(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		// As captured on Network 11.0.99 (disunified's reply log, ids scrubbed).
		{"port", `{"_id": "00000000000000000000000000000001", "_type": "cmd", "cmd": "port-recovery", "datetime": 1794767380256, "device_id": "00000000000000000000000000000002", "port": 17, "server_time_in_utc": "1794767381733", "time": 1794767380256}`, "17"},
		{"port_idx fallback", `{"_type":"cmd","cmd":"port-recovery","port_idx":5}`, "5"},
		{"port wins over port_idx", `{"_type":"cmd","cmd":"port-recovery","port":3,"port_idx":5}`, "3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewSession(uswDesc(), testInformURL, testClock)
			adopt(s)
			fx := s.Apply(testClock, []byte(c.body))
			if len(fx) != 1 || fx[0].Kind != EffectPortRecovery || fx[0].Text != c.want {
				t.Fatalf("effects = %+v, want one EffectPortRecovery for port %s", fx, c.want)
			}
		})
	}
}

// The block list comes whole in setparam's blocked_sta, and block-sta /
// unblock-sta change it ahead of the next setparam. MACs as captured on
// Network 11.0.99 (disunified's reply logs).
func TestBlockedSTA(t *testing.T) {
	const a, b = "02:00:00:00:b1:01", "02:00:00:00:b1:02"
	steps := []struct {
		name      string
		body      string
		wantFx    []string // EffectBlockedSTA texts, in order
		wantList  []string
		wantKnown bool
	}{
		{"block-sta before any list is ignored", `{"_type":"cmd","cmd":"block-sta","mac":"` + a + `"}`, nil, nil, false},
		{"setparam without the field leaves it unknown", `{"_type":"setparam","mgmt_cfg":"cfgversion=1\n"}`, nil, nil, false},
		{"empty list is a list", `{"_type":"setparam","blocked_sta":""}`, []string{""}, nil, true},
		{"block-sta adds", `{"_type":"cmd","cmd":"block-sta","mac":"` + strings.ToUpper(b) + `"}`, []string{b}, []string{b}, true},
		{"block-sta again is no change", `{"_type":"cmd","cmd":"block-sta","mac":"` + b + `"}`, nil, []string{b}, true},
		{"setparam replaces, sorted", `{"_type":"setparam","blocked_sta":"` + b + `\n` + a + `"}`, []string{a + "," + b}, []string{a, b}, true},
		{"identical setparam is no change", `{"_type":"setparam","blocked_sta":"` + a + `\n` + b + `"}`, nil, []string{a, b}, true},
		{"unblock-sta removes", `{"_type":"cmd","cmd":"unblock-sta","mac":"` + a + `"}`, []string{b}, []string{b}, true},
		{"bad MAC is ignored", `{"_type":"cmd","cmd":"block-sta","mac":"nonsense"}`, nil, []string{b}, true},
		{"setdefault forgets the list", `{"_type":"setdefault"}`, nil, nil, false},
	}
	s := NewSession(uswDesc(), testInformURL, testClock)
	adopt(s)
	for _, st := range steps {
		var got []string
		for _, e := range s.Apply(testClock, []byte(st.body)) {
			if e.Kind == EffectBlockedSTA {
				got = append(got, e.Text)
			}
		}
		if !slices.Equal(got, st.wantFx) {
			t.Errorf("%s: EffectBlockedSTA texts = %q, want %q", st.name, got, st.wantFx)
		}
		if !slices.Equal(s.st.BlockedSTA, st.wantList) || s.st.BlockedSTAKnown != st.wantKnown {
			t.Errorf("%s: list = %q known=%v, want %q known=%v", st.name, s.st.BlockedSTA, s.st.BlockedSTAKnown, st.wantList, st.wantKnown)
		}
	}
}

func TestParseBlockedSTA(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"02:00:00:00:B1:02\n02:00:00:00:b1:01", []string{"02:00:00:00:b1:01", "02:00:00:00:b1:02"}},
		{"02:00:00:00:b1:01,02:00:00:00:b1:01 junk", []string{"02:00:00:00:b1:01"}},
	}
	for _, c := range cases {
		if got := parseBlockedSTA(c.in); !slices.Equal(got, c.want) {
			t.Errorf("parseBlockedSTA(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A config push names its version at the top level, beside system_cfg. That
// is the version the controller waits to see reported; without system_cfg
// the mgmt_cfg line is what counts.
func TestSetparamCfgversionSource(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"mgmt_cfg only", `{"_type":"setparam","mgmt_cfg":"cfgversion=mgmt\n"}`, "mgmt"},
		{"system_cfg prefers top level", `{"_type":"setparam","cfgversion":"top","mgmt_cfg":"cfgversion=mgmt\n","system_cfg":"switch.stp.priority=4096\n"}`, "top"},
		{"system_cfg without top level", `{"_type":"setparam","mgmt_cfg":"cfgversion=mgmt\n","system_cfg":"switch.stp.priority=4096\n"}`, "mgmt"},
		{"top level without system_cfg", `{"_type":"setparam","cfgversion":"top","mgmt_cfg":"cfgversion=mgmt\n"}`, "mgmt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewSession(uswDesc(), testInformURL, testClock)
			adopt(s)
			s.Apply(testClock, []byte(c.body))
			if got := decode(t, s)["cfgversion"]; got != c.want {
				t.Errorf("cfgversion = %v, want %s", got, c.want)
			}
		})
	}
}
