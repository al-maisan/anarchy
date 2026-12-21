# Security policy

## Reporting a problem

Please report security problems privately through GitHub's
[private vulnerability reporting](https://github.com/al-maisan/anarchy/security/advisories/new)
("Report a vulnerability" in the Security tab). Do not open a public issue
with details.

If you cannot use that, open an issue that only says
"please contact me about a security matter", nothing more.

Please never include host names, addresses, logs or configuration of a real
installation in a report; use `example.org` and synthetic data.

## What to expect

- One maintainer, best effort. The first answer usually comes within 7 days.
- Coordinated disclosure: 90 days by default, shorter or longer by agreement.
- Fixes are prepared in a private advisory fork, shipped to known
  installations, then published.
- Fixes are made for the latest release only.

## Signing key

Commits on `main` (one squash commit per change), release tags and release
checksums are signed with the maintainer's
OpenPGP key `753B 6ECF 2B45 8FF3 D19D  568C 1E0A 2883 97AE 739E`, published
on the GitHub account that owns this repository (its `.gpg` key list). A
change of key is announced in this file, in a commit signed with the old key.
