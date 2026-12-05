package herder

import (
	"encoding/json"
	"errors"
	"io"

	wire "github.com/jamesbraid/unifi-emu/herder"
	"github.com/jamesbraid/unifi-emu/inform"
)

// requestVersion is the only device-request version this protocol accepts.
const requestVersion = wire.RequestVersion

// Request is the one strict JSON document the herder reads from --devices.
type Request = wire.Request

// RequestDevice is one requested device. Only model is required; the herder
// fills the rest. There is deliberately no ip field: Docker and the selected
// runtime decide the address after the container joins the caller's network,
// so a supplied one could only be a lie, and the strict decoder rejects it.
type RequestDevice = wire.RequestDevice

// DecodeRequest reads exactly one device request from r. Unknown fields, a
// trailing document, an unsupported version and an empty device list are all
// errors: a request the herder half-understands would start a fleet the
// caller did not ask for.
func DecodeRequest(r io.Reader) (Request, error) {
	var req Request
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return Request{}, failf(CodeInvalidRequest, PhaseValidate, "the request is empty")
		}
		return Request{}, wrapf(err, CodeInvalidRequest, PhaseValidate, "decode request: %v", err)
	}
	// The input ends at EOF and carries one document. Anything after it --
	// a second request, a stray token -- would otherwise vanish silently.
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return Request{}, failf(CodeInvalidRequest, PhaseValidate,
				"the request carries more than one JSON document")
		}
		return Request{}, wrapf(err, CodeInvalidRequest, PhaseValidate,
			"trailing input after the request: %v", err)
	}
	if req.Version != requestVersion {
		return Request{}, failf(CodeInvalidRequest, PhaseValidate,
			"request version %d is not supported (want %d)", req.Version, requestVersion)
	}
	if len(req.Devices) == 0 {
		return Request{}, failf(CodeInvalidRequest, PhaseValidate, "the request lists no devices")
	}
	return req, nil
}

// RequestStates decodes the saved state each device carries, keyed by request
// index. The device container gets the decoded state re-encoded rather than
// the caller's bytes, so it only ever sees fields it knows. A state needs a
// MAC: the controller knows the device by it, and a state under a generated
// one would hold a key no controller ever gave that address.
func RequestStates(devices []RequestDevice) (map[int]inform.SessionState, error) {
	out := map[int]inform.SessionState{}
	for i, d := range devices {
		if d.State == nil { // absent, or JSON null
			continue
		}
		if d.MAC == "" {
			return nil, failf(CodeInvalidRequest, PhaseValidate,
				"device %d carries a state but no mac", i)
		}
		var st inform.SessionState
		if err := json.Unmarshal(*d.State, &st); err != nil {
			return nil, wrapf(err, CodeInvalidRequest, PhaseValidate, "device %d state: %v", i, err)
		}
		out[i] = st
	}
	return out, nil
}
