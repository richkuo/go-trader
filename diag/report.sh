#!/usr/bin/env bash
set -uo pipefail
out="$RUNNER_TEMP/diag-out"
for arm in A B C D E F G; do
  [ -e "$out/$arm.log" ] || { echo "MISSING arm $arm"; continue; }
  echo "=== replica $1 arm $arm"
  grep -E '^LANE: |^--- |^test workers: |^(ok|FAIL|panic)|::error::' "$out/$arm.log"
  python3 -I diag/cycles.py "$out/$arm.log"
  grep -E '^child ' "$out/$arm.child" | grep -E 'ChartPatternHTFGate|HTFFilterIntegration|chart_pattern|atr_breakout'
  awk '/^slot /{n++; split($3,a,"="); if(a[2]>m)m=a[2]; s+=a[2]} END{print "SLOTS n=" n " max_wait_ms=" m " sum_wait_ms=" s}' "$out/$arm.child"
  awk '/^child /{n++; split($4,a,"="); w+=a[2]; split($5,b,"="); u+=b[2]; split($6,c,"="); y+=c[2]} END{print "CHILDREN n=" n " wall_ms=" w " user_ms=" u " sys_ms=" y}' "$out/$arm.child"
done
