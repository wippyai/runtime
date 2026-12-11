<!-- SPDX-License-Identifier: MPL-2.0 -->

# Agent instructions

Instructions for AI coding agents (Claude Code, Codex and others) working in
this repository. People should start with [CONTRIBUTING.md](CONTRIBUTING.md).

This is the Wippy runtime: a Go host that runs typed, linted Lua processes and
WebAssembly under an actor model, with a versioned registry, supervision,
storage, networking and clustering. The `wippy` CLI is built from `cmd/wippy`.

## Toolchain

- Go at the version in `go.mod` (`go 1.27.4`). With the default
  `GOTOOLCHAIN=auto`, an older Go downloads it on first use.
- CGO and a C compiler, for the SQLite bindings. Windows CI uses MSYS2 MINGW64.
- The Makefile exports `GOFLAGS=-buildvcs=false`. Do not disable the `jsonv2`
  experiment: `kaptinlin/jsonschema` needs `encoding/json/jsontext`.

## Commands

Run everything from the repository root.

| Task | Command |
| --- | --- |
| Build the CLI (reports version `dev`) | `go build -o wippy ./cmd/wippy/` |
| Build the release-shaped CLI with its confinement helper | `make build-wippy-local` (writes `dist/wippy-<os>-<arch>`) |
| Lint | `make lint` |
| Lint a subtree | `make lint LINT_PACKAGES=./api/...` |
| Short test suite, as CI runs it | `make test` |
| Tests for one area | `go test ./api/... -race -short` |
| One test | `go test -race -short -run '^TestSentinelErrors$' ./runtime/lua/` |

Packages under `./runtime/...` and `./cmd/...` need the SQLite build tags:

```sh
go test -tags "fts5 sqlite_vec sqlite_preupdate_hook" -race -short ./runtime/lua/...
```

CI sets `SKIP_TEMPORAL_TESTS=1`, `SKIP_CLOUDSTORAGE_TESTS=1` and
`SKIP_DOCKER_TESTS=1`. Set them too unless those services are available.

`make test` runs in CI on Linux and Windows and stops at the first failing
package. On macOS, the workspace-lock tests in `cmd/wippy/cmd` and
`TestNativeDarwinConfinementWallUsesSingleProcessDomain` in
`service/exec/native` (under load) can fail. CI does not run `./cmd/...` on
macOS. If a failure there is unrelated to your change, say so in the PR and let
CI decide. The native exec suite has its own CI job on macOS:

```sh
go test -race -count=1 ./api/service/exec/... ./service/exec/native/...
```

Other targets, used for specific areas: `make test-integration`,
`make test-cdc-sqlite`, `make test-cdc-postgres` (needs
`WIPPY_CDC_IT_ADMIN_DSN` and `WIPPY_CDC_IT_REPL_DSN`), `make test-network`,
`make test-wasm-heavy`, `make test-optional-features`,
`make mutation MUTATE_DIR=<dir>`, and `./test.sh` for CDC.

## Layout

| Path | Contents |
| --- | --- |
| `api/` | Public interfaces and types. Must not import `service/` (enforced by depguard in `.golangci.yml`). |
| `system/` | Core systems: registry, process, supervisor, scheduler, topology, event bus, contracts, security |
| `service/` | Service implementations: SQL, KV store, queues, HTTP, WebSocket, exec, CDC, networking, Temporal, OTel |
| `runtime/` | Language runtimes: `lua/` (VM integration, modules, LSP, workflows), `wasm/`, `security/` |
| `cluster/` | Raft, gossip membership and internode relay |
| `boot/` | Startup, component loading and dependency wiring |
| `cmd/` | The `wippy` CLI (`cmd/wippy`) and the application host (`cmd/app`) |
| `internal/` | Shared internal packages |
| `tests/` | Integration suites, fixtures and generated mocks |
| `tools/` | Release, signing and packaging helpers |

## Conventions

- Every new file starts with an SPDX header:
  `// SPDX-License-Identifier: MPL-2.0` in Go,
  `# SPDX-License-Identifier: MPL-2.0` in YAML, shell and Makefiles,
  `<!-- SPDX-License-Identifier: MPL-2.0 -->` in Markdown.
- Tests live next to the code as `*_test.go` and use testify.
- Keep `make lint` clean; the linters include `errorlint`, `gosec`,
  `revive` and `staticcheck`. A `//nolint` directive must name the linter,
  for example `//nolint:gosec`.
- Wrap errors with `%w`.

## Do not change unless a maintainer asks

- `.github/workflows/release.yml`, `nightly.yml`, and the signing targets and
  `AZURE_*` variables in the `Makefile`.
- `tools/signrelease` and `tools/hubpublish`.
- Dependency versions in `go.mod` and `go.sum`; Dependabot opens those PRs.
- `tests/mock/`: regenerate with `make mock` instead of editing.
- Public types and behavior under `api/`, unless an issue has agreed the change.

## Commits and pull requests

- Use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/)
  with a scope that names the area, for example
  `fix(sqlite): release writer before WAL truncate`. Types in use: `feat`,
  `fix`, `perf`, `revert`, `docs`, `refactor`, `test`, `build`, `ci`, `chore`.
- PRs are usually squash-merged, so the PR title becomes the commit message.
  Give it the same format.
- Keep one logical change per PR. Put the commands you ran and their results in
  the PR description, including checks you could not run and why.
- Stage files by name. Do not commit `dist/`, `.wippy/` or local configuration.
  `.gitignore` ignores dotfiles (`.*`), so a new file under `.github/` needs
  `git add -f`.

## License and DCO

The runtime is licensed under the [Mozilla Public License 2.0](LICENSE).
Contributions are accepted under the same license and the
[Developer Certificate of Origin 1.1](https://github.com/wippyai/.github/blob/main/DCO.md). There is no CLA.

- Every commit needs a `Signed-off-by` trailer (`git commit -s`) from the
  person who certifies the DCO. The DCO check fails the pull request otherwise.
- An agent must not add a `Signed-off-by` for a person. Leave the sign-off to
  the person who reviewed the change and is submitting it.
