<!-- SPDX-License-Identifier: MPL-2.0 -->

# Security policy

## Report a vulnerability

Do not open a public issue, discussion or pull request for a security problem.

Report it privately on GitHub: open this repository's **Security** tab and
choose **Report a vulnerability**. If you cannot use GitHub, email
[team@spiralscout.com](mailto:team@spiralscout.com).

Include:

- the affected version (`wippy version`) and operating system
- what an attacker can do and what access they need
- steps, a configuration or Lua code that reproduces it
- logs, with tokens, keys and personal data removed

## Supported versions

| Version | Security fixes |
| --- | --- |
| Latest release (`v0.3.x`, for example `v0.3.74a`) | Yes |
| Older releases | No |
| Nightly builds (`nightly-*`) | No |

Fixes ship in a new release. Check that the problem still exists in the latest
release before you report it.

## What to expect

- We acknowledge the report within [PENDING JD/JOHN: number of business days].
- We confirm the problem, work on a fix, and agree a disclosure date with you.
- We publish a GitHub security advisory for this repository when the fix is
  released, and credit you unless you ask us not to.

Please keep the details private until the advisory is published.
