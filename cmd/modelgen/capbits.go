package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/format"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The capbits package is generated from capability_bits.json into two
// files: the constants, and a ledger of every constant ever published.
const (
	capbitsGoFile     = "capbits.go"
	capbitsLedgerFile = "history.json"
)

// capbitsPrefix names one bitmap's constants: the Go prefix every constant
// in it starts with, and the vendor prefixes stripped off each bit name
// before the rest is camel-cased. The first strip that matches wins; with
// none matching, a leading UNIFI_ is dropped.
type capbitsPrefix struct {
	prefix string
	strip  []string
}

// capbitsPrefixes is keyed the way capability_bits.json keys its bitmaps:
// by constant family where the jar declares one, else by document path.
// It is append-only. Changing an entry renames every constant under it,
// and although the ledger keeps the old names compiling, they turn into
// deprecated duplicates. A bitmap missing from this table stops the
// generator, so a new one gets a name a person chose.
var capbitsPrefixes = map[string]capbitsPrefix{
	"PROAV_CAP":                      {"ProAVCap", []string{"PROAV_CAP_"}},
	"UNIFI_BLE_CAP":                  {"BLECap", []string{"UNIFI_BLE_CAP_"}},
	"UNIFI_ERROR":                    {"SysErrorCap", []string{"UNIFI_ERROR_"}},
	"UNIFI_HW_CAP":                   {"HWCap", []string{"UNIFI_HW_CAP_"}},
	"UNIFI_POE_CAP":                  {"PoECap", []string{"UNIFI_POE_CAP_"}},
	"UNIFI_SWITCH_CAP":               {"SwitchCap", []string{"UNIFI_SWITCH_CAP_"}},
	"UNIFI_SWITCH_CAP2":              {"SwitchCap2", []string{"UNIFI_SWITCH_CAP2_"}},
	"UNIFI_SWITCH_VLAN_CAP":          {"SwitchVLANCap", []string{"UNIFI_SWITCH_VLAN_CAP_"}},
	"UNIFI_UDAPI_CAP":                {"UDAPICap", []string{"UNIFI_UDAPI_CAP_"}},
	"UNIFI_USG2_CAP":                 {"USG2Cap", []string{"UNIFI_USG2_CAP_", "UNIFI_USG2_"}},
	"UNIFI_USG_CAP":                  {"USGCap", []string{"UNIFI_USG_CAP_"}},
	"UNIFI_WIFI_CAP":                 {"WiFiCap", []string{"UNIFI_WIFI_CAP_"}},
	"fw_caps":                        {"FWCap", nil},
	"fw2_caps":                       {"FW2Cap", nil},
	"fw3_caps":                       {"FW3Cap", nil},
	"outlet_table[].outlet_caps":     {"OutletCap", []string{"OUTLET_CAP_"}},
	"port_table[].port_caps":         {"PortCap", nil},
	"port_table[].speed_caps":        {"SpeedCap", []string{"SPEEDDUPLEX_"}},
	"psu_table[].psu_caps":           {"PSUCap", nil},
	"psu_table[].psu_type":           {"PSUType", nil},
	"radio_caps":                     {"RadioCap", nil},
	"radio_caps2":                    {"RadioCap2", nil},
	"slimcfg_caps":                   {"SlimCfgCap", nil},
	"smart_power_caps":               {"SmartPowerCap", nil},
	"switch_caps.etherlight_caps":    {"EtherLightCap", []string{"UNIFI_ETHERLIGHTING_CAP_", "UNIFI_ETHERLIGHT_CAP_"}},
	"switch_caps.igmp_snoop_caps":    {"IGMPSnoopCap", []string{"UNIFI_IGMP_CAP_"}},
	"switch_caps.ptp_caps":           {"PTPCap", nil},
	"switch_caps.storm_control_caps": {"StormControlCap", nil},
	"switch_caps.stp_caps":           {"STPCap", nil},
	"sys_fan_mode.caps":              {"FanModeCap", nil},
	"wifi_caps2":                     {"WiFiCap2", nil},
}

