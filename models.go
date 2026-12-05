package emu

import (
	"github.com/jamesbraid/unifi-emu/catalog"
	"github.com/jamesbraid/unifi-emu/inform"
)

// PortSpec and RadioSpec are the emulator's public names for the model-shape
// types, now owned by the inform package so the protocol travels with them.
type PortSpec = inform.Port
type RadioSpec = inform.Radio
type OutletSpec = inform.Outlet
type PSUSpec = inform.PSU

// ModelProfile is the per-model shape the controller expects to see.
//
// Deprecated: use catalog.ModelProfile. The catalog package is covered by
// the compatibility promise in docs/COMPATIBILITY.md; this package is not.
type ModelProfile = catalog.ModelProfile

// Profile returns the model profile for a known model. The bool is false
// for a model the catalogue does not contain.
//
// Deprecated: use catalog.Profile, which this calls.
func Profile(model string) (ModelProfile, bool) { return catalog.Profile(model) }

// Models returns the names of every model in the catalogue, sorted.
//
// Deprecated: use catalog.Models, which this calls.
func Models() []string { return catalog.Models() }
