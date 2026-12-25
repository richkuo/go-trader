#!/usr/bin/env python3
import importlib.util
import inspect
import json
import math
import os
import pathlib
import re
import sys

import numpy as np
import pandas as pd

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "shared_tools"))

import closed_bar  # noqa: E402
import htf_filter  # noqa: E402
import regime  # noqa: E402
import strategy_composition  # noqa: E402
from atr import latest_atr  # noqa: E402
from close_registry_loader import evaluate as close_evaluate, resting_rule_helpers  # noqa: E402
from strategy_engine_inputs import SEALED, sealed_cases  # noqa: E402


def load_registry():
    path = ROOT / "shared_strategies" / "open" / "registry.py"
    spec = importlib.util.spec_from_file_location("_strategy_engine_cases_registry", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def emit(row: dict) -> None:
    print(json.dumps(row, allow_nan=False))


def _violations(registry, name: str, constraints, params: dict):
    for expr in constraints:
        lhs, op, rhs = registry._parse_constraint(name, expr)
        bound = rhs if isinstance(rhs, float) else params[rhs]
        if not isinstance(bound, (int, float)) or isinstance(bound, bool):
            continue
        for value in (bound, bound - 1, bound + 1):
            yield {lhs: value}
        for value in ("text", "1_0", " 5 ", "1__0", "_1", "+7", "1e2", "inf", "-Infinity", "nan", "0x10", "", True, None):
            yield {lhs: value}


def params_cases() -> None:
    registry = load_registry()
    for platform in registry.VALID_PLATFORMS:
        for name, entry in sorted(registry.build_registry(platform, include_hidden=True).items()):
            parsed = [(e, registry._parse_constraint(name, e)) for e in entry["constraints"]]
            for overrides in [{}, *_violations(registry, name, entry["constraints"], entry["default_params"])]:
                effective = {**entry["default_params"], **overrides}
                row = {"strategy": name, "platform": platform, "overrides": overrides}
                try:
                    registry._enforce_parsed_constraints(name, effective, parsed)
                    row["params"] = effective
                except ValueError as exc:
                    row["error"] = str(exc)
                emit(row)


def cells(series) -> list:
    values = series.tolist()
    if series.dtype.kind in "fiub" and np.isfinite(series.to_numpy(dtype=float)).all():
        return [float(v) for v in values]
    out = []
    for v in values:
        if v is None or v is pd.NA or (isinstance(v, float) and math.isnan(v)):
            out.append(None)
        elif isinstance(v, str):
            out.append(v)
        elif math.isinf(v):
            out.append("inf" if v > 0 else "-inf")
        else:
            out.append(float(v))
    return out


def _candles(seed: int, bars: int, step_ms: int, price: float, vol: float, *, drift=0.0, flat=False) -> list:
    rng = np.random.default_rng(seed)
    wave = np.sin(np.arange(bars) / 23.0) * vol * 6
    closes = price * np.exp(np.cumsum(rng.normal(drift, vol, bars)) + wave)
    opens = np.concatenate([[price], closes[:-1]])
    volume = rng.lognormal(6, 0.8, bars)
    if flat:
        for start in range(20, bars, 60):
            closes[start:start + 25] = closes[start]
            opens[start + 1:start + 25] = closes[start]
            volume[start:start + 8] = 0.0
    jump = rng.random(bars) < 0.03
    opens = np.where(jump, opens * (1 + rng.normal(0, vol * 3, bars)), opens)
    noise = 0.0 if flat else 1.0
    span = np.abs(rng.normal(0, vol, (2, bars))) * price * noise
    if flat:
        moving = opens != closes
        span = np.abs(rng.normal(0, vol, (2, bars))) * price * moving
    highs, lows = np.maximum(opens, closes) + span[0], np.minimum(opens, closes) - span[1]
    first = 1_767_225_600_000 - (1_767_225_600_000 % step_ms)
    digits = 2 if price > 10 else 8
    return [[first + i * step_ms, *(round(float(x), digits) for x in row)]
            for i, row in enumerate(zip(opens, highs, lows, closes, volume))]


def _malformed(hour: int) -> list:
    rows = _candles(9, 930, hour, 100.0, 0.01)
    rows[40][2] = rows[40][3] - 1.0
    rows[80][4] = 0.0
    rows[100][0] += 1000
    rows[120][5] = -5.0
    rows[160][5] = 0.0
    rows[240][0] = rows[239][0]
    rows[361][0] = rows[360][0]
    for row in rows[480:640:3]:
        row[5] = 0.0
    for start, stop, price in ((650, 890, 100.0), (838, 839, 108.0), (850, 851, 104.0), (890, 930, 1.2e308), (895, 896, 100.0)):
        for row in rows[start:stop]:
            row[1:5] = [price] * 4
    for row in rows[860:890]:
        row[5] = 0.0
    for row in rows[905:907]:
        row[5] = 1.7e308
    del rows[200]
    return rows


def frame_timings(frames: dict) -> dict:
    hour = 3_600_000
    for row in frames["small_price_15m"]:
        row[0] += hour // 4 - 1
    return {
        "mixed_1h": {"interval_ms": hour, "timestamp_kind": "open"},
        "large_price_4h": {"no_time_zone": True},
        "small_price_15m": {"interval_ms": hour // 4, "timestamp_kind": "native_close_inclusive"},
        "flat_runs_5m": {"interval_ms": hour // 12},
        "daily": {"interval_ms": 24 * hour, "timestamp_kind": "open"},
        "short": {"interval_ms": hour, "timestamp_kind": "open"},
        "malformed_1h": {"interval_ms": hour, "timestamp_kind": "open",
                         "received_order_defect_ms": [frames["malformed_1h"][330][0]]},
    }


def candle_frames() -> dict:
    hour = 3_600_000
    return {
        "mixed_1h": _candles(1, 420, hour, 100.0, 0.01),
        "large_price_4h": _candles(2, 420, 4 * hour, 60_000.0, 0.012, drift=0.001),
        "small_price_15m": _candles(3, 420, hour // 4, 0.0123, 0.006, drift=-0.001),
        "flat_runs_5m": _candles(4, 360, hour // 12, 25.0, 0.004, flat=True),
        "daily": _candles(5, 260, 24 * hour, 1_800.0, 0.03),
        "short": _candles(6, 30, hour, 100.0, 0.01),
        "tiny": _candles(7, 3, hour, 100.0, 0.01),
        "single": _candles(8, 1, hour, 100.0, 0.01),
        "malformed_1h": _malformed(hour),
    }


DECISION_TIME_STRATEGIES = ("schaff_trend_cycle", "stochastic_momentum_index", "klinger_divergence", "camarilla_pivot_reversal", "calendar_conditioned_entry")
# Combinations and text values that one changed number does not reach.
_CALENDAR = {"training_bars": 170, "refit_bars": 24, "min_effective_obs": 2, "confidence": 0.01, "cost_hurdle": 0.0}
EXTRA_OVERRIDES = {
    "mass_index_reversal": [{"upper_threshold": 25.3, "lower_threshold": 25.0}],
    "mean_reversion_pro": [{"touch_entry": True}, {"turn_entry": False, "touch_entry": 0.5}, {"touch_entry": None}, {"turn_entry": True}],
    "calendar_conditioned_entry": [{**_CALENDAR, "training_bars": 340}, _CALENDAR, {**_CALENDAR, "holding_bars": 169, "training_bars": 360},
                                   {**_CALENDAR, "expected_interval_ms": 900_000},
                                   {**_CALENDAR, "expected_interval_ms": 86_400_000, "training_bars": 150, "refit_bars": 7, "holding_bars": 10}],
    "camarilla_pivot_reversal": [{"expected_interval_ms": 900_000}, {"expected_interval_ms": 1_200_000}],
    "chart_pattern": [{"htf_gate_factor": 4}, {"htf_gate_factor": 4, "htf_gate_mode": "align", "htf_gate_ema_fast": 3, "htf_gate_ema_slow": 8},
                      {"htf_gate_factor": 4, "htf_gate_ema_fast": 3, "htf_gate_ema_slow": 8}, {"htf_gate_mode": "other"}],
    "amd_ifvg": [{"session_tz": "Europe/London", "asian_start_hour": 0, "asian_end_hour": 7, "london_start_hour": 7, "london_end_hour": 12}, {"session_tz": "No/Zone"}],
    "analog_retrieval": [{"min_index": 60, "max_index": 90, "vol_baseline": 40, "min_t_stat": 1.0}, {"min_index": 60, "max_index": -1, "vol_baseline": 40}],
    "regime_adaptive_htf": [{"htf_factor": 3, "period": 7, "trend_entry": entry, "allow_short": True, "trend_drift_confirm": 0.01, "fade_labels": fade}
                            for entry, fade in (("breakout", "ranging"), ("pullback", "all_mr"), ("transition", "ranging"))],
}
FULL_SWEEP_FRAMES = ("mixed_1h", "small_price_15m", "flat_runs_5m")
SLOW_SWEEP_FRAMES = {"sweep_squeeze_combo": ("mixed_1h",)}
INPUT_COLUMNS = ("timestamp", "open", "high", "low", "close", "volume")
_BASE_FRAMES: dict = {}


def frame_of(candles: list, extra: dict, timing: dict) -> pd.DataFrame:
    key = id(candles)
    if key not in _BASE_FRAMES:
        df = pd.DataFrame(candles, columns=list(INPUT_COLUMNS))
        df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms", utc=not timing.get("no_time_zone"))
        _BASE_FRAMES[key] = (candles, df.set_index("datetime"))
    df = _BASE_FRAMES[key][1].copy()
    for name, values in extra.items():
        df[name] = values
    for key, attr in (("interval_ms", closed_bar.FRAME_INTERVAL_ATTR), ("timestamp_kind", closed_bar.FRAME_TIMESTAMP_KIND_ATTR),
                      ("received_order_defect_ms", closed_bar.FRAME_RECEIVED_ORDER_DEFECTS_ATTR)):
        if key in timing:
            df.attrs[attr] = timing[key]
    return df


def decision_times(candles: list, timing: dict) -> list:
    """The current closed bar, then a missing, mismatched, stale and future decision time."""
    step = timing["interval_ms"]
    end = candles[-1][0] + (1 if timing.get("timestamp_kind") == "native_close_inclusive" else step)
    return [{"cutoff_ms": end + cut, "boundary_ms": end + boundary}
            for cut, boundary in ((1000, 0), (1000, step), (step, 0), (-1, 0))] + [{}]


def param_variations(defaults: dict):
    for name, value in sorted(defaults.items()):
        if isinstance(value, bool):
            yield {name: not value}
        elif isinstance(value, int):
            for v in sorted({value - 1, value + 1, value * 2, max(value // 2, 1), 0, -1, 0.5, 1, value + 0.5} - {value}):
                yield {name: v}
        elif isinstance(value, float):
            for v in sorted({value * 0.5 or 0.5, value * 1.5, value + 1.0, 0.0, -value} - {value}):
                yield {name: v}


def extra_columns(name: str, candles: list) -> list:
    if name in ("delta_neutral_funding", "funding_skew"):
        rng = np.random.default_rng(98)
        rates = (0.00006 * np.sin(np.arange(len(candles)) / 40.0) + rng.normal(0.00006, 0.00002, len(candles))).tolist()
        return [{}, {"funding_rate": rates}, {"funding_rate": [None, *rates[1:]]}]
    if name == "pairs_spread":
        rng = np.random.default_rng(99)
        return [{}, {"close_b": [round(float(c[4] * (1 + x)), 8) for c, x in zip(candles, rng.normal(0, 0.01, len(candles)))]}]
    return [{}]


def signature_defaults(registry, entry: dict) -> dict:
    fn = inspect.unwrap(entry["fn"])
    targets = [fn]
    if any(p.kind is p.VAR_KEYWORD for p in inspect.signature(fn).parameters.values()):
        called = re.findall(r"return (\w+)\(df", inspect.getsource(fn))
        targets = [getattr(registry, name) for name in called]
    return {name: p.default for target in targets for name, p in inspect.signature(target).parameters.items()
            if name not in entry["default_params"] and isinstance(p.default, (int, float, str))}


def shared_entries(entries: list) -> list:
    """Group the platforms that run the same function with the same defaults and constraints, so that Python runs it once for them."""
    groups = []
    for platform, entry in entries:
        key = (entry["fn"], entry["default_params"], entry["constraints"])
        group = next((g for g in groups if g[0] == key), None)
        if group is None:
            groups.append((key, [platform], entry))
        else:
            group[1].append(platform)
    return [(platforms, entry) for _, platforms, entry in groups]


def strategy_cases(names: list) -> None:
    registry = load_registry()
    frames = candle_frames()
    timings = frame_timings(frames)
    for fid, candles in frames.items():
        emit({"frame": fid, "candles": candles, "timing": timings.get(fid, {})})
    built = {platform: registry.build_registry(platform, include_hidden=True) for platform in registry.VALID_PLATFORMS}
    for name in names:
        swept = []
        # Futures comes first, because its defaults allow shorts. A platform that differs only in allow_short gets no second sweep.
        for platforms, entry in shared_entries([(p, built[p][name]) for p in sorted(built) if name in built[p]]):
            sweep_key = (entry["fn"], {k: v for k, v in entry["default_params"].items() if k != "allow_short"}, entry["constraints"])
            repeated = sweep_key in swept
            swept.append(sweep_key)
            for fid, candles in frames.items():
                full = fid in SLOW_SWEEP_FRAMES.get(name, FULL_SWEEP_FRAMES) and not repeated and name not in SEALED
                sweep = param_variations({**signature_defaults(registry, entry), **entry["default_params"]}) if full else ()
                sweep = [*sweep, *EXTRA_OVERRIDES.get(name, ())]
                for extra in extra_columns(name, candles):
                    decision_base = EXTRA_OVERRIDES["calendar_conditioned_entry"][0] if name == "calendar_conditioned_entry" else {}
                    decisions = decision_times(candles, timings[fid]) if fid in FULL_SWEEP_FRAMES and name in DECISION_TIME_STRATEGIES else ()
                    for overrides, decision in [({}, None), *((o, None) for o in sweep), *((decision_base, d) for d in decisions)]:
                        row = {"strategy": name, "platforms": platforms, "case_frame": fid, "overrides": overrides, "extra": extra, "decision": decision}
                        emit(evaluated(registry, entry, row, candles, timings.get(fid, {}), {}))
        emit_sealed(registry, name, built["futures"].get(name))


def evaluated(registry, entry: dict, row: dict, candles: list, timing: dict, inputs: dict) -> dict:
    df = frame_of(candles, row["extra"], timing)
    if row["decision"] is not None:
        df.attrs[closed_bar.FRAME_DECISION_TIME_ATTR] = row["decision"]
    try:
        registry.validate_params(row["strategy"], row["overrides"], entry["default_params"])
        out = entry["fn"](df, **{**entry["default_params"], **row["overrides"], **inputs})
    except Exception as exc:
        row["error"] = f"{type(exc).__name__}: {exc}"
    else:
        row["columns"] = {str(c): cells(out[c]) for c in out.columns if c not in INPUT_COLUMNS}
    return row


def emit_sealed(registry, name: str, entry: dict) -> None:
    """Emit the cases with sealed market sections. Each candle set and each section goes out once. The first case also gets the parameter sweep."""
    sent: dict = {}

    def reference(kind: str, value, **more) -> str:
        text = json.dumps(value)
        if text not in sent:
            sent[text] = f"{name} {kind} {len(sent)}"
            emit({kind: sent[text], ("candles" if kind == "frame" else "value"): value, **more})
        return sent[text]
    for i, case in enumerate(sealed_cases(name)):
        timing = {k: v for k, v in case["timing"].items() if v}
        for overrides in [case["overrides"], *(param_variations(entry["default_params"]) if i == 0 else ())]:
            row = {"strategy": name, "platforms": ["futures"], "case_frame": reference("frame", case["candles"]), "timing": timing, "overrides": overrides, "extra": {},
                   "decision": case["decision"], "inputs": {k: reference("input", v) for k, v in case["inputs"].items()}}
            emit(evaluated(registry, entry, row, case["candles"], timing, case["inputs"]))


def _regime_specs() -> list:
    composite = {"classifier": "composite", "period": 30}
    return [
        None,
        {"default": {"classifier": "adx", "period": 14, "adx_threshold": 25}},
        {"only": 21},
        {"short": {"classifier": "adx", "period": 7, "adx_threshold": 0}, "medium": composite,
         "long": {"classifier": "composite", "period": 90, "thresholds": {"return_pct": 0.02, "range_eff": 0.01, "adx": 15.0, "efficiency": 0.2}}},
        {"b": {"classifier": "Composite", "period": 5, "thresholds": {"return_eff": 0.4, "range_eff": 0.3}}, "a": {"period": 200}},
        {"w": {"classifier": "composite", "period": 14, "thresholds": {"return_eff": 9.0, "adx": 5.0}}},
        {"loose": {"classifier": "composite", "period": 20, "thresholds": {"return_eff": 0.03, "adx": 5.0, "efficiency": 0.1}}},
        {"bad": {"classifier": "adx", "period": 1}},
        {"bad": {"classifier": "other", "period": 14}},
        {"bad": {"classifier": "composite", "period": 14, "thresholds": {"typo": 1.0}}},
        {"bad": {"span": "7d"}},
        {"regime": 14},
    ]


def _injected_payloads(measured) -> list:
    """The measured payload, then payloads that must be unavailable or that miss a window."""
    text = json.dumps(measured)
    out = [text, "", "not json", "[]", "{}", json.dumps({"other": {"regime": "ranging"}})]
    single = isinstance(measured.get("regime"), str)
    snap = measured if single else measured[sorted(measured)[0]]
    for change in ({"need": snap["need"] + 1}, {"bars": 1.5}, {"ready": 1}, {"regime": "unknown_label"}, {"regime": ""}, {"bars": -1}):
        bad = {**snap, **change}
        out.append(json.dumps(bad if single else {**measured, sorted(measured)[0]: bad}))
    return out


def _regime_row(df, spec, atr_window: str, injected, override) -> dict:
    row = {"windows": json.dumps(spec) if spec else "", "atr_window": atr_window, "injected": injected, "override": override}
    try:
        windows = regime.parse_regime_windows_spec_json(row["windows"])
        payload, live, strategy = regime.prepare_check_regime(
            df, regime_enabled=True, windows_spec=windows, atr_window=atr_window, injected_payload_json=injected)
        live, strategy, echo = regime.apply_regime_override(payload, live, strategy, override, atr_window=atr_window)
        row["want"] = json.loads(json.dumps({"payload": payload, "live": live, "strategy": strategy, "echo": echo}, allow_nan=False))
    except ValueError as exc:
        row["error"] = str(exc)
    return row


def _regime_market_cases(frames: dict):
    for fid, candles in frames.items():
        for bars in sorted({len(candles), 28, 29, 60, 201} & set(range(1, len(candles) + 1))):
            df = frame_of(candles[:bars], {}, {})
            base = {"case": "regime", "case_frame": fid, "bars": bars}
            yield {"case": "atr", "case_frame": fid, "bars": bars, "want": {m: latest_atr(df, method=m) for m in ("simple", "wilder")}}
            for spec in _regime_specs():
                yield {**base, **_regime_row(df, spec, "", None, None)}
            if fid not in FULL_SWEEP_FRAMES or bars == 28:
                continue
            for spec in _regime_specs()[:4]:
                names = sorted(spec or {"default": 0})
                measured = _regime_row(df, spec, "", None, None)["want"]["payload"]
                for injected in [None, *_injected_payloads(measured)]:
                    yield {**base, **_regime_row(df, spec, names[-1], injected, None)}
                    for windows in (names[:1], names, ["absent"]):
                        yield {**base, **_regime_row(df, spec, names[-1], injected, {"revision": 7, "label": "forced", "windows": windows})}


def _htf_market_cases(frames: dict):
    closes = [row[4] for row in frames["mixed_1h"][:60]]
    inputs = {"full": closes, "minimum": closes[:50], "short": closes[:49], "empty": [], "none": None, "level": [100.0] * 60,
              "down": closes[::-1], "nonfinite": [*closes[:59], None], "nonpositive": [0.0, *closes[1:]], "large": [1.7e308] * 60}

    def fetcher(values):
        def fetch(_symbol, _timeframe, _limit):
            if values == "error":
                raise ValueError("frame is not ready")
            return None if values is None else pd.DataFrame({"close": pd.Series(values, dtype=float)})
        return fetch
    for name, values in {**inputs, "error": "error"}.items():
        for timeframe in ("1m", "1h", "3h"):
            for signal in (-1, 0, 1):
                kept, block, indicators = htf_filter.run_htf_filter(signal, "BTC", timeframe, fetcher(values), stream=open(os.devnull, "w"))
                yield {"case": "htf", "input": name, "timeframe": timeframe, "signal": signal,
                       "closes": None if values == "error" else values, "fetch_error": "ValueError: frame is not ready" if values == "error" else "",
                       "want": {"signal": kept, "block": block, "indicators": indicators}}
    yield {"case": "htf_blocks", "want": [htf_filter.htf_skipped_block("1h", "funding_skew"), htf_filter.htf_not_evaluated_block("1d", "held")]}


def _closed_market_cases(frames: dict):
    hour = 3_600_000
    opened = [list(row) for row in frames["mixed_1h"][:80]]
    native = [[row[0] + hour - 1, *row[1:]] for row in opened]
    last = opened[-1][0]

    def sidecar(rows, has_close, interval=hour, rule=closed_bar.RULE_HYPERLIQUID_NATIVE):
        shift = hour - 1 if has_close else 0
        return {"rule": rule, "interval_ms": interval, "bars": [[row[0] - shift, row[0] - shift + hour - 1, has_close] for row in rows]}

    def changed(rows, index, field, value):
        return [[*row[:field], value, *row[field + 1:]] if i == index else row for i, row in enumerate(rows)]

    def retimed(timing, index, bar):
        return {**timing, "bars": [bar if i == index else b for i, b in enumerate(timing["bars"])]}
    timing = sidecar(native, True)
    gap = native[:40] + native[41:]
    mixed = retimed(timing, 3, [opened[3][0], opened[3][0] + hour - 1, False])
    cases = [(native, timing, "1h", cutoff, keep, 30) for cutoff in (last + hour, last + hour - 1, last + 1, last, last - 1, 0, 1)
             for keep in (0, 40, 200)]
    cases += [(opened, sidecar(opened, False), "1h", last + 1, 60, 30), (gap, sidecar(gap, True), "1h", last + 1, 60, 30),
              (native[:-2], sidecar(native[:-2], True), "1h", last + 1, 60, 30), (native[:31], sidecar(native[:31], True), "1h", last, 0, 31),
              (native[:30], sidecar(native[:30], True), "1h", last, 0, 31), ([], sidecar([], True), "1h", last, 0, 1),
              (native, timing, "1h", last, 60, 100), (native, timing, "3h", last, 60, 30), (native, timing, "4h", last, 60, 30),
              (native, None, "1h", last, 60, 30), (native, sidecar(native, True, rule="other"), "1h", last, 60, 30),
              (native, {**timing, "bars": timing["bars"][1:]}, "1h", last, 60, 30), (opened, timing, "1h", last, 60, 30),
              (native, retimed(timing, 5, [opened[5][0] + 1, opened[5][0] + hour - 1, True]), "1h", last, 60, 30),
              (changed(native, 3, 0, opened[3][0]), mixed, "1h", last, 0, 30)]
    repeated = opened[:10] + [opened[9]] + opened[10:]
    swapped = opened[:10] + [opened[11], opened[10]] + opened[12:]
    overlap = changed(opened, 10, 0, opened[10][0] - 5)
    for rows in (repeated, swapped, overlap):
        cases.append((rows, sidecar(rows, False), "1h", last, 60, 30))
    for field, value in ((1, None), (5, None), (3, 0.0), (4, -1.0), (5, -1.0), (2, 0.5), (1, 1e-7), (5, 1e16), (5, 123456789012345680.0), (5, 0.0)):
        rows = changed(native, 70, field, value)
        cases += [(rows, timing, "1h", last, 40, 30), (rows, timing, "1h", last, 5, 5)]
    for rows, timing, timeframe, cutoff, keep, min_rows in cases:
        row = {"case": "closed", "rows": rows, "timing": timing, "timeframe": timeframe, "cutoff": cutoff, "keep": keep, "min_rows": min_rows}
        python_rows = [[math.nan if v is None else v for v in r] for r in rows]
        try:
            timings = closed_bar.sealed_frame_timings(python_rows, timing, timeframe)
            selection = closed_bar.select_closed(python_rows, timings, timeframe=timeframe, cutoff_ms=cutoff,
                                                 rule=closed_bar.RULE_HYPERLIQUID_NATIVE, keep=keep, min_rows=min_rows)
        except closed_bar.ClosedBarHold as exc:
            row["error"] = exc.reason
        else:
            row["want"] = {**selection.metadata(), "first_ms": selection.rows[0][0],
                           "timestamp_kind": closed_bar.timings_timestamp_kind(selection.rows, selection.timings) or ""}
        yield row


def market_cases() -> None:
    frames = candle_frames()
    round_trip = [list(row) for row in frames["mixed_1h"][:201]]
    round_trip[-1][4] = round_trip[-14][4]
    frames["round_trip"] = round_trip
    for fid, candles in frames.items():
        emit({"frame": fid, "candles": candles})
    for source in (_regime_market_cases, _htf_market_cases, _closed_market_cases):
        for row in source(frames):
            emit(row)


RESTING_CLOSES = ("tiered_tp_atr", "tiered_tp_atr_live", "tiered_tp_atr_regime", "tiered_tp_atr_live_regime", "tiered_tp_atr_live_regime_dynamic")


def _tiers(*pairs, key="atr_multiple") -> list:
    return [{key: m, "close_fraction": f} for m, f in pairs]


def _keyed_tiers(*rows) -> list:
    return [{"trend_regime": {"trending_up": {"atr_multiple": m}, "trending_down": {"atr_multiple": m / 2}, "ranging": {"atr_multiple": m / 4}},
             "close_fraction": f} for m, f in rows]


def _close_params(fixture: dict) -> dict:
    """Parameter sets for each close evaluator: the defaults, valid ladders, ladders that are refused, and values that cannot be read."""
    ladders = [_tiers((1.0, 0.3), (2.0, 0.6), (3.0, 0.8)), _tiers((3.0, 1.0), (1.0, 0.25), (2.0, 0.5)), _tiers((1.5, 0.5)),
               _tiers((1.0, 0.6), (2.0, 0.4), (3.0, 1.0)), _tiers((1.0, 0.5), (1.0, 0.7)), [], *[case["tiers"] for case in fixture["ladder_rule"]]]
    scalar = [{}, *({"tp_tiers": t} for t in ladders)]
    live = [*scalar, {"atr_source": "entry"}, {"atr_source": "ENTRY ", "tp_tiers": ladders[0]}, {"atr_source": "other"}]
    split = [{"trend_regime": {r: {"atr_multiple": m, "close_fraction": f} for r in ("trending_up", "trending_down", "ranging")}} for m, f in ((1, 0.5), (2, 1.0))]
    composite = [{"trend_regime": {r: {"atr_multiple": m} for r in ("trending_up_clean", "ranging_directional")}, "close_fraction": f} for m, f in ((1, 0.5), (2, 1.0))]
    unified = {"trend_regime": {"trending_up": {"stop_loss_atr": 2.0, "tp_tiers": ladders[0]}, "trending_down": {"stop_loss_atr": 1.0, "tp_tiers": ladders[3]},
                                "ranging_directional": {"stop_loss_atr": 1.0, "tp_tiers": ladders[2]}, "ranging": {"stop_loss_atr": 1.0}}}
    regime_sets = [{}, {"use_defaults": True}, {"use_defaults": True, "tp_tiers": ladders[0]}, {"tp_tiers": _keyed_tiers((1.0, 0.5), (2.0, 1.0))},
                   {"tp_tiers": _keyed_tiers((2.0, 0.5), (1.0, 1.0))}, {"tp_tiers": _keyed_tiers((1.0, 0.9))}, {"tp_tiers": split}, {"tp_tiers": composite},
                   {"tp_tiers": ladders[0]}, unified, {**unified, "atr_source": "entry"}]
    ratchet = [[{"atr_multiple": m, "close_fraction": f, "trailing_mult_after": t} for m, f, t in rows] for rows in
               (((1.0, 0.0, 2.0), (2.0, 0.5, 1.0)), ((2.0, 0.6, 1.0), (1.0, 0.3, 1.5)), ((1.0, 0.5, 1.0), (2.0, 0.2, 0.5)), ((1.0, 0.0, 1.0), (2.0, 0.0, 2.0)))]
    ratchet += [[{"atr_multiple": 1.0, "tp_atr_fraction": 0.5, "close_fraction": 0.4}, {"atr_multiple": 2.0, "tp_atr_fraction": 0.2, "close_fraction": 1.0}],
                [{"atr_multiple": 1.0, "tp_atr_fraction": 0.5, "trailing_mult_after": 1.0}, {"atr_multiple": -1.0, "trailing_mult_after": 1.0}]]
    return {
        "tiered_tp_pct": [{}, {"tp_tiers": _tiers((0.02, 0.5), (0.05, 1.0), key="profit_pct")}, {"tp_tiers": _tiers((0.05, 1.0), (0.01, 0.3), key="profit_pct")}],
        "tp_at_pct": [{}, {"pct": 0.05}, {"pct": -1.0}, {"pct": None}],
        "tiered_tp_atr": scalar, "tiered_tp_atr_live": live,
        "tiered_tp_atr_regime": regime_sets, "tiered_tp_atr_live_regime": regime_sets, "tiered_tp_atr_live_regime_dynamic": regime_sets,
        "trailing_tp_ratchet": [{}, *({"tp_tiers": t} for t in ratchet), {"tp_tiers": {"default": ratchet[0]}}],
        "trailing_tp_ratchet_regime": [{}, {"tp_tiers": ratchet[0]}, {"tp_tiers": {"trending_up": ratchet[0], "ranging_directional": ratchet[1], "ranging": ratchet[2]}}],
        "time_stop": [{}, {"max_bars": 5}, {"max_bars": 6}],
        "atr_stop": [{}, {"atr_mult": 1.0}, {"atr_mult": 1.5, "atr_source": "live"}],
        "zscore_target": [{}, {"lookback": 20, "z_target": 2.0}, {"lookback": 20, "z_target": 0.0}],
        "avwap_stop": [{}, {"buffer_atr_mult": 0.0}, {"buffer_atr_mult": 1.0, "atr_source": "entry"}, {"buffer_atr_mult": -1.0}, {"buffer_atr_mult": None}],
    }


def _close_positions(name: str) -> list:
    regimes = ("trending_up", "", "trending_down", "ranging", "trending_up_clean", "ranging_directional_up") if "regime" in name else ("",)
    models = ("", "resting_limit") if name.startswith("tiered_tp_atr") else ("",)
    base = {"side": "long", "avg_cost": 100.0, "current_quantity": 2.1, "initial_quantity": 3.0, "entry_atr": 2.0, "risk_anchor_price": 0.0, "regime": regimes[0]}
    if name == "time_stop":
        base["bars_held"] = 5
    changes = [{"current_quantity": q, "initial_quantity": i} for q, i in ((3.0, 3.0), (1.2, 3.0), (0.6, 3.0), (3.0, 0.0), (0.0, 3.0), (0.3, 3.0))]
    changes += [{}, {"risk_anchor_price": 101.3}, {"entry_atr": 0.0}, {"side": ""}, *({"regime": r} for r in regimes[1:]), {"entry_atr": 0.0, "regime": ""}]
    if name == "time_stop":
        changes.append({"bars_held": None})
    return [{**base, "side": side, **change, "tp_model": model} for side in ("long", "short") for change in changes for model in models]


def _close_markets(name: str) -> list:
    if name == "zscore_target":
        return [{"mark_price": 100.0}, *({"mark_price": 100.0, "zscore": z} for z in (-2.5, -2.0, 0.0, 2.0, 2.5))]
    marks = [90.0, 95.5, 98.0, 102.0, 103.04, 110.0] if name != "tiered_tp_pct" else [95.0, 97.9, 99.0, 100.0, 101.0, 102.1, 106.0]
    markets = [{"mark_price": m, "atr": 1.7} for m in marks]
    markets += [{"mark_price": 0.0, "atr": 1.7}, {"mark_price": 104.0}, {"mark_price": 96.0}]
    if "live_regime" in name:
        markets += [{"mark_price": m, "atr": 1.7, "regime": r} for m in (96.0, 104.0) for r in ("trending_down", "ranging", "trending_up_clean")]
    if name == "avwap_stop":
        markets += [{**m, "avwap": a} for m in markets for a in (99.0, 101.0)]
    return markets


def _resting_market_cases(fixture: dict):
    helpers = resting_rule_helpers()

    def rule(case_bars, side, sz, **extra):
        return helpers.build_resting_rule(sz_decimals=sz, bars=[helpers.resting_rule_bar(ts, hi, lo, close, side, entry_bar=entry, walk_mode=True)
                                                                for ts, hi, lo, close, entry in case_bars], **{"stop_trigger_px": 0.0, **extra})
    for case in fixture["fill_rule"]:
        p = case["position"]
        anchor = p["risk_anchor_price"] or p["avg_cost"]
        walk = case["mode"] == "ohlc_walk"
        bars = [helpers.resting_rule_bar(c[0], c[2], c[3], c[4], p["side"], entry_bar=i == 0 and case["entry_bar_in_frame"], walk_mode=walk)
                for i, c in enumerate(case["candles"])]
        market = {"mark_price": case["candles"][-1][4], **case["market"], "resting_tp_rule": helpers.build_resting_rule(
            sz_decimals=case["sz_decimals"], bars=bars, stop_trigger_px=case["stop_trigger_px"], coverage=case["coverage"],
            held=bool(case["held"]), hold_reason=case["held"])}
        position = {"side": p["side"], "avg_cost": anchor, "risk_anchor_price": anchor, "current_quantity": p["quantity"],
                    "initial_quantity": p["initial_quantity"], "entry_atr": p["entry_atr"], "regime": p["regime"], "tp_model": "resting_limit"}
        for name in case.get("evaluators", RESTING_CLOSES[:4]):
            yield name, position, market, fixture["fill_rule_ladders"][name]
    rng = np.random.default_rng(11)
    for price, sz in ((100.0, 2), (98_765.4, 5), (0.01234, 0), (0.99999, 1), (9.9995, 1), (3_456.78, 4), (0.000012, 0)):
        for side in ("long", "short"):
            atr = price * 0.013
            for depth in (0.4, 1.0, 1.0001, 2.3, 8.0):
                sign = 1 if side == "long" else -1
                reach = float(price + sign * depth * atr)
                back = float(price - sign * 0.6 * atr)
                close = float(price * (1 + rng.normal(0, 0.001)))
                bars = [(1000, max(close, price), min(close, price), close, True), (2000, max(reach, back), min(reach, back), close, False)]
                position = {"side": side, "avg_cost": price, "risk_anchor_price": 0.0, "current_quantity": 1.7, "initial_quantity": 2.5,
                            "entry_atr": atr, "regime": "trending_up", "tp_model": "resting_limit"}
                for extra in ({}, {"stop_trigger_px": back}, {"prior_reach_px": float(price + sign * 1.6 * atr), "bars_from": 1}, {"coverage": "frame_truncated"}):
                    given = dict(extra)
                    used = bars[given.pop("bars_from", 0):]
                    yield "tiered_tp_atr_live", position, {"mark_price": close, "atr": atr, "resting_tp_rule": rule(used, side, sz, **given)}, {}
    for side, reaches in (("short", (98.049, 98.0490004, 98.0489996, 98.0499996)), ("long", (101.951, 101.9509996, 101.9510004, 101.9500004))):
        for reach in reaches:
            position = {"side": side, "avg_cost": 100.0, "current_quantity": 1.0, "initial_quantity": 1.0, "entry_atr": 1.3, "tp_model": "resting_limit"}
            yield "tiered_tp_atr", position, {"mark_price": 100.0, "resting_tp_rule": rule([(2000, max(reach, 100.0), min(reach, 100.0), 100.0, False)], side, 2)}, {}
    bars = [(1000, 101.0, 99.0, 100.5, True), (2000, 109.0, 99.0, 100.0, False)]
    base = {"side": "long", "avg_cost": 100.0, "current_quantity": 1.0, "initial_quantity": 1.0, "entry_atr": 2.0, "regime": "ranging", "tp_model": "resting_limit"}
    changes = ({}, {"entry_atr": 0.0}, {"regime": ""}, {"tp_model": ""}, {"side": ""}, {"current_quantity": 0.2}, {"current_quantity": 1e-12})
    for name in RESTING_CLOSES:
        for change in changes:
            for given in (rule(bars, "long", 2), rule(bars, "long", None), rule(bars, "long", 2, held=True, hold_reason="stop_unarmed"), rule([], "long", 2)):
                yield name, {**base, **change}, {"mark_price": 100.0, "atr": 1.0, "resting_tp_rule": given}, {"use_defaults": True} if "regime" in name else {}
    yield "tiered_tp_atr", base, {"mark_price": 100.0, "resting_tp_rule": rule(bars, "long", 2)}, {"tp_tiers": _tiers((1.0, 0.6), (2.0, 0.4))}


def _composer_cases(registry, frames: dict):
    built = registry.build_registry("futures", include_hidden=True)

    def get(name):
        if name not in built:
            raise ValueError(f"Unknown strategy: {name}")
        return built[name]

    def apply(name, df, params):
        entry = get(name)
        merged = strategy_composition.strip_unsupported_position_context(entry["fn"], {**entry["default_params"], **(params or {})})
        return entry["fn"](df, **merged)
    exits = ([], [{"name": "tiered_tp_atr_live", "params": {"atr_source": "entry"}}], [{"name": "rsi"}], [{"name": "rsi", "params": {"period": 7}}, {"name": "tp_at_pct", "params": {"pct": 0.001}}],
             [{"name": "avwap_stop"}, {"name": "atr_stop", "params": {"atr_mult": 0.5}}], [{"name": "tiered_tp_atr", "params": {"tp_tiers": _tiers((1.0, 0.6), (2.0, 0.4))}}], [{"name": "no_such_exit"}])
    for fid in ("mixed_1h", "flat_runs_5m", "short"):
        rows = frames[fid]
        for end in sorted({len(rows), len(rows) - 7} & set(range(2, len(rows) + 1))):
            cut, forming = f"{fid}:{end}", f"{fid}:{end - 1}"
            yield {"frame": cut, "candles": rows[:end]}
            yield {"frame": forming, "candles": rows[:end - 1]}
            for open_name, params in (("anchored_vwap", None), ("rsi", {"period": 7}), ("rsi", {"period": -1}), ("rsi", {"unknown": 5}), ("trix_momentum", {"recursion_length": 20})):
                for side in ("", "long", "short", "both"):
                    for closes, owner in [*((c, "") for c in exits), ([], "on_chain_tp"), ([], "other")]:
                        for invert, held, protection in ((False, False, False), (True, False, False), (False, False, True), (False, True, True), (False, True, False)):
                            if side == "both" and (owner or closes or held) or params and params != {"period": 7} and (side or invert):
                                continue
                            mark = rows[end - 1][4]
                            position = {"side": side, "avg_cost": mark * 0.985, "current_quantity": 1.0, "initial_quantity": 1.0,
                                        "entry_atr": mark * 0.01, "tp_model": "resting_limit"} if side in ("long", "short") else {}
                            market = {"mark_price": mark, "atr": mark * 0.012}
                            yield {"case": "compose", "strategy": open_name, "params": params, "closes": closes, "owner": owner, "side": side,
                                   "position": position, "market": market, "invert": invert, "held": held, "protection": protection,
                                   "case_frame": forming if protection else cut, "protection_frame": cut, **_composed(
                                       apply, get, rows[:end - 1] if protection else rows[:end], rows[:end], open_name, params, closes, owner, side, position, market, invert, held, protection)}


def _composed(apply, get, rows, protection_rows, open_name, params, closes, owner, side, position, market, invert, held, protection) -> dict:
    missing = []
    warn = strategy_composition.warn_avwap_stop_missing_context
    strategy_composition.warn_avwap_stop_missing_context = lambda: missing.append(True)
    try:
        evaluation = strategy_composition.evaluate_open_close(
            apply, get, None if held else frame_of(rows, {}, {}), open_name, None, [c["name"] for c in closes], side, params, position or None,
            close_evaluate=close_evaluate, market_ctx=market, close_params_by_name={c["name"]: c["params"] for c in closes if c.get("params")} or None,
            close_owner=owner or None, invert_open_signal=invert,
            **({"protection_df": frame_of(protection_rows, {}, {}), "protection_params": params} if protection else {}))
        decision = strategy_composition.finalize_decision(evaluation, side, evaluation.open_signal, invert)
    except (ValueError, TypeError, ZeroDivisionError) as exc:
        return {"error": f"{type(exc).__name__}: {exc}"}
    finally:
        strategy_composition.warn_avwap_stop_missing_context = warn
    signal = decision.pop("signal")
    for key in ("close_strategies", "close_strategy", "open_action"):
        if not decision[key]:
            del decision[key]
    return {"want": {"decision": decision, "signal": signal, "missing_line": bool(missing)}}


def exit_cases() -> None:
    fixture = json.loads((ROOT / "backtest" / "testdata" / "tp_tier_parity.json").read_text())

    def close_row(name, position, market, params) -> dict:
        return {"case": "close", "name": name, "position": position, "market": market, "params": params, "want": close_evaluate(name, position, market, params)}
    for name, param_sets in _close_params(fixture).items():
        for position in _close_positions(name):
            for market in _close_markets(name):
                for params in param_sets:
                    emit(close_row(name, position, market, params))
    for case in fixture["geometry"]:
        ladder, p = fixture["ladders"][case["ladder"]], case["position"]
        emit(close_row(ladder["name"], {"side": p["side"], "avg_cost": p["avg_cost"], "risk_anchor_price": p["risk_anchor_price"], "entry_atr": p["entry_atr"],
                                        "regime": case["want"]["regime"], "current_quantity": p["quantity"], "initial_quantity": p["initial_quantity"], "tp_model": "resting_limit"},
                       case["market"], {**ladder["params"], **case.get("params_override", {})}))
    for args in _resting_market_cases(fixture):
        emit(close_row(*args))
    for row in _composer_cases(load_registry(), candle_frames()):
        emit(row)


MODES = {"exits": exit_cases, "params": params_cases, "strategies": strategy_cases, "market": market_cases}


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else ""
    if mode not in MODES or len(sys.argv) != (3 if mode == "strategies" else 2):
        print("usage: strategy_engine_cases.py {params|market|exits|strategies NAME[,NAME...]}", file=sys.stderr)
        return 2
    if mode == "strategies":
        strategy_cases([n for n in sys.argv[2].split(",") if n])
    else:
        MODES[mode]()
    return 0


if __name__ == "__main__":
    sys.exit(main())
