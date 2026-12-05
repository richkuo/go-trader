import json
import os
import subprocess
import sys

import pytest


_REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
CHECK_REGIME = os.path.join(_REPO_ROOT, "shared_scripts", "check_regime.py")
OFFLINE = os.path.join(_REPO_ROOT, "shared_scripts", "testdata", "htf_offline")

H = 3_600_000
T0 = 1_699_999_200_000
SPEC = json.dumps({
    "fast": {"classifier": "adx", "period": 14, "adx_threshold": 20},
    "slow": {"classifier": "composite", "period": 30},
})
WARMING_SPEC = json.dumps({
    "fast": {"classifier": "adx", "period": 14, "adx_threshold": 20},
    "huge": {"classifier": "adx", "period": 150, "adx_threshold": 20},
})


def _bars(n, start=T0):
    out = []
    price = 100.0
    for i in range(n):
        price = price + (0.4 if i % 3 else -0.7) + (0.05 * i)
        out.append({"t": start + i * H, "T": start + (i + 1) * H - 1,
                    "o": price - 0.1, "h": price + 0.6, "l": price - 0.6, "c": price, "v": 1000.0 + i})
    return out


def _sealed(bars, cutoff_ms, *, timing=True, contradict=False):
    rows = [[b["T"], b["o"], b["h"], b["l"], b["c"], b["v"]] for b in bars]
    frame = {"rows": rows, "ready": True}
    if timing:
        marks = [[b["t"], b["T"], True] for b in bars]
        if contradict:
            marks[-2] = [marks[-2][0], marks[-2][1] - 5, True]
        frame["timing"] = {"rule": "hyperliquid_native_close", "interval_ms": H, "bars": marks}
    market = {"version": 4, "snapshot_id": "regime-history/1", "sealed_at_ms": cutoff_ms,
              "frames": {"BTC|1h": frame}}
    if cutoff_ms:
        market["decision_cutoff_ms"] = cutoff_ms
    return {"v": 2, "market": market}


def _run(argv, stdin_payload=None, env_extra=None):
    env = dict(os.environ)
    env["GO_TRADER_HL_OHLCV_CACHE"] = "0"
    if env_extra:
        env.update(env_extra)
    proc = subprocess.run(
        [sys.executable, CHECK_REGIME] + argv,
        input=json.dumps(stdin_payload) if stdin_payload is not None else "",
        capture_output=True, text=True, cwd=_REPO_ROOT, env=env, timeout=240,
    )
    assert proc.returncode == 0, proc.stderr + proc.stdout
    return json.loads(proc.stdout)


def _standard(doc):
    return {k: v for k, v in doc.items() if k not in ("timestamp", "closed_history")}


def _sealed_pair(bars, cutoff_ms, spec=SPEC, **kw):
    argv = ["--platform", "hyperliquid", "--symbol", "BTC", "--timeframe", "1h",
            "--regime-windows-spec-json", spec, "--ohlcv-limit", "300", "--min-bars", "1", "--market-stdin"]
    plain = _run(argv, _sealed(bars, cutoff_ms, **kw))
    with_history = _run(argv + ["--closed-history"], _sealed(bars, cutoff_ms, **kw))
    assert "closed_history" not in plain
    assert _standard(plain) == _standard(with_history)
    return plain, with_history["closed_history"]


def test_sealed_forming_bar_uses_the_verified_earlier_bar():
    bars = _bars(120)
    forming = bars[-1]
    plain, hist = _sealed_pair(bars, forming["t"] + 60_000)
    assert hist["source"] == "hyperliquid" and hist["gap"] == ""
    assert hist["last_open_ms"] == forming["t"] and hist["last_bar_ms"] == forming["T"]
    closed = hist["closed"]
    assert closed["rule"] == "hyperliquid_native_close"
    assert closed["bar_open_ms"] == bars[-2]["t"] and closed["boundary_ms"] == forming["t"]
    assert closed["forming_rows_dropped"] == 1 and closed["rows"] == len(bars) - 1
    for name in ("fast", "slow"):
        win = closed["windows"][name]
        assert win["ready"] and win["regime"]
        assert isinstance(win["score"], float)
        assert "adx" in win["metrics"] and all(isinstance(v, float) for v in win["metrics"].values())
    assert plain["bar_time"].startswith("2023-")


def test_sealed_closed_tail_records_the_last_row():
    bars = _bars(120)
    _, hist = _sealed_pair(bars, bars[-1]["T"] + 1 + 5_000)
    assert hist["closed"]["bar_open_ms"] == bars[-1]["t"]
    assert hist["closed"]["forming_rows_dropped"] == 0


