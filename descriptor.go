package emu

import (
	"fmt"
	"strings"

	"github.com/jamesbraid/unifi-emu/catalog"
	"github.com/jamesbraid/unifi-emu/inform"
)

// buildDescriptor resolves a spec + model profile into the immutable identity
// and shape the inform payload reports. All defaulting and overrides happen
// here so the inform package stays a pure reporter.
func buildDescriptor(spec DeviceSpec, profile catalog.ModelProfile) inform.Descriptor {
	return inform.Descriptor{
		MAC:            spec.MAC,
		Serial:         resolveSerial(spec),
		Model:          spec.Model,
		ModelDisplay:   spec.ModelDisplay,
		Version:        spec.Version,
		IP:             spec.IP,
		Hostname:       spec.Name,
		Type:           profile.Type,
		FWCaps:         resolveFWCaps(spec, profile),
		UDAPIVersion:   profile.UDAPIVersion,
		UDAPICaps:      profile.UDAPICaps,
		Ports:          resolvePorts(spec, profile),
		Radios:         profile.Radios,
		SSIDs:          spec.SSIDs,
		Outlets:        resolveOutlets(spec, profile),
		PSUs:           profile.PSUs,
		SmartPowerCaps: profile.SmartPowerCaps,
		HWCaps:         profile.HWCaps,
		USGCaps:        profile.USGCaps,
	}
}

// resolveSerial reports the spec's serial when set, else the MAC in the
// uppercase separator-less form real devices use.
func resolveSerial(spec DeviceSpec) string {
	if spec.Serial != "" {
		return spec.Serial
	}
	return strings.ToUpper(strings.ReplaceAll(spec.MAC, ":", ""))
}

// resolveFWCaps applies the precedence: explicit spec value beats the model's
// captured bitmap, which beats the placeholder.
func resolveFWCaps(spec DeviceSpec, profile catalog.ModelProfile) int {
	switch {
	case spec.FWCaps != nil:
		return *spec.FWCaps
	case profile.FWCaps != 0:
		return profile.FWCaps
	default:
		return inform.PlaceholderFWCaps
	}
}

// resolvePorts returns the spec port-count override synthesized in the
// profile's style, or the profile layout when no override is set.
func resolvePorts(spec DeviceSpec, profile catalog.ModelProfile) []inform.Port {
	if spec.Ports <= 0 {
		return profile.Ports
	}
	ports := make([]inform.Port, 0, spec.Ports)
	for i := 1; i <= spec.Ports; i++ {
		ports = append(ports, inform.Port{
			IfName:   fmt.Sprintf("eth%d", i-1),
			Name:     fmt.Sprintf("Port %d", i),
			PortIdx:  i,
			Media:    "GE",
			IsUplink: i == 1,
		})
	}
	return ports
}

// resolveOutlets returns the spec outlet-count override synthesized in the
// profile's style, or the profile layout when no override is set. It mirrors
// resolvePorts: a caller driving a synthetic fleet can ask for an N-outlet
// power device without the catalogue carrying that exact model.
func resolveOutlets(spec DeviceSpec, profile catalog.ModelProfile) []inform.Outlet {
	if spec.Outlets <= 0 {
		return profile.Outlets
	}
	outlets := make([]inform.Outlet, 0, spec.Outlets)
	for i := 1; i <= spec.Outlets; i++ {
		outlets = append(outlets, inform.Outlet{
			Index:       i,
			Name:        fmt.Sprintf("Outlet %d", i),
			Group:       "standard",
			HasRelay:    true,
			HasMetering: true,
			Caps:        inform.OutletCapHasRelay | inform.OutletCapPowerMeter | inform.OutletCapAC,
		})
	}
	return outlets
}
