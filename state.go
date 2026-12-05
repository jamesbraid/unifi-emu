package emu

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jamesbraid/unifi-emu/inform"
)

// stateFile is the name of a device's state file inside a state directory:
// the MAC's twelve hex digits, lowercase, with no separators, then ".json".
// Colons are left out because docker cp and scp read one as a host
// separator. The herder reads the same name back out of device containers,
// so changing it breaks state capture.
func stateFile(mac string) (string, error) {
	norm, err := normalizeMAC(mac)
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(norm, ":", "") + ".json", nil
}

// loadState reads a device's saved state. A missing file is a device that
// has nothing to resume, and returns nil with no error. A file that does not
// decode is an error naming it: starting that device fresh would quietly
// throw away an adoption.
func loadState(dir, mac string) (*inform.SessionState, error) {
	name, err := stateFile(mac)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read device state: %w", err)
	}
	var st inform.SessionState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("device state %s: %w", path, err)
	}
	return &st, nil
}

// saveState writes a device's state through a temporary file and a rename,
// so a reader, or a restart after a crash, sees the old file or the new one
// and never half of either. The file holds the inform key, so only the
// owner can read it.
func saveState(dir, mac string, st inform.SessionState) error {
	name, err := stateFile(mac)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // a no-op once the rename has happened
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}
