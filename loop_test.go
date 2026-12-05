package emu

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jamesbraid/unifi-emu/inform"
	"github.com/jamesbraid/unifi-emu/informtest"
)

func ugwSpec() DeviceSpec {
	return DeviceSpec{MAC: "dc:9f:db:00:00:01", Model: "UGW3", IP: "10.0.0.1"}
}

func uswSpec() DeviceSpec {
	return DeviceSpec{MAC: "00:27:22:00:00:02", Model: "USWED74", IP: "10.0.0.3"}
}

func uapSpec() DeviceSpec {
	return DeviceSpec{MAC: "00:15:6d:00:00:01", Model: "U7MP", IP: "10.0.0.57"}
}

func deviceKey(d *device) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.session.AuthKey()
}

// runDevice starts d's inform loop until the test ends.
func runDevice(t *testing.T, d *device) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

// waitFor polls cond every 5ms for up to 2s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after 2s waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// adoptAll makes c answer as a controller does once the user has clicked
// Adopt: a default-key inform gets set-adopt, an adopted-key inform a noop.
// Every device gets the same key, so one controller serves several.
func adoptAll(c *informtest.Controller) {
	setAdopt := informtest.JSON(`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `","uri":"` + c.URL() + `"}`)
	noop := informtest.JSON(`{"_type":"noop","interval":1}`)
	c.FallbackFunc(func(in informtest.Inform) informtest.Reply {
		if in.Key == inform.DefaultKey {
			return setAdopt
		}
		return noop
	})
}

// The real adoption handshake: the controller 404s a pending device until
// the user clicks Adopt, then answers its default-key inform with set-adopt
// and its adopted-key informs with a noop.
func TestDeviceLoopFullHandshake(t *testing.T) {
	specs := map[string]DeviceSpec{
		"ugw": ugwSpec(),
		"usw": uswSpec(),
		"uap": uapSpec(),
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			c := informtest.New(t)
			d, err := newDevice(spec, c.URL())
			if err != nil {
				t.Fatalf("newDevice: %v", err)
			}
			d.interval = 20 * time.Millisecond

			// Sampled at the first adopt-key inform: the device state then,
			// and the state field the inform carried.
			firstAdoptedState := atomic.Int32{}
			firstAdoptedState.Store(-1)
			firstProtocolState := atomic.Int32{}
			firstProtocolState.Store(-1)
			c.OnInform(func(in informtest.Inform) {
				if in.Key == inform.DefaultKey {
					return
				}
				if firstAdoptedState.CompareAndSwap(-1, int32(d.State())) {
					if st, ok := in.Fields["state"].(float64); ok {
						firstProtocolState.Store(int32(st))
					}
				}
			})
			runDevice(t, d)

			// Pending: the controller has nothing queued, so it 404s.
			time.Sleep(150 * time.Millisecond)
			informs := c.Informs()
			if len(informs) < 3 {
				t.Errorf("informs after 150ms = %d, want >= 3", len(informs))
			}
			for _, in := range informs {
				if in.Key != inform.DefaultKey || in.Status != http.StatusNotFound {
					t.Errorf("pending inform on key %q answered %d, want the default key and 404", in.Key, in.Status)
				}
			}
			if got := d.State(); got != StatePending {
				t.Errorf("state = %v, want PENDING while controller 404s", got)
			}
			if in, ok := c.LastInform(); !ok || in.Fields["default"] != true {
				t.Errorf("last payload default flag = %v, want true while pending", in.Fields["default"])
			}

			// Adoption: the user clicks Adopt. The device must rotate keys
			// mid-stream, inform once with the adopt key while ADOPTING, then connect.
			adoptAll(c)
			waitFor(t, "CONNECTED", func() bool { return d.State() == StateConnected })
			if in, _ := c.LastInform(); in.Key != adoptKey {
				t.Errorf("last inform on key %q, want the adopt key", in.Key)
			}
			if got := deviceKey(d); got != adoptKey {
				t.Errorf("key = %q, want rotated key %q", got, adoptKey)
			}
			if got := DeviceState(firstAdoptedState.Load()); got != StateAdopting {
				t.Errorf("first adopt-key inform sent in state %v, want ADOPTING", got)
			}
			if got := firstProtocolState.Load(); got != 4 {
				t.Errorf("first adopt-key inform protocol state = %d, want 4", got)
			}
		})
	}
}

func TestDeviceLoopSwitchesToNegotiatedGCM(t *testing.T) {
	c := informtest.New(t)
	c.Reply(informtest.JSON(`{"_type":"setparam","mgmt_cfg":"cfgversion=abc123\nauthkey=` + adoptKey + `\nuse_aes_gcm=true\n"}`))
	c.Fallback(informtest.JSON(`{"_type":"noop"}`))

	d, err := newDevice(uapSpec(), c.URL())
	if err != nil {
		t.Fatalf("newDevice: %v", err)
	}
	d.interval = 10 * time.Millisecond
	runDevice(t, d)

	waitFor(t, "a GCM inform after use_aes_gcm=true", func() bool {
		in, ok := c.LastInform()
		return ok && in.GCM && in.Key == adoptKey
	})
}

func TestDeviceLoopStopsOnContextCancel(t *testing.T) {
	c := informtest.New(t)
	d, err := newDevice(ugwSpec(), c.URL())
	if err != nil {
		t.Fatalf("newDevice: %v", err)
	}
	d.interval = time.Hour // only ctx.Done may wake the loop

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.run(ctx)
	}()

	waitFor(t, "the first inform", func() bool { return c.Count() > 0 })
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return within 2s of cancel")
	}
}

