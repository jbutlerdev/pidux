#!/usr/bin/env bash
# scripts/integration.sh — one command for the whole pidux protocol-v2 test
# surface. Runs every suite, never aborts on the first red, and prints a
# single PASS/FAIL summary with the list of red surfaces.
#
# Red comes in two kinds and both are reported, never hidden:
#   FAIL        a contract assertion that is genuinely violated
#   RED(agent X) a v2 surface that agent X has not implemented yet (the Go
#               suite reports those as greppable skips so the harness stays
#               green-with-known-gaps)
#
# Nothing here edits another agent's files, and no step can leave processes
# behind: the Go suite kills its fake pi / fake language-server process groups
# in teardown (see daemon/internal/integration/harness_test.go).
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$PWD"
JOBS="${JOBS:-}"           # optional -run filter for the Go suite
VERBOSE="${VERBOSE:-1}"

declare -a NAME=() RESULT=() DETAIL=()
overall=0

record() { # name status detail
  NAME+=("$1"); RESULT+=("$2"); DETAIL+=("$3")
  [ "$2" = "FAIL" ] && overall=1
  return 0
}

run() { # name dir cmd...
  local name="$1" dir="$2"; shift 2
  local log; log="$(mktemp /tmp/pidux-int-XXXXXX.log)"
  echo "==> ${name}"
  if [ ! -d "$ROOT/$dir" ]; then
    echo "    SKIP (no $dir)"
    record "$name" SKIP "directory $dir does not exist yet"
    rm -f "$log"; return 0
  fi
  local rc=0
  ( cd "$dir" && "$@" ) >"$log" 2>&1 || rc=$?
  local reds; reds="$(grep -oE 'RED\(agent [A-E]\): [^—]*' "$log" | sort -u || true)"
  local nred; nred="$(printf '%s' "$reds" | grep -c 'RED(' || true)"
  if [ $rc -eq 0 ]; then
    echo "    PASS${nred:+ (${nred} red surface(s))}"
    printf '%s\n' "$reds" | sed '/^$/d; s/^/      /'
    record "$name" PASS "$reds"
  else
    echo "    FAIL (exit $rc) — tail:"
    tail -n 25 "$log" | sed 's/^/      /'
    printf '%s\n' "$reds" | sed '/^$/d; s/^/      /'
    record "$name" FAIL "$(printf '%s\n%s' "$reds" "$(tail -n 5 "$log" | tr '\n' ' ')")"
  fi
  KEEP_LOGS=${KEEP_LOGS:-}
  if [ -n "$KEEP_LOGS" ]; then mv "$log" "/tmp/pidux-int-$(echo "$name" | tr ' /' '__').log"; else rm -f "$log"; fi
  return 0
}

# --- 1. daemon: vet + race tests (the integration contract suite lives here) ---
GOTEST_ARGS=(-race -count=1)
[ "$VERBOSE" = "1" ] && GOTEST_ARGS+=(-v)
[ -n "$JOBS" ] && GOTEST_ARGS+=(-run "$JOBS")

# go test on ./... would compile every agent's in-flight package; a broken
# sibling package must not hide the integration results, so the integration
# package is always run explicitly as well.
run "daemon: go vet ./..." daemon go vet ./...
run "daemon: go test -race ./... (all packages)" daemon go test "${GOTEST_ARGS[@]}" ./...
run "daemon: go test -race ./internal/integration (contract suite)" \
    daemon go test "${GOTEST_ARGS[@]}" ./internal/integration/

# --- 2. pi extension suites (node's own test runner, no build step) ---
# --import registers the ".js" -> ".ts" resolver (pidux-ide/test/pidux/tsJsResolver.mjs):
# the client's value imports use .js specifiers because that is what the compiler
# and the extension host understand, and plain node has no idea a .js name may
# exist only as TypeScript. Without the hook, src/remoteFsProvider.ts — the file
# holding the rename-CAS and path-splitting guards — does not load, and its whole
# suite is silently absent from the run.
TS_HOOK="$PWD/pidux-ide/test/pidux/registerTsHooks.mjs"
NODE_TEST=(node --experimental-strip-types --import "$TS_HOOK" --test '**/*.test.ts' '*.test.ts')
# Scoped to the involved-mode gate this branch adds; the rest of the directory
# is main's extensions and their tests are main's job.
run "pi extension: node --test (involved-mode gate)" pidux-extensions \
    node --experimental-strip-types --test pidux-approval.test.ts
run "pidux-ide/extensions/pidux-hub: node --test (agent D)" \
    pidux-ide/extensions/pidux-hub "${NODE_TEST[@]}"
# No '**' here. The workbench read-models live at test/pidux/unit, but the cwd
# for this run is the fork's root, where '**/*.test.ts' matches vscode's own
# 3,600-odd test files — which need the AMD loader, not node's runner, so the
# job either mass-fails or runs for hours. Name the directory instead.
run "pidux-ide/src/vs/workbench/contrib/pidux: node --test (agent E)" \
    pidux-ide node --experimental-strip-types --import "$TS_HOOK" --test 'test/pidux/unit/*.test.ts'

# --- 3. playwright e2e (skipped unless the harness deps + a build exist) ---
if [ -d pidux-ide/test/e2e ] && [ -x pidux-ide/node_modules/.bin/playwright ]; then
  run "pidux-ide: playwright e2e" pidux-ide node_modules/.bin/playwright test test/e2e/pidux.spec.ts
else
  record "pidux-ide: playwright e2e" SKIP "playwright not installed (npm i -D @playwright/test in pidux-ide/)"
  echo "==> pidux-ide: playwright e2e — SKIP (playwright not installed)"
fi

# --- summary ---
echo
echo "================ pidux integration summary ================"
for i in "${!NAME[@]}"; do
  printf '%-58s %s\n' "${NAME[$i]}" "${RESULT[$i]}"
done
echo "-----------------------------------------------------------"
ALLREDS="$(for i in "${!NAME[@]}"; do printf '%s\n' "${DETAIL[$i]}"; done \
  | grep -oE 'RED\(agent [A-E]\): [^—]*' | sort -u || true)"
if [ -n "$ALLREDS" ]; then
  echo "RED surfaces (unimplemented — owned by the named agent):"
  printf '%s\n' "$ALLREDS" | sed '/^$/d; s/^/  /'
fi
if [ $overall -eq 0 ]; then
  echo "RESULT: PASS"
else
  echo "RESULT: FAIL"
fi
echo "==========================================================="
exit $overall
