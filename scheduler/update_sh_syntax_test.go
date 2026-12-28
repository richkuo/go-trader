package main

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

type shellSuiteWiring struct {
	goTest       string
	goTestFile   string
	ciStep       bool
	sudo         bool
	manualReason string
	marker       string
	requireEnv   []string
	forbidden    []string
	permitted    map[string]string
	shardEnv     string
	shardDefault string
	shardGates   map[string]string
	manualShards map[string]string
	gates        []string
	soleRoot     bool
}

var shellSuiteWirings = map[string]shellSuiteWiring{
	"test_merge_paper_instance.sh": {
		goTest:     "TestMergePaperInstance",
		goTestFile: "merge_paper_instance_test.go",
		marker:     "OK: merge-paper-instance tests passed",
		gates:      []string{"merge_paper"},
	},
	"test_update_helpers.sh": {
		goTest:     "TestUpdateHelpersEnvfileParsing790",
		goTestFile: "update_sh_pyintegration_test.go",
		marker:     "OK: update_helpers tests passed",
		forbidden: []string{
			"note: GO_TRADER_BIN unset; effective-cadence drift case skipped",
			"note: GO_TRADER_BIN unset; cpu-class binary cases skipped",
			"note: this git does not simulate another owner; the trust and refusal cases are skipped",
			"note: git not installed; update_git cases skipped",
			"exists; the uv-missing case is skipped",
			"note: go or git not installed; the export build case is skipped",
		},
	},
	"test_observation_replay.sh": {
		ciStep: true,
		marker: "PASS: observation replay harness (sealed payload decisions match recording replay; tampered and truncated recordings refused)",
	},
	"test_trade_flow_replay.sh": {
		ciStep: true,
		marker: "PASS: trade-flow replay harness (sealed trade-flow payloads and decisions match the independent recording replay; tampered, truncated and contradicted recordings refused)",
	},
	"test_macro_event_replay.sh": {
		ciStep: true,
		marker: "PASS: macro-event replay harness (Python-imported artifacts sealed by the Go owner give equal websocket, shared and offline decisions; altered artifact bytes refused)",
	},
	"test_volume_profile_replay.sh": {
		ciStep: true,
		marker: "PASS: volume-profile replay harness (sealed profile sessions, hand-calculated value areas and decisions match the independent recording replay; tampered, truncated, contradicted and unclosed recordings refused)",
	},
	"test_shared_feed_convert_budget.sh": {
		ciStep: true,
		marker: "PASS: shared-feed-convert budget (a new backup needs the full weight policy; an unsafe candidate fails the real probe with the config bytes unchanged and no SIGHUP; a calibration failure restores a byte-identical config; calibrate refuses a backup that is not steady, keeps room for the largest single read and refuses non-numeric /health values; a tree owned by another user is probed only as its owner; no root write follows a planted symlink or a symlinked parent; a consumer config symlink resolves only to the own config of that unit, or into its own go-trader StateDirectory, and a config another unit also uses is refused; switch and rollback refuse a config path that changed after it was recorded; the inventory reports a refused unit that is not selected and continues; a config path with a control character, a symlinked state folder or a shared state folder is refused; switch, its failure restore and rollback succeed on the migrated layout and a legacy tree, also through a root-owned folder symlink)",
	},
	"test_feed_parity.sh": {
		ciStep: true,
		marker: "PASS: feed-parity audit (per-key backup fills from one backup seal pass; wrong or unlogged backup seals, same-seal fill contradictions and every earlier failure rule fail)",
	},
	"test_book_replay.sh": {
		ciStep: true,
		marker: "PASS: l2_book replay harness (sealed book payloads match the independent recording replay; mixed v3 runs keep every importer; tampered, truncated, unclosed, dropped, mislabeled and contradicted recordings refused)",
	},
	"test_quote_replay.sh": {
		ciStep: true,
		marker: "PASS: quote replay harness (recorder output replays through the real quote coordinator with an equal independent ledger; resume reproduces records; the frozen study scores every split; depth-only, raw-trade-gap, tampered, altered, credentialed and archive-cache inputs refused or unscored; ordinary discovery unchanged)",
	},
	"test_premium_replay.sh": {
		ciStep: true,
		marker: "PASS: premium replay harness (sealed quote/oracle payloads and decisions match the independent recording replay; premium-only, book-only and mixed v3 runs import by their typed contracts and kind/contract mismatches are refused; tampered, truncated and contradicted recordings refused)",
	},
	"test_ledger_export.sh": {
		ciStep:     true,
		marker:     "PASS: ledger capture and export (active-WAL capture without source effects, version 6 export contract, every refusal leaves inputs unchanged)",
		requireEnv: []string{"LEDGER_EXPORT_REQUIRE_CAPTURE", "LEDGER_EXPORT_REQUIRE_STRACE"},
		forbidden: []string{
			"NOTE: strace is not installed; the syscall audit of capture is skipped",
			"NOTE: unshare --user is unavailable here; the shared-mount-namespace worker refusal in a new user namespace is not checked",
			"NOTE: running as root; the permission-denied refusal is not exercised",
		},
	},
	"test_merge_paper_service_fixture.sh": {
		ciStep:     true,
		sudo:       true,
		marker:     "OK: merge-paper service fixture passed (exit 79 for the second start)",
		requireEnv: []string{"MERGE_PAPER_SERVICE_FIXTURE_REQUIRE_RUN"},
	},
	"test_robinhood_session_service_fixture.sh": {
		ciStep:     true,
		sudo:       true,
		marker:     "OK: robinhood session service fixture passed (state-directory session, owner-only modes, no home writes, reuse on second start)",
		requireEnv: []string{"ROBINHOOD_SESSION_SERVICE_FIXTURE_REQUIRE_RUN"},
	},
	"test_container_image.sh": {
		manualReason: "needs Docker and a built image; .github/workflows/container.yml runs it through scripts/run_ci_shell_suite.sh on linux/amd64 for every pull request, and on linux/amd64 and linux/arm64 for every main push and release",
		marker:       "PASS: container image (identity, clean layers, volume setup, bind and token policy, auth, SIGHUP reload, dashboard and crash restarts, persistence, graceful stop with a Python child, fatal holds 78/79/80, early-failure restarts, one-shot exits, backup and restore)",
		forbidden: []string{
			"NOTE: GO_TRADER_TEST_REQUIRE_ONCE=0",
		},
	},
	"test_egress_enforcement.sh": {
		ciStep:     true,
		sudo:       true,
		marker:     "PASS: egress enforcement (namespace rules, attestation, relay-only egress, controller loss, address refresh, refusal paths)",
		requireEnv: []string{"EGRESS_FIXTURE_REQUIRE_RUN", "EGRESS_REQUIRE_SYSTEMD"},
		forbidden: []string{
			"NOTE: systemd is not running; the unit sandbox and the launcher are not checked",
		},
	},
	"test_egress_docker.sh": {
		ciStep:     true,
		sudo:       true,
		marker:     "PASS: egress docker deployment (anchor enforcement, application attestation, relay-only egress, status relay, one-shot commands, anchor restart)",
		requireEnv: []string{"EGRESS_DOCKER_FIXTURE_REQUIRE_RUN"},
		gates:      []string{"egress_docker"},
	},
	"test_migrate_service_layout_fixture.sh": {
		ciStep:     true,
		sudo:       true,
		marker:     "OK: migrate-service-layout fixture passed (%s)",
		requireEnv: []string{"MIGRATE_SERVICE_LAYOUT_FIXTURE_REQUIRE_RUN"},
		forbidden: []string{
			"note: this host has a system uv; the root-private uv refusals are skipped",
		},
		shardEnv:     "FIXTURE_SCENARIOS",
		shardDefault: "SCENARIOS",
		shardGates: map[string]string{
			"refuse":                  "migrate",
			"plan":                    "migrate",
			"confirm":                 "migrate",
			"apply":                   "migrate",
			"latch":                   "migrate",
			"conflict":                "migrate",
			"resume":                  "migrate",
			"signal":                  "migrate",
			"stages":                  "migrate",
			"kill":                    "migrate",
			"fold":                    "migrate",
			"newtarget":               "migrate",
			"update":                  "update",
			"update_recovery":         "update",
			"update_recovery_restart": "update",
		},
		manualShards: map[string]string{
			"sharedfeed_migrated": "waits on real one-minute feed deadlines for more than the seven-minute job limit; ci_code_changed.sh warns on a pull request that touches its paths",
			"sharedfeed_legacy":   "waits on real one-minute feed deadlines for more than the seven-minute job limit; ci_code_changed.sh warns on a pull request that touches its paths",
		},
		gates:    []string{"update", "migrate"},
		soleRoot: true,
	},
}

func assertShellSuiteOutput(t *testing.T, script string, out []byte) {
	t.Helper()
	w, ok := shellSuiteWirings[script]
	if !ok {
		t.Fatalf("scripts/%s has no declared wiring in shellSuiteWirings", script)
	}
	sawMarker := false
	var problems []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == w.marker {
			sawMarker = true
		}
		if strings.HasPrefix(line, "SKIP:") {
			problems = append(problems, "SKIP line: "+line)
		}
		for _, text := range w.forbidden {
			if strings.Contains(line, text) {
				problems = append(problems, "omission not on the permitted list: "+line)
			}
		}
		for text, reason := range w.permitted {
			if strings.Contains(line, text) {
				t.Logf("permitted omission (%s): %s", reason, line)
			}
		}
	}
	if !sawMarker {
		problems = append(problems, "missing success line: "+w.marker)
	}
	if len(problems) > 0 {
		t.Fatalf("scripts/%s did not prove its criteria:\n%s\n--- output:\n%s", script, strings.Join(problems, "\n"), out)
	}
}

