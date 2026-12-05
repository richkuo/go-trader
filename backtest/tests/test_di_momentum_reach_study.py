import gzip
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

import pandas as pd
import pytest

REPO = Path(__file__).resolve().parents[2]
for p in (REPO / "backtest", REPO / "shared_tools"):
    if str(p) not in sys.path:
        sys.path.insert(0, str(p))

import di_momentum_reach as reach
import offline_manifest as om

FIXTURES = REPO / "backtest" / "testdata" / "di_momentum_reach"
STUDY = REPO / "backtest" / "di_momentum_reach_study.py"
STEP = 300_000
T0 = 1_796_000_000_000 - (1_796_000_000_000 % STEP)


def bar(k, o, h, low, c):
    return reach.Bar(T0 + k * STEP, o, h, low, c)


def excursion(direction, bars, horizon=5, anchor=100.0, atr=10.0):
    return reach.measure_excursion(anchor, atr, direction, bars, T0, STEP, horizon, 1.0)


def touch(direction, bars, horizon=5, anchor=100.0, atr=10.0):
    return reach.first_touch(anchor, atr, direction, bars, T0, STEP, horizon, 1.0)


def mirror(bars):
    return [reach.Bar(b.open_ms, 200 - b.open, 200 - b.low, 200 - b.high, 200 - b.close) for b in bars]


@pytest.mark.parametrize("direction", ["down", "up"])
def test_hand_computed_paths_in_both_directions(direction):
    def d(bars):
        return bars if direction == "down" else mirror(bars)

    zero = excursion(direction, d([bar(1, 101, 111, 100, 110)]))
    assert (zero.outcome, zero.value, zero.bars) == ("determinate", 0.0, 1)

    horizon = excursion(direction, d([bar(1, 99, 100, 95, 96), bar(2, 96, 97, 93, 94)]), horizon=2)
    assert horizon.outcome == "determinate" and horizon.value == pytest.approx(0.7) and horizon.bars == 2

    open_gap = excursion(direction, d([bar(1, 99, 100, 94, 95), bar(2, 107, 108, 106, 107)]))
    assert open_gap.outcome == "determinate" and open_gap.value == pytest.approx(0.6) and open_gap.bars == 2
    assert open_gap.reason == "pullback at the open"

    both_end_apart = excursion(direction, d([bar(1, 100, 110, 85, 88)]))
    assert both_end_apart.outcome == "ambiguous"
    one_order_ends = excursion(direction, d([bar(1, 100, 104, 85, 90)]))
    assert one_order_ends.outcome == "ambiguous"
    both_end_same = excursion(direction, d([bar(1, 100, 104, 85, 96)]))
    assert both_end_same.outcome == "determinate" and both_end_same.value == pytest.approx(1.5)
    same_both = excursion(direction, d([bar(1, 100, 101, 95, 100), bar(2, 100, 106, 96, 105)]))
    assert same_both.outcome == "determinate" and same_both.value == pytest.approx(0.5)

    gap = excursion(direction, d([bar(1, 99, 100, 97, 98), bar(3, 98, 99, 97, 98)]))
    assert gap.outcome == "incomplete" and "gap" in gap.reason
    invalid = excursion(direction, d([bar(1, 99, 100, 97, 98), bar(2, 98, 96, 97, 98)]))
    assert invalid.outcome == "incomplete" and "invalid" in invalid.reason
    short = excursion(direction, d([bar(1, 99, 100, 97, 98)]), horizon=3)
    assert short.outcome == "incomplete" and "ends" in short.reason

    assert touch(direction, d([bar(1, 100, 110, 90, 100)])) == "tie"
    assert touch(direction, d([bar(1, 100, 105, 90, 95)])) == "adverse"
    assert touch(direction, d([bar(1, 100, 110, 95, 105)])) == "favorable"
    assert touch(direction, d([bar(1, 89, 95, 85, 90)])) == "adverse"
    assert touch(direction, d([bar(1, 100, 101, 99, 100)]), horizon=1) == "neither"
    assert touch(direction, d([bar(1, 100, 101, 99, 100), bar(3, 100, 101, 99, 100)]), horizon=2) == "incomplete"


def test_table_levels_and_shares_are_inclusive_and_exact():
    values = [0.0, 0.5, 0.5, 1.0, 2.0, 4.0]
    table = reach.build_table(values, 3.0)
    assert table == [{"d": 0.5, "n": 5}, {"d": 1.0, "n": 3}, {"d": 2.0, "n": 2}, {"d": 3.0, "n": 1}]
    assert reach.share_at(table, 0.5) == 5
    assert reach.share_at(table, 0.25) == 5
    assert reach.share_at(table, 0.75) == 3
    assert reach.share_at(table, 3.0) == 1
    assert reach.share_at(table, 3.01) is None
    assert reach.share_at(table, 0.0) is None
    assert reach.level_for_rate(table, len(values), 1, 2)["d"] == 1.0
    assert reach.level_for_rate(table, len(values), 1, 4)["d"] == 2.0
    assert reach.level_for_rate(table, len(values), 1, 10)["d"] == 3.0
    assert reach.level_for_rate(reach.build_table([0.0, 0.0], 3.0), 2, 1, 2) is None
    assert reach.nearest_rank([1, 2, 3, 4], 50) == 2 and reach.nearest_rank([1, 2, 3, 4], 90) == 4


def run_cli(*args):
    return subprocess.run([sys.executable, str(STUDY), *args], capture_output=True, text=True, cwd=REPO)


