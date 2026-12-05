package emu

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jamesbraid/unifi-emu/inform"
	"github.com/jamesbraid/unifi-emu/informtest"
)

func TestStateFileName(t *testing.T) {
	got, err := stateFile("02:27:22:1E:00:11")
	if err != nil || got != "0227221e0011.json" {
		t.Errorf("stateFile = %q, %v; want 0227221e0011.json", got, err)
	}
}

// startFleet builds and starts a one-device fleet against c.
func startFleet(t *testing.T, c *informtest.Controller, spec DeviceSpec, opts ...Option) *Emu {
	t.Helper()
	e := New(c.URL(), append([]Option{WithInformInterval(20 * time.Millisecond)}, opts...)...)
	if err := e.Add(spec); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Stop)
	return e
}

// A device adopted in one run comes back in the next on the key it was
// given: it never informs on the default key, and it is never pending.
func TestStateDirSurvivesRestart(t *testing.T) {
	c := informtest.New(t)
	adoptAll(c)
	dir := t.TempDir()
	spec := uapSpec()

	first := startFleet(t, c, spec, WithStateDir(dir))
	if err := first.WaitState(waitCtx(t, 2*time.Second), spec.MAC, StateConnected); err != nil {
		t.Fatal(err)
	}
	first.Stop()
	saved, err := loadState(dir, spec.MAC)
	if err != nil || saved == nil {
		t.Fatalf("saved state = %v, %v", saved, err)
	}
	if saved.Key != adoptKey || !saved.Adopted {
		t.Fatalf("saved state has key %q adopted %v, want %q adopted", saved.Key, saved.Adopted, adoptKey)
	}

	before := c.Count()
	second := New(c.URL(), WithInformInterval(20*time.Millisecond), WithStateDir(dir))
	if err := second.Add(spec); err != nil {
		t.Fatalf("Add after restart: %v", err)
	}
	if st, _ := second.State(spec.MAC); st != StateAdopting {
		t.Errorf("resumed device starts %s, want %s", st, StateAdopting)
	}
	if err := second.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer second.Stop()
	if err := second.WaitState(waitCtx(t, 2*time.Second), spec.MAC, StateConnected); err != nil {
		t.Fatal(err)
	}
	after := c.Informs()[before:]
	if len(after) == 0 {
		t.Fatal("the restarted device sent no informs")
	}
	for i, in := range after {
		if in.Key != adoptKey {
			t.Errorf("inform %d after restart used key %q, want the saved %q", i, in.Key, adoptKey)
		}
		if in.Fields["default"] != false {
			t.Errorf("inform %d after restart reports default=%v, want false", i, in.Fields["default"])
		}
	}
}

// Resume is how a caller hands a saved state in without a directory. The
// saved inform URL is ignored: the device informs the fleet's controller.
func TestResumeFromSpec(t *testing.T) {
	c := informtest.New(t)
	adoptAll(c)
	// Teach the controller the key, as an earlier run would have.
	pending := uapSpec()
	probe := startFleet(t, c, pending)
	if err := probe.WaitState(waitCtx(t, 2*time.Second), pending.MAC, StateConnected); err != nil {
		t.Fatal(err)
	}
	probe.Stop()

	spec := uapSpec()
	spec.Resume = &inform.SessionState{Key: adoptKey, Adopted: true, InformURL: "http://198.51.100.1:8080/inform"}
	before := c.Count()
	e := startFleet(t, c, spec)
	if err := e.WaitState(waitCtx(t, 2*time.Second), spec.MAC, StateConnected); err != nil {
		t.Fatal(err)
	}
	for _, in := range c.Informs()[before:] {
		if in.Key != adoptKey {
			t.Errorf("resumed device informed on %q, want %q", in.Key, adoptKey)
		}
	}
}

// With a state directory, a device resumed from its spec is saved straight
// away, and a file already in the directory wins over the spec.
func TestStateDirSavesResumedSpecAndPrefersTheFile(t *testing.T) {
	dir := t.TempDir()
	spec := uapSpec()
	spec.Resume = &inform.SessionState{Key: adoptKey, Adopted: true}
	e := New("http://127.0.0.1:1/inform", WithStateDir(dir))
	if err := e.Add(spec); err != nil {
		t.Fatal(err)
	}
	saved, err := loadState(dir, spec.MAC)
	if err != nil || saved == nil || saved.Key != adoptKey {
		t.Fatalf("saved state = %+v, %v; want key %q", saved, err, adoptKey)
	}

	const fileKey = "bb03d5cfcc0d08eaf66e1cb798b07522"
	if err := saveState(dir, spec.MAC, inform.SessionState{Key: fileKey, Adopted: true}); err != nil {
		t.Fatal(err)
	}
	e = New("http://127.0.0.1:1/inform", WithStateDir(dir))
	if err := e.Add(spec); err != nil {
		t.Fatal(err)
	}
	if got := deviceKey(e.devices[spec.MAC]); got != fileKey {
		t.Errorf("key = %q, want the file's %q", got, fileKey)
	}
}

func TestStateDirMissingFileStartsFresh(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-yet")
	e := New("http://127.0.0.1:1/inform", WithStateDir(dir))
	spec := uapSpec()
	if err := e.Add(spec); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.State(spec.MAC); st != StatePending {
		t.Errorf("state = %s, want %s", st, StatePending)
	}
	if got := deviceKey(e.devices[spec.MAC]); got != DefaultKey {
		t.Errorf("key = %q, want the default", got)
	}
	// A fresh device has nothing to resume, so nothing is written for it.
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("state directory holds %d entries before any change, want 0", len(entries))
	}
}

func TestStateDirCorruptFileNamesIt(t *testing.T) {
	dir := t.TempDir()
	spec := uapSpec()
	name, _ := stateFile(spec.MAC)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(`{"authkey":`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := New("http://127.0.0.1:1/inform", WithStateDir(dir)).Add(spec)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Add = %v, want an error naming %s", err, path)
	}
}

// saveState replaces the file whole and leaves no temporary file behind.
func TestSaveStateReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	mac := uapSpec().MAC
	for _, key := range []string{"one", "two"} {
		if err := saveState(dir, mac, inform.SessionState{Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("state directory holds %d entries, want 1", len(entries))
	}
	got, err := loadState(dir, mac)
	if err != nil || got.Key != "two" {
		t.Errorf("loaded %+v, %v; want key two", got, err)
	}
	if info, _ := entries[0].Info(); info.Mode().Perm() != 0o600 {
		t.Errorf("state file mode %v, want 0600", info.Mode().Perm())
	}
}
