import json
import os
import pathlib
import re
import shutil
import subprocess
import sys

SCRIPT = pathlib.Path(__file__).with_name("check_test_budget.py")
REPO = SCRIPT.resolve().parent.parent
COMPOSITION = REPO / "shared_tools" / "strategy_composition.py"
BASELINE = "scripts/test_budget_baseline.json"
SCAN_ROOTS = ("scheduler", "shared_tools", "shared_strategies", "platforms", "backtest", "shared_scripts", "scripts",
              ".github/scripts")
GO_READER_FILES = ("scheduler/go.mod", "scheduler/go.sum", "scheduler/internal/testinventory/inventory.go",
                   "scheduler/cmd/test-inventory/main.go")
CANONICAL = "shared_scripts/test_no_edge_admission.py"
CANONICAL_IDS = [
    f"{CANONICAL}::test_every_other_check_script_wires_each_refusal_class",
    f"{CANONICAL}::test_hyperliquid_check_refuses_every_no_edge_input_outside_explicit_paper",
]
SECTION = "SKILL.md section Add Or Change Strategies"
WORDING_SOURCE = ["def test_message():", '    assert "x" in message()']
CONTRACT_SOURCES = {
    "backtest/tests/test_strategy_backtest_contract.py": [
        "REPLACED_PER_STRATEGY_TESTS = ()",
        "def test_backtest_contract(case):",
        "    assert case",
    ],
    "shared_scripts/test_strategy_check_contract.py": [
        'REPLACED_PER_STRATEGY_TESTS = ("test_retired_check",)',
        "def test_check_contract(case):",
        "    assert case",
    ],
}

