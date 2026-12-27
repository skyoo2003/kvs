---
title: "Contributing"
weight: 9
group: "Project"
description: "Development commands and pull request guidelines."
---

Contributions are welcome! See [`CONTRIBUTING.md`](https://github.com/skyoo2003/kvs/blob/main/CONTRIBUTING.md) for the full guide.

## Quick Start

1. **Fork** the repository
2. **Clone** your fork and run `go mod download`
3. **Make changes** — run `make all` to verify lint, tests, and build pass
4. **Open a Pull Request** against `main`

## Development Commands

```sh
make all       # vet + lint + test + build
make test      # run tests
make lint      # run golangci-lint
make build     # build binary
```

CI also runs the tests with the race detector and on Windows, and checks the third-party notices, the changelog
fragments, and the GoReleaser configuration. Two of those have a target of their own:

```sh
make race      # tests with the race detector
make notice    # verify the third-party notice inventory
```

The soak test is separate and opt-in, because it is measured in
hours rather than seconds:

```sh
make soak            # 5 minutes of load with a node restarted every 30 seconds
make soak SOAK=4h    # the length of the runs on the clustering page
```

CI runs 15 minutes of it every Monday. Run the `Soak` workflow by hand on a branch that changes the
version of `hashicorp/raft`.

Benchmarks are opt-in too. `make memtier` needs `memtier_benchmark` and `redis-cli` on `PATH`
(`brew install memtier_benchmark redis`):

```sh
make bench                      # Go benchmarks for the store, RESP, and a three-node cluster
make memtier BENCH_MODE=cluster # 60 seconds of memtier load; memory, durable, or cluster
```

## PR Guidelines

- Keep PRs small and focused on a single concern
- Include tests for new functionality
- Add a changelog fragment for a user-visible change with `changie new`
- Update the documentation if behaviour changes
- Ensure `make all`, `make race`, and `make notice` pass before pushing
