package catalog

import (
	"strings"
	"testing"
)

// modelRegistry is the embedded catalogue's map, for the data tests that
// index it directly.
var modelRegistry = embedded.profiles

// TestLoadDerivesRadioChannel guards the one thing the embed+parse step
// can't get from model_profiles.json itself: each radio's channel, which
// Load derives from the radio band via defaultChannel.
func TestLoadDerivesRadioChannel(t *testing.T) {
	if len(modelRegistry) <= 150 {
		t.Fatalf("model registry has %d models, want the full lineup", len(modelRegistry))
	}

	profile, ok := modelRegistry["U7PRO"]
	if !ok {
		t.Fatal("model registry is missing U7PRO")
	}
	if len(profile.Radios) == 0 {
		t.Fatal("U7PRO has no radios")
	}
	if got := profile.Radios[0].Radio; got != "ng" {
		t.Fatalf("U7PRO radio[0] band = %q, want ng", got)
	}
	if got := profile.Radios[0].Channel; got != 1 {
		t.Errorf("U7PRO ng radio channel = %d, want 1", got)
	}

	var foundNA bool
	for _, r := range profile.Radios {
		if r.Radio != "na" {
			continue
		}
		foundNA = true
		if r.Channel != 36 {
			t.Errorf("U7PRO na radio channel = %d, want 36", r.Channel)
		}
	}
	if !foundNA {
		t.Fatal("U7PRO has no na radio")
	}

	var found6E bool
	for _, r := range profile.Radios {
		if r.Radio != "6e" {
			continue
		}
		found6E = true
		if r.Channel != 5 {
			t.Errorf("U7PRO 6e radio channel = %d, want 5", r.Channel)
		}
	}
	if !found6E {
		t.Fatal("U7PRO has no 6e radio")
	}
}

func TestProfileKnown(t *testing.T) {
	p, ok := Profile("UGW3")
	if !ok {
		t.Fatal("Profile(UGW3) ok=false, want true")
	}
	if p.Type != "ugw" {
		t.Fatalf("Profile(UGW3).Type = %q, want ugw", p.Type)
	}
}

func TestProfileUnknown(t *testing.T) {
	if _, ok := Profile("NOPE"); ok {
		t.Fatal("Profile(NOPE) ok=true, want false")
	}
}

func TestModels(t *testing.T) {
	got := Models()
	if len(got) != len(modelRegistry) {
		t.Fatalf("Models() len = %d, want %d", len(got), len(modelRegistry))
	}
	// Sorted, and every name resolves through Profile.
	for i, m := range got {
		if i > 0 && got[i-1] > m {
			t.Fatalf("Models() not sorted at %d: %q > %q", i, got[i-1], m)
		}
		if _, ok := Profile(m); !ok {
			t.Fatalf("Models() returned %q, which Profile does not know", m)
		}
	}
}

// A catalogue loaded at runtime answers from its own models, not the
// embedded ones, gets the same channel derivation, and ignores fields this
// version does not know so a newer modelgen's output still loads.
func TestLoadReadsAnotherCatalogue(t *testing.T) {
	c, err := Load(strings.NewReader(`{"controller_version": "99.0.0", "models": [
		{"model": "UNEW", "model_display": "New AP", "type": "uap", "version": "9.9.9",
		 "radios": [{"name": "wifi0", "radio": "na", "ht": "80"}], "future_field": 1}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Models(); len(got) != 1 || got[0] != "UNEW" {
		t.Fatalf("Models() = %v, want [UNEW]", got)
	}
	p, ok := c.Profile("UNEW")
	if !ok || p.ModelDisplay != "New AP" || p.Radios[0].Channel != 36 {
		t.Fatalf("Profile(UNEW) = %+v, %v", p, ok)
	}
	if _, ok := c.Profile("UGW3"); ok {
		t.Error("loaded catalogue answered for UGW3, which only the embedded one has")
	}
	if _, ok := Profile("UNEW"); ok {
		t.Error("Load changed the embedded catalogue")
	}
}

func TestLoadRejectsBrokenCatalogues(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"malformed", `{"models": [`, "parse catalogue"},
		{"empty", `{"models": []}`, "no models"},
		{"unnamed", `{"models": [{"type": "uap"}]}`, "model 0 has no name"},
		{"duplicate", `{"models": [{"model": "U1"}, {"model": "U1"}]}`, "U1 is listed twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(strings.NewReader(tc.in))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestDefaultIsTheEmbeddedCatalogue(t *testing.T) {
	if Default() != embedded {
		t.Fatal("Default() is not the embedded catalogue")
	}
	var zero Catalog
	if _, ok := zero.Profile("UGW3"); ok || len(zero.Models()) != 0 {
		t.Fatal("zero Catalog is not empty")
	}
}
