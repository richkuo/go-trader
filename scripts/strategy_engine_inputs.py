"""Sealed market sections for the strategy parity cases: valid sections, then sections that a strategy must refuse or hold on."""
import copy
import hashlib
import pathlib
import random
import sys
from decimal import Decimal

ROOT = pathlib.Path(__file__).resolve().parent.parent
for folder in ("shared_strategies/open", "shared_tools"):
    sys.path.insert(0, str(ROOT / folder))

import book_inputs  # noqa: E402
import cumulative_volume_delta_divergence as cvd  # noqa: E402
import macro_event_inputs as macro  # noqa: E402
import perpetual_premium_reversion as premium  # noqa: E402
import volume_profile_inputs as profile  # noqa: E402

DAY0 = 1_767_225_600_000
MINUTE, HOUR, DAY = 60_000, 3_600_000, 86_400_000


def _hex(*parts) -> str:
    return hashlib.sha256(repr(parts).encode()).hexdigest()


def _text(value: float, digits: int) -> str:
    text = f"{value:.{digits}f}"
    return (text.rstrip("0").rstrip(".") if "." in text else text) or "0"


def _changed(section: dict, *path, value) -> dict:
    out = copy.deepcopy(section)
    at = out
    for key in path[:-1]:
        at = at[key]
    if value is KeyError:
        del at[path[-1]]
    else:
        at[path[-1]] = value
    return out


def _walk(rng, bars: int, step: int, price: float, vol: float, start: int = DAY0) -> list:
    rows = []
    for i in range(bars):
        close = price * (1 + rng.gauss(0, vol))
        high, low = max(price, close) * (1 + abs(rng.gauss(0, vol / 3))), min(price, close) * (1 - abs(rng.gauss(0, vol / 3)))
        rows.append([start + i * step, *(round(x, 4) for x in (price, high, low, close)), round(rng.lognormvariate(4, 0.6), 3)])
        price = rows[-1][4]
    return rows


def _case(candles, step, inputs, overrides=None, decision=None, kind="open") -> dict:
    return {"candles": candles, "timing": {"interval_ms": step, "timestamp_kind": kind}, "inputs": inputs, "overrides": overrides or {}, "decision": decision}


def trade_flow(rows: list, step: int, rng, lean=lambda i: 0.0) -> dict:
    """Minute trade flow for each candle. It also sets each candle volume to the sum of its minutes."""
    intervals = []
    for i, row in enumerate(rows):
        total = Decimal(0)
        for start in range(row[0], row[0] + step, MINUTE):
            quiet = rng.random() < 0.05
            share = min(max(0.5 + lean(i) + rng.gauss(0, 0.15), 0), 1)
            size = 0 if quiet else row[5] * MINUTE / step * rng.random()
            buy, sell = (Decimal(_text(size * x, 8)) for x in (share, 1 - share))
            if rng.random() < 0.05 and not quiet:
                buy += Decimal("0.00000012")
                sell = Decimal("0.0000003")
            total += buy + sell
            texts = {k: _text_decimal(v) for k, v in (("buy", buy), ("sell", sell), ("total", buy + sell))}
            intervals.append({"start_ms": start, "end_ms": start + MINUTE, "status": "complete", **texts, "trades": 0 if buy + sell == 0 else rng.randint(1, 90),
                              "finalized_ms": start + MINUTE + 5_000, "invalid_ms": None, "records_hash": _hex("flow", start)[:32]})
        row[5] = float(total)
    return {**cvd.TRADE_FLOW_CONTRACT, "kind": "trade_flow", "coin": "ETH", "available": True, "side_evidence": cvd.REQUIRED_SIDE_EVIDENCE,
            "bar_interval_ms": step, "cutoff_ms": None, "intervals": intervals}


def _text_decimal(value: Decimal) -> str:
    text = f"{value:f}"
    return text.rstrip("0").rstrip(".") if "." in text else text


def _flow_defects(flow: dict, end: int) -> list:
    k = len(flow["intervals"]) // 2
    late = copy.deepcopy(flow)
    for i, interval in enumerate(late["intervals"][30::60]):
        interval.update(status="invalid", invalid_ms=interval["end_ms"] + (10 + 37 * i % 170) * MINUTE)
    return [late, _changed(flow, "intervals", k, value=KeyError), _changed(flow, "cutoff_ms", value=end + 7_000), _changed(flow, "cutoff_ms", value=end - 1),
            _changed(flow, "cutoff_ms", value="soon"), _changed(flow, "available", value=False), _changed(flow, "units", value="quote"),
            _changed(flow, "interval_ms", value=60_000.0), _changed(flow, "side_evidence", value="unverified"), _changed(flow, "bar_interval_ms", value=MINUTE),
            _changed(flow, "intervals", value={}), _changed(flow, "intervals", k, "buy", value="1.50"), _changed(flow, "intervals", k, "trades", value=-1),
            _changed(flow, "intervals", k, "total", value="999999"), _changed(flow, "intervals", k, "status", value="open"),
            _changed(flow, "intervals", k, value=flow["intervals"][k - 1]), _changed(flow, "intervals", k, "finalized_ms", value=flow["intervals"][k]["end_ms"]), [], None]


