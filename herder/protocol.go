// Package herder is the Go side of the unifi-emu-herder protocol: the wire
// types the herder reads as its device request and writes as NDJSON events on
// stdout, and a client that runs the herder process and reads those events.
//
// The process stays the contract. The herder is a separate binary, and a
// harness runs whichever release it installed; this package does not start
// devices itself. What it adds is one shared definition of the wire: the
// herder encodes its events with these types, so a field renamed on one side
// is a compile error on the other rather than a harness that silently stops
// matching.
//
// The package imports only the standard library, so a harness that uses it
// pulls in no Docker or Testcontainers client. Callers in other languages get
// the same wire as JSON Schema documents in the schema directory next to this
// file, which the package's tests keep in step with these types.
package herder

import (
	"encoding/json"
	"slices"
)

// ProtocolVersion is the stdout control-protocol version every event carries.
// Fields may be added within a version; removing one or changing its meaning
// requires a new version.
const ProtocolVersion = 1

// RequestVersion is the only device-request version the herder accepts.
const RequestVersion = 1

// Phase names the stage a failure happened in.
type Phase string

const (
	PhaseValidate Phase = "validate"
	PhasePull     Phase = "pull"
	PhaseStart    Phase = "start"
	PhaseHealth   Phase = "health"
	PhaseRuntime  Phase = "runtime"
	PhaseCleanup  Phase = "cleanup"
)

// Code is a stable public failure code. Callers match on these rather than on
// message text, so a code's meaning never changes. A later herder may report a
// code this package does not define; treat it as a failure like any other.
type Code string

const (
	CodeInvalidRequest           Code = "invalid_request"
	CodeInvalidRuntimeConfig     Code = "invalid_runtime_config"
	CodeNetworkNotFound          Code = "network_not_found"
	CodeInformURLInvalid         Code = "inform_url_invalid"
	CodeDockerVersionUnsupported Code = "docker_version_unsupported"
	CodeReaperDisabled           Code = "reaper_disabled"
	CodeSyntheticModelUnknown    Code = "synthetic_model_unknown"
	CodeSyntheticImageRequired   Code = "synthetic_image_required"
	CodeImagePullFailed          Code = "image_pull_failed"
	CodeStartupTimeout           Code = "startup_timeout"
	CodeImageInvalid             Code = "image_invalid"
	CodeCapabilityUnsupported    Code = "capability_unsupported"
	CodeContainerStartFailed     Code = "container_start_failed"
	CodeEndpointMACMismatch      Code = "endpoint_mac_mismatch"
	CodeDeviceUnhealthy          Code = "device_unhealthy"
	CodeDeviceExited             Code = "device_exited"
	CodeDeviceRestarted          Code = "device_restarted"
	CodeNetworkDetached          Code = "network_detached"
	CodeDockerUnavailable        Code = "docker_unavailable"
	CodeCleanupFailed            Code = "cleanup_failed"
)

// codeSpec is one row of the protocol-1 code/phase/exit matrix: where a code
// may legally be reported and the stable public summary that goes with it.
// Raw Docker errors, registry hosts and image references never reach stdout,
// so the summary is the only downstream-facing text.
type codeSpec struct {
	phases  []Phase
	exit    int
	message string
}

var codeMatrix = map[Code]codeSpec{
	CodeInvalidRequest: {[]Phase{PhaseValidate}, 1,
		"the device request is not valid"},
	CodeInvalidRuntimeConfig: {[]Phase{PhaseValidate}, 1,
		"the runtime configuration is not valid"},
	CodeNetworkNotFound: {[]Phase{PhaseValidate}, 1,
		"the requested Docker network does not exist"},
	CodeInformURLInvalid: {[]Phase{PhaseValidate}, 1,
		"the inform URL is not a canonical IPv4 inform endpoint"},
	CodeDockerVersionUnsupported: {[]Phase{PhaseValidate}, 1,
		"the Docker daemon is older than the supported engine and API versions"},
	CodeReaperDisabled: {[]Phase{PhaseValidate}, 1,
		"the Testcontainers reaper is disabled"},
	CodeSyntheticModelUnknown: {[]Phase{PhaseValidate}, 1,
		"a requested model has no synthetic profile"},
	CodeSyntheticImageRequired: {[]Phase{PhaseValidate}, 1,
		"the plan needs a synthetic image and none was selected"},
	CodeImagePullFailed: {[]Phase{PhasePull}, 1,
		"a required device image could not be pulled"},
	CodeStartupTimeout: {[]Phase{PhaseValidate, PhasePull, PhaseStart, PhaseHealth}, 1,
		"startup did not complete before the startup timeout"},
	CodeImageInvalid: {[]Phase{PhasePull}, 1,
		"a required device image does not satisfy the device-container contract"},
	CodeCapabilityUnsupported: {[]Phase{PhaseValidate}, 1,
		"the Docker daemon cannot apply the configured capability set"},
	CodeContainerStartFailed: {[]Phase{PhaseStart}, 1,
		"a device container could not be created or started as required"},
	CodeEndpointMACMismatch: {[]Phase{PhaseStart}, 1,
		"a device container endpoint MAC does not match the requested MAC"},
	CodeDeviceUnhealthy: {[]Phase{PhaseHealth, PhaseRuntime}, 1,
		"one or more device runtimes did not become healthy"},
	CodeDeviceExited: {[]Phase{PhaseHealth, PhaseRuntime}, 1,
		"one or more device containers exited"},
	CodeDeviceRestarted: {[]Phase{PhaseRuntime}, 1,
		"one or more device containers restarted"},
	CodeNetworkDetached: {[]Phase{PhaseRuntime}, 1,
		"a device container network attachment changed"},
	CodeDockerUnavailable: {[]Phase{PhaseValidate, PhasePull, PhaseStart, PhaseHealth, PhaseRuntime}, 1,
		"the Docker API became unavailable"},
	CodeCleanupFailed: {[]Phase{PhaseCleanup}, 1,
		"one or more device containers remain after cleanup"},
}