func shellSuiteRepoRoot(t *testing.T) (string, string) {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	schedDir := filepath.Dir(thisFile)
	return schedDir, filepath.Join(schedDir, "..")
}

func TestUpdateShellScriptSyntax(t *testing.T) {
	t.Parallel()
	_, repoRoot := shellSuiteRepoRoot(t)
	names := map[string]struct{}{}
	for _, name := range []string{
		"update.sh", "update_helpers.sh", "create-run-sh.sh", "test_update_helpers.sh", "migrate-config-out-of-tree.sh",
		"check-live-paper-config-drift.sh", "merge-paper-instance.sh", "test_merge_paper_instance.sh", "test_merge_paper_service_fixture.sh",
		"shared-feed-convert.sh", "feed-parity.sh", "feed-source-compare.sh", "run_ci_shell_suite.sh",
	} {
		names[name] = struct{}{}
	}
	suites, err := filepath.Glob(filepath.Join(repoRoot, "scripts", "test_*.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if len(suites) == 0 {
		t.Fatal("found no scripts/test_*.sh suites")
	}
	for _, suite := range suites {
		names[filepath.Base(suite)] = struct{}{}
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	for _, name := range sorted {
		script := filepath.Join(repoRoot, "scripts", name)
		out, err := exec.Command("bash", "-n", script).CombinedOutput()
		if err != nil {
			t.Fatalf("bash -n scripts/%s: %v\n%s", name, err, out)
		}
	}
}

const (
	ciFullRunJobs    = 15
	ciJobTimeoutLine = "    timeout-minutes: 7"
)

type ciCountProblem struct {
	line int
	text string
}

type ciWorkflowJob struct {
	raw         []string
	logical     [][]string
	gates       []string
	problems    []string
	docsGate    bool
	jobGate     string
	line        int
	expands     int
	matrix      bool
	uncountable []ciCountProblem
}

var (
	ciJobHeader     = regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*$`)
	ciRunKey        = regexp.MustCompile(`^(\s*)(- )?run:\s*(.*)$`)
	ciStepIf        = regexp.MustCompile(`^\s*(- )?if:`)
	ciShellKey      = regexp.MustCompile(`^\s*(- )?(shell|defaults):`)
	ciLaneStart     = regexp.MustCompile(`^bash scripts/ci_lane\.sh start (?:--ram-tmp )?(--no-skips )?([a-z][a-z0-9-]*) -- (.+)$`)
	ciPyLaneCmd     = regexp.MustCompile(`^go -C scheduler test -v -timeout [0-9]+m -tags pyintegration -run '([^']*)'( -skip '([^']*)')? \./\.\.\.$`)
	ciRunPattern    = regexp.MustCompile(`-run '([^']*)'`)
	ciSkipPattern   = regexp.MustCompile(`-skip '([^']*)'`)
	ciSuiteInvoke   = regexp.MustCompile(`bash scripts/(test_[A-Za-z0-9_.-]+\.sh)`)
	ciReplayHarness = regexp.MustCompile(`^(?:GO_TRADER_[A-Z0-9_]+_OUT="\$OUT[^" ]*" )+go -C "\$ROOT/scheduler" test -exec "\$ROOT/scripts/go_test_without_python\.sh" -run '\^(\([A-Za-z0-9|]+\)|[A-Za-z0-9]+)\$' -count=1 \.$`)
	ciOmissionMsg   = regexp.MustCompile(`^\s*echo "((?:NOTE|note): [^"]*)"`)
	ciShardName     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	ciShellJobKey   = regexp.MustCompile(`^\s*(- )?(strategy|matrix|needs):`)
	ciStepStart     = regexp.MustCompile(`^      - `)
	ciStepGate      = regexp.MustCompile(`^        if: \$\{\{ needs\.changes\.outputs\.([a-z][a-z0-9_]*) == 'true' \}\}$`)
	ciJobGate       = regexp.MustCompile(`^    if: \$\{\{ needs\.changes\.outputs\.([a-z][a-z0-9_]*) == 'true' \}\}$`)
	ciChangesOut    = regexp.MustCompile(`^      ([a-z][a-z0-9_]*): \$\{\{ steps\.diff\.outputs\.([a-z][a-z0-9_]*) \}\}$`)
	ciPlainKey      = regexp.MustCompile(`^( *)([A-Za-z0-9_-]+):(?:\s+(.*))?$`)
)

const (
	ciDocsGateNeeds = "    needs: changes"
	ciDocsGateIf    = "    if: ${{ needs.changes.outputs.code == 'true' }}"
	ciLaneScript    = "scripts/ci_lane.sh"
	ciLaneJoin      = "bash scripts/ci_lane.sh join"
	ciLaneJoinIf    = "        if: ${{ !cancelled() }}"
	ciLaneJoinGate  = "!cancelled()"
	ciLaneClock     = `date +%s >"$RUNNER_TEMP/ci-job-started"`
	ciPyBuildLine   = "go -C scheduler test -v -count=1 -tags pyintegration -run '^$' ./..."
	ciPyBinaryLine  = "go -C scheduler build -tags pyintegration -o /dev/null ."
	ciRaceBuildLine = "go -C scheduler test -race -run '^$' ."
	ciGoOnlyCopy    = `cp -a "$GITHUB_WORKSPACE" "$RUNNER_TEMP/go-only"`
	ciReplayExec    = `go -C "$ROOT/scheduler" test -exec "$ROOT/scripts/go_test_without_python.sh" -run `
	ciGoOnlyTest    = `go -C "$RUNNER_TEMP/go-only/scheduler" test `
)

func parseCIWorkflowJobs(t *testing.T, path string) (map[string]*ciWorkflowJob, []ciCountProblem) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(string(data), "\n")
	jobsAt := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "defaults:") {
			t.Fatalf("%s has a top-level defaults: block, which can change the shell every run: step uses", path)
		}
		if line == "jobs:" {
			if jobsAt >= 0 {
				t.Fatalf("%s has more than one top-level jobs: key", path)
			}
			jobsAt = i
		}
	}
	if jobsAt < 0 {
		t.Fatalf("%s has no top-level jobs: key", path)
	}
	jobs := map[string]*ciWorkflowJob{}
	rawAt := map[*ciWorkflowJob][]int{}
	var stray []ciCountProblem
	var cur *ciWorkflowJob
	curName := ""
	for i, line := range lines[jobsAt+1:] {
		lineNo := jobsAt + 2 + i
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		switch {
		case trimmed == "":
		case line[0] == '#':
			continue
		case line[0] == '\t':
			stray = append(stray, ciCountProblem{lineNo, fmt.Sprintf("a line under jobs: starts with a tab (%s)", trimmed)})
			continue
		case indent == 0:
		case ciJobHeader.MatchString(line):
		case cur == nil && !strings.HasPrefix(trimmed, "#"):
			stray = append(stray, ciCountProblem{lineNo, fmt.Sprintf("a line under jobs: comes before the first job heading (%s)", trimmed)})
		case indent < 4 && !strings.HasPrefix(trimmed, "#"):
			stray = append(stray, ciCountProblem{lineNo, fmt.Sprintf("a line indented fewer than four spaces under jobs: is not a plain job heading (%s); the parser would add it to job %s", trimmed, curName)})
		}
		if trimmed != "" && indent == 0 {
			break
		}
		if m := ciJobHeader.FindStringSubmatch(line); m != nil {
			if _, dup := jobs[m[1]]; dup {
				t.Fatalf("%s declares job %s twice", path, m[1])
			}
			cur = &ciWorkflowJob{line: lineNo}
			curName = m[1]
			jobs[m[1]] = cur
			continue
		}
		if cur != nil {
			cur.raw = append(cur.raw, line)
			rawAt[cur] = append(rawAt[cur], lineNo)
		}
	}
	for name, job := range jobs {
		job.expands, job.matrix, job.uncountable = readCIJobExpansion(name, job.raw, rawAt[job])
		var kept []string
		gateNeeds, gateIf := 0, 0
		for _, line := range job.raw {
			m := ciJobGate.FindStringSubmatch(line)
			switch {
			case line == ciDocsGateNeeds:
				gateNeeds++
			case line == ciDocsGateIf:
				gateIf++
			case m != nil && m[1] != "code":
				gateIf++
				job.jobGate = m[1]
			default:
				kept = append(kept, line)
			}
		}
		alwaysRuns := name == "checks" && gateNeeds == 1 && gateIf == 0
		if !alwaysRuns && (gateNeeds != gateIf || gateNeeds > 1) {
			job.problems = append(job.problems, fmt.Sprintf("job %s must carry the docs-only gate as exactly one %q line and one %q line (or one suite gate if: ${{ needs.changes.outputs.<gate> == 'true' }}), or neither", name, strings.TrimSpace(ciDocsGateNeeds), strings.TrimSpace(ciDocsGateIf)))
		}
		job.raw = kept
		job.docsGate = !alwaysRuns && (gateNeeds > 0 || gateIf > 0)
		stepOf := make([]int, len(job.raw))
		stepGate := map[int]string{}
		step := -1
		for i, line := range job.raw {
			if ciStepStart.MatchString(line) {
				step++
			}
			stepOf[i] = step
			if m := ciStepGate.FindStringSubmatch(line); m != nil {
				if _, dup := stepGate[step]; dup || step < 0 || job.jobGate != "" {
					job.problems = append(job.problems, fmt.Sprintf("job %s has a step with more than one condition, a condition outside a step, or a step condition inside a job that a suite gate already gates", name))
				}
				stepGate[step] = m[1]
			}
			if line == ciLaneJoinIf {
				if _, dup := stepGate[step]; dup || step < 0 || job.jobGate != "" {
					job.problems = append(job.problems, fmt.Sprintf("job %s has a step with more than one condition, a condition outside a step, or a step condition inside a job that a suite gate already gates", name))
				}
				stepGate[step] = ciLaneJoinGate
			}
		}
		for i := 0; i < len(job.raw); i++ {
			m := ciRunKey.FindStringSubmatch(job.raw[i])
			if m == nil {
				continue
			}
			gate := stepGate[stepOf[i]]
			if job.jobGate != "" {
				gate = job.jobGate
			}
			keyCol := len(m[1]) + len(m[2])
			value := strings.TrimSpace(m[3])
			var body []string
			switch value {
			case "|", "|-":
				for i+1 < len(job.raw) {
					next := job.raw[i+1]
					if strings.TrimSpace(next) != "" && len(next)-len(strings.TrimLeft(next, " ")) <= keyCol {
						break
					}
					body = append(body, strings.TrimSpace(next))
					i++
				}
			case "":
				job.problems = append(job.problems, fmt.Sprintf("job %s has an empty run: value", name))
				continue
			default:
				if strings.ContainsAny(value[:1], `|>'"`) {
					job.problems = append(job.problems, fmt.Sprintf("job %s uses a run: form this guard cannot read (%s); use a plain value or a | block", name, value))
					continue
				}
				body = []string{value}
			}
			if gate == ciLaneJoinGate && (len(body) != 1 || body[0] != ciLaneJoin) {
				job.problems = append(job.problems, fmt.Sprintf("job %s runs %q under %q, which is only for the step that runs %q", name, body, strings.TrimSpace(ciLaneJoinIf), ciLaneJoin))
			}
			job.logical = append(job.logical, ciLogicalLines(body))
			job.gates = append(job.gates, gate)
		}
	}
	return jobs, stray
}