GRID_CASES = [
    '    (["--mode=live"], "explicit live mode"),',
    '    (["--mode", "live"], "explicit live mode"),',
    '    ([], "missing mode"),',
    '    (["--mode=paper", "--mode=paper"], "invalid mode input"),',
    '    (["--mode=paper", "--mode", "live"], "invalid mode input"),',
    '    (["--mode="], "invalid mode input"),',
    '    (["--mode=Paper"], "invalid mode input"),',
    '    (["--mode=live", "--allow-no-edge=1"], "invalid acknowledgement"),',
    '    (["--mode=live", "--allow-no-edge=true"], "invalid acknowledgement"),',
    '    (["--mode=paper", "--allow-no-edge", "--allow-no-edge"], "invalid acknowledgement"),',
]
CANONICAL_SOURCE = [
    "import pytest",
    "",
    "REFUSED_INPUTS = [",
    *GRID_CASES,
    "]",
    "REFUSAL_CLASS_INPUTS = [",
    '    (["--mode=live"], "explicit live mode"),',
    '    ([], "missing mode"),',
    '    (["--mode=Paper"], "invalid mode input"),',
    '    (["--mode=live", "--allow-no-edge=1"], "invalid acknowledgement"),',
    "]",
    'SCRIPTS = [("check_okx.py", ["rsi"]), ("check_robinhood.py", ["rsi"])]',
    "",
    "",
    '@pytest.mark.parametrize("extra,reason", REFUSED_INPUTS)',
    "def test_hyperliquid_check_refuses_every_no_edge_input_outside_explicit_paper(extra, reason):",
    "    assert run(extra) == reason",
    "",
    "",
    '@pytest.mark.parametrize("script,positional", SCRIPTS)',
    '@pytest.mark.parametrize("extra,reason", REFUSAL_CLASS_INPUTS)',
    "def test_every_other_check_script_wires_each_refusal_class(script, positional, extra, reason):",
    "    assert run(extra) == reason",
    "",
    "",
    '@pytest.mark.parametrize("extra", [["--mode=paper"], ["--mode", "paper"], ["--mode=live", "--allow-no-edge"]])',
    "def test_paper_or_acknowledged_evaluation_runs(extra):",
    "    assert run(extra) is None",
]
PLANTED = {
    "literal": [
        "import pytest",
        "",
        "",
        '@pytest.mark.parametrize("extra,reason", [',
        *GRID_CASES,
        "])",
        "def test_new_strategy_is_refused(extra, reason):",
        "    assert run(extra) == reason",
    ],
    "named": [
        "import pytest",
        "",
        "NEW_INPUTS = [",
        *GRID_CASES,
        "]",
        "ALIAS = NEW_INPUTS",
        "",
        "",
        '@pytest.mark.parametrize("extra,reason", ALIAS)',
        "def test_new_strategy_is_refused(extra, reason):",
        "    assert run(extra) == reason",
    ],
    "imported": [
        "import pytest",
        "from test_no_edge_admission import REFUSED_INPUTS",
        "",
        "",
        '@pytest.mark.parametrize("extra,reason", REFUSED_INPUTS)',
        "def test_new_strategy_is_refused(extra, reason):",
        "    assert run(extra) == reason",
    ],
    "pytest_param_with_missing_mode": [
        "import pytest",
        "",
        "",
        "class TestNewStrategy:",
        '    @pytest.mark.parametrize(argnames=["extra", "reason"], argvalues=[',
        '        pytest.param([], "missing mode", id="missing"),',
        '        pytest.param(["--mode=live"], "explicit live mode", id="live"),',
        '        pytest.param(["--mode=Paper"], "invalid mode input", id="invalid"),',
        "    ])",
        "    def test_new_strategy_is_refused(self, extra, reason):",
        "        assert run(extra) == reason",
    ],
    "close_fallback_copy": [
        "import json",
        "import pytest",
        "",
        "SHORT = [",
        '    (["--mode=live"], "explicit live mode"),',
        '    ([], "missing mode (treated as live)"),',
        '    (["--mode=live", "--allow-no-edge=true"], "invalid acknowledgement refused"),',
        "]",
        "",
        "",
        '@pytest.mark.parametrize("extra,reason", SHORT)',
        "def test_new_strategy_is_refused(extra, reason):",
        '    refs = json.dumps({"open": {"name": "breakout"}, "closes": [{"name": "new"}]})',
        '    assert run(["--strategy-refs", refs] + extra) == reason',
    ],
    "subtest_loop": [
        "from test_no_edge_admission import REFUSAL_CLASS_INPUTS",
        "",
        "",
        "def test_new_strategy_is_refused(subtests):",
        "    for extra, reason in REFUSAL_CLASS_INPUTS:",
        '        with subtests.test(extra=" ".join(extra)):',
        "            assert run(extra) == reason",
    ],
    "comprehension_over_imported": [
        "from test_no_edge_admission import REFUSED_INPUTS",
        "",
        "",
        "def test_new_strategy_is_refused(subtests):",
        '    cases = [("new", extra, reason) for extra, reason in REFUSED_INPUTS]',
        "    for name, extra, reason in cases:",
        "        with subtests.test(name=name):",
        "            assert run(extra) == reason",
    ],
}
PERMITTED = {
    "admitted_and_acknowledged": [
        "import pytest",
        "",
        "",
        '@pytest.mark.parametrize("extra,outcome", [',
        '    (["--mode=paper"], "admitted"),',
        '    (["--mode", "paper"], "admitted"),',
        '    (["--mode=live", "--allow-no-edge"], "acknowledged live"),',
        '    (["--allow-no-edge"], "acknowledged missing mode"),',
        "])",
        "def test_new_strategy_is_refused_outside_explicit_paper(extra, outcome):",
        "    assert run(extra) == outcome",
    ],
    "mixed_effective_references": [
        "import pytest",
        "",
        'NAME = "new"',
        "",
        "",
        '@pytest.mark.parametrize("refs,mode,needle", [',
        '    ({"open": {"name": NAME}}, ["--mode=live"], "explicit live mode"),',
        '    ({"open": {"name": NAME}}, [], "missing mode"),',
        '    ({"open": {"name": "breakout"}, "closes": [{"name": NAME}]}, ["--mode=live"], "explicit live mode"),',
        '    ({"open": {"name": "breakout"}, "closes": [{"name": NAME}]}, [], "missing mode"),',
        '    ({"open": {"name": "breakout"}, "closes": [{"name": NAME}]}, ["--mode=Paper"], "invalid mode input"),',
        "])",
        "def test_effective_open_and_close_fallback_are_gated(refs, mode, needle):",
        "    assert run(refs, mode) == needle",
    ],
    "unrelated_backtest_modes": [
        "import pytest",
        "",
        "MODES = [",
        '    (["--mode", "approximate"], "approximate comparison"),',
        '    (["--mode=strict"], "strict comparison"),',
        '    (["--mode=walk_forward"], "walk forward"),',
        '    ([], "strict comparison"),',
        "]",
        "",
        "",
        '@pytest.mark.parametrize("argv,label", MODES)',
        "def test_backtest_modes(argv, label):",
        "    assert run(argv) == label",
    ],
    "mismatched_class_and_arguments": [
        "import pytest",
        "",
        "",
        '@pytest.mark.parametrize("extra,reason", [',
        '    (["--mode=paper"], "explicit live mode"),',
        '    (["--mode=live", "--allow-no-edge"], "missing mode"),',
        '    (["--mode=paper"], "invalid acknowledgement"),',
        "])",
        "def test_messages(extra, reason):",
        "    assert run(extra) != reason",
    ],
    "two_case_registration": [
        "import pytest",
        "",
        "",
        '@pytest.mark.parametrize("extra,reason", [(["--mode=live"], "explicit live mode"), ([], "missing mode")])',
        "def test_close_fallback_is_refused(extra, reason):",
        "    assert run(extra) == reason",
    ],
    "non_refusal_loop": [
        "def test_new_strategy_runs_when_admitted(subtests):",
        '    for extra in (["--mode=paper"], ["--mode=live", "--allow-no-edge"]):',
        '        with subtests.test(extra=" ".join(extra)):',
        "            assert run(extra) is None",
        '    for extra, outcome in [(["--mode=paper"], "admitted"), (["--mode=live", "--allow-no-edge"], "acked")]:',
        "        with subtests.test(outcome=outcome):",
        "            assert run(extra) == outcome",
    ],
}
GO_TEST_FILE = "scheduler/internal/nested/store_test.go"
PY_TEST_FILE = "shared_tools/test_store.py"
GO_TEST = ["", "func TestStoreRoundTrip(t *testing.T) {", "\tif got := save(t); got != 1 {",
           '\t\tt.Fatalf("got %d", got)', "\t}", "}"]
