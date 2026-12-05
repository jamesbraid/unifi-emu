package herder

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultStartupTimeout and DefaultStopTimeout are the herder's own
	// --startup-timeout and --stop-timeout defaults. Start always passes
	// both, so the client and the child work to the same clock.
	DefaultStartupTimeout = 5 * time.Minute
	DefaultStopTimeout    = 30 * time.Second

	// Slack is how much longer every client-side wait is than the child's
	// own deadline for the same phase. A stuck run is then reported by the
	// herder as a failed event with a code and a phase, rather than by the
	// client as a bare timeout.
	Slack = 30 * time.Second

	// DefaultStartupBudget is how long Run.Ready may take, measured from
	// Start, with the default startup timeout. Size a test context as this
	// plus the time the test itself needs.
	DefaultStartupBudget = DefaultStartupTimeout + Slack

	// killGrace bounds each wait after SIGKILL, and the wait for the output
	// pipes to close once the process has exited. A killed process closes
	// its pipe ends at once, so this only elapses when something else, such
	// as a process that inherited them, holds them open.
	killGrace = 5 * time.Second

	// stderrLimit caps how much of the herder's stderr a Run keeps. Device
	// logs over a long suite can run to many megabytes; the tail is what
	// explains a failure.
	stderrLimit = 1 << 20
)

// childDropEnv is removed from the inherited environment. A harness that
// disables the Testcontainers reaper for its own Compose lifecycle would
// otherwise pass that on, and the herder refuses to run without the reaper
// because it is the only thing that removes device containers when the herder
// is killed.
const childDropEnv = "TESTCONTAINERS_RYUK_DISABLED"

var (
	// ErrNotConfigured is returned by Start when Options.Binary is empty.
	// Whether that skips or fails a suite is the caller's decision.
	ErrNotConfigured = errors.New("herder: no unifi-emu-herder binary configured")

	// ErrProtocol wraps every way stdout can break the protocol: a line
	// that is not a JSON event, an event at another protocol version,
	// events out of order or repeated, or a ready event whose devices do
	// not pair with the request.
	ErrProtocol = errors.New("herder: protocol violation")

	// ErrNoTerminalEvent means stdout closed without a failed or stopped
	// event, so nothing confirmed that the device containers were removed.
	ErrNoTerminalEvent = errors.New("herder: stdout closed without a terminal event")
)

// FailedError is a run that ended in a failed event. Match on Code; Message
// is the code's fixed summary, and the detail is in Run.Stderr.
//
// A Code this package does not define is still a failure: a later herder may
// report a failure that had no code before.
type FailedError struct {
	FailedEvent
	// AfterReady reports that the run had already reached ready, so the
	// fleet failed underneath the caller rather than during startup.
	AfterReady bool
}

func (e *FailedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "herder: run %s failed in phase %s: %s", e.RunID, e.Phase, e.Code)
	if e.Cause != "" {
		fmt.Fprintf(&b, " (after %s)", e.Cause)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	if !e.CleanupComplete {
		b.WriteString("; cleanup did not complete")
	}
	return b.String()
}

// Options configures one herder run.
type Options struct {
	// Binary is the unifi-emu-herder executable. Start returns
	// ErrNotConfigured when it is empty.
	Binary string
	// Network is the existing Docker network to start devices on, and
	// InformURL the controller endpoint, exactly http://<IPv4>:<port>/inform.
	Network   string
	InformURL string
	// Devices is the request. ReadyDevice i of a successful Ready is the
	// device started for Devices[i].
	Devices []RequestDevice
	// SyntheticImage overrides the synthetic device image. Leave it empty
	// for a release herder, which runs the image built from its own tag; a
	// development build has no default and needs one.
	SyntheticImage string
	// RuntimeConfig is passed as --runtime-config when set.
	RuntimeConfig string
	// StartupTimeout and StopTimeout are passed to the child. Zero means
	// DefaultStartupTimeout and DefaultStopTimeout.
	StartupTimeout time.Duration
	StopTimeout    time.Duration
	// Env is the child's environment, used as given. Nil means this
	// process's environment without TESTCONTAINERS_RYUK_DISABLED.
	Env []string
	// OnStderr, when set, receives each line the herder writes to stderr,
	// as it is written, from a goroutine of its own. Stderr is diagnostics
	// and device logs: it is never parsed, and its contents are not stable.
	// Run.Stderr keeps the tail either way.
	OnStderr func(line string)

	// slack and killGrace stand in for the package constants, so tests can
	// exercise the timeout paths on a short clock.
	slack     time.Duration
	killGrace time.Duration
}