func ciInlineForm(value string) string {
	switch {
	case strings.Contains(value, "${{"):
		return "an expression"
	case strings.HasPrefix(value, "*"):
		return "an alias"
	case strings.HasPrefix(value, "&"):
		return "an anchor"
	case value == "[]":
		return "an empty list"
	case strings.HasPrefix(value, "["):
		return "a flow list"
	case strings.HasPrefix(value, "{"):
		return "a flow mapping"
	}
	return "an inline value"
}

func readCIJobExpansion(name string, lines []string, at []int) (int, bool, []ciCountProblem) {
	const (
		inJob = iota
		inStrategy
		inMatrix
		inInclude
	)
	state := inJob
	sawContent, sawStrategy, sawMatrix, sawInclude := false, false, false, false
	rows := 0
	lastRowFlow := false
	fail := func(i int, format string, args ...any) (int, bool, []ciCountProblem) {
		return 0, false, []ciCountProblem{{at[i], fmt.Sprintf("job %s ", name) + fmt.Sprintf(format, args...)}}
	}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent < 4 {
			continue
		}
		if !sawContent {
			sawContent = true
			if indent != 4 {
				return fail(i, "indents its keys by %d spaces, want 4", indent)
			}
		}
		key, value := "", ""
		m := ciPlainKey.FindStringSubmatch(line)
		if m != nil && len(m[1]) == indent {
			key, value = m[2], strings.TrimSpace(m[3])
		}
		if indent == 4 {
			if key == "" {
				return fail(i, "has a job-level line that is not a plain key (%s)", trimmed)
			}
			switch key {
			case "uses":
				return fail(i, "calls a reusable workflow (uses:), which starts jobs this count does not see")
			case "strategy":
				if sawStrategy {
					return fail(i, "declares strategy: as a second key")
				}
				if value != "" {
					return fail(i, "declares strategy: as %s", ciInlineForm(value))
				}
				sawStrategy = true
				state = inStrategy
			default:
				state = inJob
			}
			continue
		}
		if state == inJob {
			continue
		}
		if indent == 6 {
			switch {
			case key == "matrix" && sawMatrix:
				return fail(i, "declares matrix: twice")
			case key == "matrix" && value != "":
				return fail(i, "builds its matrix from %s", ciInlineForm(value))
			case key == "matrix":
				sawMatrix = true
				state = inMatrix
			case (key == "fail-fast" || key == "max-parallel") && value != "":
				state = inStrategy
			default:
				return fail(i, "has a strategy line the count does not know (%s)", trimmed)
			}
			continue
		}
		if state == inStrategy {
			return fail(i, "has a strategy line the count does not know (%s)", trimmed)
		}
		if indent == 8 {
			switch {
			case key == "include" && sawInclude:
				return fail(i, "declares include: twice")
			case key == "include" && value != "":
				return fail(i, "gives include as %s; write one row per line under it", ciInlineForm(value))
			case key == "include":
				sawInclude = true
				state = inInclude
				continue
			case key == "exclude":
				return fail(i, "has a matrix exclude list")
			case key != "":
				return fail(i, "has the matrix axis %s; the only matrix shape counted is include with literal rows", key)
			}
			return fail(i, "has a matrix line at an indent the count cannot read (%s)", trimmed)
		}
		if strings.Contains(line, "${{") {
			return fail(i, "has an expression in its matrix (%s)", trimmed)
		}
		if state != inInclude || indent == 9 || indent == 11 || indent < 8 {
			return fail(i, "has a matrix line at an indent the count cannot read (%s)", trimmed)
		}
		if indent == 10 {
			if !strings.HasPrefix(trimmed, "- ") {
				return fail(i, "has a matrix line at an indent the count cannot read (%s)", trimmed)
			}
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
			switch {
			case strings.HasPrefix(rest, "{"):
				if !strings.HasSuffix(rest, "}") || strings.Count(rest, "{") != strings.Count(rest, "}") || strings.Count(rest, "{") != 1 {
					return fail(i, "has an include row that is not a literal mapping (%s)", trimmed)
				}
				lastRowFlow = true
			case ciPlainKey.MatchString(rest):
				lastRowFlow = false
			default:
				return fail(i, "has an include row that is not a literal mapping (%s)", trimmed)
			}
			rows++
			continue
		}
		if rows == 0 || lastRowFlow {
			return fail(i, "has a matrix line at an indent the count cannot read (%s)", trimmed)
		}
	}
	if !sawContent {
		return 0, false, []ciCountProblem{{0, fmt.Sprintf("job %s has no keys", name)}}
	}
	if !sawStrategy {
		return 1, false, nil
	}
	if !sawMatrix {
		return 0, false, []ciCountProblem{{0, fmt.Sprintf("job %s declares strategy: without matrix:", name)}}
	}
	if !sawInclude {
		return 0, false, []ciCountProblem{{0, fmt.Sprintf("job %s declares matrix: without include:", name)}}
	}
	if rows == 0 {
		return 0, false, []ciCountProblem{{0, fmt.Sprintf("job %s declares an include list with no rows", name)}}
	}
	return rows, true, nil
}

func checkCIJobTimeouts(t *testing.T, jobs map[string]*ciWorkflowJob) {
	t.Helper()
	var names []string
	for name := range jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		exact, any := 0, 0
		for _, line := range jobs[name].raw {
			if line == ciJobTimeoutLine {
				exact++
			}
			if strings.Contains(line, "timeout-minutes") {
				any++
			}
		}
		if exact != 1 || any != 1 {
			t.Errorf(".github/workflows/ci.yml:%d: job %s must set %q exactly once and no other timeout-minutes, so no CI job runs longer than seven minutes", jobs[name].line, name, strings.TrimSpace(ciJobTimeoutLine))
		}
	}
}

func checkCIFullRunJobs(t *testing.T, jobs map[string]*ciWorkflowJob, stray []ciCountProblem) {
	t.Helper()
	problems := append([]ciCountProblem(nil), stray...)
	var names []string
	for name, job := range jobs {
		names = append(names, name)
		for _, p := range job.uncountable {
			if p.line == 0 {
				p.line = job.line
			}
			problems = append(problems, p)
		}
	}
	sort.Strings(names)
	sort.SliceStable(problems, func(i, j int) bool { return problems[i].line < problems[j].line })
	for _, p := range problems {
		t.Errorf(".github/workflows/ci.yml:%d: %s, so the job count cannot be read", p.line, p.text)
	}
	if len(problems) > 0 {
		t.Errorf("the job count is not compared with ciFullRunJobs until each line above is fixed")
		return
	}
	total, static, rows := 0, 0, 0
	var breakdown []string
	for _, name := range names {
		job := jobs[name]
		total += job.expands
		if job.matrix {
			rows += job.expands
			breakdown = append(breakdown, fmt.Sprintf("%s=%d", name, job.expands))
		} else {
			static++
		}
	}
	if total != ciFullRunJobs {
		t.Errorf("a full .github/workflows/ci.yml run starts %d jobs (%d static job definitions and %d matrix rows: %s), but ciFullRunJobs is %d; a change of the job count in either direction needs ciFullRunJobs changed in the same pull request (SKILL.md, CI job limit)", total, static, rows, strings.Join(breakdown, ", "), ciFullRunJobs)
	}
}

