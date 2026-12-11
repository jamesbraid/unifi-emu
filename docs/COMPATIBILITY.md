# Compatibility

Other projects build on two parts of unifi-emu. Go modules import the
`inform`, `discovery` and `catalog` packages. Test harnesses in ubitofu,
go-unifi and terraform-provider-unifi run `unifi-emu-herder` and read its
output, and Go harnesses can do that through the `herder` package. This page
says what those callers can rely on and what counts as breaking them.

## Module path

The module is `oddparts.dev/unifi-emu` from 0.7.0. Releases up to 0.6.2 were
published as `github.com/jamesbraid/unifi-emu`, and stay there. 0.6.2 marks
that path deprecated, so the go command points its importers here. 0.7.0
changes no package's API, so moving is a matter of changing import paths.

The herder is a module of its own, `oddparts.dev/unifi-emu/cmd/unifi-emu-herder`,
so importing the library no longer pulls the Docker client and Testcontainers
into your module graph. It is versioned in step with the library: herder
vX.Y.Z requires unifi-emu vX.Y.Z, and
`go install oddparts.dev/unifi-emu/cmd/unifi-emu-herder@vX.Y.Z` works as
before. Its go.mod is not an API.

## Versioning

Releases are pre-1.0 semver.

| Change | Bump |
|---|---|
| Breaks a caller of a surface below | minor: 0.6.x to 0.7.0 |
| Anything else, including new features | patch: 0.6.0 to 0.6.1 |

The release notes name every breaking change and what a caller must do about
it. After 1.0, a breaking change is a major bump.

Not covered: the root `emu` package, the `informtest` package (see below), the
`unifi-emu` CLI and its `SIM_*` variables, everything under `internal/`, and
stderr. They change when the
controller does. The root package's `ModelProfile`, `Profile` and `Models`
are deprecated aliases for the `catalog` ones and are kept working, but only
the `catalog` names carry the promise below.

## The `catalog` package

The model catalogue: one `ModelProfile` per model the emulator can pretend to
be. disunified reads it.

Stable: every exported identifier, with its signature. That covers
`ModelProfile` and its fields, including their JSON tags, `Catalog` and its
methods, `Profile`, `Models`, `Default` and `Load`. `Load` accepts the
`model_profiles.json` format `cmd/modelgen` writes, and ignores fields it does
not know.

The catalogue's contents are data, not API. They follow real hardware and the
controller's hardware database, so in a patch release:

- New models appear.
- A profile is corrected: its display name, firmware version, ports, media,
  PoE, radios, outlets, power supplies or capability bitmaps.

Code that needs a fixed shape for a model should pin the unifi-emu version, or
`Load` a copy of the catalogue it controls.

Breaking:

- Removing or renaming an exported identifier, or changing a signature, a
  field's type or a JSON tag.
- Removing a model or changing its model code. The herder refuses a model the
  catalogue does not have, so this breaks its callers too.
- `Load` rejecting a catalogue the previous release's `cmd/modelgen` wrote.

Not breaking:

- New exported identifiers and struct fields. Use keyed struct literals.
- New models, and corrections to existing profiles.

A catalogue passed to `Load` only answers lookups. The emulator's devices are
always built from the embedded catalogue.

### `catalog/capbits`

One constant per named bit of each capability bitmap, generated from
`catalog/capability_bits.json`, which is read out of the controller's
application jar. Use them instead of copying values by hand.

Stable: every constant's name and value. When a regenerated
`capability_bits.json` stops listing a bit, its constant stays with its old
value and a `Deprecated:` note. The generator keeps a ledger of every constant
it has published, `catalog/capbits/history.json`, so a dropped name is never
deleted by accident.

Breaking:

- Changing a published constant's value. The generator refuses to do it
  unless the constant's entry is deleted from the ledger by hand, and the
  change ships in a minor release. Ubiquiti has moved a bit before: fw3_caps
  `MULTICAST_INSPECT` went from 32 to 128 after controller 10.5.67.
- Removing a constant.

Not breaking:

