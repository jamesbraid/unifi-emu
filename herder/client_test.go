package herder

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeEnv names the scenario the test binary plays when it is re-executed as
// a stand-in herder. The real herder never runs here: it needs Docker.
const fakeEnv = "UNIFI_EMU_FAKE_HERDER"

func TestMain(m *testing.M) {
	if scenario := os.Getenv(fakeEnv); scenario != "" {
		os.Exit(fakeHerder(scenario))
	}
	os.Exit(m.Run())
}

// fakeHerder speaks just enough of the protocol to drive the client. It
// parses the same flags the herder does and decodes the request as strictly,
// so a client that sends the wrong command line or leaves stdin open fails
// here rather than against a real herder.
func fakeHerder(scenario string) int {
	if scenario == "sleep" {
		time.Sleep(3 * time.Second)
		return 0
	}
	// Ask for the signal before anything is written, so a client that
	// sends SIGTERM straight after an event cannot beat the handler.
	sigs := make(chan os.Signal, 1)
	if scenario == "deaf" {
		signal.Ignore(syscall.SIGTERM)
	} else {
		signal.Notify(sigs, syscall.SIGTERM)
	}

	fs := flag.NewFlagSet("fake", flag.ContinueOnError)
	network := fs.String("network", "", "")
	informURL := fs.String("inform-url", "", "")
	devices := fs.String("devices", "", "")
	fs.String("runtime-config", "", "")
	image := fs.String("synthetic-image", "", "")
	fs.Duration("startup-timeout", 0, "")
	fs.Duration("stop-timeout", 0, "")
	if err := fs.Parse(os.Args[1:]); err != nil || *network == "" || *informURL == "" || *devices != "-" {
		return 2
	}
	fmt.Fprintf(os.Stderr, "fake herder: network %s image %q\n", *network, *image)

	out := func(v any) {
		body, _ := json.Marshal(v)
		os.Stdout.Write(append(body, '\n')) //nolint:errcheck // the client reports a broken stream
	}
	raw := func(s string) { os.Stdout.WriteString(s + "\n") } //nolint:errcheck // as above
	failed := func(phase Phase, code Code) {
		out(FailedEvent{Protocol: 1, Event: EventFailed, RunID: "run1", Phase: phase, Code: code,
			Message: code.Message(), CleanupComplete: true, Devices: []Identity{}})
	}
	awaitStop := func() int {
		<-sigs
		out(StoppedEvent{Protocol: 1, Event: EventStopped, RunID: "run1", Reason: StopReasonSignal})
		return 0
	}

	switch scenario {
	case "protocol2":
		raw(`{"protocol":2,"event":"started","run_id":"run1"}`)
		return awaitStop()
	case "silent":
		<-sigs
		return 1
	}
	if scenario == "extra-fields" {
		raw(`{"protocol":1,"event":"started","run_id":"run1","herder_version":"9.9.9"}`)
	} else {
		out(StartedEvent{Protocol: 1, Event: EventStarted, RunID: "run1"})
	}

	dec := json.NewDecoder(os.Stdin)
	dec.DisallowUnknownFields()
	var req Request
	if err := dec.Decode(&req); err != nil || req.Version != RequestVersion {
		failed(PhaseValidate, CodeInvalidRequest)
		return 1
	}
	// The request ends at EOF: this blocks for as long as stdin is open.
	if err := dec.Decode(&json.RawMessage{}); err == nil {
		failed(PhaseValidate, CodeInvalidRequest)
		return 1
	}

	ready := make([]ReadyDevice, len(req.Devices))
	for i, d := range req.Devices {
		mac := strings.ToLower(d.MAC)
		if mac == "" {
			mac = fmt.Sprintf("02:00:00:00:00:%02x", i)
		}
		serial := d.Serial
		if serial == "" {
			serial = strings.ToUpper(strings.ReplaceAll(mac, ":", ""))
		}
		name := d.Name
		if name == "" {
			name = "emu-" + strings.ToLower(d.Model) + "-" + strings.ReplaceAll(mac, ":", "")
		}
		ready[i] = ReadyDevice{Identity: Identity{Index: i, Model: d.Model, MAC: mac, Serial: serial, Name: name},
			IP: "172.28.0.4"}
	}
	emitReady := func() {
		out(ReadyEvent{Protocol: 1, Event: EventReady, RunID: "run1", Devices: ready})
	}

	switch scenario {
	case "ready":
		emitReady()
		return awaitStop()
	case "reversed":
		slices.Reverse(ready)
		emitReady()
		return awaitStop()
	case "bad-index":
		ready[len(ready)-1].Index = len(ready)
		emitReady()
		return awaitStop()
	case "dup-index":
		ready[len(ready)-1].Index = 0
		emitReady()
		return awaitStop()
	case "wrong-model":
		ready[0].Model = "UGW3"
		emitReady()
		return awaitStop()
	case "extra-fields":
		raw(`{"protocol":1,"event":"ready","run_id":"run1","runtime_hint":{"x":1},"devices":[` +
			`{"index":0,"model":"U7PRO","mac":"02:00:00:00:00:00","serial":"020000000000",` +
			`"name":"emu-u7pro-020000000000","ip":"172.28.0.4","vlan":7}]}`)
		<-sigs
		raw(`{"protocol":1,"event":"stopped","run_id":"run1","reason":"signal","took":"1s"}`)
		return 0
	case "fail":
		phase, code := Phase(os.Getenv("FAKE_PHASE")), Code(os.Getenv("FAKE_CODE"))
		ev := FailedEvent{Protocol: 1, Event: EventFailed, RunID: "run1", Phase: phase, Code: code,
			Message: "summary for " + string(code), CleanupComplete: phase != PhaseCleanup,
			Devices: []Identity{ready[0].Identity}}
		if code == CodeCleanupFailed {
			ev.Cause = CodeDeviceUnhealthy
		}
		out(ev)
		return 1
	case "fail-after-ready":
		emitReady()
		time.Sleep(50 * time.Millisecond)
		failed(PhaseRuntime, CodeDeviceExited)
		return 1
	case "eof":
		fmt.Fprintln(os.Stderr, "fake herder: dying without a terminal event")
		return 1
	case "hang", "deaf":
		if scenario == "deaf" {
			time.Sleep(time.Hour) // an empty select would trip the deadlock detector
		}
		return awaitStop()
	case "garbage":
		raw("this is not an event")
		emitReady()
		return awaitStop()
	case "double-ready":
		emitReady()
		emitReady()
		return awaitStop()
	case "stopped-then-failed":
		emitReady()
		<-sigs
		out(StoppedEvent{Protocol: 1, Event: EventStopped, RunID: "run1", Reason: StopReasonSignal})
		failed(PhaseCleanup, CodeCleanupFailed)
		return 0
	case "env":
		if os.Getenv(childDropEnv) != "" {
			failed(PhaseValidate, CodeReaperDisabled)
			return 1
		}
		emitReady()
		return awaitStop()
	case "linger":
		// A grandchild that inherits stdout and outlives the herder.
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), fakeEnv+"=sleep")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			return 1
		}
		emitReady()
		return awaitStop()
	case "stopped-nonzero":
		emitReady()
		awaitStop()
		return 1
	case "saved":
		// Each device comes back with the state it was started from, as a
		// device the controller left alone would.
		emitReady()
		<-sigs
		var saved []StoppedDevice
		for i, d := range req.Devices {
			if d.State != nil {
				saved = append(saved, StoppedDevice{Identity: ready[i].Identity, State: *d.State})
			}
		}
		out(StoppedEvent{Protocol: 1, Event: EventStopped, RunID: "run1", Reason: StopReasonSignal, Devices: &saved})
		return 0
	}
	fmt.Fprintf(os.Stderr, "fake herder: unknown scenario %q\n", scenario)
	return 1
}

