// Package informtest is an in-process fake UniFi controller for testing inform
// clients: the emulator's device loop, a bridge built on inform.Session, or
// anything else that speaks the inform protocol.
//
// The fake decrypts each inform with the key the controller would hold, records
// it, and answers with the next scripted reply, encrypted the way a real
// controller does: with the key the inform used, in the inform's mode (AES-CBC
// or AES-GCM). It follows the key the way a controller does, through set-adopt
// and mgmt_cfg authkey replies, and it can forget a device the way a given
// controller version does. It does nothing else a controller does: it keeps no
// device records, sends nothing unscripted, and checks nothing in the payload.
//
// It depends only on the inform package and the standard library. Unlike
// inform, it is not yet covered by the compatibility promise in
// docs/COMPATIBILITY.md: any release may change it.
package informtest

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jamesbraid/unifi-emu/inform"
)

// Reply is one scripted answer to an inform.
type Reply struct {
	// Status is the HTTP status, 200 when zero. Any other status is sent
	// with an empty body, as a controller sends its 404s and 400s.
	Status int
	// Payload is the reply's JSON, encrypted with the key the inform came
	// in on, in the inform's mode. Empty sends a 200 with no body.
	Payload string
}

// JSON is a 200 Reply carrying payload.
func JSON(payload string) Reply { return Reply{Payload: payload} }

// NotFound is the 404 a controller answers when nothing is queued for a
// device, which is every inform from a device nobody has adopted.
var NotFound = Reply{Status: http.StatusNotFound}

// Inform is one inform the controller received.
type Inform struct {
	// MAC is the device MAC from the packet header.
	MAC [6]byte
	// Key is the key that decrypted the inform.
	Key string
	// GCM reports an AES-GCM inform; false is AES-CBC.
	GCM bool
	// Payload is the decrypted JSON, byte for byte.
	Payload []byte
	// Fields is Payload decoded.
	Fields map[string]any
	// Status is the HTTP status the controller answered with.
	Status int
}

// Forget describes how a controller treats a device after an operator forgets
// it. ForgetNetwork11 and ForgetNetwork10 return the behaviour of the
// controller versions it has been seen on.
type Forget struct {
	// Version is the controller version this reproduces, for messages.
	Version string
	// Reply is sent once, to the first inform that arrives on the
	// forgotten key. Empty sends none.
	Reply string
	// RejectForgottenKey answers every later inform on the forgotten key
	// with HTTP 400 and an empty body. Without it they get a 404.
	RejectForgottenKey bool
	// DefaultKeyRejects is how many informs on the default key, after the
	// Forget, get HTTP 400 with an empty body before the 404s of a pending
	// device resume.
	DefaultKeyRejects int
}

// ForgetNetwork11 is a Forget as Network 11.0.99 does it: one setdefault
// envelope to the next inform on the old key, then an empty-body 400 for
// every inform on that key, for as long as the device keeps sending them.
// Captured by disunified on 2026-11-16.
func ForgetNetwork11() Forget {
	return Forget{
		Version:            "11.0.99",
		Reply:              `{"_type":"setdefault"}`,
		RejectForgottenKey: true,
	}
}

// ForgetNetwork10 is a Forget as Network 10.6.106 does it, as far as it has
// been observed: the forgotten device's default-key informs get an empty-body
// 400 for about a minute, then 404s. Six rejects stand for that minute at the
// default 10 second interval. The setdefault is sent in the cmd form; how
// 10.6.106 words it was not captured.
func ForgetNetwork10() Forget {
	return Forget{
		Version:           "10.6.106",
		Reply:             `{"_type":"cmd","cmd":"setdefault"}`,
		DefaultKeyRejects: 6,
	}
}

// Controller is a fake UniFi controller serving the inform endpoint over
// httptest. Its methods are safe to call while devices inform.
//
// It holds one key, the way a controller holds one per device, so it stands
// for one device. Several devices can share it while the controller hands
// them all the same key.
type Controller struct {
	tb  testing.TB
	srv *httptest.Server

	mu       sync.Mutex
	key      string
	queue    []Reply
	fallback func(Inform) Reply
	onInform func(Inform)
	informs  []Inform

	forgotten      string // the key a Forget dropped, "" if none
	forget         Forget
	forgetReplied  bool
	defaultRejects int
}

// New starts a controller that holds the default key and answers every inform
// with a 404 until replies are queued. It is closed when the test ends.
func New(tb testing.TB) *Controller {
	tb.Helper()
	c := &Controller{tb: tb, key: inform.DefaultKey}
	c.fallback = func(Inform) Reply { return NotFound }
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	tb.Cleanup(c.srv.Close)
	return c
}

// URL is the inform URL to give a device.
func (c *Controller) URL() string { return c.srv.URL + "/inform" }

// Key is the key the controller expects the device to inform with.
func (c *Controller) Key() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.key
}

// Reply queues replies, one per inform, in order.
func (c *Controller) Reply(replies ...Reply) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, replies...)
}

// Fallback sets the answer once the queue is empty. It starts as NotFound.
func (c *Controller) Fallback(r Reply) {
	c.FallbackFunc(func(Inform) Reply { return r })
}

// FallbackFunc sets a function that picks the answer once the queue is empty,
// for replies that depend on the inform, such as set-adopt for a pending
// device and noop for an adopted one. f runs with the Controller locked and
// must not call its methods.
func (c *Controller) FallbackFunc(f func(Inform) Reply) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fallback = f
}