func (o Options) startupTimeout() time.Duration {
	if o.StartupTimeout > 0 {
		return o.StartupTimeout
	}
	return DefaultStartupTimeout
}

func (o Options) stopTimeout() time.Duration {
	if o.StopTimeout > 0 {
		return o.StopTimeout
	}
	return DefaultStopTimeout
}

func (o Options) slackOrDefault() time.Duration {
	if o.slack > 0 {
		return o.slack
	}
	return Slack
}

func (o Options) killGraceOrDefault() time.Duration {
	if o.killGrace > 0 {
		return o.killGrace
	}
	return killGrace
}

// StartupBudget is how long Run.Ready may take, measured from Start: the
// startup timeout passed to the child plus Slack.
func (o Options) StartupBudget() time.Duration {
	return o.startupTimeout() + o.slackOrDefault()
}

// args is the child's command line. The request always goes in on stdin.
func (o Options) args() []string {
	args := []string{
		"--network", o.Network,
		"--inform-url", o.InformURL,
		"--devices", "-",
		"--startup-timeout", o.startupTimeout().String(),
		"--stop-timeout", o.stopTimeout().String(),
	}
	if o.SyntheticImage != "" {
		args = append(args, "--synthetic-image", o.SyntheticImage)
	}
	if o.RuntimeConfig != "" {
		args = append(args, "--runtime-config", o.RuntimeConfig)
	}
	return args
}

func childEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		if !strings.HasPrefix(kv, childDropEnv+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// Run is one running herder process. Stop it once Start has returned it,
// whatever Ready said: Stop is what removes the device containers.
type Run struct {
	opts  Options
	cmd   *exec.Cmd
	begun time.Time

	stdout, stderr *os.File
	readers        chan struct{} // closed once stdout and stderr hit EOF
	exited         chan struct{} // closed once the process is reaped
	waitErr        error         // valid after exited closes

	mu         sync.Mutex
	runID      string
	started    bool
	ready      *ReadyEvent
	failed     *FailedError
	stopped    *StoppedEvent
	eof        bool
	violation  error
	startedCh  chan struct{}
	readyCh    chan struct{}
	violatedCh chan struct{}
	done       chan struct{} // closed on the terminal event or stdout EOF
	tail       tailBuffer

	stopOnce sync.Once
	stopErr  error
}

// Start runs the herder and hands it the request on stdin. It returns once
// the process is running; Run.Ready waits for the devices.
//
// The process is deliberately not tied to a context. Cancelling one would
// kill the herder outright and skip the cleanup that removes its containers,
// so a run ends only through Stop.
func Start(opts Options) (*Run, error) {
	if opts.Binary == "" {
		return nil, ErrNotConfigured
	}
	switch {
	case opts.Network == "":
		return nil, errors.New("herder: Options.Network is empty")
	case opts.InformURL == "":
		return nil, errors.New("herder: Options.InformURL is empty")
	case len(opts.Devices) == 0:
		return nil, errors.New("herder: Options.Devices is empty")
	}
	body, err := json.Marshal(Request{Version: RequestVersion, Devices: opts.Devices})
	if err != nil {
		return nil, fmt.Errorf("herder: encode the request: %w", err)
	}

	cmd := exec.Command(opts.Binary, opts.args()...) // #nosec G204 -- the caller names the binary
	cmd.Env = opts.Env
	if cmd.Env == nil {
		cmd.Env = childEnv(os.Environ())
	}
	// The request is one document ending at EOF. exec closes stdin once it
	// has been copied, which is what tells the herder the request is whole.
	cmd.Stdin = bytes.NewReader(body)

	// Plain pipes rather than StdoutPipe: Wait closes those, so it could not
	// run until both readers finished, and a process that inherited the
	// write end would then block the reap forever.
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("herder: stdout pipe: %w", err)
	}
	stderr, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdout.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("herder: stderr pipe: %w", err)
	}
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	err = cmd.Start()
	// The child holds its own copies. Ours must close, or EOF never comes.
	_ = stdoutW.Close()
	_ = stderrW.Close()
	if err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("herder: start %s: %w", opts.Binary, err)
	}

	r := &Run{
		opts:       opts,
		cmd:        cmd,
		begun:      time.Now(),
		stdout:     stdout,
		stderr:     stderr,
		readers:    make(chan struct{}),
		exited:     make(chan struct{}),
		startedCh:  make(chan struct{}),
		readyCh:    make(chan struct{}),
		violatedCh: make(chan struct{}),
		done:       make(chan struct{}),
		tail:       tailBuffer{limit: stderrLimit},
	}
	go func() {
		r.waitErr = cmd.Wait()
		close(r.exited)
	}()
	// Both streams are read for the whole run. A reader that stopped would
	// let the pipe fill, and a herder blocked writing to it can no longer
	// handle SIGTERM or remove its containers.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.readEvents(stdout)
	}()
	go func() {
		defer wg.Done()
		r.readStderr(stderr)
	}()
	go func() {
		wg.Wait()
		close(r.readers)
	}()
	return r, nil
}

