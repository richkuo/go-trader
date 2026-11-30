"""Span windows follow the scheduler for manual strategies, options strategies, and a disabled regime."""

import copy
import os
import socket

import pytest

import ledger_compare as lc
import data_fetcher
import offline_manifest as om

FIXTURE = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "testdata", "ledger_export"))

SLOW_SPAN = {"enabled": True, "windows": {"slow": "7d"}}
MANUAL = {"id": "manual-btc", "type": "manual", "platform": "hyperliquid", "symbol": "BTC"}
OPTIONS = {
    "id": "opt-btc", "type": "options", "platform": "deribit", "symbol": "BTC",
    "args": ["vol_mean_reversion", "BTC", "--platform=deribit"],
}
HOUR = {"id": "hl-1h", "type": "perps", "platform": "hyperliquid",
        "args": ["sma_crossover", "BTC", "1h", "--mode=paper"]}


def _segment(strategy, regime):
    return {"strategy": strategy, "regime": regime}


def _context(seg):
    from regime_context import resolve_regime_context
    return resolve_regime_context(
        seg, {}, {
            "partition": "paper",
            "strategy_id": seg["strategy"]["id"],
            "configuration_sha256": "span",
            "interval_start": "2026-01-05T00:00:00Z",
            "interval_end": "2026-01-06T20:00:00Z",
        },
        {"interval": "1h", "warmup_bars": 400},
        False, "strict", ".",
    )


def _offline(monkeypatch):
    def no_network(*_a, **_k):
        raise AssertionError("the comparison must not touch the network")

    monkeypatch.setattr(socket.socket, "connect", no_network)
    monkeypatch.setattr(data_fetcher, "load_cached_data", no_network)
    monkeypatch.setattr(om, "_post_info", no_network)


def _replay(tmp_path, monkeypatch, strategy, regime):
    import shutil
    _offline(monkeypatch)
    fx = tmp_path / "fx"
    shutil.copytree(FIXTURE, fx, ignore=shutil.ignore_patterns("snapshot", "source"))
    cin_path = fx / "comparison_input_manual.json"
    cin = lc._loads(cin_path.read_bytes(), str(cin_path))
    seg = cin["historical_configuration"]["timeline"][0]
    seg["strategy"] = strategy
    seg["regime"] = regime
    cin_path.write_text(__import__("json").dumps(cin), encoding="utf-8")
    return lc.compare(str(fx / "export_manual.json"), str(cin_path))


def test_manual_span_resolves_to_168_bars_and_keeps_the_manual_verdict():
    from regime import resolve_regime_for_strategy
    seg = _segment(MANUAL, SLOW_SPAN)
    resolved = resolve_regime_for_strategy(SLOW_SPAN, MANUAL)
    assert resolved["windows"]["slow"]["period"] == 168
    stops = lc.resolve_historical_stops(seg, 2, "strict")
    assert stops["applicable"] is False and stops["status"] == "not_applicable"
    ctx = _context(seg)
    assert {row["window"]: row["period"] for row in ctx["report"]["windows"]}["slow"] == 168


def test_options_span_stays_unresolved_and_the_segment_replay_completes(tmp_path, monkeypatch):
    from regime import resolve_regime_for_strategy
    regime = copy.deepcopy(SLOW_SPAN)
    resolved = resolve_regime_for_strategy(regime, OPTIONS)
    assert resolved["windows"]["slow"] == "7d"
    seg = _segment(OPTIONS, regime)
    stops = lc.resolve_historical_stops(seg, 2, "strict")
    assert stops["applicable"] is False and stops["status"] == "not_applicable"
    ctx = _context(seg)
    assert ctx["report"]["windows"] == []
    report = _replay(tmp_path, monkeypatch, OPTIONS, regime)
    assert report["outcome"]
    assert report["eligibility"]["regime"]["windows"] == []
    reasons = " ".join(report["simulation"].get("reasons") or [])
    assert "candle timeframe is unknown" not in reasons


def test_manual_segment_replay_reports_no_signal_model_and_period_168(tmp_path, monkeypatch):
    report = _replay(tmp_path, monkeypatch, MANUAL, SLOW_SPAN)
    assert "manual owner: no signal model" in report["simulation"]["reasons"]
    periods = {row["window"]: row["period"] for row in report["eligibility"]["regime"]["windows"]}
    assert periods["slow"] == 168


def test_disabled_span_windows_still_raise_because_go_refuses_them_at_load():
    """Go rejects regime.windows unless regime.enabled is true, so a disabled
    one-bar span is not a config the scheduler loads. The resolver keeps the
    same refusal it uses for an enabled one-bar span."""
    from regime import resolve_regime_for_strategy
    with pytest.raises(ValueError, match="at least 2 bars"):
        resolve_regime_for_strategy({"enabled": False, "windows": {"fast": "1h"}}, HOUR)
    with pytest.raises(ValueError, match="at least 2 bars"):
        resolve_regime_for_strategy({"enabled": True, "windows": {"fast": "1h"}}, HOUR)
