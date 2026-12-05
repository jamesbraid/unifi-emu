package inform_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/jamesbraid/unifi-emu/inform"
)

// bridgeDesc is a piece of real hardware presenting itself as a UniFi switch:
// here a MoCA adapter with one Ethernet port and one coax port.
var bridgeDesc = inform.Descriptor{
	MAC: "02:00:00:00:00:01", Serial: "020000000001", Model: "USWED35",
	ModelDisplay: "MoCA adapter", Version: "7.0.0", IP: "192.0.2.10",
	Hostname: "moca", Type: "usw",
}

// A bridge reports its hardware's ports through a PayloadProvider. The session
// still owns the adoption fields, the key and the encryption.
func ExampleNewSessionWith() {
	ports := inform.PayloadFunc(func(m map[string]any, now time.Time, st inform.SessionState) {
		if !st.Adopted {
			return // a pending device reports its identity only
		}
		// Read from the hardware on every inform; fixed here.
		m["port_table"] = []map[string]any{
			{"port_idx": 1, "name": "Ethernet", "media": "GE", "up": true, "speed": 1000},
			{"port_idx": 2, "name": "Coax", "media": "MoCA", "up": true, "speed": 2500},
		}
	})
	now := time.Now()
	s := inform.NewSessionWith(bridgeDesc, "http://192.0.2.1:8080/inform", now, inform.SessionOptions{Payload: ports})

	// The controller adopts the device.
	s.Apply(now, []byte(`{"_type":"cmd","cmd":"set-adopt","key":"aa03d5cfcc0d08eaf66e1cb798b07522"}`))

	// The bridge would POST this; read it back here instead.
	if _, err := s.EncodeInform(now); err != nil {
		log.Fatal(err)
	}
	var payload struct {
		State     int `json:"state"`
		PortTable []struct {
			PortIdx int    `json:"port_idx"`
			Name    string `json:"name"`
			Speed   int    `json:"speed"`
		} `json:"port_table"`
	}
	if err := json.Unmarshal(s.LastPayload(), &payload); err != nil {
		log.Fatal(err)
	}
	fmt.Println("state", payload.State)
	for _, p := range payload.PortTable {
		fmt.Println(p.PortIdx, p.Name, p.Speed)
	}
	// Output:
	// state 4
	// 1 Ethernet 1000
	// 2 Coax 2500
}

// A bridge that restarts must come back on the key the controller gave it.
// OnChange saves the state whenever it changes, and Resume restores it.
func ExampleSessionOptions_resume() {
	dir, err := os.MkdirTemp("", "bridge")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "state.json")

	// save writes atomically: the file holds the inform key, and a torn
	// write would lose it.
	save := func(st inform.SessionState) error {
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	}
	load := func() (*inform.SessionState, error) {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // first start: factory default
		}
		if err != nil {
			return nil, err
		}
		var st inform.SessionState
		return &st, json.Unmarshal(b, &st)
	}

	start := func() *inform.Session {
		st, err := load()
		if err != nil {
			log.Fatal(err)
		}
		return inform.NewSessionWith(bridgeDesc, "http://192.0.2.1:8080/inform", time.Now(), inform.SessionOptions{
			Resume:   st,
			OnChange: save,
		})
	}

	s := start()
	fmt.Println("first start adopted:", s.Adopted())
	s.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"authkey=4c36cd132e0a811601a3e0ca5793b677\nuse_aes_gcm=true\ncfgversion=1a2b\n"}`))

	// The process restarts.
	s = start()
	fmt.Println("after restart adopted:", s.Adopted(), "key:", s.AuthKey(), "gcm:", s.UseAESGCM())
	// Output:
	// first start adopted: false
	// after restart adopted: true key: 4c36cd132e0a811601a3e0ca5793b677 gcm: true
}

// A bridge that has to write a config push to the hardware defers the
// cfgversion: the controller keeps re-sending the push until the device
// reports its version, which it does only after MarkApplied.
func ExampleSession_MarkApplied() {
	now := time.Now()
	s := inform.NewSessionWith(bridgeDesc, "http://192.0.2.1:8080/inform", now, inform.SessionOptions{DeferCfgVersion: true})
	s.Apply(now, []byte(`{"_type":"cmd","cmd":"set-adopt","key":"aa03d5cfcc0d08eaf66e1cb798b07522"}`))
	s.Apply(now, []byte(`{"_type":"setparam","cfgversion":"c0ffee","system_cfg":"switch.port.2.name=Coax\n"}`))

	version, cfg, ok := s.Pending()
	fmt.Printf("pending %v %s %q\n", ok, version, cfg)
	fmt.Println("reported before:", s.State().CfgVersion)

	// ... write cfg to the hardware, then:
	if err := s.MarkApplied(version); err != nil {
		log.Fatal(err)
	}
	fmt.Println("reported after:", s.State().CfgVersion)
	// Output:
	// pending true c0ffee "switch.port.2.name=Coax\n"
	// reported before: 0
	// reported after: c0ffee
}