def cvd_cases(rng) -> list:
    step = 5 * MINUTE
    out = []
    for seed in range(4):
        rows = _walk(rng, 200, step, 100.0, 0.003)
        flow = trade_flow(rows, step, rng)
        out.append(_case(rows, step, {"trade_flow_observations": flow}, {"delta_threshold": 0.01} if seed else {}))
    tight = {"left_span": 1, "right_span": 1, "min_separation": 1, "delta_confirmation": False, "setup_expiry": 96, "session_hours": 24}
    out += [_case(rows, step, {"trade_flow_observations": section}, tight) for section in (flow, _flow_defects(flow, rows[-1][0])[0])]
    out += [_case(rows, step, {"trade_flow_observations": section}) for section in _flow_defects(flow, rows[-1][0])]
    forming = _changed(flow, "cutoff_ms", value=rows[-1][0] + 1_000)
    broken = [list(r) for r in rows]
    broken[20][5] += 1.0
    broken[70][2] = broken[70][3] / 2
    del broken[130]
    still = copy.deepcopy(rows)
    for row in still[96:140]:
        row[5] = 0.0
    still_flow = trade_flow(still, step, rng)
    native = [[r[0] + step - 1, *r[1:]] for r in rows]
    out += [_case(still, step, {"trade_flow_observations": still_flow}), _case(rows[7:], step, {"trade_flow_observations": flow}),
            _case(rows, step, {"trade_flow_observations": forming}, {"delta_confirmation": False}), _case(broken, step, {"trade_flow_observations": flow}),
            _case(native, step, {"trade_flow_observations": flow}, kind="native_close_inclusive"), _case(native, step, {"trade_flow_observations": flow}, kind=None),
            _case(rows, step, {"trade_flow_observations": flow}, {"session_hours": 5}), _case(rows, step, {"trade_flow_observations": flow}, {"expected_interval_ms": MINUTE})]
    return out


def _sweep_day(rng, start: int, step: int, side: int, noise: float = 1.0) -> list:
    """One day of candles: a quiet session, then a move with a gap, a sweep of the session extreme, a displacement and a retest."""
    bars, price, path = DAY // step, 100.0, []

    def add(close, up=0.05, down=0.05):
        nonlocal price
        path.append([price, max(price, close) + up * rng.random(), min(price, close) - down * rng.random(), close])
        price = close
    for i in range(96):
        add(100 + 0.6 * (1 if i % 24 < 12 else -1) * rng.random() + noise * rng.gauss(0, 0.05))
    for _ in range(rng.randint(1, 8)):
        add(100 + noise * rng.gauss(0, 0.05))
    add(99.6 + noise * rng.gauss(0, 0.05), 0.02, 0.02)
    add(99.45 + noise * rng.gauss(0, 0.05), 0.02, 0.02)
    for _ in range(rng.randint(1, 3)):
        add(98.8 + noise * rng.gauss(0, 0.15), 0.05, 0.2)
    add(99.8 + noise * rng.gauss(0, 0.1), 0.02, 0.02)
    add(100.4 + noise * rng.gauss(0, 0.3), 0.02, 0.02)
    for _ in range(rng.randint(1, 5)):
        add(100.3 + noise * rng.gauss(0, 0.15))
    if noise and rng.random() < 0.3:
        price = 98.95
    add(99.6 + noise * rng.gauss(0, 0.2) if price > 99 else 98.95, 0.02, 0.2)
    while len(path) < bars:
        add(100 + noise * rng.gauss(0, 0.1))
    if side < 0:
        path = [[200 - o, 200 - lo, 200 - h, 200 - c] for o, h, lo, c in path]
    return [[start + i * step, *(round(x, 4) for x in row), round(rng.lognormvariate(4, 0.4), 3)] for i, row in enumerate(path)]


def absorption_cases(rng) -> list:
    step = 5 * MINUTE
    out = []
    for seed in range(12):
        side = rng.choice((1, -1))
        rows = _sweep_day(rng, DAY0, step, side, noise=float(seed < 11))
        flow = trade_flow(rows, step, rng, lambda i: 0.12 * side * (1 if seed % 4 else -1))
        hourly, price = [], 100.0
        for h in range(-48, 24):
            close = price + side * 0.05 + 0.4 * (1 if h % 8 < 4 else -1) + rng.gauss(0, 0.02)
            hourly.append([DAY0 + h * HOUR, price, max(price, close) + 0.05 * rng.random(), min(price, close) - 0.05 * rng.random(), close, 1.0])
            price = close
        htf = {"available": True, "kind": "htf_candles", "interval_ms": HOUR, "timestamp_kind": "open", "rows": hourly}
        inputs = {"trade_flow_observations": flow, "htf_candles": htf}
        loose = {"absorption_filter": False, "min_displacement_atr": 0.1}
        out += [_case(rows, step, inputs, overrides) for overrides in ({}, loose if seed % 2 else {"entry_level": 0.2, "absorption_threshold": 0.3})]
        out.append(_case(rows, step, {**inputs, "trade_flow_observations": _changed(flow, "intervals", 60, value={
            **flow["intervals"][60], "status": "invalid", "invalid_ms": DAY0 + (106 + seed) * step})}, loose))
    out += [_case(rows, step, {**inputs, "trade_flow_observations": section}) for section in _flow_defects(flow, rows[-1][0])]
    closing = [[r[0] + HOUR - 1, *r[1:]] for r in hourly]
    for section in (None, [], _changed(htf, "available", value=False), _changed(htf, "kind", value="x"), _changed(htf, "interval_ms", value=1),
                    _changed(htf, "timestamp_kind", value="x"), _changed(htf, "rows", value=None), _changed(htf, "rows", 5, 2, value=1.0),
                    _changed(htf, "rows", 5, 0, value=5), _changed(htf, "rows", 60, value=KeyError), _changed(htf, "rows", 5, value=hourly[4]),
                    _changed(htf, "rows", 5, 1, value="x"), {**htf, "timestamp_kind": "native_close_inclusive", "rows": closing}):
        out.append(_case(rows, step, {**inputs, "htf_candles": section}))
    gone, bad, other = ([list(r) for r in rows] for _ in range(3))
    del gone[104]
    bad[110][2] = 1.0
    other[50][5] += 1
    end = rows[-1][0] + step
    out += [_case(gone, step, inputs), _case(bad, step, inputs), _case(other, step, inputs, loose), _case(rows[150:], step, inputs), _case(rows, step, inputs, {"session_start_hour_utc": 20, "session_end_hour_utc": 4})]
    out += [_case(rows, step, inputs, decision=d) for d in ({}, {"cutoff_ms": end, "boundary_ms": end}, {"cutoff_ms": end, "boundary_ms": end + 1},
                                                             {"cutoff_ms": end - 1, "boundary_ms": end}, {"cutoff_ms": end + step, "boundary_ms": end})]
    for overrides in ({"sweep_window": 96}, {"session_end_hour_utc": 0}, {"expected_interval_ms": 7 * MINUTE}, {"session_end_hour_utc": 23, "expected_interval_ms": 1_800_000}):
        out.append(_case(rows, step, inputs, overrides))
    return out