func ciLogicalLines(body []string) []string {
	var out []string
	pending := ""
	for _, line := range body {
		if strings.HasSuffix(line, `\`) {
			pending += strings.TrimSuffix(line, `\`)
			continue
		}
		line = pending + line
		pending = ""
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		out = append(out, strings.Join(strings.Fields(trimmed), " "))
	}
	if strings.TrimSpace(pending) != "" {
		out = append(out, strings.Join(strings.Fields(pending), " "))
	}
	return out
}

func requireCIJob(t *testing.T, jobs map[string]*ciWorkflowJob, name string) *ciWorkflowJob {
	t.Helper()
	job, ok := jobs[name]
	if !ok {
		t.Fatalf(".github/workflows/ci.yml has no %s job", name)
	}
	for _, line := range job.raw {
		if strings.Contains(line, "continue-on-error") {
			t.Fatalf("job %s sets continue-on-error, so a failing suite would not fail CI", name)
		}
		if ciStepIf.MatchString(line) && !ciStepGate.MatchString(line) && line != ciLaneJoinIf {
			t.Fatalf("job %s has a conditional (%s), so a suite step might not run; the only step condition allowed is if: ${{ needs.changes.outputs.<gate> == 'true' }}", name, strings.TrimSpace(line))
		}
		if ciShellKey.MatchString(line) {
			t.Fatalf("job %s overrides the step shell or defaults (%s), so a failing command might not fail the step", name, strings.TrimSpace(line))
		}
	}
	if len(job.problems) > 0 {
		t.Fatal(strings.Join(job.problems, "\n"))
	}
	if len(job.logical) == 0 {
		t.Fatalf("job %s has no run: steps", name)
	}
	return job
}

func requireCIChangesJob(t *testing.T, workflow string, jobs map[string]*ciWorkflowJob) map[string]bool {
	t.Helper()
	job, ok := jobs["changes"]
	if !ok {
		t.Fatalf(".github/workflows/%s has no changes job, but its suite jobs read needs.changes.outputs.code", workflow)
	}
	for _, name := range []string{"changes", "checks"} {
		if j, ok := jobs[name]; ok && j.docsGate {
			t.Fatalf(".github/workflows/%s job %s carries the docs-only gate, but it must run on every pull request", workflow, name)
		}
	}
	want := [][]string{{"bash scripts/check_ci_code_changed.sh"}, {"bash scripts/ci_code_changed.sh"}}
	if !reflect.DeepEqual(job.logical, want) {
		t.Fatalf(".github/workflows/%s changes job runs %q, want the detector check and then the detector: %q", workflow, job.logical, want)
	}
	outputs := 0
	declared := map[string]bool{}
	for _, line := range job.raw {
		if line == "      code: ${{ steps.diff.outputs.code }}" {
			outputs++
		}
		if m := ciChangesOut.FindStringSubmatch(line); m != nil {
			if m[1] != m[2] || declared[m[1]] {
				t.Fatalf(".github/workflows/%s changes job declares output %s twice or from another step output (%s)", workflow, m[1], strings.TrimSpace(line))
			}
			declared[m[1]] = true
		}
		if ciStepIf.MatchString(line) || strings.Contains(line, "continue-on-error") {
			t.Fatalf(".github/workflows/%s changes job has %s, so the detector check might not run", workflow, strings.TrimSpace(line))
		}
	}
	if outputs != 1 {
		t.Fatalf(".github/workflows/%s changes job declares its code output %d times, want 1", workflow, outputs)
	}
	return declared
}

func goTestFuncBody(t *testing.T, path, name string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := string(data)
	if !strings.HasPrefix(src, "//go:build pyintegration\n") {
		t.Fatalf("%s does not carry the pyintegration build tag the go-python-integration job passes", filepath.Base(path))
	}
	decl := "\nfunc " + name + "(t *testing.T) {\n"
	if strings.Count(src, decl) != 1 {
		t.Fatalf("%s does not declare %s exactly once", filepath.Base(path), name)
	}
	body := src[strings.Index(src, decl)+len(decl):]
	end := strings.Index(body, "\n}\n")
	if end < 0 {
		t.Fatalf("cannot find the end of %s in %s", name, filepath.Base(path))
	}
	return body[:end]
}

const ciPyIntegrationJob = "go-python-integration"

type ciLane struct {
	name    string
	gate    string
	noSkips bool
	command string
}

type ciPyIntegrationShard struct {
	job  string
	lane string
	gate string
	run  *regexp.Regexp
	skip *regexp.Regexp
}

type pyIntegrationCIExemption struct {
	reason string
	issue  int
}

var pyIntegrationCIExemptions = map[string]pyIntegrationCIExemption{}

func (s ciPyIntegrationShard) selects(test string) bool {
	return s.run.MatchString(test) && (s.skip == nil || !s.skip.MatchString(test))
}

func readPyIntegrationShards(t *testing.T, jobs map[string]*ciWorkflowJob) []ciPyIntegrationShard {
	t.Helper()
	if _, ok := jobs[ciPyIntegrationJob]; !ok {
		t.Fatalf(".github/workflows/ci.yml has no %s job, which holds the allowlist", ciPyIntegrationJob)
	}
	var named []string
	for name, job := range jobs {
		holds := name == "go" || name == ciShellSuitesJob
		if strings.HasPrefix(name, ciPyIntegrationJob+"-") {
			holds = true
		}
		if holds {
			named = append(named, name)
			continue
		}
		if name == ciPyIntegrationJob {
			continue
		}
		for _, line := range job.raw {
			if strings.Contains(line, "pyintegration") {
				t.Fatalf("job %s runs pyintegration tests outside the go, %s and %s jobs: %s", name, ciShellSuitesJob, ciPyIntegrationJob, strings.TrimSpace(line))
			}
		}
	}
	sort.Strings(named)
	shards := readPyIntegrationShard(t, ciPyIntegrationJob, requireCIJob(t, jobs, ciPyIntegrationJob))
	if shards[0].lane != "main" || shards[0].gate != "" {
		t.Fatalf("%s must hold the allowlist in its first lane, named main, with no condition", ciPyIntegrationJob)
	}
	if jobs[ciPyIntegrationJob].jobGate != "" || jobs[ciShellSuitesJob] == nil || jobs[ciShellSuitesJob].jobGate != "" {
		t.Fatalf("%s and %s must run on every code change, never under a suite gate", ciPyIntegrationJob, ciShellSuitesJob)
	}
	for _, name := range named {
		shards = append(shards, readPyIntegrationShard(t, name, requireCIJob(t, jobs, name))...)
	}
	return shards
}

func readCILanes(t *testing.T, name string, job *ciWorkflowJob) []ciLane {
	t.Helper()
	var lanes []ciLane
	seen := map[string]bool{}
	joined := false
	for si, step := range job.logical {
		for _, line := range step {
			if !strings.Contains(line, ciLaneScript) {
				continue
			}
			if len(step) != 1 {
				t.Fatalf("job %s must run %s in a step of one command: %s", name, ciLaneScript, line)
			}
			if joined {
				t.Fatalf("job %s runs a lane command after the join: %s", name, line)
			}
			if line == ciLaneJoin {
				if job.gates[si] != ciLaneJoinGate || len(lanes) == 0 {
					t.Fatalf("job %s must join its lanes in a step with the condition %q, after at least one lane starts, or a failed step hides the output of every lane", name, strings.TrimSpace(ciLaneJoinIf))
				}
				joined = true
				continue
			}
			m := ciLaneStart.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("job %s has a lane command this guard cannot read: %s", name, line)
			}
			if seen[m[2]] {
				t.Fatalf("job %s starts lane %s twice", name, m[2])
			}
			seen[m[2]] = true
			lanes = append(lanes, ciLane{name: m[2], gate: job.gates[si], noSkips: m[1] != "", command: m[3]})
		}
	}
	if len(lanes) > 0 && !joined {
		t.Fatalf("job %s starts lanes but never runs %q, so a failing lane passes", name, ciLaneJoin)
	}
	return lanes
}

func checkCILaneJobs(t *testing.T, jobs map[string]*ciWorkflowJob) {
	t.Helper()
	var names []string
	for name := range jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		uses := false
		for _, line := range jobs[name].raw {
			if strings.Contains(line, ciLaneScript) {
				uses = true
			}
		}
		if !uses {
			continue
		}
		job := requireCIJob(t, jobs, name)
		if len(readCILanes(t, name, job)) == 0 {
			t.Errorf("job %s names %s but starts no lane", name, ciLaneScript)
		}
		first := ""
		for i, line := range job.raw {
			if ciStepStart.MatchString(line) && i+1 < len(job.raw) {
				first = strings.TrimSpace(job.raw[i+1])
				break
			}
		}
		if first != "run: "+ciLaneClock {
			t.Errorf("job %s must run %q in its first step, which gives the join its deadline; found %q", name, ciLaneClock, first)
		}
	}
}

func compilePyIntegrationPattern(t *testing.T, job, flag, pattern string) *regexp.Regexp {
	t.Helper()
	if strings.Contains(pattern, "/") {
		t.Fatalf("%s %s pattern has a /, and go test then matches subtests, which this guard does not model: %s", job, flag, pattern)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("%s %s regex does not compile: %v", job, flag, err)
	}
	return re
}

func readPyIntegrationShard(t *testing.T, name string, job *ciWorkflowJob) []ciPyIntegrationShard {
	t.Helper()
	var shards []ciPyIntegrationShard
	for _, lane := range readCILanes(t, name, job) {
		if !strings.Contains(lane.command, "pyintegration") {
			continue
		}
		m := ciPyLaneCmd.FindStringSubmatch(lane.command)
		if m == nil {
			t.Fatalf("%s lane %s must be one verbose pyintegration go test with -timeout, one -run '...', at most one -skip '...' and the packages ./...: %s", name, lane.name, lane.command)
		}
		if !lane.noSkips {
			t.Fatalf("%s lane %s must start with --no-skips, or a --- SKIP line does not fail the job", name, lane.name)
		}
		label := name + " lane " + lane.name
		shard := ciPyIntegrationShard{job: label, lane: lane.name, gate: lane.gate, run: compilePyIntegrationPattern(t, label, "-run", m[1])}
		if m[2] != "" {
			shard.skip = compilePyIntegrationPattern(t, label, "-skip", m[3])
		}
		shards = append(shards, shard)
	}
	if len(shards) == 0 {
		t.Fatalf("%s starts no pyintegration lane", name)
	}
	for _, step := range job.logical {
		for _, line := range step {
			if !strings.Contains(line, "pyintegration") || line == ciPyBuildLine || line == ciPyBinaryLine {
				continue
			}
			if !strings.HasPrefix(line, "bash "+ciLaneScript+" start ") {
				t.Fatalf("%s runs pyintegration tests outside a lane: %s", name, line)
			}
		}
	}
	return shards
}

func pyIntegrationBuildTests(t *testing.T, schedDir string) ([]string, map[string]bool) {
	t.Helper()
	ctx := build.Default
	ctx.GOOS = "linux"
	ctx.GOARCH = "amd64"
	untaggedCtx := ctx
	untaggedCtx.BuildTags = nil
	ctx.BuildTags = []string{"pyintegration"}
	paths, err := filepath.Glob(filepath.Join(schedDir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var tests []string
	tagged := map[string]bool{}
	for _, path := range paths {
		ok, err := ctx.MatchFile(schedDir, filepath.Base(path))
		if err != nil {
			t.Fatalf("read build constraints of %s: %v", filepath.Base(path), err)
		}
		if !ok {
			continue
		}
		untagged, err := untaggedCtx.MatchFile(schedDir, filepath.Base(path))
		if err != nil {
			t.Fatalf("read build constraints of %s: %v", filepath.Base(path), err)
		}
		for _, name := range goTestRunnersInFile(t, fset, path) {
			tests = append(tests, name)
			if !untagged {
				tagged[name] = true
			}
		}
	}
	if len(tests) == 0 {
		t.Fatalf("found no test functions in %s", schedDir)
	}
	sort.Strings(tests)
	return tests, tagged
}

func goTestRunnersInFile(t *testing.T, fset *token.FileSet, path string) []string {
	t.Helper()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", filepath.Base(path), err)
	}
	testingName := ""
	for _, imp := range file.Imports {
		if imp.Path.Value != `"testing"` {
			continue
		}
		testingName = "testing"
		if imp.Name != nil {
			testingName = imp.Name.Name
		}
	}
	if testingName == "" {
		return nil
	}
	var names []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		if goTestRunnerName(fn, testingName, "Test", "T") || goTestRunnerName(fn, testingName, "Fuzz", "F") {
			names = append(names, fn.Name.Name)
		}
	}
	return names
}

const ciFeedWeightFilter = "^TestFeedWeight"

func ciFeedWeightTestLine(t *testing.T, name string, job *ciWorkflowJob, lane, prefix string) string {
	t.Helper()
	found := ""
	for _, l := range readCILanes(t, name, job) {
		if l.name == lane {
			if l.gate != "" {
				t.Fatalf("job %s lane %s must have no condition", name, lane)
			}
			found = l.command
		}
	}
	if !strings.HasPrefix(found, prefix) {
		t.Fatalf("job %s must start lane %s with a command that begins %q: %q", name, lane, prefix, found)
	}
	return found
}

func checkGoOnlyCheckout(t *testing.T, job *ciWorkflowJob) {
	t.Helper()
	copied := false
	for _, line := range job.raw {
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, "run: "+ciGoOnlyCopy) {
			copied = true
		}
		if !copied && (strings.Contains(trimmed, "setup-uv") || strings.Contains(trimmed, "uv sync")) {
			t.Fatalf("job go sets up Python before %q, so the Go tests could read the Python environment", ciGoOnlyCopy)
		}
		if strings.Contains(trimmed, "go-only") && !strings.HasSuffix(trimmed, ciGoOnlyCopy) && !strings.Contains(trimmed, " -- "+ciGoOnlyTest) {
			t.Fatalf("job go changes the Go-only checkout outside its copy and its test lane: %s", trimmed)
		}
	}
	if !copied {
		t.Fatalf("job go must run %q before any Python setup, so the Go tests prove that they need no Python environment", ciGoOnlyCopy)
	}
}

func ciFeedWeightPattern(t *testing.T, name, flag, want string, re *regexp.Regexp, line string) {
	t.Helper()
	m := re.FindAllStringSubmatch(line, -1)
	if strings.Count(line, flag+" ") != 1 || len(m) != 1 || m[0][1] != want {
		t.Fatalf("job %s must pass %s '%s' exactly once, so the go filter removes only tests that go-race or a replay suite runs: %s", name, flag, want, line)
	}
}

func readReplaySuiteTests(t *testing.T, jobs map[string]*ciWorkflowJob, repoRoot string) []string {
	t.Helper()
	job := requireCIJob(t, jobs, ciShellSuitesJob)
	if !job.docsGate || job.jobGate != "" {
		t.Fatalf("job %s must carry needs: changes and the code condition, never a suite gate, so it runs the replay suites on every code change", ciShellSuitesJob)
	}
	var names []string
	commands := map[string][]string{}
	for si, step := range job.logical {
		if job.gates[si] != "" {
			continue
		}
		for _, line := range step {
			m := ciSuiteInvoke.FindStringSubmatch(line)
			if m == nil || !strings.HasSuffix(m[1], "_replay.sh") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(repoRoot, "scripts", m[1]))
			if err != nil {
				t.Fatal(err)
			}
			text := strings.ReplaceAll(string(data), "\\\n    ", "")
			if !strings.HasPrefix(text, "#!/usr/bin/env bash\nset -euo pipefail\n") {
				t.Fatalf("scripts/%s must start with set -euo pipefail, so a failing recording test fails the suite", m[1])
			}
			commands[m[1]] = strings.Split(text, "\n")
			for _, cmd := range commands[m[1]] {
				if h := ciReplayHarness.FindStringSubmatch(cmd); h != nil {
					names = append(names, strings.Split(strings.Trim(h[1], "()"), "|")...)
				}
			}
		}
	}
	sort.Strings(names)
	suites := make([]string, 0, len(commands))
	for suite := range commands {
		suites = append(suites, suite)
	}
	sort.Strings(suites)
	for _, suite := range suites {
		for _, cmd := range commands[suite] {
			for _, name := range names {
				if strings.Contains(cmd, name) && !strings.Contains(cmd, ciReplayExec) {
					t.Errorf("scripts/%s runs the recording test %s without %q: %s", suite, name, ciReplayExec, cmd)
				}
			}
		}
	}
	return names
}

func checkReplaySuiteTests(t *testing.T, names []string, schedDir string) {
	t.Helper()
	if len(names) == 0 {
		t.Fatalf("job %s runs no recording test through a replay suite", ciShellSuitesJob)
	}
	ordinary := build.Default
	ordinary.GOOS = "linux"
	ordinary.GOARCH = "amd64"
	ordinary.CgoEnabled = true
	ordinary.BuildTags = nil
	paths, err := filepath.Glob(filepath.Join(schedDir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	declared := map[string]bool{}
	for _, path := range paths {
		ok, err := ordinary.MatchFile(schedDir, filepath.Base(path))
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		for _, name := range goTestRunnersInFile(t, fset, path) {
			declared[name] = true
		}
	}
	for i, name := range names {
		if i > 0 && names[i-1] == name {
			t.Errorf("two replay suite commands run the recording test %s with only output variables", name)
		}
		if !declared[name] {
			t.Errorf("a replay suite runs %s, but the ordinary build of the scheduler package does not declare it", name)
		}
		if regexp.MustCompile(ciFeedWeightFilter).MatchString(name) {
			t.Errorf("the replay suite test %s matches the feed weight filter %q", name, ciFeedWeightFilter)
		}
	}
}

func checkFeedWeightSplit(t *testing.T, jobs map[string]*ciWorkflowJob, schedDir string, shards []ciPyIntegrationShard) {
	t.Helper()
	goJob := requireCIJob(t, jobs, "go")
	raceJob := requireCIJob(t, jobs, "go-race")
	for _, name := range []string{"go", "go-race"} {
		if job := jobs[name]; !job.docsGate || job.jobGate != "" {
			t.Fatalf("job %s must carry needs: changes and the code condition, never a suite gate, so it runs on every code change", name)
		}
	}
	checkGoOnlyCheckout(t, goJob)
	goLine := ciFeedWeightTestLine(t, "go", goJob, "go", ciGoOnlyTest)
	raceLine := ciFeedWeightTestLine(t, "go-race", raceJob, "feed-weight", "go -C scheduler test ")
	if strings.Contains(goLine, "-run") || !strings.HasSuffix(goLine, " ./...") {
		t.Fatalf("job go must select tests only with -skip and name the packages ./...: %s", goLine)
	}
	if strings.Contains(raceLine, "-skip") || !strings.Contains(raceLine, " -race ") || !strings.Contains(raceLine, " -count=1 ") || !strings.HasSuffix(raceLine, " .") {
		t.Fatalf("the go-race feed weight command must pass -race and -count=1, no -skip, and name the package .: %s", raceLine)
	}
	replayed := readReplaySuiteTests(t, jobs, filepath.Dir(schedDir))
	checkReplaySuiteTests(t, replayed, schedDir)
	ciFeedWeightPattern(t, "go", "-skip", "^(TestFeedWeight.*|"+strings.Join(replayed, "|")+")$", ciSkipPattern, goLine)
	ciFeedWeightPattern(t, "go-race", "-run", ciFeedWeightFilter, ciRunPattern, raceLine)
	skip := regexp.MustCompile(ciFeedWeightFilter)
	run := regexp.MustCompile(ciFeedWeightFilter)

	ordinary := build.Default
	ordinary.GOOS = "linux"
	ordinary.GOARCH = "amd64"
	ordinary.CgoEnabled = true
	ordinary.BuildTags = nil
	race := ordinary
	race.BuildTags = []string{"race"}
	fset := token.NewFileSet()
	skippedRoot := map[string]string{}
	var outside []string
	raced := map[string]string{}
	err := filepath.WalkDir(schedDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dir := filepath.Dir(path)
		if d.IsDir() {
			if path == schedDir {
				return nil
			}
			base := d.Name()
			if base == "testdata" || base == "vendor" || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(schedDir, path)
		if err != nil {
			return err
		}
		inOrdinary, err := ordinary.MatchFile(dir, d.Name())
		if err != nil {
			return fmt.Errorf("read build constraints of %s: %v", rel, err)
		}
		inRace := false
		if dir == schedDir {
			if inRace, err = race.MatchFile(dir, d.Name()); err != nil {
				return fmt.Errorf("read build constraints of %s: %v", rel, err)
			}
		}
		if !inOrdinary && !inRace {
			return nil
		}
		for _, name := range goTestRunnersInFile(t, fset, path) {
			if inOrdinary && skip.MatchString(name) {
				if dir == schedDir {
					skippedRoot[name] = rel
				} else {
					outside = append(outside, fmt.Sprintf("go skips the untagged feed weight test %s in %s, which is outside the scheduler root package, so the go-race step (package .) never runs it", name, filepath.ToSlash(filepath.Dir(rel))))
				}
			}
			if inRace && run.MatchString(name) {
				raced[name] = rel
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", schedDir, err)
	}
	if len(skippedRoot) == 0 && len(outside) == 0 {
		t.Errorf("the go -skip pattern %q matches no untagged test in the scheduler module", skip.String())
	}
	if len(raced) == 0 {
		t.Errorf("the go-race -run pattern %q matches no test in the -race build of the scheduler package", run.String())
	}
	sort.Strings(outside)
	for _, msg := range outside {
		t.Error(msg)
	}
	names := map[string]bool{}
	for name := range skippedRoot {
		names[name] = true
	}
	for name := range raced {
		names[name] = true
	}
	var sorted []string
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	for _, name := range sorted {
		file, skipped := skippedRoot[name]
		raceFile, inRace := raced[name]
		switch {
		case skipped && !inRace:
			t.Errorf("go skips %s (%s), but the -race build of the scheduler package does not declare it, so no CI job runs it", name, file)
		case inRace && !skipped:
			t.Errorf("go-race runs %s (%s), but the ordinary build does not declare it, so the go filter and the race filter select different sets", name, raceFile)
		}
		for _, shard := range shards {
			if shard.selects(name) {
				t.Errorf("%s also runs the untagged feed weight test %s, which go-race already runs", shard.job, name)
			}
		}
	}
}

func goTestRunnerName(fn *ast.FuncDecl, testingName, prefix, param string) bool {
	name := fn.Name.Name
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) > len(prefix) {
		if r, _ := utf8.DecodeRuneInString(name[len(prefix):]); unicode.IsLower(r) {
			return false
		}
	}
	params := fn.Type.Params.List
	if len(params) != 1 || len(params[0].Names) > 1 || fn.Type.Results != nil {
		return false
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != param {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == testingName
}

func checkPyIntegrationPartition(t *testing.T, shards []ciPyIntegrationShard, tests []string, tagged map[string]bool) {
	t.Helper()
	allowlist := shards[0].run
	selected := map[string]int{}
	for _, test := range tests {
		var owners []string
		for _, shard := range shards {
			if shard.selects(test) {
				owners = append(owners, shard.job)
				selected[shard.job]++
			}
		}
		allowed := allowlist.MatchString(test)
		_, exempt := pyIntegrationCIExemptions[test]
		switch {
		case !allowed && len(owners) > 0:
			t.Errorf("%s runs %s, which the %s allowlist does not select", strings.Join(owners, " and "), test, ciPyIntegrationJob)
		case allowed && exempt:
			t.Errorf("pyIntegrationCIExemptions exempts %s, but the %s allowlist selects it", test, ciPyIntegrationJob)
		case allowed && len(owners) == 0:
			t.Errorf("no %s shard job runs the allowlisted %s", ciPyIntegrationJob, test)
		case len(owners) > 1:
			t.Errorf("%s runs in more than one shard job: %s", test, strings.Join(owners, ", "))
		case tagged[test] && !allowed && !exempt:
			t.Errorf("the pyintegration test %s runs in no CI job: add it to the %s allowlist, or to pyIntegrationCIExemptions with a written reason and an issue number", test, ciPyIntegrationJob)
		}
	}
	var exempted []string
	for test := range pyIntegrationCIExemptions {
		exempted = append(exempted, test)
	}
	sort.Strings(exempted)
	for _, test := range exempted {
		exemption := pyIntegrationCIExemptions[test]
		if !tagged[test] {
			t.Errorf("pyIntegrationCIExemptions exempts %s, which is not a test that only the pyintegration build declares", test)
		}
		if strings.TrimSpace(exemption.reason) == "" || exemption.issue <= 0 {
			t.Errorf("pyIntegrationCIExemptions entry for %s needs a written reason and an issue number", test)
		}
	}
	for _, shard := range shards {
		if selected[shard.job] == 0 {
			t.Errorf("%s selects no test, so it proves nothing", shard.job)
		}
	}
}

const ciShellSuitesJob = "shell-suites"

type ciSuiteShard struct {
	job       string
	gate      string
	jobGate   string
	scenarios []string
}

func readCIShardList(t *testing.T, job, script string, w shellSuiteWiring, envArgs string) []string {
	t.Helper()
	if n := strings.Count(envArgs, w.shardEnv); n != 1 {
		t.Fatalf("the %s command for scripts/%s must name %s exactly once, as %s='<scenarios>' before bash, found %d: %s", job, script, w.shardEnv, w.shardEnv, n, envArgs)
	}
	m := regexp.MustCompile(` ` + regexp.QuoteMeta(w.shardEnv) + `='([^']*)' `).FindStringSubmatch(" " + envArgs)
	if m == nil {
		t.Fatalf("the %s command for scripts/%s must set %s to one single-quoted literal scenario list before bash: %s", job, script, w.shardEnv, envArgs)
	}
	list := strings.Fields(m[1])
	if len(list) == 0 {
		t.Fatalf("the %s command for scripts/%s sets an empty %s, and the script then runs its whole default list", job, script, w.shardEnv)
	}
	seen := map[string]bool{}
	for _, name := range list {
		if !ciShardName.MatchString(name) {
			t.Fatalf("the %s command for scripts/%s lists %q in %s, which is not a plain scenario name", job, script, name, w.shardEnv)
		}
		if seen[name] {
			t.Fatalf("the %s command for scripts/%s lists scenario %s twice in %s", job, script, name, w.shardEnv)
		}
		seen[name] = true
	}
	return list
}