// OnInform calls f with each inform, before it is answered. f runs on the
// server's goroutine and may call the Controller's methods. It must not call
// t.Fatal or t.FailNow.
func (c *Controller) OnInform(f func(Inform)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onInform = f
}

// Forget forgets the device as f describes: the controller drops its key and
// its queued replies, and from now on holds the default key again.
func (c *Controller) Forget(f Forget) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key != inform.DefaultKey {
		c.forgotten = c.key
	}
	c.key = inform.DefaultKey
	c.queue = nil
	c.forget = f
	c.forgetReplied = false
	c.defaultRejects = f.DefaultKeyRejects
}

// LastInform returns the most recent inform, if there has been one.
func (c *Controller) LastInform() (Inform, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.informs) == 0 {
		return Inform{}, false
	}
	return c.informs[len(c.informs)-1], true
}

// Informs returns every inform received so far, oldest first.
func (c *Controller) Informs() []Inform {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Inform(nil), c.informs...)
}

// Count is how many informs have been received.
func (c *Controller) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.informs)
}

func (c *Controller) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	in, ok := c.decode(body)
	if !ok {
		c.tb.Errorf("informtest: an inform decrypts with neither the controller's key nor the default key")
		http.Error(w, "undecryptable", http.StatusBadRequest)
		return
	}

	c.mu.Lock()
	reply := c.answer(in)
	if reply.Status == 0 {
		reply.Status = http.StatusOK
	}
	in.Status = reply.Status
	c.informs = append(c.informs, in)
	onInform := c.onInform
	c.mu.Unlock()

	if onInform != nil {
		onInform(in)
	}
	if reply.Status != http.StatusOK || reply.Payload == "" {
		w.WriteHeader(reply.Status)
		return
	}
	pkt := &inform.Packet{MAC: in.MAC, Payload: []byte(reply.Payload)}
	var enc []byte
	if in.GCM {
		enc, err = pkt.EncodeGCM(in.Key)
	} else {
		enc, err = pkt.Encode(in.Key)
	}
	if err != nil {
		c.tb.Errorf("informtest: encrypt reply: %v", err)
		http.Error(w, "encrypt reply", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-binary")
	_, _ = w.Write(enc)
}

// decode tries the controller's key, then the key a Forget dropped, then the
// default key a reset device falls back to.
func (c *Controller) decode(body []byte) (Inform, bool) {
	c.mu.Lock()
	keys := []string{c.key}
	if c.forgotten != "" {
		keys = append(keys, c.forgotten)
	}
	if c.key != inform.DefaultKey {
		keys = append(keys, inform.DefaultKey)
	}
	c.mu.Unlock()
	for _, key := range keys {
		pkt, err := inform.Decode(body, key)
		if err != nil {
			continue
		}
		in := Inform{MAC: pkt.MAC, Key: key, GCM: isGCM(body), Payload: pkt.Payload}
		if err := json.Unmarshal(pkt.Payload, &in.Fields); err != nil {
			c.tb.Errorf("informtest: inform payload is not JSON: %v", err)
		}
		return in, true
	}
	return Inform{}, false
}

// isGCM reads the AES-GCM flag from the packet header.
func isGCM(body []byte) bool {
	return len(body) >= 16 && binary.BigEndian.Uint16(body[14:16])&(1<<3) != 0
}

// answer picks the reply to an inform, and follows the key the reply hands
// out. Called with c.mu held.
func (c *Controller) answer(in Inform) Reply {
	switch {
	case c.forgotten != "" && in.Key == c.forgotten:
		if !c.forgetReplied && c.forget.Reply != "" {
			c.forgetReplied = true
			return JSON(c.forget.Reply)
		}
		if c.forget.RejectForgottenKey {
			return Reply{Status: http.StatusBadRequest}
		}
		return NotFound
	case in.Key == inform.DefaultKey && c.defaultRejects > 0:
		c.defaultRejects--
		return Reply{Status: http.StatusBadRequest}
	}
	var r Reply
	if len(c.queue) > 0 {
		r = c.queue[0]
		c.queue = c.queue[1:]
	} else {
		r = c.fallback(in)
	}
	if r.Payload != "" && (r.Status == 0 || r.Status == http.StatusOK) {
		c.follow(r.Payload)
	}
	return r
}

// follow updates the controller's key from a reply it sends: set-adopt's key,
// a mgmt_cfg authkey line, or the default key after a setdefault. A
// controller expects the key it last handed out.
func (c *Controller) follow(payload string) {
	var r struct {
		Type    string `json:"_type"`
		Cmd     string `json:"cmd"`
		Key     string `json:"key"`
		MgmtCfg string `json:"mgmt_cfg"`
	}
	if json.Unmarshal([]byte(payload), &r) != nil {
		return
	}
	switch {
	case r.Type == "setdefault" || r.Type == "cmd" && r.Cmd == "setdefault":
		c.key = inform.DefaultKey
	case r.Type == "cmd" && (r.Cmd == "set-adopt" || r.Cmd == "adopt") && r.Key != "":
		c.key = r.Key
	case r.Type == "setparam":
		for _, line := range strings.Split(r.MgmtCfg, "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k == "authkey" && v != "" {
				c.key = v
			}
		}
	}
}