- New constants, as the jar names new bits.
- A deprecation, and changes to doc comments, including provenance grades.
- `ControllerVersion`, which names the controller the vocabulary was read
  from and changes with every regeneration.

## The `inform` and `discovery` packages

Stable: every exported identifier in both packages, with its signature. That
covers functions, methods, types, struct fields and constants, including their
values. unifi-ghost depends on `DefaultKey`, `ParseKey`, `Packet`,
`Packet.Encode`, `Packet.EncodeGCM` and `Decode`.

The wire format is stable too. `Packet.Encode`, `Packet.EncodeGCM` and `Decode`
produce and accept the inform packet described in
[the protocol spec](PROTOCOL.md). `discovery.Parse` and
`Announcement.Marshal` do the same for the L2 discovery packet.

A bridge for real hardware can drive `inform.Session` instead of forking it,
through `NewSessionWith`, `SessionOptions`, `SessionState`, `PayloadProvider`,
`PayloadFunc`, `Session.State`, `Session.Pending`, `Session.MarkApplied` and
`Session.LastPayload`. Beyond their signatures, these behaviours are stable:

- `SessionState`'s JSON tags are an on-disk format. A state file written by
  one release loads in the next. New fields may appear, with `omitempty`.
- `PayloadProvider.Fill` is called once per inform, under the session lock,
  after the Descriptor's payload and the setstate echo are in the map. The
  session then writes the lifecycle keys `inform_url`, `cfgversion`,
  `x_authkey`, `default`, `_default_key` and `state`, and the notification
  keys when a command answer is due. That list only shrinks.
- `OnChange` is called only when the state changed, never with the session
  lock held, never concurrently with itself, and never with an older state
  than the call before.
- Deferred cfgversion is off unless `DeferCfgVersion` is set, and
  `NewSession` behaves as `NewSessionWith` with zero options.
- Every `Session` method is safe for concurrent use.

Breaking:

- Removing or renaming an exported identifier.
- Changing a signature, a field's type, or a constant's value.
- Changing the bytes `Encode` writes or the packets `Decode` accepts for the
  same input.

Not breaking:

- New exported identifiers, methods and struct fields. Use keyed struct
  literals, or a new field breaks your build.
- The contents of the inform payload a `Session` builds and the commands it
  answers. They follow what real devices send and grow in patch releases.

## The `informtest` package

`oddparts.dev/unifi-emu/informtest` is a fake controller for testing
inform clients in-process. It imports only `inform` and the standard library.

It is **not** a stable surface yet. Any release may rename, remove or change
its identifiers and behaviour, and the release notes will say so. Three
reasons:

- It is new, and has one caller, this repo's own loop tests. Its shape should
  settle once a second project, such as disunified's replay tests, has used
  it.
- What it models comes from a few captures. The `Forget` presets in particular
  will be corrected as more controller versions are observed, and a test
  pinned to today's behaviour should break when that happens.
- A change costs a caller a test fix, not a broken build of shipped code.

The parts that track the protocol follow `inform`'s rules anyway: it decodes
whatever `inform.Decode` accepts, and it encrypts replies with
`Packet.Encode` and `Packet.EncodeGCM`.

## The `herder` package

`oddparts.dev/unifi-emu/herder` holds the protocol's wire types and a
client that runs the herder process. The herder itself encodes its events with
these types, so the package and the process cannot drift apart. It imports only
the standard library.

Stable: every exported identifier, with its signature, under the same rules as
`inform` above. That covers `ProtocolVersion`, `RequestVersion`, `Phase`,
`Code` and their constants, `Codes`, the `Code` methods, the event, device and
request structs, `FailedError`, the `Err*` sentinels, `Options`, `Start`, `Run`
and its methods, and the timeout constants.

The client's behaviour is stable too:

- `Start` runs `Options.Binary` with the request on stdin and closes stdin. It
  passes `--startup-timeout` and `--stop-timeout` every time, so the client and
  the herder share a clock. It never ties the process to a context.
- With `Options.Env` nil, the child gets this process's environment minus
  `TESTCONTAINERS_RYUK_DISABLED`.
- `Run.Ready` returns the ready devices in request order and checks each one
  against its request entry by index.
