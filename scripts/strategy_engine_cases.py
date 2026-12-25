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


def series_inputs() -> dict:
    rng = np.random.default_rng(2236)
    walk = 100 + np.cumsum(rng.normal(0, 1, 260))
    gaps = walk.copy()
    gaps[rng.choice(260, 40, replace=False)] = np.nan
    gaps[:3] = np.nan
    flat = np.repeat(rng.normal(0, 5, 26), 10)
    spikes = np.where(rng.random(260) < 0.05, 1e12, 1e-3) * rng.normal(0, 1, 260)
    infinite = walk.copy()
    infinite[[20, 21, 90]] = [np.inf, -np.inf, np.inf]
    return {"walk": walk, "gaps": gaps, "flat": flat, "spikes": spikes, "infinite": infinite,
            "zeros": np.zeros(40), "all_nan": np.full(20, np.nan), "short": walk[:4], "one": walk[:1]}


def series_cases() -> None:
    sys.path.insert(0, str(ROOT / "shared_strategies" / "open"))
    import indicators_core as core

    for name, values in series_inputs().items():
        s = pd.Series(values)
        high, low = s + 1.25, s - 0.75
        results = {"diff": s.diff(), "ffill": s.ffill(), "cumsum": s.cumsum(), "clip": s.clip(-1, 1),
                   "group_cumsum": s.groupby(np.arange(len(s)) // 7).cumsum(),
                   "expanding_std": s.expanding().std(), "expanding_max": s.expanding().max(),
                   "expanding_mean": s.expanding().mean()}
        for n in (1, 2, 3, 14, 50):
            for mp in {n, 1, min(n, 5)}:
                roll = s.rolling(n, min_periods=mp)
                for op in ("mean", "sum", "std", "min", "max"):
                    results[f"roll_{op}/{n}/{mp}"] = getattr(roll, op)()
            results[f"roll_std0/{n}/{n}"] = s.rolling(n).std(ddof=0)
            results[f"roll_npmean/{n}/{n}"] = s.rolling(n).apply(np.mean, raw=True)
            results[f"roll_npstd/{n}/{n}"] = s.rolling(n).apply(np.std, raw=True)
            results[f"ewm_span/{n}/0"] = s.ewm(span=n, adjust=False).mean()
            results[f"ewm_span/{n}/{n}"] = s.ewm(span=n, adjust=False, min_periods=n).mean()
            results[f"ewm_alpha/{n}/{n}"] = s.ewm(alpha=1 / n, adjust=False, min_periods=n).mean()
            results[f"shift/{n}/0"] = s.shift(n)
            results[f"rsi/{n}/0"] = core.wilder_rsi(s, n)
            results[f"fixed_ema/{n}/{3 * n}"] = pd.Series(core.fixed_length_ema(values, n, 3 * n))
            for method in core.ATR_METHODS:
                results[f"atr_{method}/{n}/{n}"] = core.atr_sma_series(high, low, s, n, method=method)
                results[f"atr_raw_{method}/{n}/{n}"] = core.atr_sma_series(high, low, s, n, round_large=False, method=method)
        for op, out in results.items():
            emit({"input": name, "op": op, "values": cells(values.tolist()), "want": cells(out.tolist())})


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
    }


FULL_SWEEP_FRAMES = ("mixed_1h", "small_price_15m", "flat_runs_5m")
INPUT_COLUMNS = ("timestamp", "open", "high", "low", "close", "volume")


def frame_of(candles: list, extra: dict) -> pd.DataFrame:
    df = pd.DataFrame(candles, columns=list(INPUT_COLUMNS))
    df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms", utc=True)
    df = df.set_index("datetime")
    for name, values in extra.items():
        df[name] = values
    return df


def param_variations(defaults: dict):
    for name, value in sorted(defaults.items()):
        if isinstance(value, bool):
            yield {name: not value}
        elif isinstance(value, int):
            for v in sorted({value - 1, value + 1, value * 2, max(value // 2, 1), 0, -1, 0.5, 1, value + 0.5} - {value}):
                yield {name: v}
        elif isinstance(value, float):
            for v in sorted({value * 0.5, value * 1.5, value + 1.0, 0.0, -value} - {value}):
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
    for fid, candles in frames.items():
        emit({"frame": fid, "candles": candles})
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
                        df = frame_of(candles, extra)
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


MODES = {"params": params_cases, "series": series_cases, "strategies": strategy_cases}


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else ""
    if mode not in MODES or len(sys.argv) != (3 if mode == "strategies" else 2):
        print("usage: strategy_engine_cases.py {params|series|strategies NAME[,NAME...]}", file=sys.stderr)
        return 2
    if mode == "strategies":
        strategy_cases([n for n in sys.argv[2].split(",") if n])
    else:
        MODES[mode]()
    return 0


if __name__ == "__main__":
    sys.exit(main())
