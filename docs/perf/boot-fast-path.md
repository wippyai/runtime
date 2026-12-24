# perf/boot-fast-path

Branch: `perf/boot-fast-path`, from `main` at `1776eba75`.
Old branch for comparison: `perf/test-boot` (`f7b1c0bab..5325d79e1`).
Application: FindMeApartment (`tg-apartments-bot`, commit `803ba8f7`),
`wippy test --config .wippy.test.yaml`, 1854 tests.

## Problem

A warm `wippy test` of the application spends about half of its instructions
before the first test starts. A CPU profile of the boot on `main` shows these
costs:

| Cost | Cause |
|---|---|
| `io.flush` takes about 5 ms a call when stdout is a file | `runtime/lua/modules/io/module.go` `ioFlush` calls `os.File.Sync`. On macOS this is `F_FULLFSYNC`. On a pipe, `/dev/null` or a terminal `Sync` fails, so `io.flush` returns an error there. The test runner flushes after each line. |
| Compile of each function, process and workflow at registration | `engine/process_factory.go` `CreateFactory` compiles at once. At a warm start each compile only reads the cache (`DiskStore.Get`, `os.ReadFile`), and many entries are never called. About 490 ms of 1880 ms of samples. |
| Parse of each Lua source in `AddNode` | `code/manager.go` `AddNode` parses only to reject a syntax error and drops the result. 1083 parses, about 76 MB of allocations. |
| Builtin hash | `code/cache_runtime.go` `refreshBuiltinHash` encodes every module manifest on each `AddBuiltinType`. The cost grows with the square of the module count, about 60 MB. |
| Cycle check | `code/memory_graph.go` `hasCycle` walks the whole closure of a new dependency with two new maps for each call, about 22 MB. |
| Second read of the source | the dependency scan of `wippy run` and `wippy test` loads and interpolates all source files, and the entry load reads the same files again. |

## Old solution and its faults

The old branch has the same six ideas. The measured gain is real. These are
its weak points:

- `5325d79e1` (io.flush): correct, but the test covers only a buffered writer.
  The pipe case (an error on `main`) has no test.
- `4692826ca` (compile on first call): a new `compiled_before.go` duplicates the
  graph walk and the fingerprint code of the manager. A `cachedFingerprints`
  `sync.Map` keeps each proven fingerprint for the life of the process, so the
  map grows with each source change in a long-running process and is never
  cleaned.
- `f7b1c0bab` (source scan once): `update.go` keeps the scan when the config
  has no source excludes, but `loader.go` takes it only when the module config
  is `nil`. When the two conditions differ, the scan stays in memory and is
  never used. Nothing drops the scan after the first load, so a later reload
  can get the old entries.
- `01bd5d800` (builtin hash): keeps the hash by manifest pointer through a
  closure. It depends on the manifest not changing after its first hash, and
  the commit does not say why that is true.
- The upstream branch `perf/lua-lazy-compile` (`bcb6a8af7`, no PR) also defers
  the compile, but for every process, so a compile error moves from the
  registration to the first call. The old branch did not compare with it.

## New solution

Seven performance commits, one change each, and one fix of a start race
that the faster boot shows more often (see "Fixed problem" below). Each new
test failed before its fix.