PY_TEST = ["", "    def test_store_round_trip(self):", "        assert save() == 1"]
COUNTED = {
    GO_TEST_FILE: ["//go:build windows", "", "package nested", "", 'import "testing"', *GO_TEST],
    PY_TEST_FILE: ["class TestStore:", *PY_TEST[1:]],
}


def _write(root, rel, content):
    path = root / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    if isinstance(content, bytes):
        path.write_bytes(content)
    elif isinstance(content, list):
        path.write_text("\n".join(content) + "\n")
    else:
        path.write_text(content)


def _limits(root):
    python = {path for pattern in ("test_*.py", "*_test.py") for path in root.rglob(pattern) if path.is_file()}
    return {
        "go_test_limit": sum(len(re.findall(rb"^func Test\w*\(\w+ \*testing\.T\)", path.read_bytes(), re.M))
                             for path in (root / "scheduler").rglob("*_test.go")),
        "python_test_limit": sum(len(re.findall(rb"^(?:    )?def test", path.read_bytes(), re.M)) for path in python),
    }


def _tree(tmp_path, files=None, baseline=None):
    for rel in SCAN_ROOTS:
        (tmp_path / rel).mkdir(parents=True, exist_ok=True)
    for rel in GO_READER_FILES:
        _write(tmp_path, rel, (REPO / rel).read_bytes())
    subprocess.run(["git", "init", "-q"], cwd=tmp_path, check=True, timeout=60)
    _write(tmp_path, "scripts/check_test_budget.py", SCRIPT.read_text())
    _write(tmp_path, "shared_tools/strategy_composition.py", COMPOSITION.read_text())
    _write(tmp_path, CANONICAL, CANONICAL_SOURCE)
    for rel, content in CONTRACT_SOURCES.items():
        _write(tmp_path, rel, content)
    for rel, content in (files or {}).items():
        _write(tmp_path, rel, content)
    if baseline is None:
        baseline = {"wording_only_tests": [], "refusal_grid_tests": list(CANONICAL_IDS), "contract_copy_tests": []}
    if baseline is not False:
        _write(tmp_path, BASELINE,
               baseline if isinstance(baseline, str) else json.dumps({**_limits(tmp_path), **baseline}))
    return tmp_path


