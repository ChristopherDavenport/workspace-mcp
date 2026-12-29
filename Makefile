GO ?= go
STATICCHECK ?= $(GO) run honnef.co/go/tools/cmd/staticcheck@latest
GOVULNCHECK ?= $(GO) run golang.org/x/vuln/cmd/govulncheck@latest

.PHONY: build deps test vet fmt tidy tidy-check lint vuln check \
	release-guard release release-commit clean

build:
	$(GO) build ./...

# The module must build from agenttool, agentworkspace, agentpolicy,
# openresponses and the standard library alone. Each of those brings its
# own dependencies, which are its choice and not this module's, so they
# are allowed only as what those four require: agentpolicy imports
# agentturn for its turn types, so agentturn comes in through it and is
# allowed here alone (the grep stops at the module paths and their
# subpackages).
#
# The MCP Go SDK, which connect and offer speak MCP through, is the one
# more, with what the SDK itself requires: its JSON and schema packages
# and the golang.org/x modules it uses. They are allowed as the SDK's
# dependencies and no further.
#
# toolbundle, which bundle builds the command line form of the tools
# with, comes in with agentskill, which it writes the skill with, and
# agentskill's YAML parser. Those three are allowed here and nothing
# they bring in beyond that.
#
# agentredact's secrets module, which internal/redact filters the output of
# servers and units with, is allowed as that one module and not the rest of agentredact: it
# imports the standard library alone.
#
# mvdan.cc/sh, the parser of bash's grammar tools reads a command line
# with, is allowed as its syntax package and the fileutil package that
# one imports, and nothing else of it.
deps:
	@deps=$$($(GO) list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./... \
	  | grep -v '^github.com/ChristopherDavenport/workspace-mcp' \
	  | grep -v '^github.com/ChristopherDavenport/toolbundle' \
	  | grep -v '^github.com/ChristopherDavenport/agentskill' \
	  | grep -v '^go.yaml.in/yaml/v3' \
	  | grep -v '^github.com/ChristopherDavenport/agenttool' \
	  | grep -v '^github.com/ChristopherDavenport/agentworkspace' \
	  | grep -v '^github.com/ChristopherDavenport/agentecosystem$$' \
	  | grep -v '^github.com/ChristopherDavenport/agentecosystem/lsp' \
	  | grep -v '^github.com/ChristopherDavenport/agentecosystem/checks' \
	  | grep -v '^github.com/ChristopherDavenport/agentecosystem/reader' \
	  | grep -v '^github.com/ChristopherDavenport/agentecosystem/project' \
	  | grep -v '^github.com/ChristopherDavenport/agentecosystem/workspacemd' \
	  | grep -v '^github.com/ChristopherDavenport/agentecosystem/internal/' \
	  | grep -v '^github.com/ChristopherDavenport/agentpolicy' \
	  | grep -v '^github.com/ChristopherDavenport/openresponses' \
	  | grep -v '^github.com/ChristopherDavenport/agentturn\(/tools/tasks\)\?$$' \
	  | grep -v '^github.com/ChristopherDavenport/agentredact/secrets$$' \
	  | grep -v '^github.com/modelcontextprotocol/go-sdk' \
	  | grep -v '^github.com/google/jsonschema-go' \
	  | grep -v '^github.com/segmentio/asm' \
	  | grep -v '^github.com/segmentio/encoding' \
	  | grep -v '^github.com/yosida95/uritemplate/v3' \
	  | grep -v '^golang.org/x/oauth2' \
	  | grep -v '^golang.org/x/sync' \
	  | grep -v '^golang.org/x/sys/cpu$$' \
	  | grep -v '^golang.org/x/time' \
	  | grep -v '^mvdan.cc/sh/v3/syntax$$' \
	  | grep -v '^mvdan.cc/sh/v3/fileutil$$' \
	  || true); \
	  test -z "$$deps" || { echo "module depends on: $$deps"; exit 1; }

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

# Fails when a file is not gofmt-formatted, so the check says which.
fmt:
	gofmt -l . && test -z "$$(gofmt -l .)"

tidy:
	$(GO) mod tidy

# Fails when go mod tidy would change go.mod or go.sum, without writing,
# so a stray dependency shows up in make check and not only in CI's diff.
tidy-check:
	$(GO) mod tidy -diff

lint:
	$(STATICCHECK) ./...

vuln:
	$(GOVULNCHECK) ./...

# Everything CI runs.
check: fmt tidy-check vet deps lint vuln test

# Checks one tag is safe to push, before it is pushed. A pushed tag is
# permanent: the proxy and the checksum database keep the version
# forever, so this is the last point at which a mistake is free:
#   make release-guard TAG=v0.1.0
release-guard:
	@test -n "$(TAG)" || { echo "usage: make release-guard TAG=<tag>"; exit 1; }
	@scripts/release-guard.sh "$(TAG)"

# Cut a release:
#
#   make release VERSION=v0.1.0
#
# The changelog's Unreleased section is dated and becomes the release
# commit, which is checked and committed; the tag is guarded, then written
# with the changelog section as its message, and the branch and the tag
# are pushed in one atomic push. Nothing is public until that last line.
# If a guard refuses, undo with git reset --hard HEAD~1 and git tag -d.
release: release-commit
	@scripts/release-guard.sh "$(VERSION)"
	@notes="$$(scripts/release-notes.sh $(VERSION))" || exit 1; \
	 git tag -a $(VERSION) -m "$$notes"
	git push origin --atomic HEAD $(VERSION)

# Dates the changelog, checks everything, commits. Nothing here is pushed,
# so a failure costs a git reset and no more. TRAILER, when set, is
# appended to the commit message.
#
# The changelog is dated through a temp file rather than sed -i, which is
# a GNU-ism: BSD sed reads the argument after -i as a backup suffix, so
# the GNU spelling fails outright on macOS, where these releases are cut.
# The temp file is removed if sed dies, so a failed run leaves nothing
# untracked behind for the clean-tree gate to trip over next time.
release-commit:
	@test -n "$(VERSION)" || { echo "usage: make release VERSION=vX.Y.Z"; exit 1; }
	@grep -q '^## Unreleased$$' CHANGELOG.md || { echo "CHANGELOG.md has no Unreleased section"; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "working tree is not clean"; exit 1; }
	sed 's/^## Unreleased$$/## $(VERSION) - '"$$(date +%F)"'/' CHANGELOG.md > CHANGELOG.md.tmp \
	  && mv CHANGELOG.md.tmp CHANGELOG.md \
	  || { rm -f CHANGELOG.md.tmp; exit 1; }
	$(MAKE) tidy
	$(MAKE) check
	git add -A && git commit -q -m "Release $(VERSION)" $(if $(TRAILER),-m "$(TRAILER)")

clean:
	rm -rf .cache
