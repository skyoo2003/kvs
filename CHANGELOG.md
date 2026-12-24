## [v1.2.0](https://github.com/skyoo2003/kvs/releases/tag/v1.2.0) - 2026-12-24
### Added
* `KVS.LEAVE <node-id>` removes a cluster member, so a node that is not coming back stops counting towards the majority. ([#292](https://github.com/skyoo2003/kvs/issues/292))
* The append log is compacted while kvs runs, once it reaches 64 MiB and has doubled since the last time, instead of only at startup. ([#302](https://github.com/skyoo2003/kvs/issues/302))
### Changed
* An HTTP `PUT` body over 64 MiB answers 413 instead of being read into memory; larger values can still be written over the Redis API. ([#296](https://github.com/skyoo2003/kvs/issues/296))
* Redis commands with short arguments allocate far less memory, about 0.8 KB instead of 5.6 KB for a small `SET`. ([#297](https://github.com/skyoo2003/kvs/issues/297))
* On a cluster leader, `SCAN` and `KEYS` no longer sort the whole keyspace again after every overwrite. ([#298](https://github.com/skyoo2003/kvs/issues/298))
* With `--data-dir`, concurrent writes share a disk flush, so 50 clients get about 20 times as many writes done, and reads no longer wait behind them. ([#299](https://github.com/skyoo2003/kvs/issues/299))
* A cluster agrees on up to 64 concurrent writes at a time, about 10 times as many writes a second with 50 clients. ([#300](https://github.com/skyoo2003/kvs/issues/300))
* A cluster node taking a snapshot holds up reads and writes for a fraction of the time, about 0.1 seconds instead of 2 with a million keys. ([#301](https://github.com/skyoo2003/kvs/issues/301))
* With `--data-dir`, changing a list, hash, set or sorted set logs the change instead of all of it. The data directory becomes format 3, which older versions refuse to open. ([#304](https://github.com/skyoo2003/kvs/issues/304))
### Fixed
* A new cluster node whose id names no host, such as `:6379`, is refused at startup, and `KVS.JOIN` refuses an id already in use at another address. ([#291](https://github.com/skyoo2003/kvs/issues/291))
* HTTP refuses keys and values that are not valid UTF-8 instead of replacing their bytes, and gRPC names the reason when it cannot return one. ([#293](https://github.com/skyoo2003/kvs/issues/293))
* kvs exits within about 5 seconds of being told to stop, even while a client holds a gRPC stream such as a health `Watch` open. ([#294](https://github.com/skyoo2003/kvs/issues/294))
* An HTTP `PUT` without a `value` answers 400 instead of overwriting the key with an empty string. ([#295](https://github.com/skyoo2003/kvs/issues/295))
* With `--data-dir`, a key that was given an expiry and ran out no longer comes back after a restart without one. ([#303](https://github.com/skyoo2003/kvs/issues/303))
* `INCRBYFLOAT` and `HINCRBYFLOAT` refuse a result that is infinite or not a number instead of storing it, and infinite scores read `inf` as in Redis. ([#306](https://github.com/skyoo2003/kvs/issues/306))
* Keys, values and members that are not valid UTF-8, and infinite sorted set scores, survive a restart with `--data-dir` and are the same on every cluster node. ([#307](https://github.com/skyoo2003/kvs/issues/307))
## [v1.1.0](https://github.com/skyoo2003/kvs/releases/tag/v1.1.0) - 2026-12-24
### Added
* `INFO` now reports `total_connections_received`, `total_commands_processed`, and `used_memory`, and `make bench` and `make memtier` measure the store, the RESP path, and a three-node cluster. ([#270](https://github.com/skyoo2003/kvs/issues/270))
* Writes now carry a revision: `Store.Revision` and `Store.WriteRevision` report it, and every `Entry` records the revisions it was created and last changed at. Data directories move to format 2, and format 1 is upgraded in place. ([#272](https://github.com/skyoo2003/kvs/issues/272))
### Changed
* **Breaking for Go importers:** the library moves from `github.com/skyoo2003/kvs` to `github.com/skyoo2003/kvs/pkg/kvs`, and `pkg/resp` is now internal. Update your imports; the module retracts v1.0.0 and earlier. ([#266](https://github.com/skyoo2003/kvs/issues/266))
* kvs is now licensed under Apache-2.0 instead of MIT, and archives and container images carry the license and notice files of every module linked into the binary. ([#267](https://github.com/skyoo2003/kvs/issues/267))
### Fixed
* A clustered node no longer overwrites acknowledged writes just after an election or a restart, and a write cut off by a lost leadership is reported as having an unknown outcome instead of being redirected. ([#284](https://github.com/skyoo2003/kvs/issues/284))
* `EXEC`, `EVAL`, and `EVALSHA` on a node that is not the leader now answer `MOVED` or `CLUSTERDOWN` instead of closing the connection. ([#285](https://github.com/skyoo2003/kvs/issues/285))
* A clustered write that stalls while the leadership moves to another node and back no longer overwrites writes acknowledged in between; it is refused and safe to send again. ([#287](https://github.com/skyoo2003/kvs/issues/287))
### Documentation
* A new performance page gives throughput and latency for the store, the RESP path, and a three-node cluster, with the commands that reproduce each number. ([#271](https://github.com/skyoo2003/kvs/issues/271))
## [v1.0.0](https://github.com/skyoo2003/kvs/releases/tag/v1.0.0) - 2026-08-12
### Added
* A Redis/Valkey compatible RESP2 server on 127.0.0.1:6379, sharing one keyspace with the HTTP and gRPC APIs. It steps aside if the port is taken, holds at most 10000 connections, and bounds one transaction's queue at 64MiB ([#232](https://github.com/skyoo2003/kvs/issues/232))
* Lua scripting with EVAL, EVALSHA, and SCRIPT LOAD/EXISTS/FLUSH, sandboxed under one write lock so a script's redis.call sequence is atomic. A script gives up after 5 seconds rather than hold the store ([#232](https://github.com/skyoo2003/kvs/issues/232))
* Keep the keyspace across restarts with `kvs serve --data-dir`, which appends every change to a log and replays it at startup ([#236](https://github.com/skyoo2003/kvs/issues/236))
* The cjson library inside a script, so cjson.encode and cjson.decode work under EVAL instead of failing on a nil global. A JSON null decodes to cjson.null rather than nil, so it does not end the array it sits in ([#232](https://github.com/skyoo2003/kvs/issues/232))
* Run a Raft cluster with `kvs serve --raft-addr` and `--join`; writes pass consensus, and losing the leader triggers an election instead of needing a person ([#236](https://github.com/skyoo2003/kvs/issues/236))
* A compatibility page stating what v1 promises not to break, what it leaves out, and the trust boundary kvs assumes. The exported Go surface is pinned in testdata/api-surface.txt and checked by a test, so it cannot widen or narrow unnoticed ([#244](https://github.com/skyoo2003/kvs/issues/244))
* A data directory now carries a format version, and kvs refuses to start on one it does not recognise, naming both versions and what to do about it. This covers the Raft store as well as the append log ([#245](https://github.com/skyoo2003/kvs/issues/245))
### Changed
* Container images now run 'serve' by default as UID 65534 and no longer declare a volume ([#228](https://github.com/skyoo2003/kvs/issues/228))
* RESP SCAN, HSCAN, SSCAN, and ZSCAN now page their walk, WATCH tracks only the keys it was given, lists cost O(1) at both ends, and expired keys are reclaimed by a sampling sweep ([#232](https://github.com/skyoo2003/kvs/issues/232))
* INFO and HELLO now report what a clustered node actually is: a follower answers role:slave and names the leader, a leader counts the others in connected_slaves, and cluster_enabled:0 says kvs is not Redis Cluster ([#236](https://github.com/skyoo2003/kvs/issues/236))
* Homebrew installs a cask instead of a formula, since GoReleaser deprecated the formula path for pre-built binaries. `brew install skyoo2003/tap/kvs` is unchanged, and a tap_migrations.json entry moves an existing install across ([#248](https://github.com/skyoo2003/kvs/issues/248))
### Removed
* Drop the unused data structure packages pkg/bitset, pkg/cuckoofilter, pkg/lsm, and pkg/rbt, which nothing imported once the storage engine went to an append log and Raft. pkg/resp stays, since the RESP server is built on it ([#236](https://github.com/skyoo2003/kvs/issues/236))
### Fixed
* Fix multi-arch (linux/arm64) release images and expose the gRPC port 3457 in container images ([#228](https://github.com/skyoo2003/kvs/issues/228))
* An HTTP 405 now carries the same JSON error body as every other HTTP error, instead of an empty response the documented contract did not allow ([#244](https://github.com/skyoo2003/kvs/issues/244))
### Documentation
* The durability and clustering page now carries numbers from a four hour run with a node stopped every thirty seconds: 329,631 acknowledged writes, none lost across 479 restarts, and 51 bytes of append log per write. `make soak` reproduces it ([#246](https://github.com/skyoo2003/kvs/issues/246))
* The release page now covers what one tag actually produces, the checks worth running before pushing it, and an upgrade section measured by running v0.1.1 and v1 side by side ([#248](https://github.com/skyoo2003/kvs/issues/248))
* The clustering page no longer claims that a node restarting without pause grows the heap; repeating the run moved it from 6.7MB to 7.0MB where the old figure implies about 130MB. The Raft log still grows with writes, and the soak now fails on a doubled heap ([#248](https://github.com/skyoo2003/kvs/issues/248))
### Misc
* Migrate golangci-lint config to v2 and pin the linter to v2.12.2 in CI ([#229](https://github.com/skyoo2003/kvs/issues/229))
## [v0.1.1](https://github.com/skyoo2003/kvs/releases/tag/v0.1.1) - 2026-04-20

### Changed
* Improve open-source project infrastructure and documentation
* Align release process with existing projects (GoReleaser v2, Dockerfile security, release-drafter)
* Bump alpine from 3.14.0 to 3.23.4
* Bump actions/upload-pages-artifact from 4 to 5

### Fixed
* Fix goreleaser flag: --rm-dist → --clean for v2 compatibility
## [v0.1.0](https://github.com/skyoo2003/kvs/releases/tag/v0.1.0) - 2026-03-14
### Added
* Implement a usable kvs module and release path ([#184](https://github.com/skyoo2003/kvs/issues/184))
* Implement RBTree operations and tests ([#187](https://github.com/skyoo2003/kvs/issues/187))
* Implement in-memory LSM tree package ([#188](https://github.com/skyoo2003/kvs/issues/188))
* Implement a minimal Cobra/Viper CLI  ([#189](https://github.com/skyoo2003/kvs/issues/189))
* Add static documentation site ([#190](https://github.com/skyoo2003/kvs/issues/190))
* Add HTTP and gRPC server support ([#191](https://github.com/skyoo2003/kvs/issues/191))
### Misc
* Support Homebrew release ([#19](https://github.com/skyoo2003/kvs/issues/19))
* Fix GitHub Pages deployment ([#193](https://github.com/skyoo2003/kvs/issues/193))
