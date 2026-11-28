# Compatibility

Other projects build on two parts of unifi-emu. Go modules import the `inform`
and `discovery` packages. Test harnesses in ubitofu, go-unifi and
terraform-provider-unifi run `unifi-emu-herder` and read its output. This page
says what those callers can rely on and what counts as breaking them.

## Versioning

Releases are pre-1.0 semver.

| Change | Bump |
|---|---|
| Breaks a caller of a surface below | minor: 0.6.x to 0.7.0 |
| Anything else, including new features | patch: 0.6.0 to 0.6.1 |

The release notes name every breaking change and what a caller must do about
it. After 1.0, a breaking change is a major bump.

Not covered: the root `emu` package, the `unifi-emu` CLI and its `SIM_*`
variables, everything under `internal/`, and stderr. They change when the
controller does.

## The `inform` and `discovery` packages

Stable: every exported identifier in both packages, with its signature. That
covers functions, methods, types, struct fields and constants, including their
values. unifi-ghost depends on `DefaultKey`, `ParseKey`, `Packet`,
`Packet.Encode`, `Packet.EncodeGCM` and `Decode`.

The wire format is stable too. `Packet.Encode`, `Packet.EncodeGCM` and `Decode`
produce and accept the inform packet described in
[the protocol spec](PROTOCOL.md). `discovery.Parse` and
`Announcement.Marshal` do the same for the L2 discovery packet.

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

## The herder protocol

The herder is consumed as a process, not a Go API. Its protocol version is 1.
Every stdout event carries `"protocol": 1`.

### Stable

Command line:

- Flags `--network`, `--inform-url`, `--devices`, `--runtime-config`,
  `--synthetic-image`, `--startup-timeout` (default `5m`), `--stop-timeout`
  (default `30s`) and `--version`, with their current meanings.
- `UNIFI_EMU_RUNTIME_CONFIG` and `/etc/unifi-emu-herder/runtimes.json` as the
  runtime-config fallbacks, in that order.
- A release herder `vX.Y.Z` runs `ghcr.io/jamesbraid/unifi-emu:X.Y.Z` unless
  `--synthetic-image` says otherwise.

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

`--inform-url` must be exactly `http://<IPv4>:<port>/inform`, with a canonical,
non-loopback IPv4 literal.

Stdout carries one JSON event per line and nothing else:

| Event | Fields |
|---|---|
| `started` | `run_id` |
| `ready` | `run_id`, `devices`: `index`, `model`, `mac`, `serial`, `name`, `ip` |
| `failed` | `run_id`, `phase`, `code`, `cause` (only with `cleanup_failed`), `message`, `cleanup_complete`, `devices`: the same minus `ip` |
| `stopped` | `run_id`, `reason`: `signal` or `canceled` |

`started` comes first, exactly once. `ready` comes at most once. The run ends
with exactly one `failed` or `stopped`. `devices` are in request order, and
`index` is the position in the request.

Failure codes, the phases each may appear in, and their exit statuses are
fixed by the matrix in
[`internal/herder/protocol.go`](../internal/herder/protocol.go). Match on
`code`. `message` is a fixed summary per code with no run detail in it.

Exit statuses:

- 0: a stop signal was handled and cleanup succeeded, or `--version` printed
  the version.
- 1: a failure after the command line was accepted. The run normally ends with
  a `failed` event. If stdout is broken or the herder cannot start, there is
  no event, only a diagnostic on stderr.
- 2: the command line was wrong. Nothing was written to stdout.

### Breaking

- Removing or renaming a flag, or changing a flag's meaning or default.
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

Nothing compares either surface with the last release automatically. The
tests in `internal/herder` and `cmd/unifi-emu-herder` pin the event shapes, the
code/phase/exit matrix, the request rules and the flag defaults. A change that
needs one of those tests rewritten is a candidate for a minor bump.
