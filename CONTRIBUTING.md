# Contributing

Issues and pull requests are welcome. For anything larger than a bug
fix, open an issue first.

## Development

Go 1.26 or later is required. The local check is:

```sh
GOWORK=off GOFLAGS=-mod=readonly make check
```

It runs gofmt, `go mod tidy -diff`, vet, the dependency check, staticcheck,
govulncheck and the race tests. CI runs the same steps on Go 1.26.x and the
current stable release.

## Pull requests

- Keep the change focused.
- Add or update tests. Tests are table-driven and run offline.
- Note user-visible changes under *Unreleased* in `CHANGELOG.md`.

## Releases

The user cuts releases: `make release VERSION=vX.Y.Z`, with the changelog's
*Unreleased* section written. It dates the section, commits, guards the
tag, writes it with the section as its message, and pushes the branch and
the tag in one atomic push. A pushed tag is permanent, so
`make release-guard TAG=vX.Y.Z` is worth running first.