// fakeOptions runs the test binary as a herder playing scenario, on a short
// clock so the timeout paths take seconds rather than minutes.
func fakeOptions(scenario string, env ...string) Options {
	return Options{
		Binary:      os.Args[0],
		Network:     "unifi-lab",
		InformURL:   "http://172.28.0.2:8080/inform",
		Devices:     []RequestDevice{{Model: "U7PRO"}, {Model: "USM8P"}},
		StopTimeout: time.Second,
		Env:         append(append(os.Environ(), fakeEnv+"="+scenario), env...),
		slack:       5 * time.Second,
		killGrace:   time.Second,
	}
}

func startFake(t *testing.T, opts Options) *Run {
	t.Helper()
	run, err := Start(opts)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = run.Stop() })
	return run
}

func readyCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestReadyReturnsDevicesAndStopEndsCleanly(t *testing.T) {
	run := startFake(t, fakeOptions("ready"))
	devices, err := run.Ready(readyCtx(t))
	if err != nil {
		t.Fatalf("Ready: %v\nstderr:\n%s", err, run.Stderr())
	}
	if len(devices) != 2 || devices[0].Model != "U7PRO" || devices[1].Model != "USM8P" {
		t.Fatalf("devices = %+v, want U7PRO then USM8P", devices)
	}
	if devices[1].MAC != "02:00:00:00:00:01" || devices[1].IP != "172.28.0.4" {
		t.Fatalf("device 1 = %+v", devices[1])
	}
	if got := run.RunID(); got != "run1" {
		t.Fatalf("RunID = %q, want run1", got)
	}
	if err := run.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-run.Done():
	default:
		t.Fatal("Done is still open after a clean stop")
	}
	if err := run.Err(); err != nil {
		t.Fatalf("Err after a clean stop = %v", err)
	}
	if err := run.Stop(); err != nil {
		t.Fatalf("second Stop = %v, want the first result again", err)
	}
}