- Every client-side wait is the herder's own timeout plus `Slack`.
- `Run.Stop` sends SIGTERM, waits for the terminal event and reaps the process,
  within the stop timeout plus `Slack`. Only then does it kill.
- `Run.RunID` returns the `started` event's id from the moment it arrives,
  including after `Ready` fails, after `Stop` and after a kill.
- `Run.Saved` returns the `stopped` event's `devices`, and nil when the run
  did not end in `stopped` or no device saved a state.
- Unknown event fields are ignored, an unknown failure code is a
  `*FailedError`, and stderr is never parsed.

Not breaking: new exported identifiers, new `Options` fields whose zero value
keeps the old behaviour, error text, and new codes and event fields as allowed
for the protocol below. Adding a code here is how the herder starts reporting
it.

## Checked on every pull request

The `apidiff` workflow (`.github/workflows/apidiff.yaml`) runs x/exp's
`apidiff` on every pull request. For each stable Go package (`inform`,
`discovery`, `catalog`, `catalog/capbits` and `herder`) it compares the
exported API at the pull request's head with the point where it branched from
its base. A package the base does not have yet is skipped. Any incompatible
change fails the job, and the log names the package and the identifier, for
example:

```
inform:
- ParseKey: removed
```

The job also fails if `apidiff` cannot load a package, so a Go upgrade that
outruns the pinned `apidiff` shows up as a red check instead of a silent pass.
Bump the pin in the workflow when that happens.

To make an intended break, add the `breaking-change` label to the pull request.
That skips the job. The next release is then a minor bump, and its notes must
name the break.

`apidiff` sees types, not behaviour. It cannot tell that the bytes `Encode`
writes or the packets `Decode` accepts have changed; only the package tests
guard the wire format.

## The herder protocol

The herder is consumed as a process. The `herder` package is one way to drive
it; the protocol below is the contract either way. Its protocol version is 1.
Every stdout event carries `"protocol": 1`.

### Stable

Command line:

- Flags `--network`, `--inform-url`, `--devices`, `--runtime-config`,
  `--synthetic-image`, `--startup-timeout` (default `5m`), `--stop-timeout`
  (default `30s`) and `--version`, with their current meanings.
- `UNIFI_EMU_RUNTIME_CONFIG` and `/etc/unifi-emu-herder/runtimes.json` as the
  runtime-config fallbacks, in that order.
- A release herder `vX.Y.Z` runs the synthetic image from the same release
  unless `--synthetic-image` says otherwise: `ghcr.io/oddparts/unifi-emu:X.Y.Z`
  from 0.7.0, and `ghcr.io/jamesbraid/unifi-emu:X.Y.Z` for 0.6.x and earlier.

The `--devices` request is one JSON document:

```json
{"version": 1, "devices": [{"model": "U7PRO", "mac": "", "serial": "", "name": ""}]}
```

Only `model` is required. Unknown fields, a second document, any `version`
other than 1 and an empty device list are rejected. The herder validates and
fills in the rest:

- `model` is printable ASCII and must have a synthetic profile.
- `mac` is a 6-byte, locally administered, unicast address. It comes back
  lowercase and colon-separated. A missing one is generated with the same
  properties.
- `serial` is 1 to 12 printable ASCII bytes. A missing one is the MAC in
  uppercase hex with no separators.
- `name` is a lowercase RFC 1123 label of at most 63 bytes. A missing one is
  `emu-<model>-<mac hex>`, with the model lowercased and reduced to a label.
- MACs, serials and names are unique within a request.
- `state` is optional: a saved `inform.SessionState` as a JSON object, which
  the device resumes from. It requires a non-empty `mac`. Its format is
  `SessionState`'s JSON tags, under the `inform` rules above; fields the
  herder does not know are dropped, not passed to the device. This is a new
  optional field: a herder from before it rejects a request that sends it,
  so a caller that sends it needs a herder that knows it.

`--inform-url` must be exactly `http://<IPv4>:<port>/inform`, with a canonical,
non-loopback IPv4 literal.

Stdout carries one JSON event per line and nothing else:

| Event | Fields |
|---|---|
| `started` | `run_id` |
| `ready` | `run_id`, `devices`: `index`, `model`, `mac`, `serial`, `name`, `ip` |
| `failed` | `run_id`, `phase`, `code`, `cause` (only with `cleanup_failed`), `message`, `cleanup_complete`, `devices`: the same minus `ip` |
| `stopped` | `run_id`, `reason`: `signal` or `canceled`, `devices` (only when a device saved a state): the `failed` fields plus `state` |

`started` comes first, exactly once. `ready` comes at most once. The run ends
with exactly one `failed` or `stopped`. `devices` are in request order, and
`index` is the position in the request. Every field in the table is always
present except `cause` and the `stopped` event's `devices`; a `failed` event
with no particular devices carries an empty `devices` list. `cleanup_complete`
is false exactly when `code` is `cleanup_failed`.

A `stopped` event's `devices` lists each device whose runtime saved a state,
with that state as an `inform.SessionState` object, ready to send back as the
device's request `state`. The herder stops each container before removing it
and reads the state file the device wrote under `UNIFI_EMU_STATE_DIR`, a
variable it sets on every device container. The synthetic image always writes
one for a device the controller changed or that was started from a state; an
opaque runtime that ignores the variable is never listed. A `failed` run lists
no states. Herders before this field never send it.

Failure codes, the phases each may appear in, and their exit statuses are
fixed by the matrix in [`herder/protocol.go`](../herder/protocol.go). Match on
`code`. `message` is a fixed summary per code with no run detail in it.

Exit statuses:

- 0: a stop signal was handled and cleanup succeeded, or `--version` printed
  the version.
- 1: a failure after the command line was accepted. The run normally ends with
  a `failed` event. If stdout is broken or the herder cannot start, there is
  no event, only a diagnostic on stderr.
- 2: the command line was wrong. Nothing was written to stdout.

JSON Schemas (draft 2020-12) in [`herder/schema/`](../herder/schema) state the
request and the four events in machine-readable form, for harnesses that
cannot import the `herder` package. They are part of this contract and change
under the same rules: the request schema rejects unknown fields as the herder
does, and the event schemas accept them, because fields are added within a
version. `failed.schema.json` holds the phases each known code may appear in
and the `cleanup_complete` rule. It accepts any other lowercase snake_case
code in any phase, because a new code is not breaking, so an older copy keeps
validating a newer herder's events. Treat a code you don't know as a failure.

### Breaking

- Removing or renaming a flag, or changing a flag's meaning or default.
- Changing which image a release herder runs by default. 0.7.0 moved it from
  `ghcr.io/jamesbraid/unifi-emu` to `ghcr.io/oddparts/unifi-emu`.
- Rejecting a request, inform URL or model that the previous release accepted.
  The 12-byte serial cap in 0.6.0 was this kind of change.
- Removing a model from the synthetic profiles.
- Changing how a missing MAC, serial or name is derived. 0.6.0 dropped the
  `EMU` prefix from derived serials.
- Removing an event field, changing its type or meaning, or emitting a new
  event type.
- Reporting an existing failure under a different code, moving a code to a new
  phase, or changing an exit status.
- Raising the minimum Docker API version, currently 1.44.
- A new protocol or request `version`. The herder speaks only one of each.

### Not breaking

- New flags with defaults that keep the old behaviour.
- New optional request fields. An older herder rejects them, so callers that
  send them need the newer herder.
- Accepting input that used to be rejected.
- New fields on existing events. Ignore fields you don't know.
- A new failure code for a failure that had no code before. Treat a code you
  don't know as a failure.
- Rewording a `message`.
- Anything on stderr, including device logs.

Nothing compares the herder protocol with the last release automatically. The
tests in `cmd/unifi-emu-herder` and its `internal/herder` pin the event shapes,
the code/phase/exit matrix, the request rules and the flag defaults, and the tests
in `herder` pin the client against a scripted stand-in herder, and the schemas
against the Go types, the code matrix and their examples. A change that
needs one of those tests rewritten is a candidate for a minor bump.
