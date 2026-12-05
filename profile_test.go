package emu

import (
	"slices"
	"testing"

	"github.com/jamesbraid/unifi-emu/catalog"
)

// The root names stay for callers written before the catalog package
// existed, so they must keep answering exactly as catalog does.
func TestRootProfileDelegatesToCatalog(t *testing.T) {
	p, ok := Profile("UGW3")
	if !ok || p.Type != "ugw" {
		t.Fatalf("Profile(UGW3) = %+v, %v; want the ugw profile", p, ok)
	}
	if _, ok := Profile("NOPE"); ok {
		t.Fatal("Profile(NOPE) ok=true, want false")
	}
	if !slices.Equal(Models(), catalog.Models()) {
		t.Fatal("Models() differs from catalog.Models()")
	}
}