def _cli(root, *flags, env=None):
    return subprocess.run([sys.executable, str(root / "scripts" / "check_test_budget.py"), *flags],
                          capture_output=True, text=True, cwd=root, timeout=120, env=env)


def _listed(proc, rule):
    return [line.split(" ", 1)[1] for line in proc.stdout.splitlines() if line.startswith(rule + " ")]


def test_cli_passes_with_only_the_canonical_and_wiring_matrices(tmp_path):
    proc = _cli(_tree(tmp_path))
    assert proc.returncode == 0, proc.stderr
    assert "refusal-grid tests: 2 (baseline 2)" in proc.stdout.splitlines()
    assert proc.stderr == ""


def test_cli_reports_a_detected_reviewed_matrix_missing_from_the_baseline_as_new(tmp_path, subtests):
    for index, dropped in enumerate(CANONICAL_IDS):
        with subtests.test(dropped=dropped):
            kept = [ident for ident in CANONICAL_IDS if ident != dropped]
            proc = _cli(_tree(tmp_path / f"case{index}", baseline={"wording_only_tests": [], "refusal_grid_tests": kept,
                                                                  "contract_copy_tests": []}))
            assert proc.returncode == 1
            assert f"  new: {dropped}" in proc.stderr.splitlines()
            assert "refusal_grid_tests" in proc.stderr and SECTION in proc.stderr


def test_cli_reports_a_nonexistent_baseline_identifier_as_stale(tmp_path):
    ghost = "shared_scripts/test_gone.py::test_gone_is_refused"
    proc = _cli(_tree(tmp_path, baseline={"wording_only_tests": [],
                                          "refusal_grid_tests": CANONICAL_IDS + [ghost],
                                          "contract_copy_tests": []}))
    assert proc.returncode == 1
    assert f"  stale: {ghost}" in proc.stderr.splitlines()
    assert "refusal_grid_tests" in proc.stderr and SECTION in proc.stderr


def test_cli_rejects_a_planted_refusal_matrix_copy(tmp_path, subtests):
    for kind in sorted(PLANTED):
        with subtests.test(kind=kind):
            rel = "shared_scripts/test_new_strategy_checks.py"
            root = _tree(tmp_path / kind, {rel: PLANTED[kind]})
            proc = _cli(root)
            assert proc.returncode == 1
            owner = "TestNewStrategy::" if kind == "pytest_param_with_missing_mode" else ""
            assert proc.stderr.splitlines().count(f"  new: {rel}::{owner}test_new_strategy_is_refused") == 1
            assert "test budget exceeded (refusal_grid_tests)" in proc.stderr and SECTION in proc.stderr


def test_cli_permits_admitted_mixed_reference_and_unrelated_mode_matrices(tmp_path, subtests):
    for kind in sorted(PERMITTED):
        with subtests.test(kind=kind):
            proc = _cli(_tree(tmp_path / kind, {"backtest/tests/test_permitted.py": PERMITTED[kind]}), "--list")
            assert proc.returncode == 0, proc.stderr
            assert _listed(proc, "refusal_grid_tests") == CANONICAL_IDS


def test_cli_fails_on_invalid_or_undecodable_test_source_without_writing_a_baseline(tmp_path, subtests):
    for content, needle in [
        (["def test_broken(:", "    pass"], "invalid test source"),
        (b"def test_bytes():\n    assert '\xff' == 1\n", "unreadable test source"),
    ]:
        with subtests.test(needle=needle):
            rel = "platforms/test_broken.py"
            root = _tree(tmp_path / needle.replace(" ", "_"), {rel: content})
            proc = _cli(root)
            assert proc.returncode == 1
            assert f"{rel}: {needle}" in proc.stderr
            before = (root / "scripts" / "test_budget_baseline.json").read_text()
            write = _cli(root, "--write-baseline")
            assert write.returncode == 1
            assert (root / "scripts" / "test_budget_baseline.json").read_text() == before


