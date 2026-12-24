#!/usr/bin/env bash
# Single-source CI and local pre-push check script for amcore-hiro-go.
# Used by both .github/workflows/ci.yml and the global git pre-push hook.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
JOB="all"
RERUN_FAILS="${CI_RERUN_FAILS:-0}"

while (( $# > 0 )); do
  case "$1" in
    --job)
      JOB="${2:?missing value for --job}"
      shift 2
      ;;
    --rerun-fails)
      RERUN_FAILS="${2:?missing value for --rerun-fails}"
      shift 2
      ;;
    -h|--help)
      echo "usage: bash scripts/ci-check.sh [--job all|lint-build|race] [--rerun-fails 0|1]"
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

case "$JOB" in
  all|lint-build|race) ;;
  *)
    echo "invalid --job: $JOB (expected all, lint-build, or race)" >&2
    exit 2
    ;;
esac

if ! [[ "$RERUN_FAILS" =~ ^[0-9]+$ ]]; then
  echo "invalid --rerun-fails: $RERUN_FAILS" >&2
  exit 2
fi

# Mirror ci.yml's docs-only skip when the caller supplies the exact changed-file list.
if [ "${CI_CHANGED_FILES_KNOWN:-0}" = "1" ]; then
  code=false
  while IFS= read -r f; do
    [ -z "$f" ] && continue
    case "$f" in
      README.md|AGENTS.md|CLAUDE.md|LICENSE|docs/*)
        ;;
      *)
        code=true
        break
        ;;
    esac
  done <<< "${CI_CHANGED_FILES:-}"
  if [ "$code" = "false" ]; then
    echo "[ci-check] docs-only change detected; skipping code checks"
    exit 0
  fi
fi

TMP_DIR=$(mktemp -d /tmp/amcore-ci-check.XXXXXX)
trap 'rm -rf "$TMP_DIR"' EXIT

GOWORK_FILE="$TMP_DIR/go.work"
GO_VER=$(awk '$1 == "go" { print $2; exit }' "$ROOT/go.mod")
ROOT_VER=$(awk '$1 == "github.com/SyngUp/amcore-hiro-go" { print $2; exit }' "$ROOT/player/go.mod")
printf 'go %s\n\nuse (\n\t%s\n\t%s/player\n)\n\nreplace github.com/SyngUp/amcore-hiro-go %s => %s\n' \
  "$GO_VER" "$ROOT" "$ROOT" "$ROOT_VER" "$ROOT" > "$GOWORK_FILE"

run_lint_build() {
  echo "=== Format check ==="
  local unformatted
  unformatted=$(cd "$ROOT" && gofmt -l . | while IFS= read -r f; do
    [ -z "$f" ] && continue
    if ! head -n 5 "$f" | grep -qE '^// Code generated .* DO NOT EDIT\.$'; then
      echo "$f"
    fi
  done)
  if [ -n "$unformatted" ]; then
    echo "Unformatted Go files:" >&2
    echo "$unformatted" >&2
    return 1
  fi

  echo "=== Module boundaries & go vet (workspace) ==="
  (
    export GOWORK="$GOWORK_FILE"
    bash "$ROOT/scripts/check-module-boundaries.sh"
    for mod in . player; do
      echo "--- go vet ($mod) ---"
      (cd "$ROOT/$mod" && go vet ./...)
    done
  )

  echo "=== Test root with -tags purego ==="
  (cd "$ROOT" && go test -tags purego ./fairplay/... ./mp4/...)

  echo "=== Test player without cgo ==="
  (cd "$ROOT/player" && GOWORK="$GOWORK_FILE" CGO_ENABLED=0 go test ./...)

  echo "=== Cross-platform build check ==="
  (
    export GOWORK="$GOWORK_FILE"
    local targets=(
      js/wasm
      linux/amd64
      linux/arm64
      darwin/arm64
      darwin/amd64
      windows/amd64
      windows/arm64
    )
    local max_jobs="${CI_CROSS_BUILD_JOBS:-3}"
    local pids=()
    local logs=()
    local running=0
    local idx=0
    local has_wait_n=0
    if (( BASH_VERSINFO[0] > 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] >= 3) )); then
      has_wait_n=1
    fi
    local batch_pids=()
    local target os arch log i

    for target in "${targets[@]}"; do
      log="$TMP_DIR/xbuild-${idx}.log"
      logs+=("$log")
      idx=$((idx + 1))
      if [ "$target" = "js/wasm" ]; then
        (
          echo "--- recognize + player Web Audio (js/wasm) ---"
          cd "$ROOT" && GOOS=js GOARCH=wasm go vet ./recognize && GOOS=js GOARCH=wasm go build ./recognize
          cd "$ROOT/player" && GOOS=js GOARCH=wasm go vet . ./audio && GOOS=js GOARCH=wasm go build . ./audio
        ) >"$log" 2>&1 &
      else
        os="${target%/*}"
        arch="${target#*/}"
        (
          echo "--- cross-build $target ---"
          for mod in . player; do
            (cd "$ROOT/$mod" && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build ./...)
          done
        ) >"$log" 2>&1 &
      fi
      pids+=("$!")
      batch_pids+=("$!")
      running=$((running + 1))
      if (( running >= max_jobs )); then
        if (( has_wait_n )); then
          wait -n || true
          running=$((running - 1))
        else
          for i in "${batch_pids[@]}"; do
            wait "$i" || true
          done
          batch_pids=()
          running=0
        fi
      fi
    done

    local failed=0
    for i in "${!pids[@]}"; do
      if wait "${pids[$i]}"; then
        cat "${logs[$i]}"
      else
        cat "${logs[$i]}" >&2
        failed=1
      fi
    done
    return "$failed"
  )
}