// capbitsWords spells the words that are not simply capitalised: Go
// initialisms and a few vendor spellings. Frozen for the same reason as
// capbitsPrefixes -- an addition renames every constant containing the
// word.
var capbitsWords = map[string]string{
	"6GHZ": "6GHz", "AC": "AC", "ACL": "ACL", "ACS": "ACS", "AP": "AP",
	"BGP": "BGP", "BLE": "BLE", "BPDU": "BPDU", "CNAME": "CNAME", "DC": "DC",
	"DDNS": "DDNS", "DFS": "DFS", "DHCP": "DHCP", "DHCPV6": "DHCPv6",
	"DNS": "DNS", "DOH": "DoH", "DOT1X": "Dot1X", "DPI": "DPI", "EEE": "EEE",
	"ETHERLIGHT": "EtherLight", "ETHERLIGHTING": "EtherLighting", "FW": "FW",
	"HTTPS": "HTTPS", "HW": "HW", "ICMP": "ICMP", "IDSIPS": "IDSIPS",
	"IGMP": "IGMP", "IP": "IP", "IPS": "IPS", "IPV4": "IPv4", "IPV6": "IPv6",
	"LACP": "LACP", "LAG": "LAG", "LAN": "LAN", "LCM": "LCM", "LED": "LED",
	"LLDP": "LLDP", "MAC": "MAC", "MC": "MC", "MDNS": "MDNS", "MED": "MED",
	"MLO": "MLO", "NAT": "NAT", "NUT": "NUT", "OOB": "OOB", "OPENVPN": "OpenVPN",
	"OSPFV2": "OSPFv2", "PBR": "PBR", "POE": "PoE", "PROAV": "ProAV",
	"PSC": "PSC", "PSK": "PSK", "PSU": "PSU", "PTP": "PTP", "PWM": "PWM",
	"QCA": "QCA", "QOS": "QoS", "RF": "RF", "RPS": "RPS", "SHA256": "SHA256",
	"SHA512": "SHA512", "SMA": "SMA", "SNMP": "SNMP", "SNMPV3": "SNMPv3",
	"SSH": "SSH", "SSL": "SSL", "STA": "STA", "STP": "STP", "THD": "THD",
	"UDAPI": "UDAPI", "USB": "USB", "USG": "USG", "USG2": "USG2", "VAP": "VAP",
	"VLAN": "VLAN", "VLANS": "VLANs", "VRRP": "VRRP", "WAN": "WAN",
	"WIFI": "WiFi", "WIREGUARD": "WireGuard", "WLAN": "WLAN", "WPA": "WPA",
	"WPA3": "WPA3",
}

// capbitsName is the Go constant name for one bit of one bitmap. It
// depends only on the two names and the frozen tables above, never on
// which other bits exist, so a regeneration that adds bits leaves every
// existing name alone.
func capbitsName(bitmap, bit string) (string, error) {
	p, ok := capbitsPrefixes[bitmap]
	if !ok {
		return "", fmt.Errorf("bitmap %q has no Go prefix; add one to capbitsPrefixes", bitmap)
	}
	suffix := strings.TrimPrefix(bit, "UNIFI_")
	for _, s := range p.strip {
		if strings.HasPrefix(bit, s) {
			suffix = strings.TrimPrefix(bit, s)
			break
		}
	}
	name := p.prefix
	for _, w := range strings.Split(suffix, "_") {
		if w == "" {
			continue
		}
		switch spelled, ok := capbitsWords[w]; {
		case ok:
			w = spelled
		case w[0] >= '0' && w[0] <= '9':
			// A leading digit keeps the word as the vendor wrote it:
			// 2P5G and 8023AF read better than 2p5g and 8023af.
		default:
			w = w[:1] + strings.ToLower(w[1:])
		}
		// Two digit runs would run together: 802_3AF must not read
		// as 8023AF.
		if last := name[len(name)-1]; last >= '0' && last <= '9' && w[0] >= '0' && w[0] <= '9' {
			name += "_"
		}
		name += w
	}
	if name == p.prefix || !token.IsIdentifier(name) || !token.IsExported(name) {
		return "", fmt.Errorf("bitmap %q bit %q makes no usable Go name (got %q)", bitmap, bit, name)
	}
	return name, nil
}

// capbitsLedger is every constant the capbits package has ever published.
// It is what keeps the package's API stable across jar regenerations: a
// name capability_bits.json stops listing stays in the package, marked
// deprecated, instead of disappearing from under its callers.
type capbitsLedger struct {
	Note      string               `json:"_note"`
	Constants []capbitsLedgerEntry `json:"constants"`
}