@pytest.mark.parametrize("kw, reason", [
    ({"timing": False}, "no per-row timing"),
    ({"contradict": True}, "contradicts"),
])
def test_sealed_missing_or_contradictory_timing_is_a_gap(kw, reason):
    bars = _bars(120)
    _, hist = _sealed_pair(bars, bars[-1]["t"] + 60_000, **kw)
    assert hist["closed"] is None
    assert reason in hist["gap"]


def test_sealed_missing_cutoff_is_a_gap():
    bars = _bars(120)
    _, hist = _sealed_pair(bars, 0)
    assert hist["closed"] is None and hist["cutoff_ms"] == 0
    assert "cutoff" in hist["gap"]


def test_warming_window_reports_not_ready():
    bars = _bars(120)
    _, hist = _sealed_pair(bars, bars[-1]["t"] + 60_000, spec=WARMING_SPEC)
    assert hist["closed"]["windows"]["fast"]["ready"] is True
    assert hist["closed"]["windows"]["huge"]["ready"] is False


def _fixture(tmp_path, rows, log_name):
    log = tmp_path / log_name
    path = tmp_path / (log_name + ".json")
    path.write_text(json.dumps({"ccxt": {"BTC/USDT|1h": rows}, "ccxt_log": str(log)}))
    return str(path), log


def _offline_env(fixture, start_ms):
    return {"PYTHONPATH": OFFLINE, "HTF_OFFLINE_FIXTURE": fixture, "HTF_OFFLINE_START_MS": str(start_ms)}


def _opening_rows(n, last_open):
    first = last_open - (n - 1) * H
    out = []
    price = 100.0
    for i in range(n):
        price = price + (0.4 if i % 3 else -0.7) + (0.05 * i)
        out.append([first + i * H, price - 0.1, price + 0.6, price - 0.6, price, 1000.0 + i])
    return out


def test_binanceus_direct_read_adds_no_venue_request(tmp_path):
    now = T0 + 200 * H + 20 * 60_000
    forming_open = now - now % H
    rows = _opening_rows(200, forming_open)
    argv = ["--platform", "binanceus", "--symbol", "BTC/USDT", "--timeframe", "1h",
            "--regime-windows-spec-json", SPEC, "--ohlcv-limit", "200", "--min-bars", "1"]
    fixture, log = _fixture(tmp_path, rows, "plain")
    plain = _run(argv, env_extra=_offline_env(fixture, now))
    plain_reads = log.read_text().splitlines()
    fixture2, log2 = _fixture(tmp_path, rows, "history")
    with_history = _run(argv + ["--closed-history"], env_extra=_offline_env(fixture2, now))
    assert _standard(plain) == _standard(with_history)
    assert plain_reads == log2.read_text().splitlines() and len(plain_reads) == 1
    hist = with_history["closed_history"]
    assert hist["source"] == "binanceus" and hist["gap"] == ""
    assert abs(hist["cutoff_ms"] - now) < 60_000
    closed = hist["closed"]
    assert closed["rule"] == "opening_time_fixed_duration"
    assert closed["bar_open_ms"] == forming_open - H and closed["forming_rows_dropped"] == 1
    assert hist["last_open_ms"] == forming_open == hist["last_bar_ms"]


def test_binanceus_unsupported_interval_is_a_gap(tmp_path):
    now = T0 + 200 * H
    rows = _opening_rows(60, now - 7 * 24 * H)
    path = tmp_path / "week.json"
    path.write_text(json.dumps({"ccxt": {"BTC/USDT|1w": rows}}))
    doc = _run(["--platform", "binanceus", "--symbol", "BTC/USDT", "--timeframe", "1w",
                "--regime-windows-spec-json", SPEC, "--ohlcv-limit", "60", "--min-bars", "1", "--closed-history"],
               env_extra=_offline_env(str(path), now))
    assert doc["closed_history"]["closed"] is None
    assert "no supported fixed-duration closure rule" in doc["closed_history"]["gap"]


def test_unsupported_source_after_fallback_names_the_supplier(tmp_path):
    now = T0 + 200 * H + 20 * 60_000
    rows = _opening_rows(120, now - now % H)
    path = tmp_path / "fallback.json"
    path.write_text(json.dumps({"ccxt": {"BTC/USDT|1h": rows}}))
    doc = _run(["--platform", "deribit", "--symbol", "BTC", "--timeframe", "1h",
                "--regime-windows-spec-json", SPEC, "--ohlcv-limit", "120", "--min-bars", "1",
                "--allow-spot-fallback", "--closed-history"],
               env_extra=_offline_env(str(path), now))
    hist = doc["closed_history"]
    assert hist["source"] == "binanceus"
    assert hist["closed"]["rule"] == "opening_time_fixed_duration"