def test_cli_fails_on_an_unreadable_test_source(tmp_path):
    root = _tree(tmp_path)
    (root / "shared_tools" / "test_missing_target.py").symlink_to(root / "shared_tools" / "absent.py")
    proc = _cli(root)
    assert proc.returncode == 1
    assert "shared_tools/test_missing_target.py: unreadable test source" in proc.stderr


def test_cli_fails_on_invalid_baseline_data(tmp_path, subtests):
    limits = {"go_test_limit": 0, "python_test_limit": 5}
    for index, baseline in enumerate([
        "{not json",
        json.dumps(CANONICAL_IDS),
        json.dumps({**limits, "wording_only_tests": []}),
        json.dumps({**limits, "wording_only_tests": [], "refusal_grid_tests": CANONICAL_IDS}),
        json.dumps({**limits, "wording_only_tests": [], "refusal_grid_tests": "all", "contract_copy_tests": []}),
        json.dumps({**limits, "wording_only_tests": [], "refusal_grid_tests": [1], "contract_copy_tests": []}),
        json.dumps({**limits, "wording_only_tests": [], "refusal_grid_tests": CANONICAL_IDS + CANONICAL_IDS[:1],
                    "contract_copy_tests": []}),
        json.dumps({**limits, "wording_only_tests": [], "refusal_grid_tests": CANONICAL_IDS,
                    "contract_copy_tests": "all"}),
        json.dumps({**limits, "wording_only_tests": [], "refusal_grid_tests": CANONICAL_IDS,
                    "contract_copy_tests": [], "extra": []}),
    ]):
        with subtests.test(baseline=baseline):
            proc = _cli(_tree(tmp_path / f"case{index}", baseline=baseline))
            assert proc.returncode == 1
            assert "invalid baseline scripts/test_budget_baseline.json" in proc.stderr


def test_list_prints_every_rule_in_order_and_still_validates(tmp_path):
    files = {
        "shared_tools/test_wording.py": WORDING_SOURCE,
        "shared_scripts/test_new_strategy_checks.py": PLANTED["literal"] + ["", "def test_check_contract():", "    pass"],
    }
    proc = _cli(_tree(tmp_path, files), "--list")
    assert proc.returncode == 1
    rules = ("wording_only_tests ", "refusal_grid_tests ", "contract_copy_tests ")
    assert [line for line in proc.stdout.splitlines() if line.startswith(rules)] == [
        "wording_only_tests shared_tools/test_wording.py::test_message",
        "refusal_grid_tests shared_scripts/test_new_strategy_checks.py::test_new_strategy_is_refused",
        "refusal_grid_tests " + CANONICAL_IDS[0],
        "refusal_grid_tests " + CANONICAL_IDS[1],
        "contract_copy_tests shared_scripts/test_new_strategy_checks.py::test_check_contract",
    ]
    assert "  new: shared_tools/test_wording.py::test_message" in proc.stderr.splitlines()


def test_write_baseline_keeps_every_key_sorted_and_the_next_run_passes(tmp_path):
    root = _tree(tmp_path, {"shared_tools/test_wording.py": WORDING_SOURCE}, baseline=False)
    proc = _cli(root, "--write-baseline")
    assert proc.returncode == 0, proc.stderr
    data = json.loads((root / "scripts" / "test_budget_baseline.json").read_text())
    assert data == {"go_test_limit": 0, "python_test_limit": 6,
                    "wording_only_tests": ["shared_tools/test_wording.py::test_message"],
                    "refusal_grid_tests": CANONICAL_IDS, "contract_copy_tests": []}
    assert _cli(root).returncode == 0


def test_wording_only_rule_still_reports_new_and_stale_entries(tmp_path):
    stale = "shared_tools/test_wording.py::test_removed"
    root = _tree(tmp_path, {"shared_tools/test_wording.py": WORDING_SOURCE},
                 baseline={"wording_only_tests": [stale], "refusal_grid_tests": CANONICAL_IDS,
                           "contract_copy_tests": []})
    proc = _cli(root)
    assert proc.returncode == 1
    lines = proc.stderr.splitlines()
    assert "test budget exceeded: new tests assert only message wording" in lines
    assert "  new: shared_tools/test_wording.py::test_message" in lines
    assert f"  stale: {stale}" in lines


