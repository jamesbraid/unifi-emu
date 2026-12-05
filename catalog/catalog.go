// Package catalog is the UniFi model catalogue the emulator is built on: for
// every model it can pretend to be, the identity strings and the port, radio,
// outlet and power-supply layout a controller expects that model to report.
//
// The data is model_profiles.json, embedded at build time. cmd/modelgen
// regenerates it from the controller's hardware database, model_overrides.json
// and capability_bits.json; the source bundle is ~5MB and not checked in, so
// the generated JSON is committed as the source of truth rather than rebuilt
// on every build.
//
// The package imports nothing from the emulator beyond the inform package's
// layout types, so a project that only wants to know what a model looks like
// can import it without the device runtime.
package catalog

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/jamesbraid/unifi-emu/inform"
)

// ModelProfile is the per-model shape the controller expects to see:
// identity strings plus the port/radio/SSID layout tables are built from.
type ModelProfile struct {
	Model        string `json:"model"`
	ModelDisplay string `json:"model_display"`
	Type         string `json:"type"` // "ugw", "uxg", "usw", "uap", "usp"
	Version      string `json:"version"`
	// UDAPIVersion and UDAPICaps describe the UDAPI config plane, and a
	// model either has both or neither: a device reporting the bitmap
	// with no version has its whole capability update dropped by the
	// controller. Set only for models Ubiquiti documents as having the
	// capability, so most profiles carry neither.
	UDAPIVersion string `json:"udapi_version,omitempty"`
	UDAPICaps    int    `json:"udapi_caps,omitempty"`
	// FWCaps is the firmware capability bitmap, captured from real
	// hardware on this model's firmware. Unset for a firmware nobody has
	// captured, which leaves the device on the built-in placeholder --
	// the controller reads an absent bitmap as 0 and the placeholder sets
	// only bits it never tests, so the two are equivalent to it.
	FWCaps int            `json:"fw_caps,omitempty"`
	Ports  []inform.Port  `json:"ports"`  // usw + ugw + uxg + uap (eth port)
	Radios []inform.Radio `json:"radios"` // uap only
	// Outlets is the power-device layout: PDUs, plugs, power strips and
	// the battery-backed models. It crosses type boundaries -- outlet
	// bearing models are typed usw, uap, uxg and usp -- so it is keyed off
	// the model, not the type.
	Outlets []inform.Outlet `json:"outlets,omitempty"`
	// PSUs is the redundant-power supply layout, for the RPS models.
	PSUs []inform.PSU `json:"psus,omitempty"`
	// SmartPowerCaps gates the controller's UPS and power behaviour for
	// battery-backed models. Zero for everything else.
	SmartPowerCaps int `json:"smart_power_caps,omitempty"`
	// HWCaps describes the hardware the model physically has. The outlet
	// bit is what makes a controller accept an outlet table.
	HWCaps int `json:"hw_caps,omitempty"`
	// USGCaps is the gateway feature bitmap: the two features every
	// gateway honours and a real one claims. Zero for everything else.
	USGCaps int `json:"usg_caps,omitempty"`
}

// Catalog is a set of model profiles keyed by model name. The zero value is
// an empty catalogue; use Default for the embedded one or Load for another.
// A Catalog is never modified after it is built, so it is safe for
// concurrent use.
type Catalog struct {
	profiles map[string]ModelProfile
}

//go:embed model_profiles.json
var modelCatalogJSON []byte

// embedded is the catalogue built into this package. A parse failure or an
// empty catalogue means the embedded asset is broken or was never populated,
// which is a build/data bug, not a runtime condition callers can recover
// from -- so it panics loudly at startup rather than leaving it silently
// empty.
var embedded = func() *Catalog {
	c, err := Load(bytes.NewReader(modelCatalogJSON))
	if err != nil {
		panic(fmt.Sprintf("catalog: embedded model_profiles.json: %v", err))
	}
	return c
}()

// catalogFile mirrors cmd/modelgen's catalogFile shape closely enough to
// unmarshal model_profiles.json directly into ModelProfile values. The
// provenance fields modelgen also writes are for whoever reads the file.
type catalogFile struct {
	Models []ModelProfile `json:"models"`
}

// Load reads a catalogue in the model_profiles.json format, such as one
// cmd/modelgen has just regenerated, so a caller can use it without waiting
// for a release that embeds it. It returns an error for malformed JSON, a
// catalogue with no models, a model with no name, or a model listed twice.
//
// A loaded catalogue only answers lookups. The emulator's devices are built
// from the embedded catalogue whatever Load is given.
func Load(r io.Reader) (*Catalog, error) {
	var f catalogFile
	if err := json.NewDecoder(r).Decode(&f); err != nil {
		return nil, fmt.Errorf("parse catalogue: %w", err)
	}
	if len(f.Models) == 0 {
		return nil, errors.New("catalogue contains no models")
	}
	profiles := make(map[string]ModelProfile, len(f.Models))
	for i, m := range f.Models {
		if m.Model == "" {
			return nil, fmt.Errorf("model %d has no name", i)
		}
		if _, dup := profiles[m.Model]; dup {
			return nil, fmt.Errorf("model %s is listed twice", m.Model)
		}
		for j := range m.Radios {
			m.Radios[j].Channel = defaultChannel(m.Radios[j].Radio)
		}
		profiles[m.Model] = m
	}
	return &Catalog{profiles: profiles}, nil
}

// Default returns the catalogue embedded in this package, the one the
// package-level Profile and Models read.
func Default() *Catalog { return embedded }

// Profile returns the model profile for a known model. The bool is false
// for a model the catalogue does not contain. Read-only: callers must not
// mutate the returned slices.
func (c *Catalog) Profile(model string) (ModelProfile, bool) {
	p, ok := c.profiles[model]
	return p, ok
}

// Models returns the names of every model in the catalogue, sorted for a
// stable order.
func (c *Catalog) Models() []string {
	names := make([]string, 0, len(c.profiles))
	for m := range c.profiles {
		names = append(names, m)
	}
	sort.Strings(names)
	return names
}

// Profile returns the embedded catalogue's profile for model. The bool is
// false for a model the catalogue does not contain. Read-only: callers must
// not mutate the returned slices.
func Profile(model string) (ModelProfile, bool) { return embedded.Profile(model) }

// Models returns the names of every model in the embedded catalogue, sorted
// for a stable order. Read-only view for callers that enumerate the known
// models, such as a UI listing what the emulator can pretend to be.
func Models() []string { return embedded.Models() }

// defaultChannel returns the channel a radio band defaults to when the
// catalogue doesn't carry one explicitly. model_profiles.json omits channel
// (it's not part of a model's static hardware facts), so the loader derives
// it the same way cmd/modelgen's identically named helper did when it used
// to bake the registry into Go source.
func defaultChannel(radio string) int {
	switch radio {
	case "ng":
		return 1
	case "na":
		return 36
	default:
		return 5
	}
}