// The request carries a device's saved state to the herder, and Saved hands
// back what the stopped event carried.
func TestSavedReturnsTheStoppedEventStates(t *testing.T) {
	const state = `{"authkey":"aa03d5cfcc0d08eaf66e1cb798b07522","cfgversion":"5","adopted":true}`
	raw := json.RawMessage(state)
	opts := fakeOptions("saved")
	opts.Devices = []RequestDevice{
		{Model: "U7PRO", MAC: "02:00:00:00:00:00", State: &raw},
		{Model: "USM8P"},
	}
	run := startFake(t, opts)
	if _, err := run.Ready(readyCtx(t)); err != nil {
		t.Fatalf("Ready: %v\nstderr:\n%s", err, run.Stderr())
	}
	if got := run.Saved(); got != nil {
		t.Fatalf("Saved before Stop = %+v, want nil", got)
	}
	if err := run.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	saved := run.Saved()
	if len(saved) != 1 || saved[0].Index != 0 || saved[0].MAC != "02:00:00:00:00:00" || string(saved[0].State) != state {
		t.Fatalf("Saved = %+v, want device 0 with %s", saved, state)
	}
}

func TestReadyPairsDevicesByIndexNotOrder(t *testing.T) {
	opts := fakeOptions("reversed")
	opts.Devices = []RequestDevice{
		{Model: "USM8P"},
		{Model: "U7PRO", MAC: "02:AA:BB:CC:DD:EE", Serial: "AP0001", Name: "ap-under-test"},
		{Model: "USM8P"},
	}
	run := startFake(t, opts)
	devices, err := run.Ready(readyCtx(t))
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	for i, d := range devices {
		if d.Index != i {
			t.Fatalf("devices[%d].Index = %d, want request order", i, d.Index)
		}
	}
	// The herder canonicalizes a supplied MAC; pairing compares addresses.
	if d := devices[1]; d.MAC != "02:aa:bb:cc:dd:ee" || d.Serial != "AP0001" || d.Name != "ap-under-test" {
		t.Fatalf("devices[1] = %+v, want the supplied identity", d)
	}
}

func TestReadyRejectsDevicesThatDoNotPairWithTheRequest(t *testing.T) {
	for _, scenario := range []string{"bad-index", "dup-index", "wrong-model"} {
		t.Run(scenario, func(t *testing.T) {
			run := startFake(t, fakeOptions(scenario))
			_, err := run.Ready(readyCtx(t))
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("Ready error = %v, want ErrProtocol", err)
			}
			if stopErr := run.Stop(); !errors.Is(stopErr, ErrProtocol) {
				t.Fatalf("Stop error = %v, want the pairing violation again", stopErr)
			}
		})
	}
}