run_race_module() {
  local mod="$1"
  local log_prefix="$2"

  if (( RERUN_FAILS <= 0 )); then
    (cd "$ROOT/$mod" && GOWORK="$GOWORK_FILE" go test -race ./...)
    return $?
  fi

  local json_log="${log_prefix}.json"
  local plan_file="${log_prefix}.plan"
  local test_rc=0
  (cd "$ROOT/$mod" && GOWORK="$GOWORK_FILE" go test -race -json ./...) >"$json_log" 2>&1 || test_rc=$?

  python3 - "$json_log" "$plan_file" "$test_rc" <<'PY'
import json, re, sys

json_log, plan_file, test_rc = sys.argv[1], sys.argv[2], int(sys.argv[3])
NON_RETRYABLE_RE = re.compile(r"(?:WARNING:\s*DATA RACE|panic:\s*test timed out|fatal error:|SIGQUIT:|SIGSEGV:|SIGABRT:)")

pkg_failed = set()
pkg_passed = []
pkg_tests_failed = {}
pkg_tests_pending = {}
pkg_outputs = {}
raw_non_json = []

with open(json_log, "r", encoding="utf-8", errors="replace") as fh:
    for line in fh:
        s = line.strip()
        if not s:
            continue
        try:
            ev = json.loads(s)
        except Exception:
            raw_non_json.append(line)
            continue
        pkg = ev.get("Package", "")
        test = ev.get("Test", "")
        action = ev.get("Action", "")
        out = ev.get("Output", "")
        if out:
            if pkg:
                pkg_outputs.setdefault(pkg, []).append(out)
            else:
                raw_non_json.append(out)
        if test and pkg:
            if action == "run":
                pkg_tests_pending.setdefault(pkg, set()).add(test)
            elif action in ("pass", "fail", "skip"):
                pkg_tests_pending.setdefault(pkg, set()).discard(test)
        if action == "pass" and not test and pkg:
            elapsed = ev.get("Elapsed", 0.0)
            pkg_passed.append((pkg, elapsed))
        elif action == "fail":
            if test:
                if "/" not in test:
                    pkg_tests_failed.setdefault(pkg, []).append(test)
            elif pkg:
                pkg_failed.add(pkg)

for line in raw_non_json:
    sys.stdout.write(line)

if test_rc == 0:
    for pkg, elapsed in pkg_passed:
        print(f"ok  \t{pkg}\t{elapsed:.3f}s")
    sys.exit(0)

for pkg in sorted(pkg_failed):
    sys.stderr.write(f"--- initial failure output: {pkg} ---\n")
    for out in pkg_outputs.get(pkg, []):
        sys.stderr.write(out)

# Only allow rerun when every failed package completed cleanly with named test failures
# (never mask data races, timeouts, hung/incomplete tests, build errors, or TestMain crashes).
if not pkg_failed:
    sys.exit(2)
if NON_RETRYABLE_RE.search("".join(raw_non_json)):
    sys.stderr.write("[ci-check] non-retryable diagnostic in raw output; refusing rerun\n")
    sys.exit(2)
for pkg in sorted(pkg_failed):
    pkg_out = "".join(pkg_outputs.get(pkg, []))
    m = NON_RETRYABLE_RE.search(pkg_out)
    if m:
        sys.stderr.write(f"[ci-check] non-retryable diagnostic ({m.group(0)}) in {pkg}; refusing rerun\n")
        sys.exit(2)
    incomplete = sorted(pkg_tests_pending.get(pkg, set()))
    if incomplete:
        sys.stderr.write(f"[ci-check] incomplete/hung test(s) in {pkg}: {', '.join(incomplete)}; refusing rerun\n")
        sys.exit(2)
    if not pkg_tests_failed.get(pkg):
        sys.stderr.write(f"[ci-check] package-level failure without test name in {pkg}; refusing rerun\n")
        sys.exit(2)

with open(plan_file, "w", encoding="utf-8") as out_f:
    for pkg in sorted(pkg_failed):
        tests = sorted(set(pkg_tests_failed[pkg]))
        regex = "^(" + "|".join(re.escape(t) for t in tests) + ")$"
        out_f.write(f"{pkg}\t{regex}\t{','.join(tests)}\n")
sys.exit(1)
PY
  local parse_rc=$?
  if (( parse_rc == 0 )); then
    return 0
  fi
  if (( parse_rc != 1 )); then
    return 1
  fi

  local flaky_summary=()
  while IFS=$'\t' read -r pkg regex tests_csv; do
    [ -z "$pkg" ] && continue
    local passed=0
    local attempt
    for (( attempt = 1; attempt <= RERUN_FAILS; attempt++ )); do
      echo "[ci-check] rerunning failed test(s) in $pkg (attempt $attempt/$RERUN_FAILS): $tests_csv"
      if (cd "$ROOT/$mod" && GOWORK="$GOWORK_FILE" go test -race -count=1 -run "$regex" "$pkg"); then
        passed=1
        break
      fi
    done
    if (( passed == 0 )); then
      echo "[ci-check] rerun still failed in $pkg: $tests_csv" >&2
      return 1
    fi
    flaky_summary+=("${pkg}:${tests_csv}")
  done < "$plan_file"

  if (( ${#flaky_summary[@]} > 0 )); then
    local joined
    joined=$(IFS=', '; echo "${flaky_summary[*]}")
    echo "::warning title=Flaky test on main::Reran flaky test(s) passed in module '${mod}': ${joined}"
  fi
  return 0
}

run_race() {
  echo "=== Test all modules with -race in parallel (workspace) ==="
  local mods=(. player)
  local pids=()
  local i mod log
  for i in "${!mods[@]}"; do
    mod="${mods[$i]}"
    log="$TMP_DIR/race-$i.log"
    run_race_module "$mod" "$TMP_DIR/race-$i" >"$log" 2>&1 &
    pids+=("$!")
  done

  local failed=0
  for i in "${!mods[@]}"; do
    mod="${mods[$i]}"
    log="$TMP_DIR/race-$i.log"
    if wait "${pids[$i]}"; then
      echo "=== PASS: $mod ==="
      cat "$log"
    else
      echo "=== FAIL: $mod ===" >&2
      cat "$log" >&2
      failed=1
    fi
  done
  return "$failed"
}

case "$JOB" in
  lint-build)
    run_lint_build
    ;;
  race)
    run_race
    ;;
  all)
    run_lint_build
    run_race
    ;;
esac
