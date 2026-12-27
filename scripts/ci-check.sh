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
  local test_rc=0
  (cd "$ROOT/$mod" && GOWORK="$GOWORK_FILE" go test -race -json ./...) >"$json_log" 2>&1 || test_rc=$?

  # Keep planning and retries in one process. An eligible failure must not
  # cross the shell's errexit boundary as a nonzero "plan ready" exit code.
  GOWORK="$GOWORK_FILE" python3 - "$json_log" "$test_rc" "$RERUN_FAILS" "$ROOT/$mod" "$mod" <<'PY'
import json
import re
import subprocess
import sys
from collections import defaultdict

json_log, test_rc, retries, cwd, module = sys.argv[1:]
NON_RETRYABLE_RE = re.compile(r"WARNING:\s*DATA RACE|panic:|fatal error:|SIGQUIT:|SIGSEGV:|SIGABRT:")


def results(lines, phase):
    failed, passed = set(), {}
    failures = defaultdict(set)
    passes = defaultdict(set)
    pending = defaultdict(set)
    output = defaultdict(list)
    for line in lines:
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            output[""].append(line)
            continue
        pkg = ev.get("Package", "")
        name = ev.get("Test", "")
        action = ev.get("Action")
        if ev.get("Output"):
            output[pkg].append(ev["Output"])
        if name:
            if action == "run":
                pending[pkg].add(name)
            elif action in ("pass", "fail", "skip"):
                pending[pkg].discard(name)
            if action == "fail":
                failures[pkg].add(name)
            elif action == "pass":
                passes[pkg].add(name)
        elif pkg and action == "pass":
            passed[pkg] = ev.get("Elapsed", 0.0)
        elif pkg and action == "fail":
            failed.add(pkg)

    # Decide for the entire invocation before retrying any one package.
    for pkg, chunks in output.items():
        if pkg in failed or not pkg:
            if pkg:
                print(f"--- {phase} failure output: {pkg} ---", file=sys.stderr)
            sys.stderr.writelines(chunks)
    for pkg in sorted(failed):
        if pending[pkg]:
            sys.exit(f"[ci-check] incomplete/hung test(s) in {pkg}: {', '.join(sorted(pending[pkg]))}; refusing rerun")
        if not any("/" not in name for name in failures[pkg]):
            sys.exit(f"[ci-check] package-level failure without test name in {pkg}; refusing rerun")
    for pkg in [*sorted(failed), ""]:
        match = NON_RETRYABLE_RE.search("".join(output[pkg]))
        if match:
            sys.exit(f"[ci-check] non-retryable diagnostic ({match[0]}) in {pkg or 'raw output'}; refusing rerun")
    return failed, passed, failures, passes


with open(json_log, encoding="utf-8", errors="replace") as log:
    failed, passed, required, _ = results(log, "initial")
if int(test_rc) == 0:
    for pkg, elapsed in passed.items():
        print(f"ok  \t{pkg}\t{elapsed:.3f}s")
    sys.exit(0)
if not failed:
    sys.exit(1)

recovered = []
for pkg in sorted(failed):
    # Let Go run the entire parent, then demand a pass for every failed path.
    tests = sorted(name for name in required[pkg] if "/" not in name)
    regex = "^(" + "|".join(map(re.escape, tests)) + ")$"
    names = ",".join(tests)
    for attempt in range(1, int(retries) + 1):
        print(f"[ci-check] rerunning failed test(s) in {pkg} (attempt {attempt}/{retries}): {names}", flush=True)
        run = subprocess.run(
            ["go", "test", "-race", "-json", "-count=1", "-run", regex, pkg],
            cwd=cwd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, encoding="utf-8", errors="replace",
        )
        still_failed, complete, _, passes = results(run.stdout.splitlines(keepends=True), "retry")
        if run.returncode:
            if pkg not in still_failed:
                sys.exit(1)
            continue
        missing = required[pkg] - passes[pkg]
        if missing or pkg not in complete:
            sys.exit(f"[ci-check] missing pass in {pkg}: {', '.join(sorted(missing)) or 'package'}")
        recovered.append(f"{pkg}:{names}")
        break
    else:
        sys.exit(f"[ci-check] rerun still failed in {pkg}: {names}")

print(f"::warning title=Flaky test on main::Reran flaky test(s) passed in module '{module}': {', '.join(recovered)}")
PY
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
