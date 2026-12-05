package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The committed catalog/capbits must be what the generator makes from the
// committed vocabulary, or a regenerated capability_bits.json has shipped
// without its constants, or someone edited the generated file.
func TestCapbitsUpToDate(t *testing.T) {
	dir := filepath.Join("..", "..", "catalog", "capbits")
	caps, err := loadCaps(filepath.Join("..", "..", "catalog", "capability_bits.json"))
	if err != nil {
		t.Fatal(err)
	}
	prev, err := loadCapbitsLedger(filepath.Join(dir, capbitsLedgerFile))
	if err != nil {
		t.Fatal(err)
	}
	src, next, err := generateCapbits(caps, prev)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := encodeCapbitsLedger(next)
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string][]byte{capbitsGoFile: src, capbitsLedgerFile: ledger} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("catalog/capbits/%s is stale; run go generate ./catalog/capbits", file)
		}
	}
}

func TestCapbitsName(t *testing.T) {
	for _, tc := range []struct{ bitmap, bit, want string }{
		{"UNIFI_UDAPI_CAP", "UNIFI_UDAPI_CAP_ROUTES_BGP", "UDAPICapRoutesBGP"},
		{"UNIFI_USG2_CAP", "UNIFI_USG2_DPI_REFRESH_INTERVAL_ENHANCEMENTS", "USG2CapDPIRefreshIntervalEnhancements"},
		{"UNIFI_HW_CAP", "UNIFI_HW_CAP_802_3AF", "HWCap802_3AF"},
		{"port_table[].speed_caps", "SPEEDDUPLEX_FULL_2P5G", "SpeedCapFull2P5G"},
		{"outlet_table[].outlet_caps", "OUTLET_CAP_USB", "OutletCapUSB"},
		{"psu_table[].psu_caps", "POWER_METER", "PSUCapPowerMeter"},
		{"switch_caps.etherlight_caps", "UNIFI_ETHERLIGHT_CAP_COMBO", "EtherLightCapCombo"},
	} {
		got, err := capbitsName(tc.bitmap, tc.bit)
		if err != nil || got != tc.want {
			t.Errorf("capbitsName(%s, %s) = %q, %v; want %q", tc.bitmap, tc.bit, got, err, tc.want)
		}
	}
	if _, err := capbitsName("new_caps", "X"); err == nil || !strings.Contains(err.Error(), "capbitsPrefixes") {
		t.Errorf("unknown bitmap error = %v, want one naming capbitsPrefixes", err)
	}
	if _, err := capbitsName("UNIFI_UDAPI_CAP", "UNIFI_UDAPI_CAP_"); err == nil {
		t.Error("a bit name that is all prefix made a constant")
	}
}

func capbitsFixture(version string, bits map[string]int) capsFile {
	prov := map[string]string{}
	for b := range bits {
		prov[b] = "named-constant"
	}
	return capsFile{ControllerVersion: version, Bitmaps: map[string]capBitmap{
		"UNIFI_UDAPI_CAP": {Path: "udapi_caps", Bits: bits, BitProvenance: prov},
	}}
}

// A bit the jar stops naming keeps its constant, deprecated, with the
// version it went missing in -- and that version does not creep forward
// on later regenerations.
func TestCapbitsKeepsADroppedConstant(t *testing.T) {
	_, l1, err := generateCapbits(capbitsFixture("1.0", map[string]int{
		"UNIFI_UDAPI_CAP_ROUTES_BGP": 1 << 22, "UNIFI_UDAPI_CAP_VRRP": 1 << 20,
	}), capbitsLedger{})
	if err != nil {
		t.Fatal(err)
	}
	src, l2, err := generateCapbits(capbitsFixture("2.0", map[string]int{"UNIFI_UDAPI_CAP_ROUTES_BGP": 1 << 22}), l1)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"UDAPICapRoutesBGP = 1 << 22",
		"UDAPICapVRRP = 1 << 20",
		"Deprecated: the jar of controller 2.0 and later",
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("generated source lacks %q:\n%s", want, src)
		}
	}
	if n := strings.Count(string(src), "Deprecated:"); n != 1 {
		t.Errorf("%d constants deprecated, want 1", n)
	}
	_, l3, err := generateCapbits(capbitsFixture("3.0", map[string]int{"UNIFI_UDAPI_CAP_ROUTES_BGP": 1 << 22}), l2)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range l3.Constants {
		if e.Name == "UDAPICapVRRP" && e.RemovedIn != "2.0" {
			t.Errorf("UDAPICapVRRP removed_in = %q, want 2.0", e.RemovedIn)
		}
	}

	// Listed again: an ordinary constant once more.
	src, _, err = generateCapbits(capbitsFixture("4.0", map[string]int{
		"UNIFI_UDAPI_CAP_ROUTES_BGP": 1 << 22, "UNIFI_UDAPI_CAP_VRRP": 1 << 20,
	}), l3)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "Deprecated:") {
		t.Errorf("relisted bit still deprecated:\n%s", src)
	}
}

func TestCapbitsRefusesAValueChange(t *testing.T) {
	_, l1, err := generateCapbits(capbitsFixture("1.0", map[string]int{"UNIFI_UDAPI_CAP_ROUTES_BGP": 1 << 22}), capbitsLedger{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = generateCapbits(capbitsFixture("2.0", map[string]int{"UNIFI_UDAPI_CAP_ROUTES_BGP": 1 << 23}), l1)
	if err == nil || !strings.Contains(err.Error(), "changed value") {
		t.Fatalf("error = %v, want a refused value change", err)
	}
}

// Bit 31 is negative in the vocabulary and must stay negative in Go, so a
// constant compares equal to the int32 a controller stores.
func TestCapbitsKeepsBit31Negative(t *testing.T) {
	src, _, err := generateCapbits(capbitsFixture("1.0", map[string]int{"UNIFI_UDAPI_CAP_TOP": -1 << 31}), capbitsLedger{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "UDAPICapTop = -1 << 31") {
		t.Errorf("bit 31 not rendered negative:\n%s", src)
	}
}
