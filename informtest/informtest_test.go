package informtest_test

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jamesbraid/unifi-emu/inform"
	"github.com/jamesbraid/unifi-emu/informtest"
)

const adoptKey = "aa03d5cfcc0d08eaf66e1cb798b07522"

var clock = time.Unix(1_700_000_000, 0)

func newSession(c *informtest.Controller) *inform.Session {
	return inform.NewSession(inform.Descriptor{
		MAC: "02:00:00:00:00:01", Serial: "020000000001", Model: "USWED35",
		Version: "7.0.0", IP: "192.0.2.10", Type: "usw",
	}, c.URL(), clock)
}

// informOnce is the smallest inform client: encode, POST, apply the reply.
// It returns the HTTP status and the effects of the reply.
func informOnce(t *testing.T, s *inform.Session) (int, []inform.Effect) {
	t.Helper()
	key := s.AuthKey()
	enc, err := s.EncodeInform(clock)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(s.InformURL(), "application/x-binary", bytes.NewReader(enc))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(body) == 0 {
		if resp.StatusCode != http.StatusOK && len(body) != 0 {
			t.Errorf("HTTP %d carried a body: %q", resp.StatusCode, body)
		}
		return resp.StatusCode, nil
	}
	pkt, err := inform.Decode(body, key)
	if err != nil {
		t.Fatalf("reply does not decrypt with the inform's key: %v", err)
	}
	return resp.StatusCode, s.Apply(clock, pkt.Payload)
}

func TestQueueThenNotFound(t *testing.T) {
	c := informtest.New(t)
	s := newSession(c)
	c.Reply(informtest.Reply{Status: http.StatusServiceUnavailable}, informtest.JSON(`{"_type":"noop","interval":30}`))
	want := []struct {
		status int
		kind   inform.EffectKind
	}{
		{http.StatusServiceUnavailable, -1},
		{http.StatusOK, inform.EffectInterval},
		{http.StatusNotFound, -1},
		{http.StatusNotFound, -1},
	}
	for i, w := range want {
		status, fx := informOnce(t, s)
		if status != w.status {
			t.Errorf("inform %d: HTTP %d, want %d", i, status, w.status)
		}
		if w.kind >= 0 && (len(fx) != 1 || fx[0].Kind != w.kind) {
			t.Errorf("inform %d: effects %+v, want one %v", i, fx, w.kind)
		}
	}
	if got := len(c.Informs()); got != len(want) {
		t.Errorf("recorded %d informs, want %d", got, len(want))
	}
}

func TestFallback(t *testing.T) {
	c := informtest.New(t)
	s := newSession(c)
	c.Fallback(informtest.JSON(`{"_type":"noop"}`))
	for range 3 {
		if status, _ := informOnce(t, s); status != http.StatusOK {
			t.Fatalf("HTTP %d, want the fallback's 200", status)
		}
	}
}

// The controller follows the key through both delivery channels, and through
// the switch to GCM, which only changes the mode the next inform uses.
func TestKeyTracking(t *testing.T) {
	cases := []struct {
		name    string
		replies []string
		wantKey string
		wantGCM bool
	}{
		{"set-adopt", []string{`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `"}`}, adoptKey, false},
		{"mgmt_cfg authkey with gcm", []string{`{"_type":"setparam","mgmt_cfg":"cfgversion=1\nauthkey=` + adoptKey + `\nuse_aes_gcm=true\n"}`}, adoptKey, true},
		{"setdefault returns to the default key", []string{
			`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `"}`,
			`{"_type":"setdefault"}`,
		}, inform.DefaultKey, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := informtest.New(t)
			s := newSession(c)
			for _, r := range tc.replies {
				c.Reply(informtest.JSON(r))
			}
			for range tc.replies {
				informOnce(t, s)
			}
			if c.Key() != tc.wantKey {
				t.Errorf("controller key = %q, want %q", c.Key(), tc.wantKey)
			}
			informOnce(t, s) // on the new key, answered 404
			in, ok := c.LastInform()
			if !ok || in.Key != tc.wantKey || in.GCM != tc.wantGCM || in.Status != http.StatusNotFound {
				t.Errorf("last inform: key %q gcm %v status %d, want %q %v 404", in.Key, in.GCM, in.Status, tc.wantKey, tc.wantGCM)
			}
		})
	}
}

func TestLastInformIsTheDecodedPayload(t *testing.T) {
	c := informtest.New(t)
	if _, ok := c.LastInform(); ok {
		t.Fatal("LastInform before any inform")
	}
	s := newSession(c)
	informOnce(t, s)
	in, ok := c.LastInform()
	if !ok {
		t.Fatal("no inform recorded")
	}
	if !bytes.Equal(in.Payload, s.LastPayload()) {
		t.Errorf("recorded payload differs from the one sent")
	}
	if in.Fields["mac"] != "02:00:00:00:00:01" || in.MAC != [6]byte{2, 0, 0, 0, 0, 1} {
		t.Errorf("fields mac %v, header mac %v", in.Fields["mac"], in.MAC)
	}
}

func TestForget(t *testing.T) {
	cases := []struct {
		forget informtest.Forget
		// statuses answered to the informs after the Forget, while the
		// device does what an inform.Session does with them.
		want []int
		// whether the device ends up reset
		reset bool
	}{
		{informtest.ForgetNetwork11(), []int{200, 404, 404}, true},
		{informtest.ForgetNetwork10(), []int{200, 400, 400, 400, 400, 400, 400, 404}, true},
	}
	for _, tc := range cases {
		t.Run(tc.forget.Version, func(t *testing.T) {
			c := informtest.New(t)
			s := newSession(c)
			c.Reply(informtest.JSON(`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `"}`))
			informOnce(t, s)
			c.Forget(tc.forget)
			var got []int
			for range tc.want {
				status, _ := informOnce(t, s)
				got = append(got, status)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("statuses %v, want %v", got, tc.want)
			}
			if s.Adopted() == tc.reset || (s.AuthKey() == inform.DefaultKey) != tc.reset {
				t.Errorf("device adopted=%v key=%q after the Forget", s.Adopted(), s.AuthKey())
			}
		})
	}
}

// A device that missed the setdefault (it was down) keeps informing on the
// forgotten key, and Network 11.0.99 refuses every one with an empty 400.
func TestForgetNetwork11MissedSetdefault(t *testing.T) {
	c := informtest.New(t)
	s := newSession(c)
	c.Reply(informtest.JSON(`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `"}`))
	informOnce(t, s)
	c.Forget(informtest.ForgetNetwork11())

	// The setdefault goes to the first inform on the old key; this device
	// is down and never applies it.
	resumed := inform.NewSessionWith(inform.Descriptor{MAC: "02:00:00:00:00:01", Type: "usw"}, c.URL(), clock,
		inform.SessionOptions{Resume: &inform.SessionState{Key: adoptKey, Adopted: true}})
	enc, err := resumed.EncodeInform(clock)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(c.URL(), "application/x-binary", bytes.NewReader(enc))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first inform after the Forget: HTTP %d, want the setdefault", resp.StatusCode)
	}
	for i := range 3 {
		if status, _ := informOnce(t, resumed); status != http.StatusBadRequest {
			t.Errorf("inform %d on the forgotten key: HTTP %d, want 400", i, status)
		}
	}
}