func readShardDefaults(t *testing.T, script string, w shellSuiteWiring, src string) []string {
	t.Helper()
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(w.shardDefault) + `="\$\{` + regexp.QuoteMeta(w.shardEnv) + `:-([^}"$]*)\}"$`)
	assignments := 0
	var defaults string
	matched := 0
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), w.shardDefault+"=") {
			assignments++
		}
		if m := re.FindStringSubmatch(line); m != nil {
			matched++
			defaults = m[1]
		}
	}
	if assignments != 1 || matched != 1 {
		t.Fatalf("scripts/%s must assign %s exactly once, as %s=\"${%s:-<default scenarios>}\"", script, w.shardDefault, w.shardDefault, w.shardEnv)
	}
	list := strings.Fields(defaults)
	if len(list) == 0 || strings.Join(list, " ") != defaults {
		t.Fatalf("scripts/%s must list its default %s as single-space separated names: %q", script, w.shardDefault, defaults)
	}
	seen := map[string]bool{}
	for _, name := range list {
		if !ciShardName.MatchString(name) || seen[name] {
			t.Fatalf("scripts/%s default %s has a repeated or unsupported scenario name %q", script, w.shardDefault, name)
		}
		seen[name] = true
	}
	line := `echo "` + fmt.Sprintf(w.marker, "$"+w.shardDefault) + `"`
	if strings.Count(src, line) != 1 {
		t.Fatalf("scripts/%s must print its success line once from the scenario list it ran: %s", script, line)
	}
	return list
}

