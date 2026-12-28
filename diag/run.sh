#!/usr/bin/env bash
set -uo pipefail
replica="$1"
root="$PWD"
job_temp="$RUNNER_TEMP"
out="$job_temp/diag-out"
mkdir -p "$out"
arms=(A B C D E F G)
python3 -I - "$root/diag/ci.yml" >"$out/lanes.txt" <<'PY'
import re, sys
text = open(sys.argv[1]).read()
job = text.split("\n  go-python-integration:\n", 1)[1].split("\n  go-python-integration-process-cycles:\n", 1)[0]
for m in re.finditer(r"^        run: (bash scripts/ci_lane\.sh start .*)$", job, re.M):
    print(m.group(1))
PY
wc -l "$out/lanes.txt"
base_cache="$(go env GOCACHE)"
stamp="$(sed -n 's/^const sjTestCommit = "\(.*\)"$/\1/p' scheduler/settings_journal_integration_test.go)"
echo "stamp=$stamp cache=$(du -sh "$base_cache" | cut -f1)"
lscpu | grep -E 'Model name|Thread|Core|^CPU\(s\)'
nproc
free -m | head -2
prep_tree() {
  local path="$job_temp/tree-$1"
  git worktree add -q --detach "$path" "$2" || return 1
  (cd "$path" && git apply "$root/diag/executor.patch" && echo "patch applied to $1 $2" || echo "patch NOT applied to $1 $2"
   uv sync --compile-bytecode -q)
}
git fetch -q origin refs/pull/2289/head
prep_tree F 34f24590
prep_tree G 0e928116f494bf97da998d7ecf72ea386e4d0c4d
state() {
  echo "STATE replica=$replica arm=$1 when=$2 loadavg=$(cut -d' ' -f1-3 /proc/loadavg) cpu_some=$(head -1 /proc/pressure/cpu 2>/dev/null || echo absent) io_some=$(head -1 /proc/pressure/io 2>/dev/null || echo absent)"
}
drop_pycache() {
  find "$root" -path "$root/.venv" -prune -o -name __pycache__ -type d -prune -exec rm -rf {} +
}
alone() {
  local tree="$1"
  (cd "$tree" && GO_TRADER_TEST_BIN_DIR="$2" go -C scheduler test -v -timeout 30m -parallel 1 -tags pyintegration -run '^(TestChartPatternHTFGate[A-Za-z]*|TestHTFFilterIntegration)$' .)
}
lanes_arm() {
  local arm="$1" line t0
  export RUNNER_TEMP="$job_temp/arm-$arm" CI_LANE_LIMIT=900
  mkdir -p "$RUNNER_TEMP"
  export GOCACHE="$job_temp/gocache-$arm"
  cp -a "$base_cache" "$GOCACHE"
  drop_pycache
  export GOFLAGS=-count=1
  t0="$(date +%s)"
  if [ "$arm" = C ]; then
    mkdir -p "$RUNNER_TEMP/ci-test-bins/pyintegration" "$RUNNER_TEMP/ci-test-bins/settings-journal"
    go -C scheduler build -tags pyintegration -o "$RUNNER_TEMP/ci-test-bins/pyintegration/go-trader" . || return 1
    go -C scheduler build -tags pyintegration -ldflags "-X main.SourceCommit=$stamp" -o "$RUNNER_TEMP/ci-test-bins/settings-journal/go-trader" . || return 1
    echo "PREBUILD replica=$replica arm=C seconds=$(($(date +%s) - t0))"
  fi
  date +%s >"$RUNNER_TEMP/ci-job-started"
  while IFS= read -r line; do
    printf '%s\n' "$line" >"$RUNNER_TEMP/lane-command.sh"
    if [ "$arm" = B ] && [[ "$line" == *" check-scripts -- "* ]]; then
      GO_TRADER_PAPER_NICE=0 bash "$RUNNER_TEMP/lane-command.sh"
    else
      bash "$RUNNER_TEMP/lane-command.sh"
    fi
  done <"$out/lanes.txt"
  bash scripts/ci_lane.sh join >"$out/$arm.log" 2>&1
  echo "ARM replica=$replica arm=$arm join_exit=$? total_seconds=$(($(date +%s) - t0))"
  rm -rf "$GOCACHE" /dev/shm/ci-lane.*
}
run_arm() (
  arm="$1"
  export DIAG_2295_LOG="$out/$arm.child"
  : >"$DIAG_2295_LOG"
  case "$arm" in
    A | B | C)
      state "$arm" before
      lanes_arm "$arm"
      ;;
    D)
      export GOFLAGS=-count=1
      DIAG_2295_LOG= go -C scheduler build -tags pyintegration -o "$job_temp/bins-D/pyintegration/go-trader" .
      DIAG_2295_LOG= go -C scheduler test -c -tags pyintegration -o "$job_temp/warm.test" .
      drop_pycache
      sync
      echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null
      state "$arm" before
      alone "$root" "$job_temp/bins-D" >"$out/$arm.log" 2>&1
      echo "ARM replica=$replica arm=$arm exit=$?"
      ;;
    E | F | G)
      export GOFLAGS=-count=1
      tree="$root"
      [ "$arm" = E ] || tree="$job_temp/tree-$arm"
      DIAG_2295_LOG= alone "$tree" "$job_temp/bins-$arm" >"$out/$arm.warmup.log" 2>&1
      echo "WARMUP replica=$replica arm=$arm exit=$?"
      state "$arm" before
      alone "$tree" "$job_temp/bins-$arm" >"$out/$arm.log" 2>&1
      echo "ARM replica=$replica arm=$arm exit=$?"
      ;;
  esac
  state "$arm" after
)
for i in 0 1 2 3 4 5 6; do
  arm="${arms[$(((replica - 1 + i) % 7))]}"
  echo "BEGIN replica=$replica arm=$arm order=$i at=$(date -u +%H:%M:%S)"
  run_arm "$arm"
done
