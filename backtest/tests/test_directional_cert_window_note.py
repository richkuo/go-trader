"""A certificate measured on a different window stays active and says so."""

from directional_certification import regime_side_certification_context, window_qualifier

STRATEGY = {"args": ["sma", "BTC", "1h"], "regime_directional_window": "slow"}
REGIME = {"enabled": True, "windows": {"slow": 50}}
RECORDED = {"classifier": "adx", "period": 14, "adx_threshold": 20}
EXACT = {"classifier": "adx", "period": 50, "adx_threshold": 20}


def _artifact(table):
    return {"path": "mem", "state": "loaded", "generated_at": "", "table": table}


def _qualified(window):
    key = "BTC|1h|adx|window=" + window_qualifier(window)
    return {key: {"states": {"trending_up": "long"}, "window": window}}


def _context(table):
    return regime_side_certification_context(
        STRATEGY, REGIME, live=True, artifact=_artifact(table))


def test_other_window_stays_certified_and_names_both_windows():
    ctx = _context(_qualified(RECORDED))
    assert ctx["states"]["trending_up"] == "long"
    note = ctx["window_note"]
    assert '"period":14' in note and '"period":50' in note
    assert note.startswith("certified on window ")


def test_exact_window_and_legacy_entry_add_no_note():
    exact = _context(_qualified(EXACT))
    assert exact["states"]["trending_up"] == "long"
    assert "window_note" not in exact
    legacy = _context({"BTC|1h|adx": {"states": {"trending_up": "long"}}})
    assert legacy["states"]["trending_up"] == "long"
    assert "window_note" not in legacy
    assert set(legacy) == {"context", "states", "active_from", "expires_at", "cell", "source"}
