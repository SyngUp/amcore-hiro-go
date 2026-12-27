#!/usr/bin/env bash
# Exercise the real shell, Go JSON stream and retry policy without running the SDK.
set -euo pipefail

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/scripts" "$tmp/player"
cp "$(dirname "$0")/ci-check.sh" "$tmp/scripts/"
cd "$tmp"
sdk=github.com/SyngUp/amcore-hiro-go
printf 'module %s\n\ngo 1.22\n' "$sdk" >go.mod
printf 'module %s/player\n\ngo 1.22\n\nrequire (\n\t%s v1.0.0\n)\n' "$sdk" "$sdk" >player/go.mod
echo 'package player' >player/player.go
cat >retry_test.go <<'GO'
package example

import (
	"os"
	"testing"
)

func TestBatch(t *testing.T) {
	outcome := os.Getenv("OUTCOME")
	_, err := os.Stat("seen")
	first := os.IsNotExist(err)
	if first {
		if err := os.WriteFile("seen", nil, 0600); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if !first && outcome == "missing" {
		t.Run("other", func(t *testing.T) {})
		return
	}
	t.Run("original,child", func(t *testing.T) {
		if first && outcome == "panic" {
			panic("initial assertion")
		}
		if first && outcome == "race" {
			t.Fatal("WARNING: DATA RACE (initial assertion)")
		}
		if first || outcome == "persistent" {
			t.Fatal("initial assertion")
		}
		if outcome == "skip" {
			t.Skip("no fixture on retry")
		}
	})
	t.Run("optional", func(t *testing.T) { t.Skip("unrelated") })
}
GO

check() {
  local outcome=$1 retries=$2 expected=$3 attempts=$4 rc=0
  rm -f seen
  OUTCOME="$outcome" CI_CHANGED_FILES_KNOWN=0 GORACE=atexit_sleep_ms=0 GOFLAGS=-count=1 \
    bash scripts/ci-check.sh --job race --rerun-fails "$retries" >run.log 2>&1 || rc=$?
  if [[ $rc != "$expected" ]] || ! grep -q 'initial assertion' run.log ||
     [[ $(grep -c 'rerunning failed test' run.log) != "$attempts" ]] ||
     [[ $(grep -c '::warning title=Flaky test' run.log) != "$((1 - expected))" ]]; then
    echo "Unexpected result for $outcome (retries=$retries, exit=$rc, expected=$expected)" >&2
    cat run.log >&2
    exit 1
  fi
}

# outcome, retry budget, exit code, expected retry count
check recovered 0 1 0
check recovered 1 0 1
check skip 1 1 1
check missing 1 1 1
check persistent 1 1 1
check panic 1 1 0
check race 1 1 0