def open_interest_cases(rng) -> list:
    step = 5 * MINUTE
    out = []
    for seed in range(3):
        rows = _walk(rng, 200, step, 100.0, 0.004)
        value, samples = 5_000.0, []
        for i, at in enumerate(range(DAY0 - HOUR, rows[-1][0] + step, MINUTE)):
            value *= 1 + rng.gauss(0.0004, 0.001)
            samples.append({"recv_ms": at - rng.randint(0, 20_000), "value": round(value, 4), "session": 1 + (seed == 2 and i > 500), "seq": i})
        obs = {"kind": "open_interest", "available": True, "source": "ws", "units": "base", "time_basis": "receipt", "cadence_ms": MINUTE,
               "bar_interval_ms": step, "bar_endpoint_offset_ms": step, "cutoff_ms": None, "samples": samples, "gaps": []}
        out += [_case(rows, step, {"open_interest_observations": obs}, o) for o in ({}, {"oi_change_threshold": 0.0, "price_lookback": 8}, {"price_lookback": 5, "oi_lookback": 12})]
    end = rows[-1][0]
    gaps = [{"start_ms": DAY0 + 8 * HOUR, "end_ms": DAY0 + 9 * HOUR, "detected_ms": None, "reason": "dröp \"x\""}, {"start_ms": end - HOUR, "end_ms": None, "detected_ms": end}]
    thin = {**obs, "samples": [s for i, s in enumerate(samples) if not 300 < i < 420 or i % 9 == 0]}
    sections = [None, [], {}, {"available": False, "reason": "it's off"}, _changed(obs, "kind", value=None), _changed(obs, "units", value="usd"),
                _changed(obs, "time_basis", value="x"), _changed(obs, "source", value=""), _changed(obs, "cadence_ms", value=1.5), _changed(obs, "cadence_ms", value="60000"),
                _changed(obs, "bar_interval_ms", value=0), _changed(obs, "bar_interval_ms", value=step + 1), _changed(obs, "bar_endpoint_offset_ms", value=step + 1),
                _changed(obs, "cutoff_ms", value="x"), _changed(obs, "cutoff_ms", value=end), _changed(obs, "cutoff_ms", value=end + 2_000),
                _changed(obs, "samples", value=None), _changed(obs, "samples", 5, value=1), _changed(obs, "samples", 5, "seq", value=None),
                _changed(obs, "samples", 5, "recv_ms", value=1), _changed(obs, "samples", 5, "seq", value=4), _changed(obs, "samples", 5, "seq", value=2_000),
                _changed(obs, "samples", 700, "value", value=-1.0), _changed(obs, "samples", 700, "value", value="x"), {**obs, "gaps": gaps}, {**obs, "gaps": [5]},
                {**obs, "gaps": [{"start_ms": 5, "end_ms": 4}]}, thin, {**obs, "samples": []}]
    out += [_case(rows, step, {"open_interest_observations": s}, {"price_lookback": 5, "oi_change_threshold": 0.0, "min_coverage": c, "max_gap_ms": g})
            for s in sections for c, g in ((0.95, 300_000), (0.1, 120_000))]
    odd = {**obs, "samples": [{**s, "value": -1.0 if i % 400 < 200 else "inf"} if i % 100 > 50 else s for i, s in enumerate(samples)]}
    loose = {"price_lookback": 5, "oi_change_threshold": 0.0}
    out += [_case(rows, step, {"open_interest_observations": x}, {**loose, **o}) for x, o in (
        (odd, {}), (thin, {"max_observation_age_ms": 600_000, "max_gap_ms": 600_000}), (thin, {"max_observation_age_ms": 400_000, "max_gap_ms": 400_000, "min_coverage": 0.05}))]
    broken = [list(r) for r in rows]
    broken[60][2] = 1.0
    broken[90][0] = broken[89][0]
    del broken[120]
    return [*out, _case(broken, step, {"open_interest_observations": obs}, {"price_lookback": 5})]


def _artifact(rng, coin: str, start: int, rows: list, digits: int = 2) -> dict:
    sizes: dict = {}
    for row in rows:
        for _ in range(6):
            sizes[_text(rng.uniform(row[3], row[2]), digits)] = _text(rng.lognormvariate(1, 1) + 0.00000001, 8)
    prices = sorted(sizes.items(), key=lambda item: Decimal(item[0]))
    art = {"session_start_ms": start, "session_end_ms": start + DAY, "trades": len(prices) * 3, "volume": _text_decimal(sum(Decimal(s) for _, s in prices)),
           "trades_hash": _hex("trades", start), "first_event_ms": start + 5, "last_event_ms": start + DAY - 5, "complete_minutes": 1440,
           "available_ms": start + DAY + 5_000, "prices": [list(p) for p in prices]}
    return {**art, "sha256": profile.artifact_sha256(coin, art)}