// RunID is the id from the started event, or "" before it arrives. Once set
// it stays set however the run ends, so a leak check can still name the run
// after Ready fails, after Stop, and after a kill.
func (r *Run) RunID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runID
}

// Stderr returns what the herder has written to stderr so far, up to the
// last megabyte. Attach it to a failure report; do not parse it.
func (r *Run) Stderr() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tail.String()
}

// Saved returns the device states the stopped event carried, in request
// order, or nil when the run did not end with one or no device saved a state.
// Call it after Stop, and keep what it returns: it holds inform keys.
func (r *Run) Saved() []StoppedDevice {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped == nil || r.stopped.Devices == nil {
		return nil
	}
	return *r.stopped.Devices
}

// Done is closed when the run ends: a terminal event arrived, or stdout
// closed without one. A Done that closes before Stop means the fleet ended
// on its own, and Err says why.
func (r *Run) Done() <-chan struct{} { return r.done }

// Err reports what has gone wrong with the run so far: a *FailedError for a
// failed event, ErrProtocol for a broken stream, ErrNoTerminalEvent when
// stdout closed early. It is nil while the run is healthy and after a clean
// stop.
func (r *Run) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.errLocked()
}

func (r *Run) errLocked() error {
	var errs []error
	if r.violation != nil {
		errs = append(errs, r.violation)
	}
	if r.failed != nil {
		errs = append(errs, r.failed)
	}
	if r.eof && r.failed == nil && r.stopped == nil {
		errs = append(errs, r.noTerminal())
	}
	return errors.Join(errs...)
}

// noTerminal describes an early EOF, with the exit status if the process has
// been reaped by now.
func (r *Run) noTerminal() error {
	select {
	case <-r.exited:
		return fmt.Errorf("%w (%s)", ErrNoTerminalEvent, exitStatus(r.waitErr))
	default:
		return ErrNoTerminalEvent
	}
}

// Ready waits for the ready event and returns its devices in request order,
// so device i was started for Options.Devices[i]. Each one is checked against
// its request entry by index: the model, and any MAC, serial or name the
// caller supplied, must match.
//
// It returns early with a *FailedError, an ErrProtocol or ErrNoTerminalEvent
// error when the run ends without becoming ready, and with ctx's error when
// ctx is done first. The run keeps going either way; Stop it.
//
// The child's started event must arrive within Slack of Start, and ready
// within Options.StartupBudget of it. A binary that never says started is
// not a herder, and waiting out the whole startup budget for it would only
// delay the report.
func (r *Run) Ready(ctx context.Context) ([]ReadyDevice, error) {
	slack := r.opts.slackOrDefault()
	if err := r.await(ctx, r.startedCh, r.begun.Add(slack), slack, EventStarted); err != nil {
		return nil, err
	}
	budget := r.opts.StartupBudget()
	if err := r.await(ctx, r.readyCh, r.begun.Add(budget), budget, EventReady); err != nil {
		return nil, err
	}
	r.mu.Lock()
	ready := r.ready
	r.mu.Unlock()
	devices, err := pair(r.opts.Devices, ready.Devices)
	if err != nil {
		r.mu.Lock()
		r.violate(err)
		r.mu.Unlock()
		return nil, err
	}
	return devices, nil
}