func TestReadyReportsFailedEventAtEachPhase(t *testing.T) {
	cases := []struct {
		phase Phase
		code  Code
	}{
		{PhaseValidate, CodeInvalidRequest},
		{PhasePull, CodeImagePullFailed},
		{PhaseStart, CodeContainerStartFailed},
		{PhaseHealth, CodeDeviceUnhealthy},
		{PhaseRuntime, CodeDockerUnavailable},
		{PhaseCleanup, CodeCleanupFailed},
	}
	for _, c := range cases {
		t.Run(string(c.phase), func(t *testing.T) {
			run := startFake(t, fakeOptions("fail", "FAKE_PHASE="+string(c.phase), "FAKE_CODE="+string(c.code)))
			_, err := run.Ready(readyCtx(t))
			var failed *FailedError
			if !errors.As(err, &failed) {
				t.Fatalf("Ready error = %v, want a *FailedError", err)
			}
			if failed.Code != c.code || failed.Phase != c.phase || failed.AfterReady {
				t.Fatalf("failure = %s/%s afterReady=%v, want %s/%s before ready",
					failed.Code, failed.Phase, failed.AfterReady, c.code, c.phase)
			}
			if failed.Message != "summary for "+string(c.code) || failed.RunID != "run1" {
				t.Fatalf("failure = %+v", failed.FailedEvent)
			}
			if len(failed.Devices) != 1 || failed.Devices[0].Model != "U7PRO" {
				t.Fatalf("failure devices = %+v", failed.Devices)
			}
			if c.code == CodeCleanupFailed {
				if failed.Cause != CodeDeviceUnhealthy || failed.CleanupComplete {
					t.Fatalf("cleanup failure = %+v, want cause device_unhealthy, incomplete", failed.FailedEvent)
				}
				if !strings.Contains(failed.Error(), "cleanup did not complete") {
					t.Fatalf("Error() = %q, want it to say cleanup did not complete", failed.Error())
				}
			}
			stopErr := run.Stop()
			if !errors.Is(stopErr, err) {
				t.Fatalf("Stop error = %v, want it to carry the Ready failure", stopErr)
			}
		})
	}
}

// A harness records RunID so its leak check can find the containers of a run
// that died before ready. The id comes from the started event and has to
// outlive every way the run can end without ready.
func TestRunIDSurvivesARunThatNeverBecomesReady(t *testing.T) {
	cases := []struct {
		name     string
		scenario string
		env      []string
		ready    bool // whether to wait in Ready before stopping
	}{
		{"failed in pull", "fail", []string{"FAKE_PHASE=pull", "FAKE_CODE=image_pull_failed"}, true},
		{"failed in start", "fail", []string{"FAKE_PHASE=start", "FAKE_CODE=container_start_failed"}, true},
		{"failed in health", "fail", []string{"FAKE_PHASE=health", "FAKE_CODE=device_unhealthy"}, true},
		{"failed in cleanup", "fail", []string{"FAKE_PHASE=cleanup", "FAKE_CODE=cleanup_failed"}, true},
		{"exited without a terminal event", "eof", nil, true},
		{"ready that does not pair", "wrong-model", nil, true},
		{"stopped while Ready waits", "hang", nil, true},
		{"stopped without calling Ready", "hang", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := startFake(t, fakeOptions(c.scenario, c.env...))
			if c.ready {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				if _, err := run.Ready(ctx); err == nil {
					t.Fatal("Ready succeeded, want the run to end or time out before ready")
				}
				if got := run.RunID(); got != "run1" {
					t.Fatalf("RunID after Ready failed = %q, want run1", got)
				}
			} else {
				// Wait for the fake's first stderr line, written once its
				// SIGTERM handler is in place, so the signal cannot kill it
				// before it says started. Nothing has asked the client to
				// wait for started; Stop alone has to drain it.
				waitForStderr(t, run, "fake herder: network")
			}
			_ = run.Stop()
			if got := run.RunID(); got != "run1" {
				t.Fatalf("RunID after Stop = %q, want run1", got)
			}
		})
	}
}

