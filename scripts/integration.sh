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
    # A Go failure interleaves its own output with the daemon's request logging, so the tail of the
    # log is usually somebody else's GET line — a FAIL report that cannot name the test is not a
    # report. Print the lines that do (the test name, the file:line, the message, a race), then the
    # tail for context.
    echo "    FAIL (exit $rc) — what failed:"
    grep -E '^\s*--- FAIL:|^--- FAIL:|^\s+[^ ]+_test\.go:[0-9]+:|^(panic|fatal error|WARNING: DATA RACE)' "$log" | head -n 60 | sed 's/^/      /'
    echo "    …tail:"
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

# --- 3. real-host smoke: the adapters inside a real extension host, against a
# real daemon. This is the only surface that can say whether a save really goes
# through the compare-and-swap or whether a language server was handed a usable
# cwd — the node suites cannot import "vscode" — and it is what found the bugs
# the mocks agreed with (the doubled language-server root, ENOENT treated as
# fatal on save, a status badge that never repainted). It self-skips with the
# reason when its four prerequisites are absent, so it stays honest on a box
# that only has the Go tree: a "SKIP (no built workbench)" line is a fact, an
# unrunnable check nobody remembers to run is a rumour.
SMOKE_SKIP=""
SMOKE_URL="${PIDUX_SMOKE_URL:-http://127.0.0.1:8899}"
[ -f pidux-ide/test/pidux/smoke.sh ] || SMOKE_SKIP="test/pidux/smoke.sh is missing"
[ -z "$SMOKE_SKIP" ] && [ ! -d pidux-ide/.build/electron ] && SMOKE_SKIP="no built workbench (.build/electron — run the fork's electron task first)"
[ -z "$SMOKE_SKIP" ] && [ -z "${DISPLAY:-}" ] && SMOKE_SKIP="no DISPLAY (run under xvfb-run)"
if [ -z "$SMOKE_SKIP" ] && ! curl -fsS -m 3 -o /dev/null "$SMOKE_URL/api/health" 2>/dev/null; then
  SMOKE_SKIP="no piduxd answering $SMOKE_URL/api/health"
fi
if [ -n "$SMOKE_SKIP" ]; then
  echo "==> pidux-ide: real-host smoke (extension host + real daemon)"
  echo "    SKIP ($SMOKE_SKIP)"
  record "pidux-ide: real-host smoke (extension host + real daemon)" SKIP "$SMOKE_SKIP"
else
  run "pidux-ide: real-host smoke (extension host + real daemon)" pidux-ide bash test/pidux/smoke.sh
fi

# --- 4. playwright e2e (skipped unless the harness deps + a build exist) ---
# Not `run`: playwright exits 0 when every test in the file skipped — and every
# one of them skipped the first time this was wired up, so the harness printed
# PASS for a suite that ran nothing. The specs skip themselves with a reason
# ("e2e environment unavailable: …"), so a suite that ran zero tests is reported
# as a SKIP carrying that reason, never as a PASS.
PW_NAME="pidux-ide: playwright e2e"
if [ ! -d "$ROOT/pidux-ide/test/e2e" ] || [ ! -x "$ROOT/pidux-ide/node_modules/.bin/playwright" ]; then
  echo "==> ${PW_NAME}"
  echo "    SKIP (playwright not installed — pnpm install in pidux-ide/; the dep is in its lockfile, so do NOT npm i it)"
  record "$PW_NAME" SKIP "playwright not installed (pnpm install in pidux-ide/ — @playwright/test is already a devDependency there)"
else
  pwlog="$(mktemp /tmp/pidux-pw-XXXXXX.log)"; pwrc=0
  echo "==> ${PW_NAME}"
  ( cd pidux-ide && node_modules/.bin/playwright test test/e2e/pidux.spec.ts ) >"$pwlog" 2>&1 || pwrc=$?
  npass="$(grep -oE '[0-9]+ passed' "$pwlog" | tail -1 | grep -oE '[0-9]+' || true)"
  reason="$(grep -oE 'e2e environment unavailable: [^)]*' "$pwlog" | head -1 || true)"
  if [ $pwrc -eq 0 ] && [ "${npass:-0}" -eq 0 ]; then
    echo "    SKIP (0 tests ran — ${reason:-the specs skipped themselves})"
    record "$PW_NAME" SKIP "${reason:-0 tests ran}"
  elif [ $pwrc -ne 0 ]; then
    echo "    FAIL (exit $pwrc) — tail:"; tail -n 25 "$pwlog" | sed 's/^/      /'
    record "$PW_NAME" FAIL "$(tail -n 5 "$pwlog" | tr '\n' ' ')"
  else
    echo "    PASS ($npass test(s))"
    record "$PW_NAME" PASS "$npass passed"
  fi
  if [ -n "${KEEP_LOGS:-}" ]; then mv "$pwlog" /tmp/pidux-pw.log; else rm -f "$pwlog"; fi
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
