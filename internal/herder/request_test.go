package herder

import (
	"strings"
	"testing"
)

func decodeRequestString(t *testing.T, body string) (Request, error) {
	t.Helper()
	return DecodeRequest(strings.NewReader(body))
}

func TestDecodeRequestAcceptsTheDocumentedShape(t *testing.T) {
	got, err := decodeRequestString(t, `{
	  "version": 1,
	  "devices": [
	    {"model": "USM8P"},
	    {"model": "UXGENT", "mac": "02:00:00:00:10:01",
	     "serial": "020000001001", "name": "gateway-under-test"}
	  ]
	}`)
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	if got.Version != 1 || len(got.Devices) != 2 {
		t.Fatalf("request = %#v", got)
	}
	if got.Devices[1].Serial != "020000001001" || got.Devices[1].Name != "gateway-under-test" {
		t.Fatalf("second device = %#v", got.Devices[1])
	}
}

func TestDecodeRequestRejectsUnknownField(t *testing.T) {
	_, err := decodeRequestString(t, `{"version":1,"devices":[{"model":"USM8P","vlan":7}]}`)
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

// The request schema has no ip: Docker and the runtime decide the address,
// so a caller trying to pin one must be told, not silently ignored.
func TestDecodeRequestRejectsIPField(t *testing.T) {
	_, err := decodeRequestString(t, `{"version":1,"devices":[{"model":"USM8P","ip":"172.28.0.9"}]}`)
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

func TestDecodeRequestRejectsTrailingDocument(t *testing.T) {
	_, err := decodeRequestString(t,
		`{"version":1,"devices":[{"model":"USM8P"}]}`+"\n"+`{"version":1,"devices":[{"model":"UGW3"}]}`)
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

func TestDecodeRequestRejectsTrailingGarbage(t *testing.T) {
	_, err := decodeRequestString(t, `{"version":1,"devices":[{"model":"USM8P"}]} oops`)
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

func TestDecodeRequestAllowsTrailingWhitespace(t *testing.T) {
	if _, err := decodeRequestString(t, `{"version":1,"devices":[{"model":"USM8P"}]}`+"\n\n  "); err != nil {
		t.Fatalf("trailing whitespace rejected: %v", err)
	}
}

func TestDecodeRequestRejectsUnsupportedVersion(t *testing.T) {
	_, err := decodeRequestString(t, `{"version":2,"devices":[{"model":"USM8P"}]}`)
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

func TestDecodeRequestRejectsEmptyDeviceList(t *testing.T) {
	_, err := decodeRequestString(t, `{"version":1,"devices":[]}`)
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

func TestDecodeRequestRejectsEmptyInput(t *testing.T) {
	_, err := decodeRequestString(t, "")
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

func TestDecodeRequestRejectsNonObject(t *testing.T) {
	_, err := decodeRequestString(t, `[{"model":"USM8P"}]`)
	assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
}

func TestRequestStatesDecodesEachDevicesState(t *testing.T) {
	req, err := decodeRequestString(t, `{"version":1,"devices":[
	  {"model":"USM8P"},
	  {"model":"U7PRO","mac":"02:00:00:00:10:01","state":{"authkey":"aa03d5cfcc0d08eaf66e1cb798b07522","adopted":true,"later":1}},
	  {"model":"UGW3","mac":"02:00:00:00:10:02","state":null}
	]}`)
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	states, err := RequestStates(req.Devices)
	if err != nil {
		t.Fatalf("RequestStates: %v", err)
	}
	if len(states) != 1 || states[1].Key != "aa03d5cfcc0d08eaf66e1cb798b07522" || !states[1].Adopted {
		t.Fatalf("states = %#v, want only device 1's", states)
	}
}

func TestRequestStatesRejects(t *testing.T) {
	for name, device := range map[string]string{
		"no mac":        `{"model":"U7PRO","state":{"authkey":"k"}}`,
		"not an object": `{"model":"U7PRO","mac":"02:00:00:00:10:01","state":"k"}`,
		"wrong type":    `{"model":"U7PRO","mac":"02:00:00:00:10:01","state":{"adopted":"yes"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			req, err := decodeRequestString(t, `{"version":1,"devices":[`+device+`]}`)
			if err != nil {
				t.Fatalf("DecodeRequest: %v", err)
			}
			_, err = RequestStates(req.Devices)
			assertFailure(t, err, CodeInvalidRequest, PhaseValidate)
		})
	}
}

func assertFailure(t *testing.T, err error, code Code, phase Phase) {
	t.Helper()
	if err == nil {
		t.Fatalf("want failure %s in phase %s, got nil", code, phase)
	}
	f, ok := asFailure(err)
	if !ok {
		t.Fatalf("error %v is not a *Failure", err)
	}
	if f.Code != code || f.Phase != phase {
		t.Fatalf("failure = %s/%s, want %s/%s (detail: %s)", f.Code, f.Phase, code, phase, f.Detail)
	}
}
