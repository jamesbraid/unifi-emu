# Releasing

A release is two tags on two commits:

- `vX.Y.Z` releases the root module, `oddparts.dev/unifi-emu`. Pushing it
  publishes the GitHub release, with both CLIs' archives, and
  `ghcr.io/oddparts/unifi-emu:X.Y.Z`.
- `cmd/unifi-emu-herder/vX.Y.Z` releases the herder module,
  `oddparts.dev/unifi-emu/cmd/unifi-emu-herder`. It publishes nothing. It
  exists so that `go install oddparts.dev/unifi-emu/cmd/unifi-emu-herder@vX.Y.Z`
  works.

Both carry the same version. A herder names its default image after its own
version, so herder vX.Y.Z must run the image built from root vX.Y.Z, and it
must be built from the same code.

## Why two steps

`go install pkg@version` builds the herder module on its own, with no
`go.work` and no `replace`, so its go.mod has to require a published unifi-emu
and its go.sum has to hold that version's checksum. A checksum for vX.Y.Z only
exists once vX.Y.Z is tagged and the module proxy has fetched it, which is
after the commit that could have recorded it. So the root goes first, and the
herder module's go.sum catches up in a second commit.

Until then, everything builds through the committed `go.work`, which points the
herder's unifi-emu requirement at the checkout. That covers CI, goreleaser and
local work. `go mod tidy` inside `cmd/unifi-emu-herder` ignores `go.work`, so it
fails while the herder requires a version the proxy does not have. Don't run
it there except in step 3.

Between the two tags, everything except `go install` of the herder works: the
archives, the image, the install-herder action and `go get` of the library.

## 1. The release pull request

On a branch from main:

```sh
echo X.Y.Z > .github/actions/install-herder/VERSION
(cd cmd/unifi-emu-herder && go mod edit -require=oddparts.dev/unifi-emu@vX.Y.Z)
```

Commit as `release: bump to X.Y.Z`, with a body saying why this is a patch or
a minor release under [COMPATIBILITY.md](COMPATIBILITY.md). The herder
module's go.sum stays as it is for now.

The release workflow refuses a root tag whose `VERSION` or herder requirement
says anything else, before it publishes anything.

Before merging, cross-compile both binaries for linux and darwin on amd64 and
arm64, and check the image builds. Merge, then pull main.

## 2. Tag the root module

```sh
git tag -a vX.Y.Z    # notes in the tag body: "vX.Y.Z — summary", then "- " bullets
git push origin vX.Y.Z
```

Push from the main checkout. The forge mirrors the tag to GitHub, where
`release.yaml` runs goreleaser (both binaries, built through `go.work`) and
pushes the image. goreleaser leaves the release body empty, so put the notes
on afterwards with `gh release edit vX.Y.Z --notes-file <file>`.

Check that the release has four archives per binary plus `checksums.txt`, that
the image has `X.Y.Z`, `X.Y` and `latest` for linux/amd64 and linux/arm64,
and that the proxy has the module:

```sh
curl -fsS https://proxy.golang.org/oddparts.dev/unifi-emu/@v/vX.Y.Z.info
```

Never ask the proxy for a version before its tag is pushed. A miss is cached,
and `go install` keeps failing for minutes after the tag exists.

## 3. Record the checksum and tag the herder module

Once the proxy answers, on a new branch from main:

```sh
cd cmd/unifi-emu-herder
GOWORK=off go mod tidy
git diff --exit-code go.mod    # only go.sum may change
GOWORK=off go build ./...
```

`go.sum` gains the two `oddparts.dev/unifi-emu vX.Y.Z` lines. If go.mod moved
too, the root release does not match what the herder was developed against:
stop and find out why.

Commit as `herder: record the unifi-emu vX.Y.Z checksums`, merge, pull main,
and tag the merge:

```sh
git tag -a cmd/unifi-emu-herder/vX.Y.Z -m "unifi-emu-herder vX.Y.Z"
git push origin cmd/unifi-emu-herder/vX.Y.Z
```

The release workflow's `herder-module` job checks the tag: `VERSION` matches,
the module requires root vX.Y.Z and has no `replace`, nothing in
`cmd/unifi-emu-herder` but go.sum changed since `vX.Y.Z`, and the module
builds outside the workspace. Anything else that merged between the two
tags is fine as long as it stayed out of `cmd/unifi-emu-herder`.

Then check what users will run:

```sh
GOBIN=$(mktemp -d) go install oddparts.dev/unifi-emu/cmd/unifi-emu-herder@vX.Y.Z
go version -m "$GOBIN/unifi-emu-herder" | grep -E 'mod|dep.*oddparts'
```

Both the herder module and its `oddparts.dev/unifi-emu` dependency should read
vX.Y.Z.

## Tags never move

The module proxy and the checksum database pin a tag's content the first time
anyone fetches it, so a moved tag breaks `go get` for everyone. A bad release
is fixed by the next patch release, plus a `retract` line when the bad one
should not be used at all: in the root go.mod, and in the herder's as well if
the herder is affected, since each module's retractions cover only its own
versions.

The herder has no releases of its own. A fix that only touches the herder still
goes out as a patch of both modules, because the herder's version names the
image it runs.
