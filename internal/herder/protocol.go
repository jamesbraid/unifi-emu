// Package herder plans and runs fake UniFi devices in Docker containers on
// behalf of a downstream test harness. Its supported integration surface is
// the foreground NDJSON protocol on stdout, not a Go API: downstream
// repositories consume the process, and this package stays internal.
//
// The wire types are the exception. They live in the public
// github.com/jamesbraid/unifi-emu/herder package, which also holds the Go
// client harnesses run the process with, and are aliased here so the herder
// encodes exactly what its clients decode. A field changed there changes
// here too, or the build fails.
package herder

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	wire "github.com/jamesbraid/unifi-emu/herder"
)

// ProtocolVersion is the stdout control-protocol version every event carries.
const ProtocolVersion = wire.ProtocolVersion

// Phase names the stage a failure happened in.
type Phase = wire.Phase

const (
	PhaseValidate = wire.PhaseValidate
	PhasePull     = wire.PhasePull
	PhaseStart    = wire.PhaseStart
	PhaseHealth   = wire.PhaseHealth
	PhaseRuntime  = wire.PhaseRuntime
	PhaseCleanup  = wire.PhaseCleanup
)

// Code is a stable public failure code. Its phases, exit status and public
// summary come from the protocol-1 matrix in the public package.
type Code = wire.Code

const (
	CodeInvalidRequest           = wire.CodeInvalidRequest
	CodeInvalidRuntimeConfig     = wire.CodeInvalidRuntimeConfig
	CodeNetworkNotFound          = wire.CodeNetworkNotFound
	CodeInformURLInvalid         = wire.CodeInformURLInvalid
	CodeDockerVersionUnsupported = wire.CodeDockerVersionUnsupported
	CodeReaperDisabled           = wire.CodeReaperDisabled
	CodeSyntheticModelUnknown    = wire.CodeSyntheticModelUnknown
	CodeSyntheticImageRequired   = wire.CodeSyntheticImageRequired
	CodeImagePullFailed          = wire.CodeImagePullFailed
	CodeStartupTimeout           = wire.CodeStartupTimeout
	CodeImageInvalid             = wire.CodeImageInvalid
	CodeCapabilityUnsupported    = wire.CodeCapabilityUnsupported
	CodeContainerStartFailed     = wire.CodeContainerStartFailed
	CodeEndpointMACMismatch      = wire.CodeEndpointMACMismatch
	CodeDeviceUnhealthy          = wire.CodeDeviceUnhealthy
	CodeDeviceExited             = wire.CodeDeviceExited
	CodeDeviceRestarted          = wire.CodeDeviceRestarted
	CodeNetworkDetached          = wire.CodeNetworkDetached
	CodeDockerUnavailable        = wire.CodeDockerUnavailable
	CodeCleanupFailed            = wire.CodeCleanupFailed
)

// Codes returns every code defined by this protocol version.
func Codes() []Code { return wire.Codes() }

// Identity is one device's public identity, as it appears in every event.
// It never carries an IP: only the ready event reports addresses.
type Identity = wire.Identity

// ReadyDevice is a ready-event entry: an identity plus the IPv4 address
// Docker assigned on the caller's network, read back by inspection rather
// than trusted from a child process.
type ReadyDevice = wire.ReadyDevice

// FailedEvent is the terminal failure event. Writer.Failed fills in the
// protocol version, the event name and the message itself, so callers set
// only the fields that describe the run.
type FailedEvent = wire.FailedEvent

// StoppedDevice is a stopped-event entry: an identity plus the state the
// device's runtime saved.
type StoppedDevice = wire.StoppedDevice

// ErrBrokenStdout reports that the control stream can no longer be written.
// It has no failure code: a broken stdout cannot carry a failed event, so the
// herder diagnoses it on stderr and exits 1.
var ErrBrokenStdout = errors.New("herder: stdout is no longer writable")

// Writer emits the NDJSON control protocol and enforces its ordering rules:
// started exactly once, ready at most once and only before the terminal
// event, and exactly one terminal event. Once a write fails the stream is
// latched broken and nothing further is attempted, so a closed pipe costs one
// failed syscall rather than one per event.
type Writer struct {
	mu       sync.Mutex
	w        io.Writer
	broken   bool
	started  bool
	ready    bool
	terminal bool
}

// NewWriter returns a Writer emitting to w, which is the process stdout in
// production. Each event is written in a single call, so it reaches the
// reader whole before the state machine continues.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Broken reports whether a previous emit failed.
func (w *Writer) Broken() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.broken
}