def test_cli_rejects_a_per_strategy_copy_of_a_contract_test_and_passes_once_it_is_removed(tmp_path, subtests):
    for index, (rel, owner) in enumerate([
        ("shared_scripts/test_new_strategy_checks.py", ""),
        ("backtest/tests/test_new_strategy_integration.py", "TestNewStrategy::"),
    ]):
        with subtests.test(rel=rel):
            if owner:
                source = ["class TestNewStrategy:", "    def test_backtest_contract(self):", "        assert True"]
                name = "test_backtest_contract"
            else:
                source = ["def test_check_contract():", "    assert True"]
                name = "test_check_contract"
            root = _tree(tmp_path / f"case{index}")
            _write(root, rel, source)
            proc = _cli(root)
            assert proc.returncode == 1
            lines = proc.stderr.splitlines()
            assert "test budget exceeded (contract_copy_tests): new tests repeat a strategy contract test" in lines
            assert f"  new: {rel}::{owner}{name}" in lines
            assert SECTION in proc.stderr
            (root / rel).unlink()
            clean = _cli(root)
            assert clean.returncode == 0, clean.stderr
            assert "contract-copy tests: 0 (baseline 0)" in clean.stdout.splitlines()


def test_cli_reports_a_removed_contract_copy_left_in_the_baseline_as_stale(tmp_path):
    ghost = "shared_scripts/test_gone_checks.py::test_check_contract"
    proc = _cli(_tree(tmp_path, baseline={"wording_only_tests": [], "refusal_grid_tests": CANONICAL_IDS,
                                          "contract_copy_tests": [ghost]}))
    assert proc.returncode == 1
    assert f"  stale: {ghost}" in proc.stderr.splitlines()


def test_cli_fails_when_a_contract_suite_is_missing(tmp_path, subtests):
    for index, missing in enumerate(sorted(CONTRACT_SOURCES)):
        with subtests.test(missing=missing):
            root = _tree(tmp_path / f"case{index}")
            (root / missing).unlink()
            proc = _cli(root)
            assert proc.returncode == 1
            assert f"{missing}: strategy contract suite missing" in proc.stderr


def test_cli_rejects_a_new_test_that_reuses_a_replaced_per_strategy_name(tmp_path):
    rel = "shared_scripts/test_new_strategy_checks.py"
    proc = _cli(_tree(tmp_path, {rel: ["def test_retired_check():", "    assert True"]}))
    assert proc.returncode == 1
    assert f"  new: {rel}::test_retired_check" in proc.stderr.splitlines()


def test_cli_fails_when_a_contract_suite_drops_its_replaced_name_list(tmp_path, subtests):
    for label, rel, first in [
        ("check-suite-list-deleted", "shared_scripts/test_strategy_check_contract.py", "import pytest"),
        ("backtest-suite-list-renamed", "backtest/tests/test_strategy_backtest_contract.py",
         'REPLACED_TESTS = ("test_retired_backtest",)'),
    ]:
        with subtests.test(label=label):
            proc = _cli(_tree(tmp_path / label, {rel: [first, "def test_contract(case):", "    assert case"]}))
            assert proc.returncode == 1
            assert f"{rel}: REPLACED_PER_STRATEGY_TESTS missing" in proc.stderr


def test_cli_fails_on_a_malformed_replaced_name_list(tmp_path, subtests):
    for index, value in enumerate(['"test_retired_check"', "(1,)", '("helper",)']):
        with subtests.test(value=value):
            rel = "shared_scripts/test_strategy_check_contract.py"
            proc = _cli(_tree(tmp_path / f"case{index}", {rel: [f"REPLACED_PER_STRATEGY_TESTS = {value}",
                                                                "def test_check_contract(case):", "    assert case"]}))
            assert proc.returncode == 1
            assert f"{rel}: REPLACED_PER_STRATEGY_TESTS must be a tuple or list of test names" in proc.stderr