def profile_cases(rng) -> list:
    step = 15 * MINUTE
    rows = _walk(rng, 288, step, 100.0, 0.004)
    sessions = [{"session_start_ms": start, "status": "available", "reason_code": "", "reason": "", "invalid_ms": None,
                 "artifact": _artifact(rng, "ETH", start, rows[k * 96:(k + 1) * 96])} for k, start in enumerate((DAY0 - DAY, DAY0, DAY0 + DAY))]
    obs = {**profile.CONTRACT, "kind": profile.KIND, "coin": "ETH", "available": True, "bar_interval_ms": step, "cutoff_ms": None, "sessions": sessions}

    def resealed(k: int, **changes) -> dict:
        art = {**sessions[k]["artifact"], **changes}
        return _changed(obs, "sessions", k, "artifact", value={**art, "sha256": profile.artifact_sha256("ETH", art)})
    dated = _changed(obs, "sessions", 1, value={**sessions[1], "status": "invalidated", "reason_code": "late", "reason": "a trade came late", "invalid_ms": DAY0 + DAY + 9 * HOUR})
    pending = _changed(obs, "sessions", 1, value={**sessions[1], "status": "pending", "reason_code": "wait", "reason": "not sealed", "artifact": None})
    art = sessions[0]["artifact"]
    sections = [obs, dated, pending, _changed(pending, "sessions", 1, "status", value="unavailable"), _changed(obs, "sessions", 1, value=KeyError), [], {},
                {"available": False, "reason": "no profile"}, _changed(obs, "kind", value="x"), _changed(obs, "units", value="usd"), _changed(obs, "max_entries", value=5),
                _changed(obs, "interval_ms", value=5), _changed(obs, "coin", value=""), _changed(obs, "source", value="x"), _changed(obs, "source", value=profile.PROXY_SOURCE),
                _changed(obs, "cutoff_ms", value=0), _changed(obs, "bar_interval_ms", value=5), _changed(obs, "sessions", value=5), _changed(obs, "cutoff_ms", value=DAY0),
                _changed(obs, "sessions", 0, "extra", value=5), _changed(obs, "sessions", 0, "session_start_ms", value=5), _changed(obs, "sessions", 1, value=sessions[0]),
                _changed(obs, "sessions", 0, "status", value="x"), _changed(obs, "sessions", 0, "reason", value="x" * 241), _changed(obs, "sessions", 0, "invalid_ms", value=5),
                _changed(dated, "sessions", 1, "invalid_ms", value=5), _changed(obs, "sessions", 0, "artifact", value=None), _changed(pending, "sessions", 1, "reason_code", value=""),
                _changed(obs, "sessions", 0, "artifact", "sha256", value="0" * 64), _changed(obs, "sessions", 0, "artifact", "sha256", value="x"),
                _changed(obs, "sessions", 0, "artifact", "x", value="x"), resealed(0, trades="5"), resealed(0, session_end_ms=5), resealed(0, complete_minutes=5),
                resealed(0, available_ms=5), resealed(0, first_event_ms=5), resealed(0, trades_hash="x"), resealed(0, prices=art["prices"][:1]), resealed(0, trades=5),
                resealed(0, volume="5.0"), resealed(0, volume="0"), resealed(0, volume="5"), resealed(0, volume="1234567890123"), resealed(0, prices=art["prices"][::-1]),
                resealed(0, prices=[["1.10", "5"], *art["prices"]]), resealed(0, prices=[["1", "0"], *art["prices"]]), resealed(0, available_ms=DAY0 + 5 * HOUR),
                _changed(obs, "sessions", 0, "artifact", "prices", 0, value=["1"]), resealed(0, prices=[["1", "0.123456789"], *art["prices"]])]
    out = [_case(rows if i < 5 else rows[90:110], step, {"volume_profile_observations": s}) for i, s in enumerate((*sections, None))]
    out += [_case(rows, step, {"volume_profile_observations": obs}, o) for o in ({"session_bounds": True}, {"profile_bins": 7, "value_area_fraction": 0.3},
                                                                               {"profile_bins": 512, "value_area_fraction": 0.99}, {"expected_interval_ms": 600_000})]
    for bars, late in ((97, 1), (97, 5_000), (150, 900_001), (150, -1), (110, 2_000_000)):
        cutoff = rows[bars - 1][0] + (step if late > 0 else 0) + late
        sealed = {**obs, "cutoff_ms": cutoff, "sessions": [s for s in sessions if s["session_start_ms"] in profile.sealed_sessions(cutoff)]}
        for decision in (None, {}, {"cutoff_ms": cutoff, "boundary_ms": cutoff}):
            out.append(_case(rows[:bars], step, {"volume_profile_observations": sealed}, decision=decision))
    whole = resealed(0, prices=[["99", "1"], ["101", "1"]], volume="2")
    jumps = [list(r) for r in rows[:96]]
    for i, row in enumerate(jumps):
        prices = [rng.choice((99.0, 101.0)) + rng.choice((-0.5, 0.0, 0.0, 0.5)) for _ in range(2)]
        jumps[i] = [row[0], prices[0], max(prices), min(prices), prices[1], 1.0]
    out += [_case(jumps, step, {"volume_profile_observations": section}, {"session_bounds": True}) for section in (whole, resealed(0, available_ms=DAY0 + 5 * HOUR))]
    broken = [list(r) for r in rows]
    broken[60][2] = 1.0
    del broken[120]
    return [*out, _case(broken, step, {"volume_profile_observations": obs}), _case(rows, step, {"volume_profile_observations": obs}, decision={}),
            _case(rows, step, {"volume_profile_observations": {}}, decision={})]