// await blocks until milestone closes, the run ends, the stream breaks, ctx
// is done or the deadline passes, then decides from the recorded state rather
// than from whichever channel won: a milestone that landed just before EOF
// still counts.
func (r *Run) await(ctx context.Context, milestone chan struct{}, deadline time.Time, budget time.Duration, want string) error {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-milestone:
	case <-r.done:
	case <-r.violatedCh:
	case <-ctx.Done():
	case <-timer.C:
	}

	r.mu.Lock()
	reached := (want == EventStarted && r.started) || (want == EventReady && r.ready != nil)
	var err error
	switch {
	case reached:
	case r.violation != nil:
		err = r.violation
	case r.failed != nil:
		err = r.failed
	case r.stopped != nil:
		err = fmt.Errorf("herder: run %s stopped (%s) before %s", r.runID, r.stopped.Reason, want)
	}
	eof := r.eof
	r.mu.Unlock()
	if reached || err != nil {
		return err
	}

	if eof {
		// Give the reaper a moment, so the error names the exit status.
		select {
		case <-r.exited:
		case <-time.After(r.opts.killGraceOrDefault()):
		}
		return fmt.Errorf("%w while waiting for %s", r.noTerminal(), want)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("herder: waiting for %s: %w", want, err)
	}
	return fmt.Errorf("herder: no %s event within %s of start: %w", want, budget, context.DeadlineExceeded)
}

// pair matches ready devices to the request by index, which the protocol
// guarantees each device carries. Matching on model would be ambiguous for
// two of one model, and trusting order alone would go unnoticed if it ever
// shifted.
func pair(request []RequestDevice, ready []ReadyDevice) ([]ReadyDevice, error) {
	if len(ready) != len(request) {
		return nil, fmt.Errorf("%w: the ready event names %d devices, want the %d requested",
			ErrProtocol, len(ready), len(request))
	}
	out := make([]ReadyDevice, len(request))
	seen := make([]bool, len(request))
	for _, d := range ready {
		if d.Index < 0 || d.Index >= len(request) {
			return nil, fmt.Errorf("%w: ready device index %d is outside the request", ErrProtocol, d.Index)
		}
		if seen[d.Index] {
			return nil, fmt.Errorf("%w: two ready devices claim index %d", ErrProtocol, d.Index)
		}
		seen[d.Index] = true
		if err := matches(request[d.Index], d); err != nil {
			return nil, fmt.Errorf("%w: ready device %d %v", ErrProtocol, d.Index, err)
		}
		out[d.Index] = d
	}
	return out, nil
}

func matches(want RequestDevice, got ReadyDevice) error {
	if got.Model != want.Model {
		return fmt.Errorf("is model %q, want %q", got.Model, want.Model)
	}
	if got.MAC == "" {
		return errors.New("carries no MAC")
	}
	if want.MAC != "" && !sameMAC(want.MAC, got.MAC) {
		return fmt.Errorf("has MAC %s, want %s", got.MAC, want.MAC)
	}
	if want.Serial != "" && got.Serial != want.Serial {
		return fmt.Errorf("has serial %q, want %q", got.Serial, want.Serial)
	}
	if want.Name != "" && got.Name != want.Name {
		return fmt.Errorf("has name %q, want %q", got.Name, want.Name)
	}
	return nil
}

// sameMAC compares two MACs as addresses: the herder returns a supplied MAC
// lowercase and colon-separated, whatever form it was given in.
func sameMAC(a, b string) bool {
	x, errA := net.ParseMAC(a)
	y, errB := net.ParseMAC(b)
	if errA != nil || errB != nil {
		return strings.EqualFold(a, b)
	}
	return bytes.Equal(x, y)
}