func waitForStderr(t *testing.T, run *Run, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(run.Stderr(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("stderr never said %q; got %q", want, run.Stderr())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUnknownFailureCodeIsStillAFailure(t *testing.T) {
	run := startFake(t, fakeOptions("fail", "FAKE_PHASE=start", "FAKE_CODE=gpu_on_fire"))
	_, err := run.Ready(readyCtx(t))
	var failed *FailedError
	if !errors.As(err, &failed) || failed.Code != "gpu_on_fire" {
		t.Fatalf("Ready error = %v, want a *FailedError with the unknown code", err)
	}
}

func TestUnknownEventFieldsAreIgnored(t *testing.T) {
	opts := fakeOptions("extra-fields")
	opts.Devices = []RequestDevice{{Model: "U7PRO"}}
	run := startFake(t, opts)
	devices, err := run.Ready(readyCtx(t))
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if len(devices) != 1 || devices[0].Name != "emu-u7pro-020000000000" {
		t.Fatalf("devices = %+v", devices)
	}
	if err := run.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestFailureAfterReadyClosesDone(t *testing.T) {
	run := startFake(t, fakeOptions("fail-after-ready"))
	if _, err := run.Ready(readyCtx(t)); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	select {
	case <-run.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Done never closed after the fleet failed")
	}
	var failed *FailedError
	if err := run.Err(); !errors.As(err, &failed) || !failed.AfterReady || failed.Code != CodeDeviceExited {
		t.Fatalf("Err = %v, want device_exited after ready", err)
	}
	if err := run.Stop(); !errors.As(err, &failed) {
		t.Fatalf("Stop = %v, want the failure", err)
	}
}

func TestStdoutClosingEarlyIsReported(t *testing.T) {
	run := startFake(t, fakeOptions("eof"))
	_, err := run.Ready(readyCtx(t))
	if !errors.Is(err, ErrNoTerminalEvent) {
		t.Fatalf("Ready error = %v, want ErrNoTerminalEvent", err)
	}
	if !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("Ready error = %q, want the exit status", err)
	}
	if !strings.Contains(run.Stderr(), "dying without a terminal event") {
		t.Fatalf("Stderr = %q, want the child's diagnostic", run.Stderr())
	}
	if err := run.Stop(); !errors.Is(err, ErrNoTerminalEvent) {
		t.Fatalf("Stop = %v, want ErrNoTerminalEvent", err)
	}
}

func TestContextCancelEndsTheWaitButNotTheHerder(t *testing.T) {
	run := startFake(t, fakeOptions("hang"))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	begun := time.Now()
	_, err := run.Ready(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ready error = %v, want the context's deadline", err)
	}
	if waited := time.Since(begun); waited > 3*time.Second {
		t.Fatalf("Ready took %s after the context expired", waited)
	}
	// The herder is still alive to handle SIGTERM: only a signalled fake
	// writes stopped, and a clean Stop needs that event.
	if err := run.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestReadyGivesUpWhenStartedNeverArrives(t *testing.T) {
	opts := fakeOptions("silent")
	opts.slack = 500 * time.Millisecond
	run := startFake(t, opts)
	_, err := run.Ready(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no started event") {
		t.Fatalf("Ready error = %v, want no started event within the slack", err)
	}
}

func TestStopKillsAHerderThatIgnoresSIGTERM(t *testing.T) {
	opts := fakeOptions("deaf")
	opts.StartupTimeout = time.Millisecond
	opts.slack = 500 * time.Millisecond
	run := startFake(t, opts)
	if _, err := run.Ready(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ready error = %v, want a timeout from a fake that never readies", err)
	}
	begun := time.Now()
	err := run.Stop()
	if err == nil || !strings.Contains(err.Error(), "device containers may remain") {
		t.Fatalf("Stop = %v, want a kill that warns about leaked containers", err)
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Fatalf("Stop took %s, want the stop timeout plus slack", took)
	}
	if got := run.RunID(); got != "run1" {
		t.Fatalf("RunID after a kill = %q, want run1 so a leak check can find the containers", got)
	}
}

func TestStopBoundsTheWaitForAnInheritedPipe(t *testing.T) {
	run := startFake(t, fakeOptions("linger"))
	if _, err := run.Ready(readyCtx(t)); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	begun := time.Now()
	err := run.Stop()
	if err == nil || !strings.Contains(err.Error(), "still open") {
		t.Fatalf("Stop = %v, want the open pipe reported", err)
	}
	if took := time.Since(begun); took > 3*time.Second {
		t.Fatalf("Stop took %s, want it bounded by the kill grace", took)
	}
}

func TestStopReportsStoppedWithNonZeroExit(t *testing.T) {
	run := startFake(t, fakeOptions("stopped-nonzero"))
	if _, err := run.Ready(readyCtx(t)); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if err := run.Stop(); err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("Stop = %v, want the exit status reported", err)
	}
}

func TestProtocolViolationsAreReported(t *testing.T) {
	cases := []struct {
		scenario string
		inReady  bool // whether Ready itself fails, or only Stop sees it
		want     string
	}{
		{"protocol2", true, "protocol 2"},
		{"garbage", false, "not a JSON event"},
		{"double-ready", false, "second ready"},
		{"stopped-then-failed", false, "second terminal"},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			run := startFake(t, fakeOptions(c.scenario))
			_, err := run.Ready(readyCtx(t))
			if c.inReady {
				if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("Ready error = %v, want ErrProtocol mentioning %q", err, c.want)
				}
			}
			stopErr := run.Stop()
			if !errors.Is(stopErr, ErrProtocol) || !strings.Contains(stopErr.Error(), c.want) {
				t.Fatalf("Stop = %v, want ErrProtocol mentioning %q", stopErr, c.want)
			}
		})
	}
}