def premium_cases(rng) -> list:
    out = []
    for step in (MINUTE, 5 * MINUTE):
        rows = _walk(rng, 200, step, 2_000.0, 0.0008)
        samples, level = [], 0.0
        for i, t in enumerate(range(DAY0 - HOUR, rows[-1][0] + step + 1, MINUTE)):
            level = level * 0.6 + rng.gauss(0, 0.0004)
            oracle = 2_000 + rng.gauss(0, 3)
            mid = oracle * (1 + level)
            samples.append({"t": t, "status": "sampled", "reason": "", "finalized_ms": t + 5_000, "invalid_ms": None,
                            "quote": {"bid": _text(mid - 0.05, 2), "ask": _text(mid + 0.06, 2), "bid_sz": "1.5", "ask_sz": "2", "bid_n": 3, "ask_n": 4,
                                      "event_ms": t - 1_200, "recv_ms": t - 1_000, "session": 7, "seq": i},
                            "context": {"oracle": _text(oracle, 3), "mark": _text(mid, 1), "mid": None, "recv_ms": t - 500, "session": 7, "seq": i}})
        obs = {**premium.PREMIUM_CONTRACT, "kind": "perp_premium", "coin": "ETH", "available": True, "bar_interval_ms": step, "cutoff_ms": None, "samples": samples}
        out += [_case(rows, step, {"premium_observations": obs}, {"expected_interval_ms": step, **o})
                for o in ({}, {"entry_z": 1.2, "lookback_samples": 20}, {"entry_z": 1.0, "turn_span": 2}, {"variance_floor": 1e-6}, {"max_mark_dislocation": 1e-6})]
    rows, step, k = rows[:80], 5 * MINUTE, 200
    obs = {**obs, "samples": samples[:470]}
    quote, context = samples[k]["quote"], samples[k]["context"]
    changes = [("status", "missing"), ("status", "x"), ("invalid_ms", samples[k]["t"] + 5 * MINUTE), ("invalid_ms", "x"), ("finalized_ms", 5), ("t", 5), ("quote", None),
               ("quote", 5), *(("quote", {**quote, f: v}) for f, v in (("bid", "9999"), ("bid", "1.0"), ("bid_sz", "0"), ("seq", None), ("recv_ms", samples[k]["t"] + 1),
                                                                       ("event_ms", samples[k]["t"] - 6_000), ("session", 8), ("ask", "2100"), ("event_ms", samples[k]["t"] + 4_500))),
               *(("context", {**context, f: v}) for f, v in (("oracle", "x"), ("mark", "1.0"), ("mid", "0"), ("mid", "5"), ("oracle_event_ms", 5), ("recv_ms", samples[k]["t"] - 5_500),
                                                             ("recv_ms", samples[k]["t"] - 4_500), ("oracle", "1500"), ("mark", "1900")))]
    end = rows[-1][0]
    sections = [None, [], {}, _changed(obs, "kind", value="x"), _changed(obs, "sample_ms", value=5), _changed(obs, "cutoff_ms", value="x"), _changed(obs, "cutoff_ms", value=end),
                _changed(obs, "cutoff_ms", value=end + step - 1), _changed(obs, "cutoff_ms", value=end - 1), _changed(obs, "samples", value=None), _changed(obs, "samples", k, value=5),
                _changed(obs, "samples", k, value=KeyError), _changed(obs, "bar_interval_ms", value=MINUTE), *(_changed(obs, "samples", k, f, value=v) for f, v in changes)]
    out += [_case(rows, step, {"premium_observations": s}, {"expected_interval_ms": step, "entry_z": 1.0}) for s in sections]
    broken = [list(r) for r in rows]
    broken[30][2] = 1.0
    broken[50][0] += 5
    out.append(_case(broken, step, {"premium_observations": obs}, {"expected_interval_ms": step, "entry_z": 1.0}))
    return [*out, *(_case(rows, step, {"premium_observations": obs}, o) for o in ({"expected_interval_ms": 90_000}, {"max_oracle_source_age_ms": 5}, {"lookback_samples": 10, "turn_span": 10}))]