// Stop ends the run the way the protocol expects: SIGTERM, wait for the
// terminal event, then reap the process. One budget, the stop timeout plus
// Slack, covers all three. A herder that misses it is killed, and the error
// says its containers may remain.
//
// Stop takes no context on purpose: a cancelled one must not be able to skip
// the cleanup that removes the device containers. It is safe to call more
// than once and returns the same result each time.
//
// The error joins everything that went wrong over the run, so a failure
// Ready already returned comes back here too; errors.Is(stopErr, readyErr)
// tells the two apart. A herder that had already exited is not a failure in
// itself: its terminal event and exit status are the verdict.
func (r *Run) Stop() error {
	r.stopOnce.Do(func() { r.stopErr = r.stop() })
	return r.stopErr
}

func (r *Run) stop() error {
	grace := r.opts.killGraceOrDefault()
	budget := r.opts.stopTimeout() + r.opts.slackOrDefault()
	deadline := time.Now().Add(budget)
	var errs []error

	select {
	case <-r.exited:
	default:
		// An error here means the process exited in the meantime.
		_ = r.cmd.Process.Signal(syscall.SIGTERM)
	}

	timer := time.NewTimer(budget)
	select {
	case <-r.done:
	case <-timer.C:
		errs = append(errs, fmt.Errorf(
			"herder: no terminal event within %s of SIGTERM; killed it, so its cleanup did not run and device containers may remain",
			budget))
		_ = r.cmd.Process.Kill()
	}
	timer.Stop()

	reap := max(time.Until(deadline), grace)
	select {
	case <-r.exited:
	case <-time.After(reap):
		errs = append(errs, fmt.Errorf("herder: process did not exit within %s; killed it", reap))
		_ = r.cmd.Process.Kill()
		select {
		case <-r.exited:
		case <-time.After(grace):
			errs = append(errs, fmt.Errorf("herder: process still running %s after SIGKILL", grace))
		}
	}

	select {
	case <-r.readers:
	case <-time.After(grace):
		// Closing our ends releases the readers. Whatever holds the other
		// end outlived the herder and is not this run's to kill.
		errs = append(errs, fmt.Errorf(
			"herder: stdout or stderr still open %s after exit; a process that inherited them may still be running",
			grace))
		_ = r.stdout.Close()
		_ = r.stderr.Close()
		<-r.readers
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.errLocked(); err != nil {
		errs = append(errs, err)
	}
	if r.stopped != nil && r.exitedNow() && r.waitErr != nil {
		errs = append(errs, fmt.Errorf("herder: run %s stopped but the process exited with %v", r.runID, r.waitErr))
	}
	return errors.Join(errs...)
}

func (r *Run) exitedNow() bool {
	select {
	case <-r.exited:
		return true
	default:
		return false
	}
}

func exitStatus(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// readEvents decodes stdout until EOF. It never blocks on a consumer: every
// event is recorded under the mutex and waiters are released by closing
// channels.
func (r *Run) readEvents(stdout io.Reader) {
	br := bufio.NewReader(stdout)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			r.record(line)
		}
		if err != nil {
			break
		}
	}
	r.mu.Lock()
	r.eof = true
	r.closeDone()
	r.mu.Unlock()
}

// envelope is the part of every event that says what the rest is.
type envelope struct {
	Protocol int    `json:"protocol"`
	Event    string `json:"event"`
}