// Terminal reports whether a terminal event has been emitted.
func (w *Writer) Terminal() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.terminal
}

// Started emits the run's first event. It precedes request decoding so a
// downstream can name the run even when validation fails.
func (w *Writer) Started(runID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return errors.New("herder: started already emitted")
	}
	if err := w.emit(wire.StartedEvent{
		Protocol: ProtocolVersion, Event: wire.EventStarted, RunID: runID,
	}); err != nil {
		return err
	}
	w.started = true
	return nil
}

// Ready emits the single ready event, after every planned container is
// healthy and its address has been inspected.
func (w *Writer) Ready(runID string, devices []ReadyDevice) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return errors.New("herder: ready before started")
	}
	if w.ready {
		return errors.New("herder: ready already emitted")
	}
	if w.terminal {
		return errors.New("herder: ready after the terminal event")
	}
	if devices == nil {
		devices = []ReadyDevice{}
	}
	if err := w.emit(wire.ReadyEvent{
		Protocol: ProtocolVersion, Event: wire.EventReady, RunID: runID, Devices: devices,
	}); err != nil {
		return err
	}
	w.ready = true
	return nil
}

// Failed emits the terminal failure event. The code/phase pairing is checked
// against the protocol matrix: an out-of-matrix pairing is a herder bug and
// is refused rather than published.
func (w *Writer) Failed(ev FailedEvent) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.beforeTerminal(); err != nil {
		return err
	}
	if !ev.Code.AllowsPhase(ev.Phase) {
		return fmt.Errorf("herder: code %s is not defined for phase %s", ev.Code, ev.Phase)
	}
	ev.Protocol, ev.Event, ev.Message = ProtocolVersion, wire.EventFailed, ev.Code.Message()
	if ev.Devices == nil {
		ev.Devices = []Identity{}
	}
	if err := w.emit(ev); err != nil {
		return err
	}
	w.terminal = true
	return nil
}

// Stopped emits the terminal clean-stop event. It means a caller-requested
// signal was handled and cleanup succeeded. saved is the state each device
// left behind, in request order, and may be empty.
func (w *Writer) Stopped(runID, reason string, saved []StoppedDevice) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.beforeTerminal(); err != nil {
		return err
	}
	ev := wire.StoppedEvent{Protocol: ProtocolVersion, Event: wire.EventStopped, RunID: runID, Reason: reason}
	if len(saved) > 0 {
		ev.Devices = &saved
	}
	if err := w.emit(ev); err != nil {
		return err
	}
	w.terminal = true
	return nil
}

func (w *Writer) beforeTerminal() error {
	if !w.started {
		return errors.New("herder: terminal event before started")
	}
	if w.terminal {
		return errors.New("herder: terminal event already emitted")
	}
	return nil
}

func (w *Writer) emit(v any) error {
	if w.broken {
		return ErrBrokenStdout
	}
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.w.Write(append(body, '\n')); err != nil {
		w.broken = true
		return fmt.Errorf("%w: %v", ErrBrokenStdout, err)
	}
	return nil
}

// Failure is an internal error carrying the public code and phase to report
// alongside the private detail. The detail explains the cause on stderr; only
// the code's stable summary reaches stdout.
type Failure struct {
	Code  Code
	Phase Phase
	// Devices are the public identities the failed event names, when the
	// failure belongs to a particular unit rather than to the request or
	// the daemon.
	Devices []Identity
	Detail  string
	Err     error
}

func (f *Failure) Error() string {
	if f.Detail == "" {
		return string(f.Code)
	}
	return string(f.Code) + ": " + f.Detail
}

func (f *Failure) Unwrap() error { return f.Err }

// Message is the stable public summary for this failure.
func (f *Failure) Message() string { return f.Code.Message() }

// failf builds a Failure whose detail is formatted for stderr only.
func failf(code Code, phase Phase, format string, args ...any) *Failure {
	return &Failure{Code: code, Phase: phase, Detail: fmt.Sprintf(format, args...)}
}

// wrapf builds a Failure that keeps err in the chain for stderr diagnosis.
func wrapf(err error, code Code, phase Phase, format string, args ...any) *Failure {
	f := failf(code, phase, format, args...)
	f.Err = err
	return f
}

// asFailure extracts the Failure an error carries, if any.
func asFailure(err error) (*Failure, bool) {
	var f *Failure
	if errors.As(err, &f) {
		return f, true
	}
	return nil, false
}
