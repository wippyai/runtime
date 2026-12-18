<!-- SPDX-License-Identifier: MPL-2.0 -->

# Contributing to the Wippy runtime

If you work through a coding agent, point it at [AGENTS.md](AGENTS.md).

## Pick something to work on

- [`good first issue`](https://github.com/wippyai/runtime/labels/good%20first%20issue):
  small, self-contained changes.
- [`agent-ready`](https://github.com/wippyai/runtime/labels/agent-ready):
  issues that name the files, the change and the command that must pass.
- For anything larger, open an issue or a
  [discussion](https://github.com/wippyai/runtime/discussions) first to agree
  on the approach.

Comment on the issue to say you are taking it.

## Set up

You need Go (the version in `go.mod`; `GOTOOLCHAIN=auto` fetches it), Git,
Make and a C compiler for CGO.

```sh
git clone https://github.com/<you>/runtime.git
cd runtime
go build -o wippy ./cmd/wippy/
```

## Test

```sh
make lint
make test
```

While you work, run the packages you touched, for example
`go test ./service/sql/... -race -short`. AGENTS.md lists the build tags and
environment variables some packages need.

## Pull requests

1. Branch from `main`; keep one logical change per PR.
2. Add or update tests for changed behavior.
3. Use a [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/)
   title, for example `fix(http): close idle connections on shutdown`.
4. Fill in the pull request template, including the commands you ran.
5. CI must pass. A maintainer reviews and merges.

## License and sign-off

Contributions are accepted under the [MPL-2.0](LICENSE) and the
[Developer Certificate of Origin 1.1](https://github.com/wippyai/.github/blob/main/DCO.md).
There is no CLA.

Sign off every commit with `git commit -s`, which adds a `Signed-off-by`
trailer with your name and email. A pull request with an unsigned commit fails
the DCO check. To sign off commits already on your branch, run
`git rebase --signoff main`.

New files need the `SPDX-License-Identifier: MPL-2.0` header.

## Security

Do not report vulnerabilities in public issues. See [SECURITY.md](SECURITY.md).

## Conduct

This project follows the
[Wippy code of conduct](https://github.com/wippyai/.github/blob/main/.github/CODE_OF_CONDUCT.md).
