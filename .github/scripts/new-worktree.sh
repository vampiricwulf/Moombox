#!/usr/bin/env bash
# Make a worktree that can build and run the tests straight away.
#
#   new-worktree.sh <branch> [<start-point>]
#
# Creates branch <branch> from <start-point> (default: main) in
# .worktrees/<branch, with each / turned into -> under the main checkout, then
# gives it what git does not carry:
#
#   - the player fixtures in internal/cipher/testdata/, copied from the main
#     checkout: real YouTube players, which some tests read and skip without;
#   - web/tests/node_modules, by `npm ci` there, so the DOM suites run.
#
# It ends with `go build ./...` as proof. Run it from anywhere inside the
# repository. It deletes nothing and refuses a branch or directory that
# exists.
#
# jspage's `npm test` and its build need `npm ci --ignore-scripts` in the
# worktree's jspage/; this script leaves that to whoever updates what is in
# there.
set -euo pipefail

case ${1:-} in
-h | --help)
	sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p;}' "$0" >&2
	exit 2
	;;
-*)
	echo "new-worktree.sh: a branch name cannot start with -" >&2
	exit 2
	;;
esac

[ "$#" -ge 1 ] && [ "$#" -le 2 ] || {
	echo "usage: new-worktree.sh <branch> [<start-point>]" >&2
	exit 2
}
branch=$1
start=${2:-main}

# The main checkout is the parent of the git directory all worktrees share.
main=$(cd "$(git rev-parse --git-common-dir)/.." && pwd)
wt=$main/.worktrees/${branch//\//-}

[ ! -e "$wt" ] || {
	echo "new-worktree.sh: $wt already exists" >&2
	exit 1
}

cd "$main"
git worktree add -b "$branch" "$wt" "$start"

copied=0
while read -r f; do
	[ -n "$f" ] || continue
	mkdir -p "$wt/$(dirname "$f")"
	cp -- "$f" "$wt/$f"
	copied=$((copied + 1))
done <<<"$(git ls-files --others --ignored --exclude-standard -- internal/cipher/testdata/)"
echo "player fixtures copied: $copied"

if [ "$copied" -eq 0 ]; then
	echo "new-worktree.sh: the main checkout has no player fixtures, so the tests that read one will skip; fetch-cipher-fixture.sh in the worktree downloads one" >&2
fi

if command -v npm >/dev/null 2>&1; then
	(cd "$wt/web/tests" && npm ci --silent --no-audit --no-fund)
else
	echo "new-worktree.sh: npm not found, so the frontend DOM suites will skip" >&2
fi

if [ -z "${GOTMPDIR:-}" ] && command -v cygpath >/dev/null 2>&1; then
	# See local-gate.sh for why Go gets its own temp directory, spelled the
	# Windows way.
	mkdir -p "$main/.superpowers/gotmp"
	GOTMPDIR=$(cygpath -w "$main/.superpowers/gotmp")
	export GOTMPDIR
fi

# Clear the cookie copies a hard-killed live-test run left (live-tests.sh).
bash "$wt/.github/scripts/live-tests.sh" --sweep || true

cd "$wt"
go build ./...
echo "READY $wt"