// A Forget on Network 11.0.99: the controller answers the adopted device's
// next inform with a setdefault envelope, and the device goes back to pending
// on the default key, where it gets the 404s of a device nobody adopted.
func TestDeviceLoopForgottenOnNetwork11(t *testing.T) {
	c := informtest.New(t)
	c.Reply(informtest.JSON(`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `"}`))
	c.Fallback(informtest.JSON(`{"_type":"noop"}`))
	d, err := newDevice(uswSpec(), c.URL())
	if err != nil {
		t.Fatalf("newDevice: %v", err)
	}
	d.interval = 10 * time.Millisecond
	runDevice(t, d)
	waitFor(t, "CONNECTED", func() bool { return d.State() == StateConnected })

	c.Fallback(informtest.NotFound)
	c.Forget(informtest.ForgetNetwork11())
	waitFor(t, "PENDING after the Forget", func() bool { return d.State() == StatePending })
	waitFor(t, "a 404 on the default key", func() bool {
		in, _ := c.LastInform()
		return in.Key == inform.DefaultKey && in.Status == http.StatusNotFound
	})
	for _, in := range c.Informs() {
		if in.Status == http.StatusBadRequest {
			t.Errorf("an inform was refused: the device kept the forgotten key")
		}
	}
}

// lockedBuffer is a bytes.Buffer safe for concurrent log writes and test
// reads; the log package serializes each Write, the test reads in parallel.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The 404 verdict needs per-device evidence of the inform HTTP-status
// flow: the first 404 must speak up (pending is normal), repeats must
// stay silent, and the first 200 must say how many 404s preceded it.
func TestInformStatusTransitionsLogged(t *testing.T) {
	var logs lockedBuffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	c := informtest.New(t)
	c.Reply(informtest.NotFound, informtest.NotFound) // two "pending, nothing queued" replies
	c.Fallback(informtest.JSON(`{"_type":"noop","interval":1}`))

	d, err := newDevice(ugwSpec(), c.URL())
	if err != nil {
		t.Fatalf("newDevice: %v", err)
	}
	d.interval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for {
		out := logs.String()
		if strings.Contains(out, "inform: HTTP 200 after 2 x 404") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing 404->200 transition logs, got:\n%s", out)
		}
		time.Sleep(5 * time.Millisecond)
	}

	out := logs.String()
	mac := "dc:9f:db:00:00:01"
	first404 := "[" + mac + "] inform: HTTP 404 (nothing queued)"
	if !strings.Contains(out, first404) {
		t.Errorf("missing first-404 log %q, got:\n%s", first404, out)
	}
	if n := strings.Count(out, "HTTP 404"); n != 1 {
		t.Errorf("404 logged %d times, want exactly 1 (repeats stay silent):\n%s", n, out)
	}
	if !strings.Contains(out, "["+mac+"] inform: HTTP 200 after 2 x 404") {
		t.Errorf("missing 200-after-404s transition, got:\n%s", out)
	}
	time.Sleep(50 * time.Millisecond) // several more 200 informs must stay silent
	if n := strings.Count(logs.String(), "HTTP 200"); n != 1 {
		t.Errorf("200 logged %d times, want exactly 1 (repeats stay silent)", n)
	}
}

// Silence on a repeated status is right for a short run and wrong for a long
// one: a device the controller never lists 404s forever, and the transition
// log alone then says nothing for as long as the device is stuck -- exactly
// when an operator needs to know it is still trying rather than wedged. The
// heartbeat relogs the run periodically without restoring per-inform spam.
func TestInformStatusHeartbeatWhileStuck(t *testing.T) {
	var logs lockedBuffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	prevHeartbeat := informStatusHeartbeat
	informStatusHeartbeat = 20 * time.Millisecond
	t.Cleanup(func() { informStatusHeartbeat = prevHeartbeat })

	// A controller that never lists the device: 404, every time, forever.
	c := informtest.New(t)

	d, err := newDevice(ugwSpec(), c.URL())
	if err != nil {
		t.Fatalf("newDevice: %v", err)
	}
	d.interval = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.run(ctx)

	mac := "dc:9f:db:00:00:01"
	heartbeat := "[" + mac + "] inform: still HTTP 404 ("
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := logs.String()
		if strings.Count(got, heartbeat) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want at least 2 %q heartbeats, got:\n%s", heartbeat, got)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The heartbeat supplements the transition log, it does not replace it.
	out := logs.String()
	first404 := "[" + mac + "] inform: HTTP 404 (nothing queued)"
	if n := strings.Count(out, first404); n != 1 {
		t.Errorf("first-404 transition logged %d times, want exactly 1:\n%s", n, out)
	}
	// The run count must climb, proving it reports the run and not a constant.
	// How many informs land inside one heartbeat window is timing-dependent,
	// so assert the growth, not any particular count.
	runs := regexp.MustCompile(`still HTTP 404 \((\d+) in a row`).FindAllStringSubmatch(out, -1)
	if len(runs) < 2 {
		t.Fatalf("want at least 2 heartbeat run counts, got %d:\n%s", len(runs), out)
	}
	first, _ := strconv.Atoi(runs[0][1])
	second, _ := strconv.Atoi(runs[1][1])
	if second <= first {
		t.Errorf("heartbeat run count did not grow: %d then %d:\n%s", first, second, out)
	}
}

// A controller that accepts the inform and never answers must not hold the
// device forever: the inform times out and the device informs again.
func TestInformTimesOutOnAHungController(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs before srv.Close, which waits for handlers

	d, err := newDevice(ugwSpec(), srv.URL+"/inform")
	if err != nil {
		t.Fatalf("newDevice: %v", err)
	}
	if d.client.Timeout != informTimeout {
		t.Errorf("inform client timeout = %v, want %v", d.client.Timeout, informTimeout)
	}
	d.client.Timeout = 50 * time.Millisecond
	d.interval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("informs = %d after 2s against a hung controller, want >= 2", calls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