func checkCIShardPartition(t *testing.T, script string, w shellSuiteWiring, src, workflow string, runs []ciSuiteShard) {
	t.Helper()
	defaults := readShardDefaults(t, script, w, src)
	if len(runs) == 0 {
		t.Errorf("no CI step runs scripts/%s", script)
	}
	if n := strings.Count(workflow, w.shardEnv); n != len(runs) {
		t.Errorf(".github/workflows/ci.yml names %s %d times, but %d CI commands run scripts/%s with it", w.shardEnv, n, len(runs), script)
	}
	for _, m := range regexp.MustCompile(regexp.QuoteMeta(w.shardEnv)+`='([^']*)'`).FindAllStringSubmatch(workflow, -1) {
		if strings.Join(strings.Fields(m[1]), " ") != m[1] {
			t.Errorf(".github/workflows/ci.yml sets %s='%s', which is not a single-space separated list, so its success line differs from the marker", w.shardEnv, m[1])
		}
	}
	owners := map[string][]string{}
	for _, run := range runs {
		for _, name := range run.scenarios {
			owners[name] = append(owners[name], run.job+" (gate "+run.gate+")")
		}
	}
	for _, run := range runs {
		for _, name := range run.scenarios {
			want, ok := w.shardGates[name]
			if !ok {
				continue
			}
			if run.jobGate != want || run.gate != want {
				t.Errorf("%s runs scenario %s of scripts/%s under job gate %q, but its shardGates entry requires the job-level gate %q", run.job, name, script, run.jobGate, want)
			}
		}
	}
	known := map[string]bool{}
	for _, name := range defaults {
		known[name] = true
		if reason, manual := w.manualShards[name]; manual {
			if strings.TrimSpace(reason) == "" {
				t.Errorf("scripts/%s keeps scenario %s manual without a reason", script, name)
			}
			if _, gated := w.shardGates[name]; gated || len(owners[name]) > 0 {
				t.Errorf("scenario %s of scripts/%s is manual, so it must have no shardGates entry and no CI step (found %s)", name, script, strings.Join(owners[name], ", "))
			}
			continue
		}
		if gate, ok := w.shardGates[name]; !ok {
			t.Errorf("scenario %s of scripts/%s has no shardGates entry: give it the one gate whose paths it proves", name, script)
		} else if !wiringHasGate(w, gate) {
			t.Errorf("shardGates gives scenario %s of scripts/%s gate %s, which is not one of its gates %v", name, script, gate, w.gates)
		}
		switch len(owners[name]) {
		case 0:
			t.Errorf("no CI step runs scenario %s of scripts/%s: add it to exactly one %s list", name, script, w.shardEnv)
		case 1:
		default:
			t.Errorf("scenario %s of scripts/%s runs in more than one shard: %s", name, script, strings.Join(owners[name], ", "))
		}
	}
	var unknown []string
	for name := range owners {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unknown)
	for _, name := range unknown {
		t.Errorf("%s runs scenario %s of scripts/%s, which is not in its default %s list", strings.Join(owners[name], ", "), name, script, w.shardDefault)
	}
	var stale []string
	for name := range w.shardGates {
		if !known[name] {
			stale = append(stale, name)
		}
	}
	for name := range w.manualShards {
		if !known[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	for _, name := range stale {
		t.Errorf("the scripts/%s wiring names scenario %s in shardGates or manualShards, but its default %s list does not", script, name, w.shardDefault)
	}
}

func wiringHasGate(w shellSuiteWiring, gate string) bool {
	if len(w.gates) == 0 {
		return gate == ""
	}
	for _, g := range w.gates {
		if g == gate {
			return true
		}
	}
	return false
}

func checkCIStepGates(t *testing.T, jobs map[string]*ciWorkflowJob, declared map[string]bool) {
	t.Helper()
	var names []string
	for name := range jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if g := jobs[name].jobGate; g != "" && !declared[g] {
			t.Errorf("job %s is gated on needs.changes.outputs.%s, which is not a suite gate the changes job declares", name, g)
		}
		for _, line := range jobs[name].raw {
			m := ciStepGate.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			if m[1] == "code" || !declared[m[1]] {
				t.Errorf("job %s gates a step on needs.changes.outputs.%s, which is not a suite gate the changes job declares", name, m[1])
			}
		}
	}
}

func checkGatedPyIntegrationShards(t *testing.T, shards []ciPyIntegrationShard, tests []string) {
	t.Helper()
	wrappers := map[string]shellSuiteWiring{}
	for _, w := range shellSuiteWirings {
		if w.goTest != "" {
			wrappers[w.goTest] = w
		}
	}
	for _, test := range tests {
		for _, shard := range shards {
			if !shard.selects(test) {
				continue
			}
			w, isWrapper := wrappers[test]
			switch {
			case shard.gate != "" && !isWrapper:
				t.Errorf("%s runs %s only when needs.changes.outputs.%s is true, but only a shell suite wrapper with that gate may run under a condition", shard.job, test, shard.gate)
			case isWrapper && !wiringHasGate(w, shard.gate):
				t.Errorf("%s runs %s under condition %q, but its shellSuiteWirings gates are %v", shard.job, test, shard.gate, w.gates)
			}
		}
	}
}

func TestShellSuiteCIWiring(t *testing.T) {
	t.Parallel()
	schedDir, repoRoot := shellSuiteRepoRoot(t)
	suites, err := filepath.Glob(filepath.Join(repoRoot, "scripts", "test_*.sh"))
	if err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	for _, suite := range suites {
		present[filepath.Base(suite)] = true
	}
	var names []string
	for name := range present {
		names = append(names, name)
	}
	for name := range shellSuiteWirings {
		if !present[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	workflowPath := filepath.Join(repoRoot, ".github", "workflows", "ci.yml")
	workflow, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(workflow), "GOFLAGS") {
		t.Fatal(".github/workflows/ci.yml sets GOFLAGS, which can change the tests a go-python-integration shard selects")
	}
	checkCIConcurrency(t, workflow)
	jobs, stray := parseCIWorkflowJobs(t, workflowPath)
	checkCIFullRunJobs(t, jobs, stray)
	checkCIJobTimeouts(t, jobs)
	checkCILaneJobs(t, jobs)
	var declared map[string]bool
	for _, wf := range []string{"ci.yml", "container.yml"} {
		wfJobs := jobs
		if wf != "ci.yml" {
			wfJobs, _ = parseCIWorkflowJobs(t, filepath.Join(repoRoot, ".github", "workflows", wf))
		}
		outputs := requireCIChangesJob(t, wf, wfJobs)
		if wf == "ci.yml" {
			declared = outputs
		}
	}
	checkCIStepGates(t, jobs, declared)
	shards := readPyIntegrationShards(t, jobs)
	allowlist := shards[0].run
	requireCIJob(t, jobs, ciShellSuitesJob)
	var shellJobs []string
	for name, job := range jobs {
		runsSuite := false
		for _, step := range job.logical {
			for _, line := range step {
				if strings.Contains(line, "scripts/test_") {
					runsSuite = true
				}
			}
		}
		if runsSuite || name == ciShellSuitesJob || strings.HasPrefix(name, ciShellSuitesJob+"-") {
			shellJobs = append(shellJobs, name)
		}
	}
	sort.Strings(shellJobs)
	pyTests, pyTagged := pyIntegrationBuildTests(t, schedDir)
	checkPyIntegrationPartition(t, shards, pyTests, pyTagged)
	checkGatedPyIntegrationShards(t, shards, pyTests)
	checkFeedWeightSplit(t, jobs, schedDir, shards)

	invoked := map[string]int{}
	shardRuns := map[string][]ciSuiteShard{}
	usedGates := map[string]map[string]bool{}
	for _, jobName := range shellJobs {
		shellJob := requireCIJob(t, jobs, jobName)
		for _, line := range shellJob.raw {
			if ciShellJobKey.MatchString(line) {
				t.Fatalf("job %s declares %s, so each of its suites might not run once on its own runner", jobName, strings.TrimSpace(line))
			}
		}
		var rootSuites []string
		soleRoot := ""
		shardInvocations := map[string]int{}
		for si, step := range shellJob.logical {
			gate := shellJob.gates[si]
			for _, line := range step {
				all := strings.Count(line, "scripts/test_")
				found := ciSuiteInvoke.FindAllStringSubmatch(line, -1)
				if all == 0 {
					continue
				}
				if all != 1 || len(found) != 1 {
					t.Fatalf("%s must invoke one suite per command as bash scripts/test_<name>.sh: %s", jobName, line)
				}
				script := found[0][1]
				invoked[script]++
				w, ok := shellSuiteWirings[script]
				if !ok || !w.ciStep {
					t.Fatalf("%s runs scripts/%s, which is not declared as a shell-suites step", jobName, script)
				}
				if !wiringHasGate(w, gate) {
					t.Fatalf("the %s step that runs scripts/%s has condition %q, but its shellSuiteWirings gates are %v (no gates means no condition)", jobName, script, gate, w.gates)
				}
				if usedGates[script] == nil {
					usedGates[script] = map[string]bool{}
				}
				usedGates[script][gate] = true
				if w.sudo {
					rootSuites = append(rootSuites, script)
					if w.soleRoot {
						soleRoot = script
					}
				}
				if strings.Contains(line, "#") {
					t.Fatalf("the %s command for scripts/%s contains #, so part of it may be a comment: %s", jobName, script, line)
				}
				if m := ciLaneStart.FindStringSubmatch(line); m != nil {
					if w.sudo || gate != "" {
						t.Fatalf("%s starts scripts/%s in a lane, but a root or gated suite must run in its own step", jobName, script)
					}
					line = m[3]
				}
				const runner = "bash scripts/run_ci_shell_suite.sh "
				if !strings.HasPrefix(line, runner) {
					t.Fatalf("%s must run scripts/%s through scripts/run_ci_shell_suite.sh: %s", jobName, script, line)
				}
				sep := strings.Index(line, " -- ")
				if sep < 0 || strings.Count(line, " -- ") != 1 {
					t.Fatalf("%s command for scripts/%s must have one -- separator: %s", jobName, script, line)
				}
				if sep < len(runner) {
					t.Fatalf("%s command for scripts/%s must pass its runner options before --: %s", jobName, script, line)
				}
				opts, cmd := line[len(runner):sep], line[sep+len(" -- "):]
				if !strings.HasSuffix(cmd, "bash scripts/"+script) {
					t.Fatalf("%s command for scripts/%s must end with bash scripts/%s: %s", jobName, script, script, cmd)
				}
				if w.sudo != strings.HasPrefix(cmd, "sudo env ") || (!w.sudo && strings.Contains(cmd, "sudo")) {
					t.Fatalf("scripts/%s sudo=%v, but its %s command is: %s", script, w.sudo, jobName, cmd)
				}
				marker := w.marker
				if w.shardEnv != "" {
					shardInvocations[script]++
					if shardInvocations[script] > 1 {
						t.Fatalf("job %s runs the sharded scripts/%s more than once; give each scenario list its own job", jobName, script)
					}
					list := readCIShardList(t, jobName, script, w, strings.TrimSuffix(cmd, "bash scripts/"+script))
					shardRuns[script] = append(shardRuns[script], ciSuiteShard{job: jobName, gate: gate, jobGate: shellJob.jobGate, scenarios: list})
					marker = fmt.Sprintf(w.marker, strings.Join(list, " "))
				}
				if strings.Count(opts, "--marker ") != 1 || !strings.Contains(opts, "--marker '"+marker+"'") {
					t.Fatalf("%s command for scripts/%s does not require exactly its success line %q", jobName, script, marker)
				}
				if strings.Count(opts, "--forbid '") != len(w.forbidden) {
					t.Fatalf("%s command for scripts/%s must forbid exactly its %d unpermitted omissions: %s", jobName, script, len(w.forbidden), opts)
				}
				for _, text := range w.forbidden {
					if !strings.Contains(opts, "--forbid '"+text+"'") {
						t.Fatalf("%s command for scripts/%s does not forbid %q", jobName, script, text)
					}
				}
				for _, env := range w.requireEnv {
					if !strings.Contains(" "+cmd+" ", " "+env+"=1 ") {
						t.Fatalf("%s command for scripts/%s does not set %s=1", jobName, script, env)
					}
				}
			}
		}
		if soleRoot != "" {
			for _, other := range rootSuites {
				if other != soleRoot {
					t.Errorf("job %s runs scripts/%s, which changes host-wide systemd files and state, beside the root suite scripts/%s; give it a job with no other root suite", jobName, soleRoot, other)
				}
			}
		}
	}

	for _, name := range names {
		w, ok := shellSuiteWirings[name]
		if !ok {
			t.Errorf("scripts/%s has no declared wiring: add it to shellSuiteWirings as a Go wrapper test, a shell-suites step, or manual-only with a reason", name)
			continue
		}
		if !present[name] {
			t.Errorf("shellSuiteWirings declares scripts/%s, which does not exist", name)
			continue
		}
		kinds := 0
		if w.goTest != "" {
			kinds++
		}
		if w.ciStep {
			kinds++
		}
		if w.manualReason != "" {
			kinds++
		}
		if kinds != 1 {
			t.Errorf("scripts/%s must declare exactly one wiring (Go wrapper, shell-suites step, or manual-only reason)", name)
			continue
		}
		if w.manualReason == "" && w.marker == "" {
			t.Errorf("scripts/%s declares no success line", name)
		}
		switch {
		case w.goTest != "":
			if !allowlist.MatchString(w.goTest) {
				t.Errorf("the go-python-integration allowlist does not select %s, so scripts/%s never runs", w.goTest, name)
			}
			body := goTestFuncBody(t, filepath.Join(schedDir, w.goTestFile), w.goTest)
			if !strings.Contains(body, `"`+name+`"`) || !strings.Contains(body, "exec.Command(") {
				t.Errorf("%s does not run scripts/%s", w.goTest, name)
			}
			if !strings.Contains(body, `assertShellSuiteOutput(t, "`+name+`", `) {
				t.Errorf("%s does not check scripts/%s output with assertShellSuiteOutput", w.goTest, name)
			}
		case w.ciStep && w.shardEnv == "":
			if invoked[name] != 1 {
				t.Errorf("the CI jobs run scripts/%s %d times, want exactly once", name, invoked[name])
			}
		}
		if w.ciStep {
			for _, gate := range w.gates {
				if !usedGates[name][gate] {
					t.Errorf("shellSuiteWirings gives scripts/%s gate %s, but no CI step runs it under that condition", name, gate)
				}
			}
		}

		src, err := os.ReadFile(filepath.Join(repoRoot, "scripts", name))
		if err != nil {
			t.Fatal(err)
		}
		if w.shardEnv != "" {
			if !w.ciStep || w.shardDefault == "" || strings.Count(w.marker, "%s") != 1 || strings.Count(w.marker, "%") != 1 {
				t.Errorf("scripts/%s declares shards, so it needs ciStep, shardDefault and a marker with one %%s for the scenario list", name)
				continue
			}
			checkCIShardPartition(t, name, w, string(src), string(workflow), shardRuns[name])
		}
		for _, env := range w.requireEnv {
			if !strings.Contains(string(src), env) {
				t.Errorf("scripts/%s does not read %s", name, env)
			}
		}
		for text, reason := range w.permitted {
			if strings.TrimSpace(reason) == "" {
				t.Errorf("scripts/%s permits omission %q without a reason", name, text)
			}
		}
		declared := append([]string{}, w.forbidden...)
		for text := range w.permitted {
			declared = append(declared, text)
		}
		used := map[string]bool{}
		for _, line := range strings.Split(string(src), "\n") {
			m := ciOmissionMsg.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			hits := 0
			for _, text := range declared {
				if strings.Contains(m[1], text) {
					hits++
					used[text] = true
				}
			}
			if hits != 1 {
				t.Errorf("scripts/%s omission line %q must match exactly one forbidden or permitted omission", name, m[1])
			}
		}
		for _, text := range declared {
			if !used[text] {
				t.Errorf("scripts/%s declares omission %q, which the script never prints", name, text)
			}
		}
	}
}

func TestRunCIShellSuiteVerdicts(t *testing.T) {
	t.Parallel()
	_, repoRoot := shellSuiteRepoRoot(t)
	runner := filepath.Join(repoRoot, "scripts", "run_ci_shell_suite.sh")
	const marker = "OK: stub suite passed"
	const forbidden = "note: stub check skipped"
	cases := []struct {
		name   string
		script string
		pass   bool
	}{
		{"marker only", `printf '%s\n' "$1"; exit 0`, true},
		{"marker and SKIP line", `printf '%s\nSKIP: x\n' "$1"; exit 0`, false},
		{"marker as a prefix only", `printf '%s extra\n' "$1"; exit 0`, false},
		{"marker, exit 3 and forbidden text", `printf '%s\n%s\n' "$1" "$2"; exit 3`, false},
		{"marker and exit 3", `printf '%s\n' "$1"; exit 3`, false},
		{"marker and forbidden text", `printf '%s\nx %s\n' "$1" "$2"; exit 0`, false},
		{"marker and SKIP not at line start", `printf '%s\nnote: SKIP: x\n' "$1"; exit 0`, true},
		{"no marker", `printf 'OK\n'; exit 0`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("bash", runner, "--marker", marker, "--forbid", forbidden, "--", "bash", "-c", tc.script, "stub", marker, forbidden)
			cmd.Env = append(os.Environ(), "RUNNER_TEMP="+t.TempDir())
			out, err := cmd.CombinedOutput()
			if err != nil {
				if _, ok := err.(*exec.ExitError); !ok {
					t.Fatalf("run %s: %v\n%s", runner, err, out)
				}
			}
			if got := err == nil; got != tc.pass {
				t.Fatalf("run_ci_shell_suite.sh passed=%v, want %v\n%s", got, tc.pass, out)
			}
		})
	}
}

const (
	ciConcurrencyGroup  = `  group: ${{ github.event_name == 'pull_request' && github.run_attempt == '1' && format('go-trader-ci-pr-{0}', github.ref) || format('go-trader-ci-run-{0}', github.run_id) }}`
	ciConcurrencyCancel = `  cancel-in-progress: ${{ github.event_name == 'pull_request' && github.run_attempt == '1' }}`
)

func checkCIConcurrency(t *testing.T, workflow []byte) {
	t.Helper()
	lines := strings.Split(string(workflow), "\n")
	concurrencyAt, jobsAt, cancelLines := -1, -1, 0
	var concurrencyLines []int
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "concurrency:") {
			concurrencyLines = append(concurrencyLines, i+1)
			concurrencyAt = i
		}
		if line == "jobs:" && jobsAt < 0 {
			jobsAt = i
		}
		if strings.Contains(line, "cancel-in-progress") {
			cancelLines++
		}
	}
	if len(concurrencyLines) != 1 {
		t.Fatalf(".github/workflows/ci.yml has concurrency: on lines %v, want exactly one workflow-level block above jobs:", concurrencyLines)
	}
	if lines[concurrencyAt] != "concurrency:" {
		t.Fatalf(".github/workflows/ci.yml line %d is %q, want a zero-indent workflow-level concurrency: key", concurrencyAt+1, lines[concurrencyAt])
	}
	if jobsAt < 0 || concurrencyAt > jobsAt {
		t.Fatalf(".github/workflows/ci.yml concurrency: on line %d is not above the top-level jobs: key", concurrencyAt+1)
	}
	if concurrencyAt+2 >= len(lines) || lines[concurrencyAt+1] != ciConcurrencyGroup || lines[concurrencyAt+2] != ciConcurrencyCancel {
		t.Fatalf(".github/workflows/ci.yml concurrency: block does not match the pinned rule; a pull request first attempt must use go-trader-ci-pr-<merge ref> with cancel-in-progress, and every main push run and rerun must use its own go-trader-ci-run-<run id> group\nwant:\n%s\n%s", ciConcurrencyGroup, ciConcurrencyCancel)
	}
	if cancelLines != 1 {
		t.Fatalf(".github/workflows/ci.yml has %d lines with cancel-in-progress, want exactly one in the workflow-level concurrency: block", cancelLines)
	}
}
