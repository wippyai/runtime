<!-- SPDX-License-Identifier: MPL-2.0 -->

# Contributing to the Wippy runtime

Thanks for helping. This guide covers the short path from an issue to a merged
pull request. If you work through an AI coding agent, point it at
[AGENTS.md](AGENTS.md); it has the exact commands and conventions.

## Pick something to work on

- Issues labeled [`good first issue`](https://github.com/wippyai/runtime/labels/good%20first%20issue)
  are small and self-contained.
- Issues labeled [`agent-ready`](https://github.com/wippyai/runtime/labels/agent-ready)
  name the files to read, the change to make and the command that must pass.
  They are written so a coding agent can finish them with a person reviewing.
- For anything larger, open an issue or a
  [discussion](https://github.com/wippyai/runtime/discussions) first so we can
  agree on the approach before you write code.

Comment on the issue to say you are taking it.

## Set up

You need Go (the version in `go.mod`; the default `GOTOOLCHAIN=auto` fetches
it), Git, Make and a C compiler for CGO.

```sh
git clone https://github.com/<you>/runtime.git
cd runtime
go build -o wippy ./cmd/wippy/
./wippy version
```

## Test

```sh
make lint
make test
```

`make test` takes several minutes. While you work, run the packages you touched,
for example `go test ./service/sql/... -race -short`. AGENTS.md lists the build
tags and environment variables some packages need.

## Pull requests

1. Branch from `main` and keep the change focused.
2. Add or update tests for changed behavior.
3. Use a [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/)
   title such as `fix(http): close idle connections on shutdown`.
4. Fill in the pull request template, including the commands you ran.
5. CI must pass. A maintainer reviews and merges.

New files need the `SPDX-License-Identifier: MPL-2.0` header. Contributions
are accepted under the [MPL-2.0](LICENSE) and the
[Developer Certificate of Origin 1.1](https://github.com/wippyai/.github/blob/main/DCO.md). There is no CLA. Sign off
every commit with `git commit -s`, which adds a `Signed-off-by` trailer with
your name and email; the DCO check fails a pull request with an unsigned commit.
To sign off commits already on your branch, run `git rebase --signoff main`.

## Response times

[PENDING JD/JOHN] Maintainers aim to reply to issues within 24 hours and review
PRs within 48 hours.

## Security

Do not report vulnerabilities in public issues. See [SECURITY.md](SECURITY.md).

## Conduct

This project follows the
[Wippy code of conduct](https://github.com/wippyai/.github/blob/main/.github/CODE_OF_CONDUCT.md).