| Commit | Change | Test (fails on `main`) |
|---|---|---|
| `e82306d09` fix(io) | `io.flush` calls `Flush` when stdout has a buffer and never calls `Sync`. `spec.md` updated. | `TestFlush_ProcessStdoutPipe` (EBADF on `main`), `TestFlush_FlushesBufferWithoutDiskSync` |
| `c4c91c5f4` perf(lua) | `refreshBuiltinHash` keeps the hash of each manifest from the last refresh and encodes only new manifests. The map is rebuilt on each refresh, so a removed module leaves no entry. The comment says why a manifest does not change after its first hash. | `builtin_hash_test.go`: allocations of a refresh are less than two encodes (44414 on `main`, 2164 after); the hash is equal to a hash from scratch |
| `03960bd21` perf(lua) | `hasCycle` skips nodes at the level of the dependent node or higher. Each edge goes to a higher level, so such a node cannot reach the dependent node. | `TestMemoryGraphCycleCheckSkipsUnreachableClosure`: 0 allocations (31 on `main`), a real cycle is still found |
| `b21b381ae` perf(lua) | `CreateFactory` returns a factory that compiles on its first call only when the compile cannot fail: type check off, the build options accept every node, and the cache holds an artifact for each code node. The cache writes an artifact only after a successful compile of the same source, imports and toolchain. In all other cases the entry compiles at once. `DiskStore.Has` checks the meta file without a read. Concurrent first callers share one compile. A failed compile is retried. | `compile_on_first_call_test.go`: no cache read at registration (2 reads on `main`); an uncached entry compiles at once; a denied entry fails at registration; `TestDiskStoreHasReportsEntriesWithoutReadingThem` |
| `bb1afea9f` perf(lua) | `AddNode` skips the parse check when the cache holds the artifact of the new node. Both fingerprint paths use one function. | `add_node_parse_test.go`: allocations less than a quarter of a parse (31581 on `main`, 7892 after); a changed broken source still fails |
| `74cb9be81` perf(run) | The scan keeps its entries in the run context. The loader takes them with the same condition (no source excludes). The first entry read of the run drops the scan, so a reload reads the files. | `source_scan_test.go`, 4 tests; the drop test fails without the `defer` |
| `f37fc7837` perf(lua) | The manager keeps the last proven fingerprint of each node (one entry for each node, removed in `DeleteNode`). Entries that import the same library no longer probe its artifact again. | `TestCreateFactory_ProbesEachArtifactOnce`: each artifact is probed once (3 times before) |

Difference from the upstream `perf/lua-lazy-compile`: the new branch defers
only a compile that the cache proves, so a compile error is still reported at
registration.

## Results

Machine: 18 cores, macOS. Other jobs kept the load average between 180 and
740 during all runs, so wall time has a large spread. Instructions retired
(`/usr/bin/time -l`) and CPU time are the stable metrics. `GOGC=400`. Runs are
interleaved. Mean ± standard deviation of 5 runs.

Full test run, stdout to a file (`file`) and through a pipe (`pipe`). All runs
pass 1854 tests.

| Binary | Mode | Instructions, G | CPU, s | Max RSS, MB | Wall, s |
|---|---|---|---|---|---|
| `main` | file | 42.51 ± 0.31 | 4.47 ± 0.30 | 709 ± 58 | 18.86 ± 3.30 |
| `main` | pipe | 43.23 ± 1.02 | 4.28 ± 0.39 | 677 ± 46 | 26.69 ± 11.79 |
| old branch | file | 34.52 ± 0.37 | 3.08 ± 0.25 | 581 ± 34 | 11.18 ± 3.34 |
| old branch | pipe | 34.79 ± 0.70 | 3.27 ± 0.17 | 593 ± 42 | 19.95 ± 5.84 |
| new branch | file | 35.37 ± 0.18 | 3.19 ± 0.25 | 601 ± 39 | 11.84 ± 4.58 |
| new branch | pipe | 35.76 ± 0.74 | 3.63 ± 0.37 | 584 ± 24 | 15.28 ± 1.98 |

Boot only (a filter that matches no test), the effect of each commit:

| Binary | Instructions, G | CPU, s | Max RSS, MB |
|---|---|---|---|
| `main` | 18.96 ± 0.21 | 2.20 ± 0.23 | 434 ± 19 |
| + io.flush | 19.47 ± 0.81 | 2.06 ± 0.25 | 440 ± 26 |
| + builtin hash | 17.84 ± 0.18 | 1.93 ± 0.15 | 422 ± 13 |
| + cycle check | 16.60 ± 0.21 | 1.79 ± 0.13 | 420 ± 14 |
| + compile on first call | 14.63 ± 0.53 | 1.52 ± 0.06 | 341 ± 8 |
| + parse skip | 12.35 ± 0.20 | 1.40 ± 0.16 | 302 ± 17 |
| + source scan once | 10.96 ± 0.25 | 1.22 ± 0.10 | 314 ± 12 |
| + probe once (new branch) | 10.07 ± 0.09 | 1.04 ± 0.04 | 300 ± 16 |
| old branch | 9.44 ± 0.49 | 0.96 ± 0.10 | 301 ± 7 |