def book_cases(rng) -> list:
    rows = _walk(rng, 40, HOUR, 100.0, 0.004)

    def section(seed: int, run: int) -> dict:
        rng.seed(seed)
        cutoff, count = DAY0 + 40 * HOUR, 40
        observations = []
        side = rng.choice((1, -1))
        for i in range(count):
            recv = cutoff - (count - 1 - i) * 333 - 250
            lean = side if i >= count - run else rng.choice((0, 0, side, -side))
            mid = 100 + rng.gauss(0, 0.02)
            levels = [[[_text(mid + way * (0.01 + 0.01 * j), 4), _text(rng.uniform(300, 500) * (2.5 if lean * way < 0 else 1), 3), rng.randint(1, 9)] for j in range(6)] for way in (-1, 1)]
            observations.append({"seq": 2 * i + 2, "event_ms": recv - 40, "recv_ms": recv, "session": 1, "identity": _hex(seed, i), "bid_depth": 6, "ask_depth": 6,
                                 "bids": levels[0], "asks": levels[1]})
        markers = [{"seq": 1, "at_ms": observations[0]["recv_ms"], "reason": "epoch_start", "session": 1, "detail": ""},
                   {"seq": 31, "at_ms": observations[14]["recv_ms"] + 5, "reason": "silence", "session": 1}]
        return {**book_inputs.CONTRACT, "kind": "l2_book", "coin": "ETH", "available": True, "cutoff_ms": cutoff, "window_ms": 60_000, "depth": 6, "capacity": 256,
                "retained_from_ms": cutoff - 60_000, "prefix_complete": True, "owner_instance": "x", "observations": observations, "markers": markers}
    sections = [section(seed, run) for run in (1, 2, 3, 4, 5, 9) for seed in range(6)]
    obs = section(3, 3)
    first = obs["observations"][3]
    changes = [("identity", "x"), ("identity", obs["observations"][2]["identity"]), ("seq", 1), ("seq", 8.0), ("event_ms", first["recv_ms"] - 6_000), ("event_ms", first["recv_ms"] + 251),
               ("recv_ms", 5), ("bid_depth", 5), ("bids", []), ("bids", 5), ("bids", first["asks"]), ("asks", first["asks"][::-1]), ("bids", [["1", "1"]]), ("bids", [["1.0", "1", 1]]),
               ("bids", [["1", "1", 0]]), ("bids", first["bids"][:3]), ("asks", [["0.5", "9", 1]])]
    sections += [_changed(obs, "observations", 3, f, value=v) for f, v in changes]
    sections += [_changed(obs, f, value=v) for f, v in (("available", False), ("kind", "x"), ("coin", None), ("coin", ""), ("time_semantics", "x"), ("max_lag_ms", 1), ("cutoff_ms", None),
                                                        ("window_ms", 0), ("depth", 5), ("capacity", 3), ("retained_from_ms", obs["cutoff_ms"]), ("prefix_complete", False),
                                                        ("prefix_complete", 1), ("observations", None), ("observations", []), ("cutoff_ms", obs["cutoff_ms"] + 1), ("cutoff_ms", obs["cutoff_ms"] + 1_000),
                                                        ("cutoff_ms", obs["cutoff_ms"] + 5_000))]
    sections += [_changed(obs, "markers", 1, f, value=v) for f, v in (("reason", "x"), ("seq", 1), ("at_ms", 5), ("detail", 5), ("at_ms", obs["cutoff_ms"]))]
    sections += [None, [], {}, _changed(obs, "markers", value=[])]
    out = [_case(rows, HOUR, {"l2_book_observations": s}) for s in sections]
    return out + [_case(rows, HOUR, {"l2_book_observations": s}, o) for s in sections[:8] + sections[12:20]
                  for o in ({"depth_levels": 1, "confirmation_observations": 2, "entry_threshold": 0.2}, {"max_spread_bps": 1.5}, {"min_combined_depth_usd": 400_000.0}, {"depth_levels": 7},
                            {"max_snapshot_age_ms": 250})]


def _quote(event: int, bid: float, width: float, delay: int = 100) -> dict:
    rec = {"event_ms": event, "recv_ms": event + delay, "bid": _text(bid, 4), "ask": _text(bid + width, 4), "source_id": "q"}
    return {**rec, "record_sha256": macro.record_hash(rec, macro.QUOTE_HASH_FIELDS)}


def _event(name: str, local: str, revision=1, status="scheduled", known=DAY0 - 30 * DAY, zone="America/New_York", kind=macro.EVENT_TYPE_FOMC) -> dict:
    return macro.build_calendar_record({"event_id": name, "event_type": kind, "revision": revision, "status": status, "scheduled_local": local, "source_timezone": zone,
                                        "known_ms": known, "publication_evidence": "page", "source_id": "s"})


