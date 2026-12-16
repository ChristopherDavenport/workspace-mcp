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
The same release can run on GitHub instead of here, from the Actions tab's
*Cut release* or with

```sh
gh workflow run cut-release.yml -f version=v0.1.0 -f dry_run=true
```

`dry_run` does everything, `make check` included, but publish; leave it
out to release. An optional `trailer` ends the release commit. The job
runs `make release` on `main` and publishes the GitHub release itself,
since a push made by a workflow does not start the release workflow.
