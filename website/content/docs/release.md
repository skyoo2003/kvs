---
title: "Release Process"
weight: 10
group: "Project"
description: "How a version gets cut and what comes out of it."
---

A release is one tag push. Everything else — binaries, checksums, the container image, the
Homebrew cask, the GitHub release and its notes — comes out of that. The workflow that does it is
[`.github/workflows/release.yaml`][release-workflow], driven by
[Changie](https://github.com/miniscruff/changie) for the notes and
[GoReleaser](https://goreleaser.com/) for the artifacts.

[release-workflow]: https://github.com/skyoo2003/kvs/blob/main/.github/workflows/release.yaml

## Cutting a release

Notes come first, because the workflow refuses to run without them.

```sh
changie new                 # one fragment per user-visible change, as the change is made
changie batch v1.2.3        # fold every fragment into changes/v1.2.3.md
changie merge               # prepend that file to CHANGELOG.md
```

**A fragment is one sentence.** Two if the second earns it — a consequence, a caveat, or a number
someone would otherwise have to ask for. Write what a reader upgrading can observe, not how it was
built. `.changie.yaml` caps a body at 280 characters, which is about where a second sentence ends;
hitting the cap means the fragment is carrying documentation, and documentation belongs on a page
the notes can link to.

`changie batch` empties `changes/unreleased/`, so **read what it produced before merging.** Three
things are worth looking for, all of which have happened here:

- A fragment with no `Issue` renders as `[#<no value>]` — a dead link in the notes. `changie batch
  v1.2.3 --dry-run` shows this without consuming anything.
- Changes that cancel out. Something added and removed again between two tags is not news to
  anyone upgrading, and a release note saying both is worse than saying neither. The test is
  whether someone on the previous release can observe the difference.
- The previous version's heading glued to the last bullet of the new one. `changie batch` writes
  the version file without a trailing newline and `changie merge` concatenates verbatim, which
  costs the release below its heading. Give the file its newline and merge again.

Commit the batched file and the changelog, merge to `main`, then:

```sh
git tag v1.2.3 && git push origin v1.2.3
```

### Before pushing the tag

| Check | Why |
|---|---|
| `changes/v1.2.3.md` exists on `main` | The workflow fails in two seconds without it, after the tag is already pushed |
| `make all` passes | Nothing downstream runs the tests |
| `go test ./pkg/kvs -run TestPublicAPISurface` passes | An unintended change to the exported Go surface is a broken promise — see [Compatibility](../compatibility/) |
| `goreleaser check build/package/goreleaser.yaml` passes | Catches deprecated configuration before a floating GoReleaser version turns it into a failed release |
| `toolchain` in `go.mod` names the latest patch of Go | The binaries are built with exactly that version, so its standard library fixes are the ones users get |

A local rehearsal that does everything except publish:

```sh
# add --skip=docker without a docker daemon
goreleaser release --snapshot --clean --config build/package/goreleaser.yaml
```

The `goreleaser` job in `.github/workflows/cd.yml` runs the same command on every pull request
touching the build, so the release path is exercised before merge rather than for the first time on
a tag.

## What comes out

| Artifact | Where |
|---|---|
| Archives — darwin `amd64` `arm64`, linux `386` `amd64` `arm64` `armv7`, windows `386` `amd64` `arm64` (nine) | GitHub release |
| `CHECKSUMS` — sha256 for every archive | GitHub release |
| Container image | `ghcr.io/skyoo2003/kvs`, tagged `v1.2.3-alpine`, `v1.2-alpine`, `v1-alpine`, `latest-alpine` |
| Homebrew cask | `skyoo2003/homebrew-tap`, installed with `brew install skyoo2003/tap/kvs` |
| Release notes | The GitHub release body, taken from `changes/v1.2.3.md` |

Each archive carries the binary plus `LICENSE`, `NOTICE`, `THIRD_PARTY_LICENSES`, `README.md`,
`CHANGELOG.md`, and `CODE_OF_CONDUCT.md`. The license bundle contains the exact upstream license
and notice files for the modules linked into that release. The binary reports the tag without
its `v` through `kvs version`, so `v1.2.3` prints `1.2.3`.

**Every container tag but the first moves.** `latest-alpine`, `v1-alpine`, and `v1.2-alpine` point
at whatever was released most recently, which is why there are no pre-release tags: publishing
`v1.0.0-rc.1` would move `latest-alpine` to a release candidate. Rehearse with `--snapshot`
instead.

## Upgrading from v0.1.x

Measured by running v0.1.1 and this version side by side, not inferred from the diff.

**The Go library moves, and its signatures stay.** Since v1.1.0 the import path is
`github.com/skyoo2003/kvs/pkg/kvs` instead of `github.com/skyoo2003/kvs`. `NewStore`, `Get`, `Put`,
`Delete`, and `ErrKeyNotFound` keep the signatures they had in v0.1.1. Everything else on the package is new. [Compatibility](../compatibility/) is what
promises to keep it that way.

**The command line is unchanged.** `kvs serve --http-addr … --grpc-addr …`, `--config`, `version`,
and `-v` all still mean what they meant. The flags added since are additions.

**One new listener appears.** v1 serves RESP on `127.0.0.1:6379` unless told otherwise, which
v0.1.1 did not have. It is loopback-only, so nothing new is reachable from off the machine, and a
port already in use is logged and skipped rather than being fatal:

```
kvs: listen resp: listen tcp 127.0.0.1:6379: bind: address already in use;
RESP is off (set --resp-addr to move it, or "none" to silence this)
```

Pass `--resp-addr none` to not have it at all.

**gRPC is unchanged.** `api/kvsv1/kvs.proto` has not been touched since v0.1.1.

**HTTP refuses requests it used to take.** An ordinary `PUT`, `GET`, or `DELETE` and `/healthz` answer as
they did. These requests answer differently:

| Request | v0.1.1 | Now |
|---|---|---|
| `PUT` without a `value`, such as `{}` | `204`, and stores an empty string | `400` |
| `PUT` with a value that is not valid UTF-8 | `204`, and replaces the bytes | `400` |
| Any request for a key that is not valid UTF-8 | Looks the key up | `400` |
| `PUT` with a body over 64 MiB | `204` | `413` |
| A method the path does not take | `405` with an empty body | `405` with a JSON error |

`/readyz` is new, and so is `http_grpc_password`, which is off until you set it. See the
[HTTP API](../http-api/).

**There is no data to migrate.** v0.1.x had no `--data-dir`: the keyspace lived in memory and went
away with the process. Starting v1 with `--data-dir` on an empty directory is the whole upgrade.

Point v1 at a directory written in a format it does not know and it refuses to start, saying so
rather than replaying bytes it does not understand:

```
open data dir /var/lib/kvs: /var/lib/kvs is format 999 and this build understands format 4.
kvs does not convert between them: run the version that wrote it, or move the directory aside
and load the data again.
```

**Homebrew installs a cask now, not a formula.** `brew install skyoo2003/tap/kvs` is the same
command; GoReleaser deprecated the formula path for pre-built binaries. The tap's
`tap_migrations.json` points an install of the old formula at the cask.

## Upgrading from an earlier v1 release

**Copy the data directory first.** Stop kvs, copy the directory, then start the new version on it. The new
version upgrades the directory in place, and the older release refuses it afterwards, so the copy is
the only way back. In a cluster, read
[the notes on the format version](../clustering/#configuration-notes) before you replace the nodes one
after another.

| Release | Format it writes | Formats it reads |
|---|---|---|
| v1.0.0 | 1 | 1 |
| v1.1.0 | 2 | 1 and 2 |
| v1.2.0 | 3 | 1 to 3 |
| v1.3.0 and v1.3.1 | 4 | 1 to 4 |

**From v1.0.0, the Go import path changes** to `github.com/skyoo2003/kvs/pkg/kvs`, as above.

**From v1.0.0 or v1.1.0, HTTP refuses more requests.** The `400` and `413` rows in the table above arrived in
v1.2.0.

## Documentation site

The Hugo site at [skyoo2003.github.io/kvs](https://skyoo2003.github.io/kvs/) is published by
`.github/workflows/docs.yaml` on every push to `main` that touches `website/`, `README.md`, or
`CONTRIBUTING.md`. Hugo builds into `website/public/`, which
`actions/upload-pages-artifact` and `actions/deploy-pages` publish. It needs the repository's Pages
setting to deploy from GitHub Actions.

A page's front matter places it: `weight` orders the sidebar, `group` is the heading it sits under, and
`description` is its line on the documentation index.

## Further Reading

- [Compatibility](../compatibility/) — what v1 promises not to break
- [Contributing](../contributing/) — development commands and the pull request flow