def macro_cases(rng) -> list:
    rows = _walk(rng, 420, HOUR, 100.0, 0.006)
    events = [_event("a", "2026-01-03T14:00:00"), _event("b", "2026-01-05T09:30:00"), _event("b", "2026-01-05T09:30:00", revision=2, known=DAY0 + 4 * DAY + 18 * HOUR),
              _event("k", "2026-01-07T14:00:00", status="postponed"), _event("c", "2026-01-06T14:00:00"),
              _event("c", "2026-01-06T15:00:00", revision=2, known=DAY0 + 5 * DAY + 20 * HOUR), _event("d", "2026-01-08T14:00:00"),
              _event("d", "2026-01-08T14:00:00", revision=2, status="cancelled", known=DAY0 + 5 * DAY), _event("e", "2026-01-10T14:00:00", known=DAY0 + 9 * DAY + 21 * HOUR),
              _event("f", "2026-01-12T14:00:00"), _event("f", "2026-01-12T16:00:00", known=DAY0 + 9 * DAY), _event("g", "2026-01-14T14:00:00"), _event("h", "2026-01-14T16:00:00"),
              _event("i", "2026-01-16T14:00:00"), _event("j", "2026-01-17T14:00:00", kind=macro.EVENT_TYPE_CONTROL)]
    events.sort(key=macro.calendar_sort_key)
    coverage = [{"event_type": macro.EVENT_TYPE_FOMC, "start_ms": DAY0, "end_ms": DAY0 + 16 * DAY + 5 * HOUR}, {"event_type": macro.EVENT_TYPE_CONTROL, "start_ms": DAY0, "end_ms": DAY0 + 30 * DAY}]
    calendar = {"kind": "macro_calendar", "available": True, "reason": "", "calendar_sha256": _hex("calendar"), "schema": macro.CALENDAR_SCHEMA, "artifact_kind": "fixture",
                "event_types": list(macro.EVENT_TYPES), "coverage": coverage, "cutoff_ms": None, "records": events}
    quotes = []
    for i, row in enumerate(rows):
        close = row[0] + HOUR
        quotes += [_quote(close - 9_000, row[4], 0.02), _quote(close - 4_000, row[4], 0.09 if i % 5 == 0 else 0.03), _quote(close - 50, row[4], 0.02)]
        if i % 7 == 0:
            quotes.append(_quote(close - 4_000, row[4] + 1, 0.02))
    quotes.sort(key=macro.quote_sort_key)
    spread = {"kind": "macro_quotes", "available": True, "reason": "", "quote_sha256": _hex("quotes"), "schema": macro.QUOTE_SCHEMA, "artifact_kind": "fixture", "venue": "hyperliquid",
              "namespace": "perps", "coin": "ETH", "cutoff_ms": None, "window_ms": None, "records": quotes}

    def case(events=calendar, spreads=spread, overrides=None, decision=None, candles=rows):
        return _case(candles, HOUR, {"event_records": events, "spread_records": spreads}, overrides, decision)
    ungated = {"spread_gate": False}
    out = [case(overrides=o) for o in ({}, ungated, {**ungated, "cooldown_bars": 96}, {**ungated, "event_type": macro.EVENT_TYPE_CONTROL}, {**ungated, "confirm_bars": 2, "range_bars": 2},
                                       {**ungated, "calendar_path": "x", "calendar_sha256": calendar["calendar_sha256"]}, {**ungated, "calendar_path": "x", "calendar_sha256": "0" * 64},
                                       {"quote_path": "x", "quote_sha256": "0" * 64}, {"quote_path": "x"}, {"quote_path": "x", "quote_sha256": "X" * 64}, {"confirm_bars": 6, "post_window_bars": 5},
                                       {"expected_interval_ms": 900_000, "max_quote_age_ms": 900_001}, {"cooldown_bars": 96, "range_bars": 48, "post_window_bars": 48}, {"max_quote_age_ms": 5_000}, {"max_quote_age_ms": 1_000})]

    def record(**changes) -> dict:
        raw = {**events[0], **changes}
        return _changed(calendar, "records", 0, value={**raw, "record_sha256": macro.record_hash(raw, macro.CALENDAR_HASH_FIELDS)})
    calendars = [None, [], {}, {"kind": "macro_calendar", "available": False}, _changed(calendar, "schema", value="x"), _changed(calendar, "artifact_kind", value="x"),
                 _changed(calendar, "artifact_kind", value="official"), _changed(calendar, "calendar_sha256", value="x"), _changed(calendar, "cutoff_ms", value=0),
                 _changed(calendar, "cutoff_ms", value=DAY0), _changed(calendar, "event_types", value=5), _changed(calendar, "coverage", value=5), _changed(calendar, "coverage", 0, "end_ms", value=5),
                 _changed(calendar, "coverage", 0, "event_type", value="x"), _changed(calendar, "records", value=5), _changed(calendar, "extra", value=5), _changed(calendar, "records", 0, value=5),
                 _changed(calendar, "records", 0, "revision", value=3), _changed(calendar, "records", 0, value=events[1]), record(event_id="é"), record(revision=0), record(status="x"),
                 record(scheduled_local="2026-01-03 14:00:00"), record(scheduled_utc_ms=5), record(source_timezone="No/Zone"), record(source_timezone=""), record(known_ms=None),
                 record(known_ms=5.5), record(publication_evidence=""), record(publication_evidence="é"), record(event_type="x"), record(event_id="b", revision=9),
                 record(scheduled_local="2026-03-08T02:30:00", scheduled_utc_ms=1_772_955_000_000), record(scheduled_local="2026-11-01T01:30:00", scheduled_utc_ms=1_793_511_000_000)]
    out += [case(events=c, overrides=ungated, candles=rows[:80]) for c in calendars]

    def quote(k=3, **changes) -> dict:
        raw = {**quotes[k], **changes}
        return _changed(spread, "records", k, value={**raw, "record_sha256": macro.record_hash(raw, macro.QUOTE_HASH_FIELDS)})
    end = quotes[-1]["recv_ms"]
    out += [case(spreads=s, candles=rows[:80]) for s in (None, [], {}, {"kind": "macro_quotes", "available": False}, _changed(spread, "schema", value="x"), _changed(spread, "venue", value="x"),
                                      _changed(spread, "quote_sha256", value=5), _changed(spread, "cutoff_ms", value="x"), _changed(spread, "cutoff_ms", value=DAY0), _changed(spread, "window_ms", value=0),
                                      {**spread, "cutoff_ms": end, "window_ms": 5}, {**spread, "cutoff_ms": end, "window_ms": 40 * DAY}, _changed(spread, "records", value=5), _changed(spread, "x", value=5),
                                      _changed(spread, "records", 3, value=5), _changed(spread, "records", 3, "bid", value="1"), _changed(spread, "records", 3, value=quotes[2]), quote(recv_ms=5),
                                      quote(bid="1.0"), quote(bid="0"), quote(bid="999"), quote(bid="1.1234567890123"), quote(event_ms=5.0))]
    last = rows[-1][0] + HOUR
    for cutoff in (last, last - 1, last + HOUR, last - HOUR - 1, last + 5):
        out += [case(overrides={**ungated, "event_type": macro.EVENT_TYPE_CONTROL}, decision={"cutoff_ms": cutoff, "boundary_ms": cutoff}),
                case(events={**calendar, "cutoff_ms": cutoff}, overrides=ungated, decision={}), case(events={**calendar, "cutoff_ms": cutoff}, overrides=ungated)]
    for bars in (63, 64, 65):
        cutoff = rows[bars - 1][0] + 5
        out.append(case(candles=rows[:bars], overrides=ungated, decision={"cutoff_ms": cutoff, "boundary_ms": cutoff}))
    broken = [list(r) for r in rows]
    broken[64][2] = 1.0
    broken[320][0] = broken[319][0]
    broken[381][2] = 1.0
    del broken[135]
    return [*out, case(decision={}), *(case(candles=broken, overrides={**ungated, "confirm_bars": n, "event_type": kind}) for n in (1, 3) for kind in macro.EVENT_TYPES)]