func TestStderrIsCapturedAndForwardedLineByLine(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	opts := fakeOptions("ready")
	opts.SyntheticImage = "ghcr.io/example/emu:dev"
	opts.OnStderr = func(line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	}
	run := startFake(t, opts)
	if _, err := run.Ready(readyCtx(t)); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if err := run.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	want := `fake herder: network unifi-lab image "ghcr.io/example/emu:dev"`
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(lines, want) {
		t.Fatalf("forwarded lines = %q, want %q", lines, want)
	}
	if !strings.Contains(run.Stderr(), want+"\n") {
		t.Fatalf("Stderr = %q, want it to keep %q", run.Stderr(), want)
	}
}

func TestDefaultEnvDropsTheReaperSwitch(t *testing.T) {
	t.Setenv(fakeEnv, "env")
	t.Setenv(childDropEnv, "true")
	opts := fakeOptions("env")
	opts.Env = nil
	run := startFake(t, opts)
	if _, err := run.Ready(readyCtx(t)); err != nil {
		t.Fatalf("Ready: %v (the child saw %s)", err, childDropEnv)
	}
	if err := run.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestStartWithoutBinaryIsNotConfigured(t *testing.T) {
	opts := fakeOptions("ready")
	opts.Binary = ""
	if _, err := Start(opts); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Start error = %v, want ErrNotConfigured", err)
	}
}

func TestStartRejectsAnIncompleteRequest(t *testing.T) {
	for name, edit := range map[string]func(*Options){
		"network":    func(o *Options) { o.Network = "" },
		"inform url": func(o *Options) { o.InformURL = "" },
		"devices":    func(o *Options) { o.Devices = nil },
	} {
		t.Run(name, func(t *testing.T) {
			opts := fakeOptions("ready")
			edit(&opts)
			if _, err := Start(opts); err == nil || errors.Is(err, ErrNotConfigured) {
				t.Fatalf("Start error = %v, want a missing-option error", err)
			}
		})
	}
}

func TestStartReportsAMissingBinary(t *testing.T) {
	opts := fakeOptions("ready")
	opts.Binary = t.TempDir() + "/no-such-herder"
	if _, err := Start(opts); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Start error = %v, want a not-exist error", err)
	}
}

func TestArgsPassBothTimeoutsAndOmitAnEmptyImage(t *testing.T) {
	got := Options{Network: "n", InformURL: "u"}.args()
	want := []string{"--network", "n", "--inform-url", "u", "--devices", "-",
		"--startup-timeout", "5m0s", "--stop-timeout", "30s"}
	if !slices.Equal(got, want) {
		t.Fatalf("args = %q, want %q", got, want)
	}
	if got := (Options{}).StartupBudget(); got != DefaultStartupBudget {
		t.Fatalf("StartupBudget = %s, want %s", got, DefaultStartupBudget)
	}
}

func TestRequestEncodingOmitsFieldsTheHerderFillsIn(t *testing.T) {
	body, err := json.Marshal(Request{Version: RequestVersion, Devices: []RequestDevice{{Model: "U7PRO"}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"version":1,"devices":[{"model":"U7PRO"}]}`; string(body) != want {
		t.Fatalf("request = %s, want %s", body, want)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	tb := tailBuffer{limit: 8}
	for _, s := range []string{"aaaa", "bbbb", "cccc", "dddd", "eeee"} {
		tb.WriteString(s)
	}
	if got, want := tb.String(), "[earlier stderr dropped]\nddddeeee"; got != want {
		t.Fatalf("tail = %q, want %q", got, want)
	}
}