def test_cli_fails_only_the_language_whose_copied_test_exceeds_its_limit(tmp_path, subtests):
    root = _tree(tmp_path, COUNTED)
    for rel, copied, over, within in [
        (GO_TEST_FILE, GO_TEST, "(go_test_limit): 2 Go test declarations, limit 1", "python_test_limit"),
        (PY_TEST_FILE, PY_TEST, "(python_test_limit): 7 Python test declarations, limit 6", "go_test_limit"),
    ]:
        with subtests.test(rel=rel):
            renamed = [line.replace("RoundTrip", "RoundTripCopy").replace("round_trip", "round_trip_copy")
                       for line in copied]
            _write(root, rel, COUNTED[rel] + renamed)
            for flags in ([], ["--list"]):
                proc = _cli(root, *flags)
                assert proc.returncode == 1
                assert f"test budget exceeded {over}" in proc.stderr.splitlines()
                assert within not in proc.stderr
            _write(root, rel, COUNTED[rel])
            for flags in ([], ["--list"]):
                proc = _cli(root, *flags)
                assert proc.returncode == 0, proc.stderr
    written = []
    for _ in range(2):
        proc = _cli(root, "--write-baseline")
        assert proc.returncode == 0, proc.stderr
        written.append((root / BASELINE).read_bytes())
    assert written[0] == written[1]


def test_cli_refuses_an_altered_or_failed_go_result_and_keeps_the_baseline(tmp_path, subtests):
    root = _tree(tmp_path / "tree", COUNTED)
    before = (root / BASELINE).read_bytes()
    _write(tmp_path, "bin/reader.py", [
        "import json, os, subprocess, sys",
        f"proc = subprocess.run([{shutil.which('go')!r}, *sys.argv[1:]], stdout=subprocess.PIPE, check=True)",
        "data, fault = json.loads(proc.stdout), os.environ['READER_FAULT']",
        "if fault == 'dropped file':",
        "    data['files'].pop()",
        "if fault == 'changed hash':",
        "    data['files'][0]['sha256'] = '0' * 64",
        "print(json.dumps(data)[:-1 if fault == 'truncated' else None])",
        "sys.exit(3 if fault == 'failed' else 0)",
    ])
    _write(tmp_path, "bin/go", ["#!/bin/sh", f'exec "{sys.executable}" "{tmp_path}/bin/reader.py" "$@"'])
    (tmp_path / "bin" / "go").chmod(0o755)
    path = f"{tmp_path / 'bin'}{os.pathsep}{os.environ['PATH']}"
    for fault, needle in [
        ("none", None),
        ("dropped file", "the files are not the requested files"),
        ("changed hash", "internal/nested/store_test.go: the content hash differs"),
        ("truncated", "the Go test reader returned an invalid result"),
        ("failed", "the Go test reader failed with exit 3"),
    ]:
        with subtests.test(fault=fault):
            for flags in ([], ["--write-baseline"]) if needle else ([],):
                proc = _cli(root, *flags, env={**os.environ, "PATH": path, "READER_FAULT": fault})
                assert proc.returncode == (0 if needle is None else 1), proc.stderr
                assert (needle or "") in proc.stderr
                assert (root / BASELINE).read_bytes() == before


def test_cli_refuses_tests_that_the_scan_does_not_cover(tmp_path, subtests):
    for index, (files, needle) in enumerate([
        ({"scheduler/other/go.mod": ["module other"], "scheduler/other/store_test.go": COUNTED[GO_TEST_FILE]},
         "scheduler/other/store_test.go: test file outside the budget scan"),
        ({"tools/test_store.py": COUNTED[PY_TEST_FILE]}, "tools/test_store.py: test file outside the budget scan"),
        ({"scheduler/dot_test.go": ["package main", 'import . "testing"', "func TestDot(t *T) {}"]},
         "dot_test.go:3: TestDot has a test name but not the standard test signature"),
        ({"platforms/test_nested.py": ["class TestOuter:", "    class TestInner:", "        def test_inner(self):",
                                       "            assert True"]},
         "platforms/test_nested.py:3: test_inner has a test name but is not a module function"),
    ]):
        with subtests.test(needle=needle):
            root = _tree(tmp_path / f"case{index}")
            for rel, content in files.items():
                _write(root, rel, content)
            proc = _cli(root)
            assert proc.returncode == 1
            assert "test budget scan failed:" in proc.stderr and needle in proc.stderr
