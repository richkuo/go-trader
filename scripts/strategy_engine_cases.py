#!/usr/bin/env python3
import importlib.util
import inspect
import json
import math
import pathlib
import re
import sys

import numpy as np
import pandas as pd

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "shared_tools"))

import closed_bar  # noqa: E402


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


def cells(values) -> list:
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


def frame_of(candles: list, extra: dict, timing: dict) -> pd.DataFrame:
    df = pd.DataFrame(candles, columns=list(INPUT_COLUMNS))
    df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms", utc=True)
    df = df.set_index("datetime")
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


def strategy_cases(names: list) -> None:
    registry = load_registry()
    frames = candle_frames()
    timings = frame_timings(frames)
    for fid, candles in frames.items():
        emit({"frame": fid, "candles": candles, "timing": timings.get(fid, {})})
    for platform in registry.VALID_PLATFORMS:
        built = registry.build_registry(platform, include_hidden=True)
        for name in names:
            entry = built.get(name)
            if entry is None:
                continue
            for fid, candles in frames.items():
                sweep = param_variations({**signature_defaults(registry, entry), **entry["default_params"]}) if fid in FULL_SWEEP_FRAMES else ()
                for extra in extra_columns(name, candles):
                    for overrides in [{}, *sweep]:
                        row = {"strategy": name, "platform": platform, "case_frame": fid, "overrides": overrides, "extra": extra}
                        df = frame_of(candles, extra, timings.get(fid, {}))
                        try:
                            params = {**entry["default_params"], **overrides}
                            registry.validate_params(name, overrides, entry["default_params"])
                            out = entry["fn"](df, **params)
                        except Exception as exc:
                            row["error"] = f"{type(exc).__name__}: {exc}"
                        else:
                            row["columns"] = {str(c): cells(out[c].tolist()) for c in out.columns
                                              if c not in INPUT_COLUMNS and c not in extra}
                        emit(row)


MODES = {"params": params_cases, "strategies": strategy_cases}


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else ""
    if mode not in MODES or len(sys.argv) != (3 if mode == "strategies" else 2):
        print("usage: strategy_engine_cases.py {params|strategies NAME[,NAME...]}", file=sys.stderr)
        return 2
    if mode == "strategies":
        strategy_cases([n for n in sys.argv[2].split(",") if n])
    else:
        MODES[mode]()
    return 0


if __name__ == "__main__":
    sys.exit(main())