// record files one event against the protocol's ordering rules: started
// exactly once and first, ready at most once and only before the terminal
// event, then exactly one terminal event. The herder guarantees all of that,
// so a breach is latched and reported rather than ignored. A failed event
// arriving after stopped, in particular, must not be dropped, or a failed run
// would read as a clean one.
//
// Unknown fields are ignored, as the protocol allows. An event name this
// client does not know is skipped.
func (r *Run) record(line []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var env envelope
	if err := json.Unmarshal(line, &env); err != nil {
		r.violate(fmt.Errorf("%w: stdout line is not a JSON event: %q", ErrProtocol, truncate(line)))
		return
	}
	if env.Protocol != ProtocolVersion {
		// The herder speaks one version. Another one is a herder this
		// client does not understand, and failing now beats waiting out
		// the startup budget for an event it will never recognise.
		r.violate(fmt.Errorf("%w: %s event at protocol %d, this client speaks %d",
			ErrProtocol, env.Event, env.Protocol, ProtocolVersion))
		return
	}

	terminal := r.failed != nil || r.stopped != nil
	switch env.Event {
	case EventStarted:
		var ev StartedEvent
		if !r.decode(line, &ev) {
			return
		}
		if r.started {
			r.violate(fmt.Errorf("%w: a second started event", ErrProtocol))
			return
		}
		r.started, r.runID = true, ev.RunID
		close(r.startedCh)
	case EventReady:
		var ev ReadyEvent
		if !r.decode(line, &ev) {
			return
		}
		switch {
		case !r.started:
			r.violate(fmt.Errorf("%w: a ready event before started", ErrProtocol))
		case terminal:
			r.violate(fmt.Errorf("%w: a ready event after the terminal event", ErrProtocol))
		case r.ready != nil:
			r.violate(fmt.Errorf("%w: a second ready event", ErrProtocol))
		default:
			r.ready = &ev
			close(r.readyCh)
		}
	case EventFailed, EventStopped:
		if terminal {
			r.violate(fmt.Errorf("%w: a second terminal event (%s)", ErrProtocol, env.Event))
			return
		}
		if !r.started {
			r.violate(fmt.Errorf("%w: a %s event before started", ErrProtocol, env.Event))
		}
		if env.Event == EventFailed {
			var ev FailedEvent
			if !r.decode(line, &ev) {
				return
			}
			r.failed = &FailedError{FailedEvent: ev, AfterReady: r.ready != nil}
		} else {
			var ev StoppedEvent
			if !r.decode(line, &ev) {
				return
			}
			r.stopped = &ev
		}
		r.closeDone()
	}
}

// decode unmarshals one event's body. The caller holds the mutex.
func (r *Run) decode(line []byte, v any) bool {
	if err := json.Unmarshal(line, v); err != nil {
		r.violate(fmt.Errorf("%w: undecodable event %q: %v", ErrProtocol, truncate(line), err))
		return false
	}
	return true
}

// violate latches the first protocol breach. The caller holds the mutex.
func (r *Run) violate(err error) {
	if r.violation != nil {
		return
	}
	r.violation = err
	close(r.violatedCh)
}

// closeDone closes done once. The caller holds the mutex.
func (r *Run) closeDone() {
	select {
	case <-r.done:
	default:
		close(r.done)
	}
}

func truncate(line []byte) []byte {
	line = bytes.TrimSpace(line)
	if len(line) > 200 {
		return append(line[:200:200], "..."...)
	}
	return line
}

// readStderr keeps the tail of stderr and hands each line to OnStderr.
func (r *Run) readStderr(stderr io.Reader) {
	br := bufio.NewReader(stderr)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			r.mu.Lock()
			r.tail.WriteString(line)
			r.mu.Unlock()
			if r.opts.OnStderr != nil {
				r.opts.OnStderr(strings.TrimRight(line, "\r\n"))
			}
		}
		if err != nil {
			return
		}
	}
}

// tailBuffer keeps the last limit bytes written to it. It trims only once it
// holds twice that, so a busy stream costs one copy per limit bytes rather
// than one per line.
type tailBuffer struct {
	limit   int
	buf     []byte
	dropped bool
}

func (t *tailBuffer) WriteString(s string) {
	t.buf = append(t.buf, s...)
	if len(t.buf) > 2*t.limit {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.limit:]...)
		t.dropped = true
	}
}

func (t *tailBuffer) String() string {
	b := t.buf
	if len(b) > t.limit {
		b = b[len(b)-t.limit:]
	}
	if t.dropped || len(b) < len(t.buf) {
		return "[earlier stderr dropped]\n" + string(b)
	}
	return string(b)
}
