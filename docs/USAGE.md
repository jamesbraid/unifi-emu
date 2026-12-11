# Usage guide

How to configure a fleet, have it adopt itself, run it as a CI service, and run
the integration suite. For what unifi-emu is and why, see the
[README](../README.md).

## Installing

unifi-emu moved from `github.com/jamesbraid/unifi-emu` in 0.7.0. Releases
up to 0.6.2 stay published under that path and `ghcr.io/jamesbraid/unifi-emu`.

The image is on GHCR — multi-arch (`linux/amd64`, `linux/arm64`), scratch, and
anonymously pullable. The module is on the Go proxy. Image tags drop the `v` that
module tags carry.

```sh
docker pull ghcr.io/oddparts/unifi-emu:latest
go get oddparts.dev/unifi-emu@latest
go install oddparts.dev/unifi-emu/cmd/unifi-emu-herder@latest
```

In GitHub Actions, install the herder with the bundled action. It needs no Go
toolchain and checksums the release archive before unpacking it. Pin it to a
release tag:

```yaml
- uses: oddparts/unifi-emu/.github/actions/install-herder@v0.7.0
```

The herder runs the image built from its own release tag, so the herder and the
devices it starts come from one commit. A `go install ...@vX.Y.Z` binary reads
that tag from the version the Go command records. A build from a working tree has
no tag and asks for `--synthetic-image`.

### How the herder finds Docker

The herder talks to the daemon `docker` itself would use, in the CLI's order:

1. `DOCKER_HOST`, if set.
2. The context named by `DOCKER_CONTEXT`.
3. `currentContext` in `$DOCKER_CONFIG/config.json`, or `~/.docker/config.json`.
4. Testcontainers' own discovery: `/var/run/docker.sock`, then the rootless socket.

So colima and Docker Desktop, which install a context instead of
`/var/run/docker.sock`, need no extra setup. When the daemon runs in a VM, the
host-side socket path does not exist inside it, so the herder also sets
`TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock` unless you set it
yourself.

A context whose endpoint does not answer fails the run with `docker_unavailable`.
The detail on stderr names the context and the endpoint it tried. The herder
reads only a context's Docker host, not its TLS material, so a TLS endpoint
still needs `DOCKER_HOST` with `DOCKER_TLS_VERIFY` and `DOCKER_CERT_PATH`.
A `tc.host` entry in `~/.testcontainers.properties` overrides all of the above.

### Driving the herder from Go

A Go test harness doesn't need its own wrapper around the process. The
`herder` package runs it, feeds it the request, reads its events and stops it
cleanly:

```go
run, err := herder.Start(herder.Options{
	Binary:         os.Getenv("UNIFI_TEST_HERDER_BIN"),
	SyntheticImage: os.Getenv("UNIFI_TEST_HERDER_SYNTHETIC_IMAGE"), // dev builds only
	Network:        "unifi-lab",
	InformURL:      "http://172.28.0.2:8080/inform",
	Devices:        []herder.RequestDevice{{Model: "USM8P"}, {Model: "U7PRO"}},
})
if errors.Is(err, herder.ErrNotConfigured) {
	t.Skip("UNIFI_TEST_HERDER_BIN is not set")
}
if err != nil {
	t.Fatal(err)
}
t.Cleanup(func() {
	if err := run.Stop(); err != nil {
		t.Errorf("%v\nherder stderr:\n%s", err, run.Stderr())
	}
})

ctx, cancel := context.WithTimeout(context.Background(), herder.DefaultStartupBudget)
defer cancel()
devices, err := run.Ready(ctx) // devices[i] was started for Devices[i]
if err != nil {
	t.Fatal(err)
}
```

A failed run comes back as a `*herder.FailedError` with the `Code` and
`Phase` to match on. `run.Done()` closes if the fleet dies after ready, and
`run.Err()` says why. `Stop` takes no context: it always goes through
SIGTERM so the herder removes its containers, and kills only after the stop
timeout plus `herder.Slack`.

### Driving the herder from other languages