type capbitsLedgerEntry struct {
	Name       string `json:"name"`
	Bitmap     string `json:"bitmap"`
	Bit        string `json:"bit"`
	Value      int    `json:"value"`
	Provenance string `json:"provenance"`
	// RemovedIn is the controller version of the first capability_bits.json
	// that no longer listed the bit. Empty while it is still listed.
	RemovedIn string `json:"removed_in,omitempty"`
}

const capbitsLedgerNote = "every constant catalog/capbits has published; written by " +
	"`go generate ./catalog/capbits`, never by hand. A bit capability_bits.json drops " +
	"stays as a deprecated constant with its old value. A value change for a published " +
	"name stops the generator: deleting that entry here accepts the change, which breaks " +
	"callers and needs a minor release."

// generateCapbits builds the capbits package source and its next ledger
// from the vocabulary and the previous ledger.
func generateCapbits(caps capsFile, prev capbitsLedger) ([]byte, capbitsLedger, error) {
	current := map[string]capbitsLedgerEntry{}
	for bitmap, bm := range caps.Bitmaps {
		for bit, value := range bm.Bits {
			name, err := capbitsName(bitmap, bit)
			if err != nil {
				return nil, capbitsLedger{}, err
			}
			if other, dup := current[name]; dup {
				return nil, capbitsLedger{}, fmt.Errorf("%s %s and %s %s both make %s",
					other.Bitmap, other.Bit, bitmap, bit, name)
			}
			current[name] = capbitsLedgerEntry{
				Name: name, Bitmap: bitmap, Bit: bit, Value: value,
				Provenance: bm.BitProvenance[bit],
			}
		}
	}

	next := capbitsLedger{Note: capbitsLedgerNote}
	seen := map[string]bool{}
	for _, old := range prev.Constants {
		cur, ok := current[old.Name]
		switch {
		case !ok:
			if old.RemovedIn == "" {
				old.RemovedIn = caps.ControllerVersion
			}
			next.Constants = append(next.Constants, old)
		case cur.Bitmap != old.Bitmap || cur.Bit != old.Bit:
			return nil, capbitsLedger{}, fmt.Errorf("%s was %s %s and would now be %s %s; "+
				"a published name cannot change meaning", old.Name, old.Bitmap, old.Bit, cur.Bitmap, cur.Bit)
		case cur.Value != old.Value:
			return nil, capbitsLedger{}, fmt.Errorf("%s (%s) changed value from %d to %d; "+
				"a published constant's value is part of the API, so delete its entry from %s "+
				"to accept the change and release it as breaking", old.Name, old.Bit, old.Value, cur.Value, capbitsLedgerFile)
		default:
			// Listed again, perhaps after a gap: no longer removed.
			next.Constants = append(next.Constants, cur)
		}
		seen[old.Name] = true
	}
	for name, cur := range current {
		if !seen[name] {
			next.Constants = append(next.Constants, cur)
		}
	}
	sort.Slice(next.Constants, func(i, j int) bool { return next.Constants[i].Name < next.Constants[j].Name })

	src, err := renderCapbits(caps, next)
	if err != nil {
		return nil, capbitsLedger{}, err
	}
	return src, next, nil
}

func renderCapbits(caps capsFile, ledger capbitsLedger) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by modelgen -capbits; DO NOT EDIT.\n\npackage capbits\n\n")
	b.WriteString("// ControllerVersion is the controller whose application jar these names\n")
	b.WriteString("// were read from. Unlike the bit constants it moves with each regeneration.\n")
	fmt.Fprintf(&b, "const ControllerVersion = %q\n", caps.ControllerVersion)

	live := map[string][]capbitsLedgerEntry{}
	var removed []capbitsLedgerEntry
	for _, e := range ledger.Constants {
		if e.RemovedIn != "" {
			removed = append(removed, e)
			continue
		}
		live[e.Bitmap] = append(live[e.Bitmap], e)
	}
	bitmaps := make([]string, 0, len(live))
	for k := range live {
		bitmaps = append(bitmaps, k)
	}
	sort.Strings(bitmaps)

	for _, key := range bitmaps {
		bm := caps.Bitmaps[key]
		entries := live[key]
		sortByBit(entries)
		b.WriteString("\n")
		head := bm.Path
		if head == "" {
			head = key
		}
		head = "Bits of " + head
		if bm.Accessor != "" {
			head += ", read through the controller's " + bm.Accessor
		}
		if key != bm.Path {
			head += ". Constant family " + key
		}
		writeComment(&b, "", head+".")
		for _, n := range bm.Notes {
			b.WriteString("//\n")
			writeComment(&b, "", sentence(n))
		}
		b.WriteString("const (\n")
		for _, e := range entries {
			writeComment(&b, "\t", constDoc(e))
			fmt.Fprintf(&b, "\t%s = %s\n", e.Name, capbitsValue(e.Value))
		}
		b.WriteString(")\n")
	}

	if len(removed) > 0 {
		sort.Slice(removed, func(i, j int) bool { return removed[i].Name < removed[j].Name })
		b.WriteString("\n// Bits capability_bits.json no longer lists. They keep their last value so\n")
		b.WriteString("// code that used them still builds.\nconst (\n")
		for _, e := range removed {
			writeComment(&b, "\t", constDoc(e))
			b.WriteString("\t//\n")
			writeComment(&b, "\t", fmt.Sprintf("Deprecated: the jar of controller %s and later no longer names this bit.", e.RemovedIn))
			fmt.Fprintf(&b, "\t%s = %s\n", e.Name, capbitsValue(e.Value))
		}
		b.WriteString(")\n")
	}

	src, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("format generated capbits: %w", err)
	}
	return src, nil
}