def lead_lag_cases(rng) -> list:
    out = []
    small = {"training_bars": 48, "min_edge_bps": 0.0, "cost_bps": 5.0}
    for seed in range(3):
        bars, moves = 420, []
        for _ in range(bars):
            moves.append(rng.gauss(0, 0.004) * (4 if rng.random() < 0.06 else 1))
        leader, price, btc, rows = [], 50.0, 60_000.0, []
        for i in range(bars):
            btc *= 1 + moves[i]
            leader.append(round(btc, 1))
            nxt = price * (1 + rng.gauss(0, 0.002) + sum(0.35 * moves[i - k] for k in (1, 2) if i >= k))
            rows.append([DAY0 + i * HOUR, *(round(x, 6) for x in (price, max(price, nxt) * 1.001, min(price, nxt) * 0.999, nxt)), 5.0])
            price = nxt
        ctx = {"kind": "bitcoin_lead_lag_inputs/v1", "available": True, "basis": "historical_closed", "leader": "BTC", "follower": "ETH",
               "leader_open_ms": [r[0] for r in rows], "leader_close": leader}
        out += [_case(rows, HOUR, {"leader_context": ctx}, o) for o in ({}, small, {**small, "lag_bars": 2, "horizon_bars": 3}, {**small, "signal_mode": "follower_momentum"},
                                                                       {**small, "signal_mode": "btc_trend_filter", "impulse_z": 1.0}, {"training_bars": 49}, {"signal_mode": "x"})]
    end = rows[-1][0] + HOUR
    sealed = {**ctx, "basis": "sealed_closed", "cutoff_ms": end + 5_000, "boundary_ms": end, "sealed_at_ms": end + 6_000, "leader_last_recv_at_ms": end + 4_000, "follower_last_recv_at_ms": end + 4_000}
    k = 200
    sections = [None, [], {}, {"kind": ctx["kind"], "available": False}, {"kind": ctx["kind"], "available": False, "hold_reason": "bar_gap", "detail": "it's gone"},
                {"kind": ctx["kind"], "available": False, "hold_reason": "follower_is_leader", "detail": "x"}, _changed(ctx, "leader", value="ETH"), _changed(ctx, "follower", value="BTC"),
                _changed(ctx, "follower", value=None), _changed(ctx, "leader_close", value=5), _changed(ctx, "leader_open_ms", k, value=5), _changed(ctx, "leader_open_ms", k, value=None),
                _changed(ctx, "leader_close", k, value=0.0), _changed(ctx, "leader_close", k, value="x"), sealed, _changed(sealed, "cutoff_ms", value=None),
                _changed(sealed, "boundary_ms", value=end + 1), _changed(sealed, "boundary_ms", value=None), _changed(sealed, "cutoff_ms", value=end - 1), _changed(sealed, "cutoff_ms", value=end + HOUR),
                _changed(sealed, "sealed_at_ms", value=None), _changed(sealed, "leader_last_recv_at_ms", value=None), _changed(sealed, "follower_last_recv_at_ms", value=end + 7_000),
                _changed(sealed, "follower_last_recv_at_ms", value=end - HOUR)]
    out += [_case(rows, HOUR, {"leader_context": s}, small) for s in sections]
    for bars in range(60, 420, 9):
        end = rows[bars - 1][0] + HOUR
        out.append(_case(rows[:bars], HOUR, {"leader_context": {**sealed, "cutoff_ms": end + 5, "boundary_ms": end, "sealed_at_ms": end + 6, "leader_last_recv_at_ms": end,
                                                                "follower_last_recv_at_ms": end}}, small))
    broken = [list(r) for r in rows]
    broken[60][4] = 0.0
    broken[140][0] = broken[139][0]
    broken[260][0] += 5
    del broken[330]
    return [*out, _case(broken, HOUR, {"leader_context": ctx}, small)]


def funding_cases(rng) -> list:
    rows = _walk(rng, 420, HOUR, 100.0, 0.004)
    rate, records = 0.0, []
    for i in range(-2, 420):
        rate = rate * 0.9 + rng.gauss(0, 0.00002) + (0.0001 * rng.choice((1, -1)) if rng.random() < 0.05 else 0)
        records.append({"time": DAY0 + i * HOUR + 35, "rate": rate})
    small = {"funding_window": 40, "z_entry": 1.2}
    return [*(_case(rows, HOUR, {"funding_records": r}, small) for r in (records, records[100:], records[::3], [], None)), _case(rows, HOUR, {"funding_records": records}),
            _case(rows, HOUR, {"funding_records": records}, {**small, "allow_short": False})]


SEALED = {
    "funding_skew": funding_cases, "open_interest_breakout": open_interest_cases, "cumulative_volume_delta_divergence": cvd_cases, "sweep_absorption_ifvg": absorption_cases,
    "volume_profile_reclaim": profile_cases, "perpetual_premium_reversion": premium_cases, "order_book_imbalance": book_cases, "macro_event_breakout": macro_cases,
    "bitcoin_lead_lag": lead_lag_cases,
}


def sealed_cases(name: str, seed: int = 0) -> list:
    make = SEALED.get(name)
    return make(random.Random(f"{name} {seed}")) if make else []
