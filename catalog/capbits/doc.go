// Package capbits names the bits of the capability bitmaps a UniFi device
// reports in its inform payload: udapi_caps, hw_caps, switch_caps,
// fw_caps and the rest. The controller gates whole features on these bits,
// and their names exist nowhere but its Java application, so they are read
// out of the jar by scripts/extract_caps.py into
// catalog/capability_bits.json and generated from there into this package.
//
// Each constant's name is the bitmap's prefix and the vendor's bit name in
// Go case: UNIFI_UDAPI_CAP_ROUTES_BGP becomes UDAPICapRoutesBGP. Its doc
// comment gives the vendor name and how sure the name is, graded by
// extract_caps.py:
//
//   - named-constant and enum-constant: the vendor's own identifier.
//   - ui-bundle: the controller UI's name for the bit.
//   - enum-table: the enum is this bitmap's table, but the bit was not
//     seen used.
//   - inferred: named from how the one consumer uses it.
//   - method-name: paraphrased from the wrapper method that passes the
//     literal; the weakest grade.
//
// The values are Java ints, so a bit-31 constant is negative, exactly as
// the controller stores it. The constants are untyped: assign them to an
// int or int32, not to an unsigned type.
//
// The names and values are stable. When a regenerated capability_bits.json
// stops listing a bit, its constant stays with its old value and a
// Deprecated note, recorded in history.json beside the generated file. A
// changed value for a published name stops the generator rather than
// silently changing the constant.
package capbits

//go:generate go run ../../cmd/modelgen -caps ../capability_bits.json -capbits .