// Codes returns every code defined by this protocol version, sorted.
func Codes() []Code {
	out := make([]Code, 0, len(codeMatrix))
	for c := range codeMatrix {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

// AllowsPhase reports whether the code may be reported in phase. It is false
// for every phase when the code is not one this package defines.
func (c Code) AllowsPhase(phase Phase) bool {
	return slices.Contains(codeMatrix[c].phases, phase)
}

// ExitStatus is the process exit status a run ending in this code uses, or 0
// for a code this package does not define.
func (c Code) ExitStatus() int { return codeMatrix[c].exit }

// Message is the stable public summary emitted with this code, or "" for a
// code this package does not define.
func (c Code) Message() string { return codeMatrix[c].message }

// Event names, the value of every event's "event" field.
const (
	EventStarted = "started"
	EventReady   = "ready"
	EventFailed  = "failed"
	EventStopped = "stopped"
)

// Stop reasons a stopped event carries.
const (
	// StopReasonSignal means the herder handled SIGTERM or SIGINT.
	StopReasonSignal = "signal"
	// StopReasonCanceled means the run was cancelled without a signal.
	StopReasonCanceled = "canceled"
)

// Identity is one device's public identity, as it appears in every event.
// It never carries an IP: only the ready event reports addresses.
type Identity struct {
	Index  int    `json:"index"`
	Model  string `json:"model"`
	MAC    string `json:"mac"`
	Serial string `json:"serial"`
	Name   string `json:"name"`
}

// ReadyDevice is a ready-event entry: an identity plus the IPv4 address
// Docker assigned on the caller's network, read back by inspection rather
// than trusted from a child process.
//
// The IP is not an identity. Devices batched into one synthetic container
// share it by design, and the controller keys on MAC.
type ReadyDevice struct {
	Identity
	IP string `json:"ip"`
}

// Each event has its own struct so the encoded field set is exact: no event
// grows a field because another one needed it. The field order is the order
// the herder writes them in.

// StartedEvent is the run's first event, written before the request is read.
type StartedEvent struct {
	Protocol int    `json:"protocol"`
	Event    string `json:"event"`
	RunID    string `json:"run_id"`
}

// ReadyEvent reports that every requested device is healthy. Devices are in
// request order, and each one's Index is its position in the request.
type ReadyEvent struct {
	Protocol int           `json:"protocol"`
	Event    string        `json:"event"`
	RunID    string        `json:"run_id"`
	Devices  []ReadyDevice `json:"devices"`
}

// FailedEvent is the terminal failure event.
type FailedEvent struct {
	Protocol int    `json:"protocol"`
	Event    string `json:"event"`
	RunID    string `json:"run_id"`
	Phase    Phase  `json:"phase"`
	Code     Code   `json:"code"`
	// Cause is the failure that led to an incomplete cleanup. It is set
	// only when Code is CodeCleanupFailed, and may be empty even then.
	Cause Code `json:"cause,omitempty"`
	// Message is the code's fixed public summary. It carries no detail
	// about this run; the detail is on the herder's stderr.
	Message string `json:"message"`
	// CleanupComplete reports that every device container was removed
	// before the herder wrote this event.
	CleanupComplete bool `json:"cleanup_complete"`
	// Devices names the devices the failure belongs to, when it belongs to
	// particular devices rather than to the request or the daemon.
	Devices []Identity `json:"devices"`
}

// StoppedEvent is the terminal clean-stop event: a stop was handled and every
// device container was removed.
type StoppedEvent struct {
	Protocol int    `json:"protocol"`
	Event    string `json:"event"`
	RunID    string `json:"run_id"`
	Reason   string `json:"reason"`
	// Devices carries the state each device's runtime saved, in request
	// order, for the devices that saved one: every device the controller
	// adopted or that was started from a state. Hand an entry's State
	// back as RequestDevice.State, with the same MAC, to bring the device
	// back adopted. A herder older than this field never sends it. It is a
	// pointer so StoppedEvent stays comparable, as it was before the field;
	// Run.Saved hands back the slice.
	Devices *[]StoppedDevice `json:"devices,omitempty"`
}

// StoppedDevice is a stopped-event entry: a device's identity and the state
// its runtime saved before its container was removed.
type StoppedDevice struct {
	Identity
	// State is an inform.SessionState as JSON. It holds the device's
	// inform key, so keep it as you would a credential.
	State json.RawMessage `json:"state"`
}

// Request is the one JSON document the herder reads from --devices.
type Request struct {
	Version int             `json:"version"`
	Devices []RequestDevice `json:"devices"`
}

// RequestDevice is one requested device. Only Model is required; the herder
// fills in whatever is left empty, so the empty fields are omitted on the
// wire. There is deliberately no IP field: Docker and the selected runtime
// decide the address after the container joins the caller's network, and the
// herder rejects a request that tries to set one.
type RequestDevice struct {
	Model  string `json:"model"`
	MAC    string `json:"mac,omitempty"`
	Serial string `json:"serial,omitempty"`
	Name   string `json:"name,omitempty"`
	// State is a saved inform.SessionState as JSON, usually a
	// StoppedDevice's from an earlier run, that the device resumes from:
	// it informs with the saved key instead of starting pending. It needs
	// MAC, because the controller knows the device by its MAC. A herder
	// older than this field rejects the request. It is a pointer so
	// RequestDevice stays comparable, as it was before the field.
	State *json.RawMessage `json:"state,omitempty"`
}
