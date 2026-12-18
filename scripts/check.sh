#!/usr/bin/env bash
# The checks a change must pass before it goes into a pull request.
#
# It works from a fresh clone on Ubuntu with Go installed, and it scopes itself
# to what changed against the merge base with origin/main (committed,
# uncommitted and untracked files), so a docs-only change does not compile Go:
#
#   Go trees, go.mod, lint and deadcode config  gofmt, build, vet (also with
#                                               -tags sandbox), golangci-lint,
#                                               deadcode, every package test that
#                                               needs no database, and the tests
#                                               of changed packages that do
#   Markdown or site/                           make site (fails on a dead link)
#   deployments/helm or monitoring              make helm-check, when helm is
#                                               installed
#
# Packages that need PostgreSQL use AKF_TEST_ADMIN_DSN (and AKF_TEST_APP_DSN).
# When it is unset and Docker is available, the script starts the Compose
# database with `make demo-postgres`; otherwise it fails and says how to get
# one, because a database test that did not run is not a pass.
#
# What it leaves to CI, because it takes longer than about two minutes: the
# race-enabled suite across PostgreSQL 17 to 19, the banking showcase, live
# Temporal, kind, gosec and gitleaks. `make check` runs the full suite locally.
#
# CHECK_ALL=1 checks everything, as if every file had changed.
# CHECK_BASE=<rev> compares against that revision instead of the merge base.
#
# Exit status: 0 when every check passed, 1 when one failed. Every check runs
# even after a failure, and the summary at the end lists the failures.
set -uo pipefail

cd "$(git rev-parse --show-toplevel)" || exit 1
export PATH="$PATH:/usr/local/go/bin"

GOLANGCI_LINT_VERSION=v2.15.0 # keep in step with .github/workflows/ci.yml
DEADCODE_VERSION=v0.53.0      # keep in step with .github/workflows/ci.yml

# `go run tool@version` would otherwise build the tool with the older Go that
# its own go.mod names, and that Go cannot load this module's packages.
toolchain=$(go env GOVERSION)

failures=()
skipped=()

run() {
	local name=$1
	shift
	echo "==> $name"
	if ! "$@"; then
		echo "FAIL: $name" >&2
		failures+=("$name")
	fi
}

# --- What changed --------------------------------------------------------

base=${CHECK_BASE:-}
if [ -z "$base" ] && [ "${CHECK_ALL:-}" != 1 ]; then
	base=$(git merge-base HEAD origin/main 2>/dev/null || true)
fi
if [ -n "$base" ] && [ "${CHECK_ALL:-}" != 1 ] && ! git rev-parse --verify -q "$base^{commit}" >/dev/null; then
	# Checking nothing against an unknown base would look like a pass.
	echo "check.sh: base revision '$base' does not exist here; fetch it or set CHECK_ALL=1" >&2
	exit 1
fi
if [ -z "$base" ] || [ "${CHECK_ALL:-}" = 1 ]; then
	changed=$(git ls-files)
	scope="all files"
else
	changed=$({
		git diff --name-only "$base" --
		git ls-files --others --exclude-standard
	} | sort -u)
	scope="changes since $(git rev-parse --short "$base")"
fi
echo "check.sh: $scope"

has() { grep -qE "$1" <<<"$changed"; }

go_changed=0
# Any file under a Go tree can be embedded or read by a test, and the root
# files configure lint, deadcode and this script.
has '\.go$|^go\.(mod|sum)$|^(cmd|internal|sdk|migrations|schemas|examples)/|^\.github/deadcode\.allow$|^\.golangci\.ya?ml$|^Makefile$|^scripts/check\.sh$' && go_changed=1
docs_changed=0
has '\.md$|^site/|^docs/' && docs_changed=1
helm_changed=0
has '^deployments/(helm|monitoring)/' && helm_changed=1

# --- Go ------------------------------------------------------------------

gofmt_changed() {
	local files out
	files=$(grep -E '\.go$' <<<"$changed" | while read -r f; do [ -f "$f" ] && echo "$f"; done)
	[ -n "$files" ] || return 0
	# shellcheck disable=SC2086 # one file per word
	out=$(gofmt -l $files) || return 1
	if [ -n "$out" ]; then
		echo "not gofmt-formatted (run gofmt -w):" >&2
		echo "$out" >&2
		return 1
	fi
}

golangci_lint() {
	# An installed golangci-lint of the pinned version is used as is; any
	# other is not, because a different version reports different findings.
	if command -v golangci-lint >/dev/null 2>&1 &&
		golangci-lint version 2>/dev/null | grep -q "version ${GOLANGCI_LINT_VERSION#v} "; then
		golangci-lint run ./...
	else
		GOTOOLCHAIN=$toolchain go run "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$GOLANGCI_LINT_VERSION" run ./...
	fi
}

