package herder

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The JSON Schemas under schema/ are written by hand for callers that cannot
// import this package. These tests keep them in step with the Go types: the
// field sets, required fields, constants and code matrix must match, every
// example must pass, and what the Go types encode must pass too. Validation
// itself is the library's; only the drift checks are ours.

var schemaNames = []string{"request", "started", "ready", "failed", "stopped"}

func schemaPath(name string) string { return filepath.Join("schema", name+".schema.json") }

// compileSchema compiles one schema as draft 2020-12, with format asserted
// so the ipv4 format is checked as well as its pattern.
func compileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	s, err := c.Compile(schemaPath(name))
	if err != nil {
		t.Fatalf("compile the %s schema: %v", name, err)
	}
	return s
}

func validateJSON(t *testing.T, s *jsonschema.Schema, body []byte) error {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return s.Validate(doc)
}

// rawSchema is a schema as plain JSON, for the drift checks that read it.
func rawSchema(t *testing.T, name string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(schemaPath(name))
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatalf("decode the %s schema: %v", name, err)
	}
	return root
}

// TestSchemaExamplesValidate checks every example against the schema its file
// name starts with, then decodes it into the Go type and checks the type's own
// encoding of it against the schema as well.
func TestSchemaExamplesValidate(t *testing.T) {
	targets := map[string]func() any{
		"request": func() any { return new(Request) },
		"started": func() any { return new(StartedEvent) },
		"ready":   func() any { return new(ReadyEvent) },
		"failed":  func() any { return new(FailedEvent) },
		"stopped": func() any { return new(StoppedEvent) },
	}
	paths, err := filepath.Glob(filepath.Join("schema", "examples", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, path := range paths {
		base := filepath.Base(path)
		name, _, _ := strings.Cut(strings.TrimSuffix(base, ".json"), "-")
		t.Run(base, func(t *testing.T) {
			newTarget, ok := targets[name]
			if !ok {
				t.Fatalf("example %s names no schema; start its file name with one of %v", base, schemaNames)
			}
			seen[name] = true
			schema := compileSchema(t, name)
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateJSON(t, schema, body); err != nil {
				t.Fatalf("example fails the schema: %v", err)
			}
			// The examples use no fields beyond the Go types', so a strict
			// decode also catches an example that drifted from them.
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			v := newTarget()
			if err := dec.Decode(v); err != nil {
				t.Fatalf("example does not decode into %T: %v", v, err)
			}
			encoded, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateJSON(t, schema, encoded); err != nil {
				t.Fatalf("%T encodes %s, which fails the schema: %v", v, encoded, err)
			}
		})
	}
	for _, name := range schemaNames {
		if !seen[name] {
			t.Errorf("no example for the %s schema", name)
		}
	}
}

func TestSchemasAcceptAndRejectByTheProtocolRules(t *testing.T) {
	const (
		dev      = `{"index":0,"model":"U7PRO","mac":"02:aa:bb:cc:dd:ee","serial":"AP0001","name":"ap"}`
		readyDev = `{"index":0,"model":"U7PRO","mac":"02:aa:bb:cc:dd:ee","serial":"AP0001","name":"ap","ip":"172.28.0.4"}`
	)
	failed := func(fields string) string {
		return `{"protocol":1,"event":"failed","run_id":"r","message":"m","devices":[],` + fields + `}`
	}
	cases := []struct {
		schema, doc string
		valid       bool
	}{
		{"request", `{"version":1,"devices":[{"model":"U7PRO","mac":"","serial":"","name":""}]}`, true},
		{"request", `{"version":2,"devices":[{"model":"U7PRO"}]}`, false},
		{"request", `{"version":1,"devices":[]}`, false},
		{"request", `{"version":1}`, false},
		{"request", `{"version":1,"devices":[{"mac":"02:aa:bb:cc:dd:ee"}]}`, false},
		{"request", `{"version":1,"devices":[{"model":""}]}`, false},
		{"request", `{"version":1,"devices":[{"model":"U7PRO"}],"extra":true}`, false},
		{"request", `{"version":1,"devices":[{"model":"U7PRO","ip":"172.28.0.9"}]}`, false},
		{"request", `{"version":1,"devices":[{"model":"U7PRO","serial":"ABCDEFGHIJKLM"}]}`, false},
		{"request", `{"version":1,"devices":[{"model":"U7PRO","name":"Not-A-Label"}]}`, false},
		{"request", `{"version":1,"devices":[{"model":"U7PRO","mac":"02:aa:bb:cc:dd:ee","state":{"authkey":"k"}}]}`, true},
		{"request", `{"version":1,"devices":[{"model":"U7PRO","state":{"authkey":"k"}}]}`, false},
		{"request", `{"version":1,"devices":[{"model":"U7PRO","mac":"02:aa:bb:cc:dd:ee","state":"k"}]}`, false},

		{"started", `{"protocol":1,"event":"started","run_id":"r","herder_version":"9.9.9"}`, true},
		{"started", `{"protocol":2,"event":"started","run_id":"r"}`, false},
		{"started", `{"protocol":1,"event":"ready","run_id":"r"}`, false},
		{"started", `{"protocol":1,"event":"started"}`, false},
		{"started", `{"protocol":1,"event":"started","run_id":""}`, false},

		{"ready", `{"protocol":1,"event":"ready","run_id":"r","devices":[` + readyDev + `],"hint":{}}`, true},
		{"ready", `{"protocol":1,"event":"ready","run_id":"r","devices":[]}`, false},
		{"ready", `{"protocol":1,"event":"ready","run_id":"r","devices":[` + dev + `]}`, false},
		{"ready", `{"protocol":1,"event":"ready","run_id":"r","devices":[` +
			strings.Replace(readyDev, "02:aa", "00:aa", 1) + `]}`, false},
		{"ready", `{"protocol":1,"event":"ready","run_id":"r","devices":[` +
			strings.Replace(readyDev, "172.28.0.4", "172.28.0.256", 1) + `]}`, false},
		{"ready", `{"protocol":1,"event":"ready","run_id":"r","devices":[` +
			strings.Replace(readyDev, `"index":0`, `"index":-1`, 1) + `]}`, false},

		{"failed", failed(`"phase":"start","code":"container_start_failed","cleanup_complete":true,"took":"1s"`), true},
		{"failed", failed(`"phase":"cleanup","code":"cleanup_failed","cleanup_complete":false`), true},
		{"failed", failed(`"phase":"cleanup","code":"cleanup_failed","cause":"image_pull_failed","cleanup_complete":false`), true},
		{"failed", failed(`"phase":"cleanup","code":"cleanup_failed","cause":"gpu_on_fire","cleanup_complete":false`), true},
		{"failed", failed(`"phase":"cleanup","code":"cleanup_failed","cleanup_complete":true`), false},
		{"failed", failed(`"phase":"pull","code":"image_pull_failed","cleanup_complete":false`), false},
		{"failed", failed(`"phase":"pull","code":"image_pull_failed","cause":"device_exited","cleanup_complete":true`), false},
		{"failed", failed(`"phase":"pull","code":"image_pull_failed"`), false},
		{"failed", failed(`"phase":"start","code":"image_pull_failed","cleanup_complete":true`), false},
		{"failed", failed(`"phase":"boot","code":"device_exited","cleanup_complete":true`), false},
		// A code this release does not define is still a well-formed failure.
		{"failed", failed(`"phase":"start","code":"gpu_on_fire","cleanup_complete":true`), true},
		{"failed", failed(`"phase":"runtime","code":"gpu_on_fire","cleanup_complete":true`), true},
		{"failed", failed(`"phase":"start","code":"","cleanup_complete":true`), false},
		{"failed", failed(`"phase":"start","code":"GPU on fire","cleanup_complete":true`), false},
		{"failed", `{"protocol":1,"event":"failed","run_id":"r","phase":"pull","code":"image_pull_failed",` +
			`"message":"m","cleanup_complete":true}`, false},
		{"failed", `{"protocol":1,"event":"failed","run_id":"r","phase":"pull","code":"image_pull_failed",` +
			`"message":"m","cleanup_complete":true,"devices":null}`, false},

		{"stopped", `{"protocol":1,"event":"stopped","run_id":"r","reason":"canceled","took":"2s"}`, true},
		{"stopped", `{"protocol":1,"event":"stopped","run_id":"r","reason":"timeout"}`, false},
		{"stopped", `{"protocol":1,"event":"stopped","run_id":"r"}`, false},
		{"stopped", `{"protocol":1,"event":"stopped","run_id":"r","reason":"signal","devices":[]}`, true},
		{"stopped", `{"protocol":1,"event":"stopped","run_id":"r","reason":"signal","devices":[` +
			strings.Replace(dev, "}", `,"state":{"authkey":"k"}}`, 1) + `]}`, true},
		{"stopped", `{"protocol":1,"event":"stopped","run_id":"r","reason":"signal","devices":[` + dev + `]}`, false},
		{"stopped", `{"protocol":1,"event":"stopped","run_id":"r","reason":"signal","devices":[` +
			strings.Replace(dev, "}", `,"state":"k"}`, 1) + `]}`, false},
	}
	schemas := map[string]*jsonschema.Schema{}
	for _, name := range schemaNames {
		schemas[name] = compileSchema(t, name)
	}
	for _, c := range cases {
		err := validateJSON(t, schemas[c.schema], []byte(c.doc))
		if c.valid && err != nil {
			t.Errorf("%s schema rejects %s: %v", c.schema, c.doc, err)
		}
		if !c.valid && err == nil {
			t.Errorf("%s schema accepts %s", c.schema, c.doc)
		}
	}
}

// TestFailedSchemaMatchesTheCodeMatrix encodes a failed event for every code
// in every phase and checks the schema accepts exactly the pairs the matrix
// allows.
func TestFailedSchemaMatchesTheCodeMatrix(t *testing.T) {
	schema := compileSchema(t, "failed")
	for _, code := range Codes() {
		for _, phase := range matrixPhases() {
			ev := FailedEvent{Protocol: ProtocolVersion, Event: EventFailed, RunID: "r", Phase: phase, Code: code,
				Message: code.Message(), CleanupComplete: code != CodeCleanupFailed, Devices: []Identity{}}
			if code == CodeCleanupFailed {
				ev.Cause = CodeDeviceExited
			}
			body, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			err = validateJSON(t, schema, body)
			if allowed := code.AllowsPhase(phase); allowed != (err == nil) {
				t.Errorf("code %s in phase %s: matrix allows=%v, schema says %v", code, phase, allowed, err)
			}
		}
	}

	// Every rule names a code the package defines, and every code has a rule:
	// a new code without one would pass in any phase.
	var ruled []string
	for _, rule := range rawSchema(t, "failed")["$defs"].(map[string]any)["phases"].(map[string]any)["allOf"].([]any) {
		code := rule.(map[string]any)["if"].(map[string]any)["properties"].(map[string]any)["code"].(map[string]any)["const"]
		ruled = append(ruled, code.(string))
	}
	if want := codeStrings(Codes()); !sameStrings(ruled, want) {
		t.Errorf("failed: phase rules cover %v, Codes() is %v", ruled, want)
	}
}

// TestSchemasMatchTheGoTypes compares each schema object with the struct it
// describes: the same JSON field names, and required exactly where the Go
// field has no omitempty.
func TestSchemasMatchTheGoTypes(t *testing.T) {
	cases := []struct {
		schema, def string // def is a $defs entry, or "" for the root
		typ         any
	}{
		{"request", "", Request{}},
		{"request", "device", RequestDevice{}},
		{"started", "", StartedEvent{}},
		{"ready", "", ReadyEvent{}},
		{"ready", "device", ReadyDevice{}},
		{"failed", "", FailedEvent{}},
		{"failed", "device", Identity{}},
		{"stopped", "", StoppedEvent{}},
		{"stopped", "device", StoppedDevice{}},
	}
	for _, c := range cases {
		obj := rawSchema(t, c.schema)
		if c.def != "" {
			obj = obj["$defs"].(map[string]any)[c.def].(map[string]any)
		}
		var props, required []string
		for k := range obj["properties"].(map[string]any) {
			props = append(props, k)
		}
		for _, r := range obj["required"].([]any) {
			required = append(required, r.(string))
		}
		fields, wantRequired := jsonFields(reflect.TypeOf(c.typ))
		where := c.schema + " " + cmp.Or(c.def, "root")
		if !sameStrings(props, fields) {
			t.Errorf("%s: schema properties %v, %T has %v", where, props, c.typ, fields)
		}
		if !sameStrings(required, wantRequired) {
			t.Errorf("%s: schema requires %v, %T has no omitempty on %v", where, required, c.typ, wantRequired)
		}
	}
}

func TestSchemaConstantsMatchTheGoConstants(t *testing.T) {
	for name, event := range map[string]string{
		"started": EventStarted, "ready": EventReady, "failed": EventFailed, "stopped": EventStopped,
	} {
		root := rawSchema(t, name)
		props := root["properties"].(map[string]any)
		if got := props["protocol"].(map[string]any)["const"]; got != float64(ProtocolVersion) {
			t.Errorf("%s: protocol const %v, ProtocolVersion %d", name, got, ProtocolVersion)
		}
		if got := props["event"].(map[string]any)["const"]; got != event {
			t.Errorf("%s: event const %v, want %s", name, got, event)
		}
		if root["additionalProperties"] != nil {
			t.Errorf("%s: events must allow unknown fields; drop additionalProperties", name)
		}
	}

	req := rawSchema(t, "request")
	if got := req["properties"].(map[string]any)["version"].(map[string]any)["const"]; got != float64(RequestVersion) {
		t.Errorf("request: version const %v, RequestVersion %d", got, RequestVersion)
	}
	if req["additionalProperties"] != false {
		t.Error("request: the herder rejects unknown fields, so the schema must too")
	}

	defs := rawSchema(t, "failed")["$defs"].(map[string]any)
	if got, want := enumStrings(defs["phase"]), matrixPhases(); !sameStrings(got, phaseStrings(want)) {
		t.Errorf("failed: phase enum %v, the matrix uses %v", got, want)
	}
	stopped := rawSchema(t, "stopped")["properties"].(map[string]any)
	if got := enumStrings(stopped["reason"]); !sameStrings(got, []string{StopReasonSignal, StopReasonCanceled}) {
		t.Errorf("stopped: reason enum %v", got)
	}
}

// jsonFields lists a struct's JSON field names, flattening embedded structs
// the way encoding/json does, and which of them carry no omitempty.
func jsonFields(typ reflect.Type) (fields, required []string) {
	for f := range typ.Fields() {
		tag, ok := f.Tag.Lookup("json")
		if f.Anonymous && !ok {
			fs, rs := jsonFields(f.Type)
			fields, required = append(fields, fs...), append(required, rs...)
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" || !f.IsExported() {
			continue
		}
		fields = append(fields, name)
		if !slices.Contains(strings.Split(opts, ","), "omitempty") {
			required = append(required, name)
		}
	}
	return fields, required
}

// matrixPhases is every phase the code matrix uses, in the order the Phase
// constants are declared.
func matrixPhases() []Phase {
	all := []Phase{PhaseValidate, PhasePull, PhaseStart, PhaseHealth, PhaseRuntime, PhaseCleanup}
	var out []Phase
	for _, p := range all {
		for _, spec := range codeMatrix {
			if slices.Contains(spec.phases, p) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func enumStrings(def any) []string {
	var out []string
	for _, v := range def.(map[string]any)["enum"].([]any) {
		out = append(out, v.(string))
	}
	return out
}

func codeStrings(codes []Code) []string {
	out := make([]string, len(codes))
	for i, c := range codes {
		out[i] = string(c)
	}
	return out
}

func phaseStrings(phases []Phase) []string {
	out := make([]string, len(phases))
	for i, p := range phases {
		out[i] = string(p)
	}
	return out
}

func sameStrings(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}