Harnesses in other languages read the same protocol, described in
[the compatibility page](COMPATIBILITY.md#the-herder-protocol). JSON Schema
documents (draft 2020-12) for the `--devices` request and each stdout event
live in [`herder/schema/`](../herder/schema), with example documents in
`herder/schema/examples/`. They are part of the herder's stable contract, so
a harness can validate the request it builds and each event line it reads:

| Document | Schema |
|---|---|
| `--devices` request | `request.schema.json` |
| `started` event | `started.schema.json` |
| `ready` event | `ready.schema.json` |
| `failed` event | `failed.schema.json` |
| `stopped` event | `stopped.schema.json` |

Pick the event schema by the line's `event` field. The event schemas accept
fields and failure codes added within protocol 1, so they keep validating a
newer herder's output. Treat a failure code you don't know as a failure.

## Configuring a fleet

Three ways to say what devices to run, in increasing order of control.

- **A model list** — `SIM_MODELS` (env) or `-models` (flag): a comma-separated
  list, with an optional count per model. `U7PRO,USM8P:2,UGW3` is one U7PRO, two
  USM8P, one UGW3. Each device's MAC and IP derive from `SIM_MAC_BASE` and
  `SIM_IP_BASE` (defaults `00:27:22:e0:00:00` and `192.168.1.100`).
- **A fleet file** — `SIM_DEVICES` (env, holding the file contents) or
  `-devices` (flag, a path): YAML or JSON, one entry per device, with full
  control over MAC, serial, model, IP, name, ports, and SSIDs.
- **Single-device flags** — `-mac`, `-model`, `-ip`, and so on, for one device.

A fleet holds at most one gateway: adopting a second fails with
`api.err.NoSecondGateway`.

`SIM_CONTROLLER` is an alias for the `-inform` flag, so a service block that sets
it needs no command.

## The model catalogue

Every model a fleet can name comes from the catalogue in the `catalog`
package: identity strings and the port, radio, outlet and power-supply layout
the controller expects. Another Go project can import it on its own, without
the device runtime:

```go
import "oddparts.dev/unifi-emu/catalog"

for _, model := range catalog.Models() {
	p, _ := catalog.Profile(model)
	fmt.Println(p.Model, p.ModelDisplay, p.Type, len(p.Ports))
}
```

The data is `catalog/model_profiles.json`, embedded at build time and
regenerated by `cmd/modelgen`. To use a regenerated file before a release
embeds it, read it with `catalog.Load`. Only lookups see it; the emulator's
devices still use the embedded catalogue. See
[COMPATIBILITY.md](COMPATIBILITY.md) for what is stable and what is data.

The capability bitmaps in a profile (`UDAPICaps`, `HWCaps`, `USGCaps` and the
rest) are decoded with the constants in `catalog/capbits`, generated from the
bit names in the controller's application jar:

```go
if p.UDAPICaps&capbits.UDAPICapRoutesBGP != 0 {
	// the controller will offer BGP for this model
}
```

After regenerating `catalog/capability_bits.json`, run
`go generate ./catalog/capbits`. A test fails until you do.

## Self-adoption

Without `-adopt`, the devices inform and sit pending, waiting for someone to
click Adopt. With it, the container logs into the controller's API and adopts
them itself, so nothing outside needs an adopt client:

```sh
docker run --rm --network unifi \
  -e SIM_ADOPT=1 \
  -e SIM_ADOPT_URL=https://controller:8443 \
  -e SIM_ADOPT_USERNAME=admin -e SIM_ADOPT_PASSWORD=admin \
  unifi-emu:dev -inform http://controller:8080/inform
```

Every flag reads its default from the matching variable, so an explicit flag
beats the environment, and both beat the built-in default. Credentials have no
flag, because a password in `argv` shows up in every process listing.

| Variable | Flag | Default | Meaning |
|---|---|---|---|
| `SIM_ADOPT` | `-adopt` | off | Adopt the fleet after it informs |
| `SIM_ADOPT_URL` | `-adopt-url` | — | Controller **API** URL (required) |
| `SIM_ADOPT_USERNAME` | — | — | Controller login (required) |
| `SIM_ADOPT_PASSWORD` | — | — | Its password (required) |
| `SIM_ADOPT_PASSWORD_FILE` | — | — | Read the password from this file instead |
| `SIM_ADOPT_SITE` | `-adopt-site` | `default` | Site to adopt into |
| `SIM_ADOPT_DIALECT` | `-adopt-dialect` | from the URL port | `classic` or `unifios` |
| `SIM_ADOPT_TIMEOUT` | `-adopt-timeout` | `5m` | Budget for the whole adoption |

The container refuses to start when a setting is missing or malformed, because a
container that informs but silently never adopts looks exactly like one that is
merely slow. Setting any `SIM_ADOPT_*` variable without `SIM_ADOPT` is an error
for the same reason. To override an environment that turns adoption on, pass
`-adopt=false`.

### Two things that trip people up

**The adopt URL is the API port**, not the inform port: 8443 on the classic
Network App, 443 on UniFi OS. The container therefore needs to reach both — 8080
to inform, and the API port to adopt.

**The dialect is a guess about a port**, not a fact about the controller. Port
443 gives `unifios`, anything else gives `classic`. The container logs which way
it resolved. Set `-adopt-dialect` when the guess is wrong, as it will be for a
controller behind a proxy.

### Adoption behaviour

Adopt commands go out one device at a time, each once its device is pending.
Controllers reject bursts and reject documents that are only seconds old, so
adopting in sequence finishes sooner than adopting in parallel. The wait for
each device to connect is shared, so one slow device doesn't hold up the rest.

A controller can accept an adopt and then hold the device in state 9
(INFORM_ERROR), adopted but answering every inform 404 without sending the new
key. This has been seen on a console adopted the moment it reported healthy. A
device held there for a minute has its adopt sent again, up to three times.

The container tolerates a controller that is still booting. Informing retries
forever, and login retries for as long as `-adopt-timeout` allows. A service that
starts ahead of its controller adopts as soon as that controller answers.
Rejected credentials still fail on the first answer, rather than burning the
budget.

Readiness is the body, not the status. Early in boot a controller serves an HTML
placeholder under HTTP 200 on every path, so the status alone can't spot it.
Every answer from a running controller is JSON, a refusal included, so the wait
is for a JSON body. Pointing `SIM_ADOPT_URL` at the inform port fails
immediately rather than waiting, because that mistake reaches a controller that
answers, and a controller that answers answers in JSON.

Failure is fatal and loud. When a device never reaches connected inside
`-adopt-timeout`, or runs out of re-sent adopts, the container reports what the controller thought of every
device, stops the fleet, and exits non-zero. Success is quiet: the container
keeps running and informing until you stop it.

## Keeping adoption across restarts

An emulated device holds the key the controller gave it in memory. Stop the
emulator and the controller still lists the device as adopted, but a new
emulator with the same MAC starts on the default key, and the controller won't
take it back until someone forgets and re-adopts it. To avoid that, save each
device's state and hand it back on the next run.

The state is `inform.SessionState` as JSON: the inform key, cfgversion,
whether the device is adopted, whether AES-GCM is on, and what the controller
has provisioned. It holds the key, so treat it like a credential.

### From the CLI or the image

Give the emulator a state directory with `-state-dir`, or `SIM_STATE_DIR` in
the environment:

```sh
docker run --rm --network unifi -v "$PWD/state:/state" \
  -e SIM_STATE_DIR=/state -e SIM_MODELS=U7PRO,USM8P,UGW3 \
  unifi-emu:dev -inform http://controller:8080/inform
```

Each device gets one file, named for its MAC's hex digits:
`0027221e0011.json` for `00:27:22:1e:00:11`. A device rewrites its file each
time the controller changes its state, through a temporary file and a rename,
so the file is always whole. At start, a device with a file resumes from it;
a device without one starts fresh. A file that doesn't parse stops the
emulator with an error naming the file, because starting fresh would throw the
adoption away. Keep the MACs fixed between runs (explicit `mac` entries, or
the same `SIM_MAC_BASE` and model order), or the files won't match anything.

A resumed adopted device starts ADOPTING and informs on its saved key. It
becomes CONNECTED on the first answer from the controller, as after a live
adoption. It informs the URL this run was given, not the one saved in its
state, since a restored controller often has a new address.

### Through the herder

Ask the herder to stop cleanly (SIGTERM, or `Run.Stop` in Go). Before it
removes the containers, it stops them, reads back each device's saved state,
and lists them on the `stopped` event:

```json
{"protocol":1,"event":"stopped","run_id":"3f9c01ab","reason":"signal","devices":[
  {"index":0,"model":"U7PRO","mac":"02:aa:bb:cc:dd:ee","serial":"02AABBCCDDEE","name":"emu-u7pro-02aabbccddee",
   "state":{"authkey":"…","cfgversion":"…","adopted":true,"use_aes_gcm":true,"inform_url":"…"}}]}
```

Only devices with something to resume are listed: those the controller adopted
or changed, and those started from a state. A failed run lists none. To bring
the fleet back, send each state as that device's `state` in the next request,
with the same `mac`:

```json
{"version":1,"devices":[{"model":"U7PRO","mac":"02:aa:bb:cc:dd:ee","state":{"authkey":"…","adopted":true}}]}
```

A `state` without a `mac` is rejected. Herders before this feature reject a
request with `state`, and never send `devices` on `stopped`. In Go:

```go
saved := run.Saved() // after run.Stop(); keep it with the snapshot
// ...next run:
devices := make([]herder.RequestDevice, len(saved))
for i, s := range saved {
	st := s.State
	devices[i] = herder.RequestDevice{Model: s.Model, MAC: s.MAC, Serial: s.Serial, Name: s.Name, State: &st}
}
```

A device that saved nothing is not in `saved`; request it as before.

Only the synthetic image saves state. A device on an opaque runtime image is
listed only if that runtime writes its state where the herder asks
(`UNIFI_EMU_STATE_DIR`).

### Snapshotted controllers

The case this exists for is a controller image snapshotted with devices
already adopted, such as unifi-containers' migrated fixtures. Save the
`stopped` event's states next to the snapshot when you build it, and send them
with the same MACs whenever you start devices against that snapshot.

Whether a restored controller accepts the resumed devices and shows them
connected has **not been measured yet**. The emulator side is tested against
an in-process fake controller only. Until someone runs it against a real
snapshot, treat devices that stay offline as a gap in this feature, not
something your setup did wrong.

## As a CI service

Compose and Woodpecker start services before the test step, so the emulator
informs and adopts on its own while the pipeline waits for connected devices.

```yaml
services:
  - name: emu
    image: unifi-emu:dev
    environment:
      SIM_CONTROLLER: http://controller:8080/inform
      SIM_MODELS: U7PRO,USM8P:2
      SIM_ADOPT: "1"
      SIM_ADOPT_URL: https://controller:8443
      SIM_ADOPT_SITE: default
      SIM_ADOPT_TIMEOUT: 10m
      SIM_ADOPT_USERNAME: admin
      SIM_ADOPT_PASSWORD:
        from_secret: controller_password
```

Where the runner mounts secrets as files rather than variables, point
`SIM_ADOPT_PASSWORD_FILE` at the path instead. Give `SIM_ADOPT_TIMEOUT` room for
the controller to boot and the fleet to adopt: the default 5m suits a controller
that is already up, and a cold one can spend most of that starting.

## Integration tests

The live suite uses `testcontainers-go`. Each test creates an isolated network, a
fresh controller, and an emulator container built from the checkout. Controller
APIs use random host ports, and inform traffic stays on the container network.
The tests live in their own module under `itest/`, so Testcontainers stays out
of the library's dependencies. Run them from the repository root, where
`go.work` joins that module to the checkout.

```sh
go test -tags integration -run TestClassicUGWLive        -v -count=1 ./itest
go test -tags integration -run TestClassicFleetLive      -v -count=1 ./itest
go test -tags integration -run TestClassicContainerAdoptLive -v -count=1 ./itest
go test -tags integration -run TestUOSAPUpgradeLive      -v -count=1 ./itest
```

`UNIFI_EMU_ITEST_EMULATOR_IMAGE` tests a prebuilt emulator instead of building
one. `UNIFI_EMU_ITEST_CLASSIC_IMAGE` and `UNIFI_EMU_ITEST_UOS_IMAGE` select the
controller images.

The UniFi OS path boots a fresh seeded controller and proves the negotiated
CBC-to-AES-GCM transition and the AP firmware upgrade. Before starting, the
harness waits for that container's healthcheck, its seeded owner, and its API.