deadcode_diff() {
	local tmp
	tmp=$(mktemp -d)
	GOTOOLCHAIN=$toolchain go run "golang.org/x/tools/cmd/deadcode@$DEADCODE_VERSION" ./... >"$tmp/dead.out" || {
		rm -rf "$tmp"
		return 1
	}
	sed -n 's/^\([^:]*\):.*unreachable func: \(.*\)$/\1 \2/p' "$tmp/dead.out" | sort >"$tmp/dead.norm"
	sort .github/deadcode.allow >"$tmp/allow.norm"
	if ! diff -u "$tmp/allow.norm" "$tmp/dead.norm"; then
		echo "unreachable functions differ from .github/deadcode.allow (see AGENTS.md)" >&2
		rm -rf "$tmp"
		return 1
	fi
	rm -rf "$tmp"
}

# Test packages split by whether their tests need PostgreSQL: a test binary
# that links internal/testutil, or a test that reads AKF_TEST_ADMIN_DSN itself.
module=$(go list -m 2>/dev/null)
split_packages() {
	go list -test -f '{{if eq .Name "main"}}{{.ImportPath}}|{{join .Deps " "}}{{end}}' ./... |
		awk -F'|' -v m="$module/internal/testutil" '
			$1 ~ /\.test$/ {
				p = $1; sub(/\.test$/, "", p)
				db = 0; n = split($2, d, " ")
				for (i = 1; i <= n; i++) if (d[i] == m) db = 1
				print (db ? "db " : "pure ") p
			}'
}

needs_db_env() {
	# A package whose tests read the DSN without internal/testutil.
	local dir=$1
	grep -lq 'AKF_TEST_ADMIN_DSN' "$dir"/*_test.go 2>/dev/null
}

ensure_database() {
	if [ -n "${AKF_TEST_ADMIN_DSN:-}" ]; then
		return 0
	fi
	# internal/testutil falls back to the local socket in /var/run/postgresql.
	if command -v pg_isready >/dev/null 2>&1 && pg_isready -q -h /var/run/postgresql 2>/dev/null; then
		return 0
	fi
	if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
		echo "AKF_TEST_ADMIN_DSN is unset; starting the Compose database (make demo-postgres)"
		make demo-postgres || return 1
		export AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
		export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
		return 0
	fi
	cat >&2 <<-'EOF'
		These packages need PostgreSQL 17 to 19 with pgvector, and no database is set.
		Start one with `make demo-postgres` (Docker), or follow
		docs/runbooks/local-development.md and set AKF_TEST_ADMIN_DSN.
	EOF
	return 1
}

go_tests() {
	local pure=() db=() line kind pkg dir rel
	while read -r kind pkg; do
		rel=${pkg#"$module"}
		dir=.${rel}
		[ "$rel" = "$pkg" ] && dir=.
		if [ "$kind" = pure ] && ! needs_db_env "$dir"; then
			pure+=("$dir")
		else
			# A database package runs when its own directory changed, when
			# CHECK_ALL is set, or for storage when a migration changed.
			if [ "${CHECK_ALL:-}" = 1 ] || grep -qE "^${dir#./}/([^/]+|testdata/.*)$" <<<"$changed" ||
				{ [ "$dir" = ./internal/storage/postgres ] && has '^migrations/'; }; then
				db+=("$dir")
			fi
		fi
	done < <(split_packages)

	local rc=0
	if [ ${#pure[@]} -gt 0 ]; then
		echo "--- ${#pure[@]} packages without a database"
		go test -count=1 "${pure[@]}" || rc=1
	fi
	if [ ${#db[@]} -gt 0 ]; then
		echo "--- changed packages that need PostgreSQL: ${db[*]}"
		if ensure_database; then
			go test -count=1 -p 1 "${db[@]}" || rc=1
		else
			rc=1
		fi
	fi
	return $rc
}

if [ $go_changed = 1 ]; then
	run "gofmt" gofmt_changed
	run "go build" go build ./...
	run "go vet" go vet ./...
	run "go vet -tags sandbox" go vet -tags sandbox ./...
	run "golangci-lint $GOLANGCI_LINT_VERSION" golangci_lint
	run "deadcode" deadcode_diff
	run "go test" go_tests
fi

# --- Docs and chart ------------------------------------------------------

if [ $docs_changed = 1 ]; then
	run "make site (documentation links)" make site
fi

if [ $helm_changed = 1 ]; then
	if command -v helm >/dev/null 2>&1; then
		run "make helm-check" make helm-check
	else
		skipped+=("make helm-check: helm is not installed; CI runs it")
	fi
fi

# --- Summary -------------------------------------------------------------

echo
if [ ${#skipped[@]} -gt 0 ]; then
	for s in "${skipped[@]}"; do echo "skipped: $s"; done
fi
if [ ${#failures[@]} -gt 0 ]; then
	echo "check.sh: ${#failures[@]} failed: ${failures[*]}" >&2
	exit 1
fi
echo "check.sh: all checks passed"