def copy_fixtures(tmp_path):
    dst = tmp_path / "inputs"
    shutil.copytree(FIXTURES, dst)
    return dst


def test_verify_accepts_pinned_inputs_and_names_a_changed_file(tmp_path):
    ok = run_cli("verify", "--manifest", str(FIXTURES / "inputs_manifest.json"))
    assert ok.returncode == 0, ok.stdout + ok.stderr
    dst = copy_fixtures(tmp_path)
    target = dst / "okx_eth_5m.csv.gz"
    data = bytearray(target.read_bytes())
    data[len(data) // 2] ^= 0x01
    target.write_bytes(bytes(data))
    bad = run_cli("verify", "--manifest", str(dst / "inputs_manifest.json"))
    assert bad.returncode == 1
    assert "okx_eth_5m.csv.gz" in json.loads(bad.stdout)["error"]


def study(tmp_path, name, manifest=None, protocol=None):
    out = tmp_path / name
    res = run_cli("run", "--manifest", str(manifest or FIXTURES / "inputs_manifest.json"),
                  "--protocol", str(protocol or FIXTURES / "protocol.json"), "--out-dir", str(out))
    assert res.returncode == 0, res.stdout + res.stderr
    return out, json.loads(res.stdout)


def test_two_runs_are_byte_identical_and_publish_only_covered_cells(tmp_path):
    a, summary = study(tmp_path, "a")
    b, _ = study(tmp_path, "b")
    for name in ("report.json", "artifact.json"):
        assert (a / name).read_bytes() == (b / name).read_bytes()
    artifact = json.loads((a / "artifact.json").read_bytes())
    assert artifact["content_sha256"] == reach.sha256_hex(reach.canonical_bytes(artifact["body"]))
    keys = {(c["key"]["venue"], c["key"]["timeframe"], c["key"]["direction"]) for c in artifact["body"]["cells"]}
    assert ("hyperliquid", "5m", "down") in keys and ("hyperliquid", "5m", "up") in keys
    assert ("hyperliquid", "30m", "down") not in keys
    assert {"dataset": "hl_eth_30m", "direction": "down", "period": 5,
            "reasons": ["first_half_coverage_or_sample_size"]} in summary["unpublished"]
    report = json.loads((a / "report.json").read_bytes())
    hl = next(s for s in report["settings"] if s["dataset"] == "hl_eth_5m")
    for direction in ("down", "up"):
        cohorts = hl["directions"][direction]["cohorts"]
        for name in ("signal", "random"):
            for part in ("full", "first_half", "second_half"):
                assert set(cohorts[name][part]["excursion"]["percentiles_atr"]) == {"p25", "p50", "p75", "p90"}
        assert cohorts["random"]["full"]["counts"]["ambiguous"] > 0
    assert hl["directions"]["down"]["cohorts"]["random"]["full"]["counts"]["incomplete"] > 0
    assert hl["eligible_bars"] < hl["bars_in_sample"]
    assert "provisional" in report["provisional_note"]
    for cell in artifact["body"]["cells"]:
        table = cell["table"]
        assert table[-1]["d"] == cell["supported_max_atr"]
        assert all(x["d"] < y["d"] and x["n"] >= y["n"] for x, y in zip(table, table[1:]))


def test_random_anchors_are_selected_before_outcomes(tmp_path):
    base, _ = study(tmp_path, "base")
    dst = copy_fixtures(tmp_path)
    path = dst / "hl_eth_5m.csv.gz"
    with gzip.open(path, "rt") as fh:
        df = pd.read_csv(fh)
    protocol = json.loads((dst / "protocol.json").read_text())
    end = next(s for s in protocol["settings"] if s["dataset"] == "hl_eth_5m")["sample_end_ms"]
    tail = df["open_ms"] >= end
    assert tail.sum() > 0
    df.loc[tail, "high"] = df.loc[tail, "close"] * 1.2
    df.loc[tail, "low"] = df.loc[tail, "close"] * 0.8
    om._write_csv_gz(df, str(path))
    manifest = json.loads((dst / "inputs_manifest.json").read_text())
    for ds in manifest["datasets"]:
        if ds["key"] == "hl_eth_5m":
            ds["candles"]["sha256"] = om.sha256_file(str(path))
    (dst / "inputs_manifest.json").write_text(json.dumps(manifest))
    altered, _ = study(tmp_path, "altered", manifest=dst / "inputs_manifest.json", protocol=dst / "protocol.json")
    r1 = json.loads((base / "report.json").read_bytes())
    r2 = json.loads((altered / "report.json").read_bytes())
    s1 = next(s for s in r1["settings"] if s["dataset"] == "hl_eth_5m")
    s2 = next(s for s in r2["settings"] if s["dataset"] == "hl_eth_5m")
    for direction in ("down", "up"):
        assert s1["directions"][direction]["anchor_selection_sha256"] == s2["directions"][direction]["anchor_selection_sha256"]
    assert s1["directions"] != s2["directions"]


def test_protocol_refuses_an_unimplemented_rule(tmp_path):
    dst = copy_fixtures(tmp_path)
    protocol = json.loads((dst / "protocol.json").read_text())
    protocol["measurement"]["same_bar_rule"] = "assume_adverse_first"
    (dst / "protocol.json").write_text(json.dumps(protocol))
    res = run_cli("run", "--manifest", str(dst / "inputs_manifest.json"), "--protocol", str(dst / "protocol.json"),
                  "--out-dir", str(tmp_path / "out"))
    assert res.returncode == 1 and "same_bar_rule" in json.loads(res.stdout)["error"]
    assert not os.path.exists(tmp_path / "out")
