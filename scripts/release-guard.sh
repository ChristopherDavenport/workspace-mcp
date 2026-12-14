#!/usr/bin/env bash
# Checks a tag is safe to push before it is pushed. A pushed tag is
# permanent: the module proxy and the checksum database keep the version
# forever, so a mistake can only be retracted, never withdrawn.
#
#   scripts/release-guard.sh v0.0.7
#
# Exits non-zero, with the reason, if the tag would publish a version that
# sorts below one already released.

set -euo pipefail

TAG="${1:-}"

die() { echo "release-guard: $*" >&2; exit 1; }
ok()  { echo "  ok  $*"; }

[ -n "$TAG" ] || die "usage: $0 <tag>"

# Newest version wins a version sort; -V orders v0.0.9 before v0.0.10.
newest() { sort -V | tail -1; }

echo "release-guard: $TAG"

# --- Repository state -------------------------------------------------
[ -z "$(git status --porcelain)" ] || die "working tree is dirty; commit or stash first"
ok "working tree clean"

# --- What origin has published ----------------------------------------
# The version floor has to come from what is published, not from what
# this checkout happens to know. A clone that has not fetched recently
# carries a stale floor, and a version that sorts below one already on
# the proxy is the one mistake with no remedy.
#
# git ls-remote is read-only, so unlike a git fetch --tags at the top of
# a check it does not mutate the caller's tag state as a side effect.
#
# It fails closed. If origin cannot be reached then the push could not
# have succeeded either, so refusing costs a release nothing, while a
# silent fallback to local tags would reinstate the stale floor on
# precisely the day the network is unreliable.
REMOTE_LS="$(git ls-remote --tags origin 2>&1)" \
  || die "cannot read the published tags from origin:
            $REMOTE_LS
            The floor is what origin has published, so there is no safe answer
            without it, and a push could not have succeeded either."

# ls-remote returns the peeled ^{} refs alongside the tags; drop them.
REMOTE_TAGS="$(printf '%s\n' "$REMOTE_LS" | sed -e 's|.*refs/tags/||' -e '/\^{}$/d')"

# The floor is the union of local and remote. Remote alone would break
# make release: it writes the tag locally and does not push until the
# end, so the checks below still have to see local tags.
ALL_TAGS="$( { git tag -l; printf '%s\n' "$REMOTE_TAGS"; } | sort -u )"

# Tags matching a pattern, from that union. grep exits 1 on no match,
# which errexit would take as a failure, so the empty case is explicit.
matching() { printf '%s\n' "$ALL_TAGS" | grep -E "$1" || true; }
ok "read the published tags from origin"

git rev-parse -q --verify "refs/tags/$TAG" >/dev/null \
  && die "tag $TAG already exists locally"
printf '%s\n' "$REMOTE_TAGS" | grep -qxF -- "$TAG" \
  && die "tag $TAG already exists on origin"
ok "tag is new"

# --- Version already released -----------------------------------------
# With no release published yet the floor is empty, and any version
# sorts above it: the comparison below passes on the first release.
LATEST="$(matching '^v' | newest)"
case "$TAG" in
  v*)
    [ "$(printf '%s\n%s\n' "$LATEST" "$TAG" | newest)" = "$TAG" ] \
      || die "$TAG does not sort above the current release $LATEST"
    ok "$TAG is newer than ${LATEST:-every published release (there is none yet)}"
    ;;

  *)
    die "unrecognised tag shape: $TAG (expected vX.Y.Z)"
    ;;
esac

echo "release-guard: $TAG is safe to push"