The last three rows come from a second batch (`main` in that batch:
19.35 ± 0.57 G, 2.15 s, 416 MB).

Summary: the boot needs 47% fewer instructions and 52% less CPU, and 30% less
memory. The full run needs 17% fewer instructions and 29% less CPU in a file.
The new branch needs about 0.6 G more instructions at boot than the old
branch: `CompiledBefore` builds the graph with the same `MemoryGraph.Build`
as the compile, so a graph error is reported at registration. The old branch
uses its own walk.

## Checks

- `go test -count=1` passes for `runtime/lua/modules/io`, `runtime/lua/code`,
  `code/cache`, `code/lint`, `code/lint/rules`, `runtime/lua/engine`,
  `component`, `component/function`, `library`, `process`, `workflow`,
  `cmd/internal/entries`, `boot/deps/...`.
- `cmd/wippy/cmd`: the same 7 tests fail on `main` and on the branch on this
  Mac (lock and update commands: "a Wippy runtime is running from this
  workspace"). No new failure. The new test of the host wait passes.
- The full application run passes with the new runtime and with the new
  framework runner, with 1 worker and with 18 workers. The sorted output lines
  are equal to the lines of `main`. Only the case order of
  `newbuilds korter match` differs, and it also differs between two runs on
  `main`.

## Fixed problem: a test host can start after the test runner

Cause. `wippy test` and `wippy run <command>` waited only for the host of the
command (`cmd/wippy/cmd/run.go` `launchExecProcess` → `waitForHostRunning`).
The supervisor starts the other `auto_start` hosts, for example
`wippy.test:runner_host`, at the same time as the command host, after
`runtime ready`. This is so on `main` too: the logs show the start of
`runner_host` after `runtime ready` in each run. A host cannot use
`lifecycle.startup: complete`, because `Host` has no `WaitCompletion`. When
the runner spawned its first entry before `runner_host` ran, each entry failed
with `test process failed to start: host is not running`. The new branch
changes the timing of the boot, so the race showed more often.

Fix. Before the command starts, `waitForAutoStartHosts` reads the registry and
waits, with the same `waitForHostRunning`, for each `process.host` entry with
`lifecycle.auto_start: true`. A host without `auto_start` is not waited for.
The test runner has no retry and no sleep.

Test. `TestLaunchExecProcess_WaitsForAutoStartProcessHosts` registers a command
host and an `auto_start` process host whose start is held. Before the fix the
command started at once (`the command started before the auto_start host
app:workers ran`). After the fix it starts only when the held host runs, and a
host without `auto_start` does not block it.

Failure count. The gate command of the application (`sandbox-exec`,
`GOGC=400`, `wippy test --config .wippy.test.yaml` through a pipe), 55 runs of
each binary, interleaved, machine load 260 to 990:

| Binary | Runs | "host is not running" | Other failures |
|---|---|---|---|
| branch before the fix | 55 | 0 | 1 (an application test with a 2 s time limit took 2994 ms) |
| branch with the fix | 55 | 0 | 0 |

The race did not occur in this batch, so the batch alone does not show the
difference. Before this batch it occurred in 3 of about 85 full runs of the
branch and in 0 of about 90 runs of `main`. The test above shows the order
without a race.

## Not checked

- Linux.
- Wall time at a low machine load. Other jobs kept the load above 180.
- The documentation repository: `en/lua/system/io.md` still says that
  `io.flush` syncs stdout.
- A cache that another process changes during a run.
- One run of `main` with the old framework runner stopped without a summary
  (pipe mode, 19 G instructions). I did not find the cause. It did not occur
  again.
