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
from atr import latest_atr  # noqa: E402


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


FULL_SWEEP_FRAMES = ("mixed_1h", "small_price_15m", "flat_runs_5m")
INPUT_COLUMNS = ("timestamp", "open", "high", "low", "close", "volume")
_BASE_FRAMES: dict = {}


def frame_of(candles: list, extra: dict, timing: dict) -> pd.DataFrame:
    key = id(candles)
    if key not in _BASE_FRAMES:
        df = pd.DataFrame(candles, columns=list(INPUT_COLUMNS))
        df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms", utc=True)
        _BASE_FRAMES[key] = (candles, df.set_index("datetime"))
    df = _BASE_FRAMES[key][1].copy()
    for name, values in extra.items():
        df[name] = values
    for key, attr in (("interval_ms", closed_bar.FRAME_INTERVAL_ATTR), ("timestamp_kind", closed_bar.FRAME_TIMESTAMP_KIND_ATTR),
                      ("received_order_defect_ms", closed_bar.FRAME_RECEIVED_ORDER_DEFECTS_ATTR)):
        if key in timing:
            df.attrs[attr] = timing[key]
    return df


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
        for platforms, entry in shared_entries([(p, built[p][name]) for p in built if name in built[p]]):
            for fid, candles in frames.items():
                sweep = param_variations({**signature_defaults(registry, entry), **entry["default_params"]}) if fid in FULL_SWEEP_FRAMES else ()
                for extra in extra_columns(name, candles):
                    for overrides in [{}, *sweep]:
                        row = {"strategy": name, "platforms": platforms, "case_frame": fid, "overrides": overrides, "extra": extra}
                        df = frame_of(candles, extra, timings.get(fid, {}))
                        try:
                            params = {**entry["default_params"], **overrides}
                            registry.validate_params(name, overrides, entry["default_params"])
                            out = entry["fn"](df, **params)
                        except Exception as exc:
                            row["error"] = f"{type(exc).__name__}: {exc}"
                        else:
                            row["columns"] = {str(c): cells(out[c]) for c in out.columns
                                              if c not in INPUT_COLUMNS and c not in extra}
                        emit(row)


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


MODES = {"params": params_cases, "strategies": strategy_cases, "market": market_cases}


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else ""
    if mode not in MODES or len(sys.argv) != (3 if mode == "strategies" else 2):
        print("usage: strategy_engine_cases.py {params|market|strategies NAME[,NAME...]}", file=sys.stderr)
        return 2
    if mode == "strategies":
        strategy_cases([n for n in sys.argv[2].split(",") if n])
    else:
        MODES[mode]()
    return 0


if __name__ == "__main__":
    sys.exit(main())