// constDoc is a constant's doc comment: the vendor's name for the bit and
// the provenance grade capability_bits.json gave it.
func constDoc(e capbitsLedgerEntry) string {
	doc := fmt.Sprintf("%s is %s (%s).", e.Name, e.Bit, e.Provenance)
	if e.RemovedIn != "" {
		doc = fmt.Sprintf("%s was %s in %s (%s).", e.Name, e.Bit, e.Bitmap, e.Provenance)
	}
	if e.Value == -1<<31 {
		doc += " Bit 31, so negative, as in the controller's Java int."
	}
	return doc
}

// sentence ends a note from capability_bits.json with a full stop, which
// the file leaves off.
func sentence(s string) string {
	if strings.HasSuffix(s, ".") {
		return s
	}
	return s + "."
}

// sortByBit orders a bitmap's constants low bit first. The comparison is
// on the unsigned value so bit 31, negative as a Java int, sorts last.
func sortByBit(entries []capbitsLedgerEntry) {
	sort.Slice(entries, func(i, j int) bool {
		a, b := uint32(entries[i].Value), uint32(entries[j].Value)
		if a != b {
			return a < b
		}
		return entries[i].Name < entries[j].Name
	})
}

// capbitsValue writes a single bit as a shift, which is how the bitmaps
// are read, and anything else as the decimal capability_bits.json has.
// Bit 31 keeps the Java int's sign, so it compares equal to what a
// controller reports.
func capbitsValue(v int) string {
	if v == -1<<31 {
		return "-1 << 31"
	}
	if v > 0 && v&(v-1) == 0 {
		n := 0
		for v > 1 {
			v >>= 1
			n++
		}
		return fmt.Sprintf("1 << %d", n)
	}
	return fmt.Sprint(v)
}

// writeComment wraps text into // lines of at most about 76 columns.
func writeComment(b *bytes.Buffer, indent, text string) {
	line := ""
	for _, w := range strings.Fields(text) {
		if line != "" && len(indent)*4+3+len(line)+1+len(w) > 76 {
			fmt.Fprintf(b, "%s// %s\n", indent, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += w
	}
	if line != "" {
		fmt.Fprintf(b, "%s// %s\n", indent, line)
	}
}

func loadCapbitsLedger(path string) (capbitsLedger, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return capbitsLedger{}, nil
	}
	if err != nil {
		return capbitsLedger{}, err
	}
	var l capbitsLedger
	if err := json.Unmarshal(b, &l); err != nil {
		return capbitsLedger{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return l, nil
}

func encodeCapbitsLedger(l capbitsLedger) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(l); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// runCapbits regenerates the capbits package in dir from the vocabulary
// at capsPath.
func runCapbits(capsPath, dir string) error {
	caps, err := loadCaps(capsPath)
	if err != nil {
		return err
	}
	ledgerPath := filepath.Join(dir, capbitsLedgerFile)
	prev, err := loadCapbitsLedger(ledgerPath)
	if err != nil {
		return err
	}
	src, next, err := generateCapbits(caps, prev)
	if err != nil {
		return err
	}
	ledger, err := encodeCapbitsLedger(next)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, capbitsGoFile), src, 0o644); err != nil {
		return err
	}
	return os.WriteFile(ledgerPath, ledger, 0o644)
}
