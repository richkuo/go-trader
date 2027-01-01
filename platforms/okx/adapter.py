
import json
import os
import re
import sys
import time
import urllib.error
import urllib.request
from decimal import Decimal
from typing import Optional, Tuple

OKX_OFFLINE_FIXTURE_KEY = "offline-fixture"

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', 'shared_tools'))

import ccxt
import egress_policy
import option_data


def _bill_float(value) -> float:
    try:
        return float(value)
    except (TypeError, ValueError):
        return 0.0


def _okx_usdt_cash_balance(info):
    try:
        details = ((info or {}).get("data") or [{}])[0].get("details") or []
    except (AttributeError, IndexError, TypeError):
        return None
    for d in details:
        try:
            if str(d.get("ccy") or "").upper() == "USDT":
                return float(d.get("cashBal"))
        except (TypeError, ValueError):
            return None
    return None


def _normalize_okx_bill(entry: dict) -> dict:
    info = entry.get("info") or {}
    ts = info.get("ts")
    if ts in (None, ""):
        ts = entry.get("timestamp")
    return {
        "bill_id": str(info.get("billId") or entry.get("id") or ""),
        "ts_ms": int(_bill_float(ts)),
        "ccy": str(info.get("ccy") or ""),
        "type": str(info.get("type") or ""),
        "sub_type": str(info.get("subType") or ""),
        "bal_chg": _bill_float(info.get("balChg")),
        "pnl": _bill_float(info.get("pnl")),
        "fee": _bill_float(info.get("fee")),
        "inst_id": str(info.get("instId") or ""),
        "trade_id": str(info.get("tradeId") or ""),
    }


class OKXCloseOrdersError(RuntimeError):
    def __init__(self, message, orders):
        super().__init__(message)
        self.orders = list(orders)


def _okx_offline_fixture_url(api_key: str) -> str:
    url = os.environ.get("OKX_OFFLINE_FIXTURE", "").strip()
    if not url:
        return ""
    if api_key != OKX_OFFLINE_FIXTURE_KEY:
        raise RuntimeError("OKX_OFFLINE_FIXTURE is set but OKX_API_KEY is not offline-fixture; refusing to call OKX")
    return url


class OKXExchangeAdapter:

    def __init__(self, public_only: bool = False):
        self._public_only = bool(public_only)
        api_key = "" if self._public_only else os.environ.get("OKX_API_KEY", "")
        api_secret = "" if self._public_only else os.environ.get("OKX_API_SECRET", "")
        passphrase = "" if self._public_only else os.environ.get("OKX_PASSPHRASE", "")
        self._offline_url = _okx_offline_fixture_url(os.environ.get("OKX_API_KEY", ""))
        sandbox = os.environ.get("OKX_SANDBOX", "") == "1"

        config = {
            "enableRateLimit": True,
        }
        if sandbox:
            config["sandbox"] = True

        self._is_live = bool(api_key and api_secret and passphrase)
        if self._is_live:
            config["apiKey"] = api_key
            config["secret"] = api_secret
            config["password"] = passphrase

        self._exchange = egress_policy.pin_ccxt(ccxt.okx(config))
        self._markets_loaded = False

    @property
    def is_live(self) -> bool:
        return self._is_live

    @property
    def mode(self) -> str:
        return "live" if self.is_live else "paper"

    @property
    def name(self) -> str:
        return "okx"


    PUBLIC_INSTRUMENT_FIELDS = ("instId", "instType", "instFamily", "ctValCcy", "settleCcy", "ctVal", "ctType", "tickSz", "lotSz", "minSz", "lever", "state")

    def public_instrument_rules(self, inst_id: str) -> dict:
        if not self._public_only:
            raise RuntimeError("public instrument rules need the public-only reader")
        resp = self._exchange.publicGetPublicInstruments({"instType": "SWAP", "instId": inst_id})
        if not isinstance(resp, dict) or str(resp.get("code")) != "0":
            msg = resp.get("msg") if isinstance(resp, dict) else resp
            raise RuntimeError(f"OKX public instruments refused {inst_id}: {msg!r}")
        data = resp.get("data")
        if not isinstance(data, list) or len(data) != 1 or not isinstance(data[0], dict):
            raise RuntimeError(f"OKX public instruments returned {len(data) if isinstance(data, list) else 'no'} records for {inst_id}")
        record = data[0]
        out = {}
        for field in self.PUBLIC_INSTRUMENT_FIELDS:
            value = record.get(field)
            if not isinstance(value, str):
                raise RuntimeError(f"OKX instrument {inst_id} field {field} is not a string: {value!r}")
            out[field] = value
        if out["instId"] != inst_id:
            raise RuntimeError(f"OKX public instruments returned {out['instId']} for {inst_id}")
        return out

    def public_host(self) -> str:
        rest = ((self._exchange.urls or {}).get("api") or {}).get("rest")
        if not isinstance(rest, str):
            raise RuntimeError("OKX public REST host is unknown")
        return rest.replace("{hostname}", str(getattr(self._exchange, "hostname", "")))

    def public_order_book(self, inst_id: str, depth: int) -> dict:
        if not self._public_only:
            raise RuntimeError("public depth reads need the public-only reader")
        if isinstance(depth, bool) or not isinstance(depth, int) or not 1 <= depth <= 20:
            raise RuntimeError(f"OKX book depth {depth!r} is outside [1, 20]")
        request = {"instId": inst_id, "sz": str(depth)}
        resp = self._exchange.publicGetMarketBooks(dict(request))
        if not isinstance(resp, dict) or str(resp.get("code")) != "0" or not isinstance(resp.get("code"), str):
            msg = resp.get("msg") if isinstance(resp, dict) else resp
            raise RuntimeError(f"OKX public books refused {inst_id}: {msg!r}")
        msg = resp.get("msg", "")
        if not isinstance(msg, str):
            raise RuntimeError("OKX public books msg is not text")
        data = resp.get("data")
        if not isinstance(data, list) or len(data) != 1 or not isinstance(data[0], dict):
            raise RuntimeError(f"OKX public books returned {len(data) if isinstance(data, list) else 'no'} books for {inst_id}")
        book = data[0]
        out = {}
        for name in ("asks", "bids"):
            side = book.get(name)
            if not isinstance(side, list):
                raise RuntimeError(f"OKX public books {name} is not a list")
            levels = []
            for level in side:
                if not isinstance(level, list) or len(level) != 4 or not all(isinstance(x, str) for x in level):
                    raise RuntimeError(f"OKX public books level {level!r} is not four text fields")
                levels.append(list(level))
            out[name] = levels
        ts = book.get("ts")
        if not isinstance(ts, str):
            raise RuntimeError("OKX public books ts is not text")
        out["ts"] = ts
        return {"request": request, "response": {"code": "0", "data": [out], "msg": msg}}

    def _load_markets(self):
        if not self._markets_loaded:
            self._exchange.load_markets()
            self._markets_loaded = True

    def get_spot_price(self, symbol: str) -> float:
        for suffix in ("/USDT", "/USD", "/USDC"):
            try:
                ticker = self._exchange.fetch_ticker(symbol + suffix)
                price = ticker.get("last") or 0
                if price and price > 0:
                    return float(price)
            except Exception:
                continue
        return 0.0

    def get_perp_price(self, symbol: str) -> float:
        try:
            ticker = self._exchange.fetch_ticker(f"{symbol}/USDT:USDT")
            price = ticker.get("last") or 0
            if price and price > 0:
                return float(price)
        except Exception:
            pass
        return 0.0

    def get_ohlcv(self, symbol: str, interval: str = "1h", limit: int = 200) -> list:
        pair = f"{symbol}/USDT"
        try:
            candles = self._exchange.fetch_ohlcv(pair, interval, limit=limit)
            return candles
        except Exception:
            return []

    OHLCV_TIMESTAMP_KIND = "open"

    def fetch_candles(self, symbol: str, interval: str, limit: int, inst_type: str = "spot") -> list:
        pair = f"{symbol}/USDT:USDT" if inst_type == "swap" else f"{symbol}/USDT"
        candles = self._exchange.fetch_ohlcv(pair, interval, limit=limit)
        return [list(c) for c in (candles or [])]

    def get_ohlcv_closes(self, symbol: str, interval: str = "1h", limit: int = 200) -> list:
        candles = self.get_ohlcv(symbol, interval, limit)
        return [c[4] for c in candles] if candles else []

    def get_perp_ohlcv(self, symbol: str, interval: str = "1h", limit: int = 200) -> list:
        pair = f"{symbol}/USDT:USDT"
        try:
            candles = self._exchange.fetch_ohlcv(pair, interval, limit=limit)
            return candles
        except Exception:
            return []

    def get_funding_rate(self, symbol: str) -> float:
        try:
            pair = f"{symbol}/USDT:USDT"
            data = self._exchange.fetch_funding_rate(pair)
            return float(data.get("fundingRate", 0) or 0)
        except Exception:
            return 0.0

    PUBLIC_BARS = {"1m": "1m", "3m": "3m", "5m": "5m", "15m": "15m", "30m": "30m", "1h": "1H", "2h": "2H", "4h": "4H", "6h": "6H", "12h": "12H", "1d": "1D"}
    PUBLIC_BAR_MS = {"1m": 60_000, "3m": 180_000, "5m": 300_000, "15m": 900_000, "30m": 1_800_000, "1h": 3_600_000, "2h": 7_200_000,
                     "4h": 14_400_000, "6h": 21_600_000, "12h": 43_200_000, "1d": 86_400_000}

    def public_candles(self, inst_id: str, interval: str, limit: int) -> dict:
        if not self._public_only:
            raise RuntimeError("public candle reads need the public-only reader")
        bar = self.PUBLIC_BARS.get(interval)
        if bar is None:
            raise RuntimeError(f"OKX candle interval {interval!r} is not supported")
        if isinstance(limit, bool) or not isinstance(limit, int) or not 1 <= limit <= 300:
            raise RuntimeError(f"OKX candle limit {limit!r} is outside [1, 300]")
        ivl = self.PUBLIC_BAR_MS[interval]
        resp = self._exchange.publicGetMarketCandles({"instId": inst_id, "bar": bar, "limit": str(limit)})
        if not isinstance(resp, dict) or resp.get("code") != "0" or not isinstance(resp.get("data"), list):
            msg = resp.get("msg") if isinstance(resp, dict) else resp
            raise RuntimeError(f"OKX public candles refused {inst_id}: {msg!r}")
        closed, forming = [], []
        for row in resp["data"]:
            if not isinstance(row, list) or len(row) < 9 or not all(isinstance(v, str) for v in row[:9]):
                raise RuntimeError(f"OKX candle row {row!r} is not a list of text fields")
            if not row[0].isdigit() or int(row[0]) % ivl != 0 or row[8] not in ("0", "1"):
                raise RuntimeError(f"OKX candle row {row!r} has no aligned open time or confirm flag")
            vals = [float(v) for v in row[1:6]]
            if row[8] == "1":
                closed.append([int(row[0])] + vals)
            else:
                forming = [int(row[0]), vals[0]]
        closed.sort(key=lambda r: r[0])
        for a, b in zip(closed, closed[1:]):
            if b[0] <= a[0]:
                raise RuntimeError("OKX closed candles repeat an open time")
        return {"bars": closed, "forming": forming}

    def public_mark_price_at(self, inst_id: str, at_ms: int):
        if not self._public_only:
            raise RuntimeError("public mark reads need the public-only reader")
        if isinstance(at_ms, bool) or not isinstance(at_ms, int) or at_ms < 1:
            raise RuntimeError(f"OKX mark time {at_ms!r} must be a positive integer")
        resp = self._exchange.publicGetMarketHistoryMarkPriceCandles({"instId": inst_id, "bar": "1m", "after": str(at_ms + 1), "limit": "1"})
        if not isinstance(resp, dict) or resp.get("code") != "0" or not isinstance(resp.get("data"), list):
            msg = resp.get("msg") if isinstance(resp, dict) else resp
            raise RuntimeError(f"OKX mark price candles refused {inst_id}: {msg!r}")
        for row in resp["data"]:
            if isinstance(row, list) and len(row) >= 2 and isinstance(row[0], str) and row[0].isdigit() and int(row[0]) == at_ms and isinstance(row[1], str):
                if not self.FUNDING_DECIMAL.match(row[1]) or float(row[1]) <= 0:
                    raise RuntimeError(f"OKX mark price {row[1]!r} at {at_ms} is not a positive decimal")
                return row[1]
        return None

    def get_funding_history(self, symbol: str, days: int = 7) -> list:
        try:
            pair = f"{symbol}/USDT:USDT"
            since = int((time.time() - days * 86400) * 1000)
            records = self._exchange.fetch_funding_rate_history(pair, since=since)
            return [
                {"rate": float(r.get("fundingRate", 0) or 0), "time": int(r.get("timestamp", 0))}
                for r in records
            ]
        except Exception:
            return []

    def get_review_funding(self, symbol: str, days: int) -> tuple:
        import funding_evidence

        now_ms = int(time.time() * 1000)
        pair = f"{symbol}/USDT:USDT"
        return funding_evidence.review_funding(
            days, now_ms, lambda: self._exchange.fetch_funding_rate(pair)["fundingRate"],
            lambda start_ms: self._exchange.fetch_funding_rate_history(pair, since=start_ms),
            "fundingRate", "timestamp")

    FUNDING_PAGE_MAX = 400
    FUNDING_REQUESTS_MAX = 64
    FUNDING_INST = re.compile(r"^[A-Z0-9]+-USDT-SWAP$")
    FUNDING_DECIMAL = re.compile(r"^-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]{1,4})?$")

    @classmethod
    def funding_inst_id(cls, symbol: str) -> str:
        if not isinstance(symbol, str) or not symbol.strip() or symbol != symbol.strip():
            raise ValueError(f"OKX funding symbol {symbol!r} must be a trimmed coin or a <COIN>-USDT-SWAP instrument")
        inst = symbol if symbol.endswith("-USDT-SWAP") else f"{symbol.upper()}-USDT-SWAP"
        if not cls.FUNDING_INST.match(inst):
            raise ValueError(f"OKX funding instrument {inst!r} is not a <COIN>-USDT-SWAP perpetual")
        return inst

    def get_funding_history_range(self, symbol: str, start_ms: int, end_ms: int, page_limit: int = 100,
                                  max_requests: int = 16, deadline_ms: int = 30000) -> dict:
        for name, value in (("start_ms", start_ms), ("end_ms", end_ms), ("page_limit", page_limit),
                            ("max_requests", max_requests), ("deadline_ms", deadline_ms)):
            if isinstance(value, bool) or not isinstance(value, int):
                raise ValueError(f"OKX funding range {name} must be an integer, got {value!r}")
        if start_ms < 0 or start_ms >= end_ms:
            raise ValueError(f"OKX funding range ({start_ms}, {end_ms}] is empty or negative")
        if not 1 <= page_limit <= self.FUNDING_PAGE_MAX:
            raise ValueError(f"OKX funding page_limit {page_limit} is outside [1, {self.FUNDING_PAGE_MAX}]")
        if not 1 <= max_requests <= self.FUNDING_REQUESTS_MAX:
            raise ValueError(f"OKX funding max_requests {max_requests} is outside [1, {self.FUNDING_REQUESTS_MAX}]")
        if deadline_ms <= 0:
            raise ValueError("OKX funding deadline_ms must be above zero")
        inst = self.funding_inst_id(symbol)
        stop_at = time.monotonic() + deadline_ms / 1000.0
        events = {}
        cursor = end_ms + 1
        requests = 0
        reached_start = False
        stop_reason = ""
        error = ""
        while True:
            if requests >= max_requests:
                stop_reason = "request_limit"
                break
            if time.monotonic() >= stop_at:
                stop_reason = "deadline"
                break
            requests += 1
            try:
                resp = self._exchange.publicGetPublicFundingRateHistory({"instId": inst, "after": str(cursor), "limit": str(page_limit)})
            except ccxt.NetworkError as exc:
                stop_reason, error = "transport_error", f"{type(exc).__name__}: {exc}"
                break
            except Exception as exc:
                stop_reason, error = "venue_error", f"{type(exc).__name__}: {exc}"
                break
            if not isinstance(resp, dict) or not isinstance(resp.get("code"), str) or resp.get("code") != "0":
                msg = resp.get("msg") if isinstance(resp, dict) else resp
                stop_reason, error = "venue_error", f"OKX funding history refused {inst}: {msg!r}"
                break
            data = resp.get("data")
            if not isinstance(data, list):
                stop_reason, error = "malformed_response", "OKX funding history data is not a list"
                break
            if len(data) > page_limit:
                stop_reason, error = "truncation", f"OKX funding history returned {len(data)} rows for a page limit of {page_limit}"
                break
            if not data:
                stop_reason = "history_exhausted"
                break
            page_min = None
            bad = ""
            for row in data:
                if not isinstance(row, dict):
                    bad = "a funding history row is not an object"
                    break
                if row.get("instId") != inst:
                    bad = f"a funding history row is for {row.get('instId')!r}, not {inst}"
                    break
                ft, rate = row.get("fundingTime"), row.get("realizedRate")
                if not isinstance(ft, str) or not ft.isdigit() or not isinstance(rate, str) or not self.FUNDING_DECIMAL.match(rate):
                    bad = f"a funding history row has fundingTime {ft!r} and realizedRate {rate!r}"
                    break
                t = int(ft)
                if t >= cursor:
                    bad = f"funding time {t} is not earlier than the cursor {cursor}; the cursor made no progress"
                    break
                if t in events and events[t]["realized_rate"] != rate:
                    bad = f"funding time {t} carries conflicting realized rates {events[t]['realized_rate']!r} and {rate!r}"
                    break
                if start_ms < t <= end_ms:
                    events[t] = {"event_ms": t, "inst_id": inst, "realized_rate": rate,
                                 "funding_rate": row.get("fundingRate") if isinstance(row.get("fundingRate"), str) else "",
                                 "method": row.get("method") if isinstance(row.get("method"), str) else "",
                                 "formula_type": row.get("formulaType") if isinstance(row.get("formulaType"), str) else ""}
                if t <= start_ms:
                    reached_start = True
                page_min = t if page_min is None else min(page_min, t)
            if bad:
                stop_reason, error = "malformed_response", bad
                break
            if reached_start:
                break
            if len(data) < page_limit:
                stop_reason = "history_exhausted"
                break
            cursor = page_min
        ordered = [] if error else [events[t] for t in sorted(events)]
        proven, gaps = [], []
        if error:
            gaps.append({"from_ms": start_ms, "through_ms": end_ms, "reason": stop_reason})
        elif not ordered:
            gaps.append({"from_ms": start_ms, "through_ms": end_ms, "reason": "after_last_record" if reached_start else stop_reason})
        else:
            newest = ordered[-1]["event_ms"]
            lower = start_ms if reached_start else ordered[0]["event_ms"] - 1
            proven.append({"from_ms": lower, "through_ms": newest})
            if lower > start_ms:
                gaps.append({"from_ms": start_ms, "through_ms": lower, "reason": stop_reason})
            if newest < end_ms:
                gaps.append({"from_ms": newest, "through_ms": end_ms, "reason": "after_last_record"})
        return {
            "provider": "okx",
            "inst_id": inst,
            "rate_field": "realizedRate",
            "requested": {"from_ms": start_ms, "through_ms": end_ms},
            "events": ordered,
            "proven": proven,
            "gaps": gaps,
            "complete": bool(proven) and not gaps,
            "requests": requests,
            "stop_reason": stop_reason,
            "error": error,
        }

    def fetch_open_positions(self) -> list:
        if not self._is_live:
            raise RuntimeError(
                "fetch_open_positions requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        return self._exchange.fetch_positions() or []

    def fetch_swap_positions_raw(self) -> list:
        if not self._is_live:
            raise RuntimeError(
                "fetch_swap_positions_raw requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        resp = self._exchange.privateGetAccountPositions({"instType": "SWAP"})
        if not isinstance(resp, dict) or str(resp.get("code")) != "0":
            raise RuntimeError(f"OKX positions query failed: {resp!r}")
        if "data" not in resp or not isinstance(resp.get("data"), list):
            raise RuntimeError(f"OKX positions query returned no position list: {resp!r}")
        return resp["data"]

    @staticmethod
    def order_pair(symbol: str, inst_type: str = "spot") -> str:
        if inst_type == "swap":
            return f"{symbol}/USDT:USDT"
        return f"{symbol}/USDT"

    def market_open(self, symbol: str, is_buy: bool, size: float, inst_type: str = "spot",
                    client_order_id: str | None = None, reduce_only: bool = False,
                    exp_time_ms: int | None = None) -> dict:
        if not self._is_live:
            raise RuntimeError(
                "market_open requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        side = "buy" if is_buy else "sell"
        pair = self.order_pair(symbol, inst_type)
        if inst_type == "swap":
            params = {"tdMode": "cross"}
            if reduce_only:
                params["reduceOnly"] = True
        else:
            params = {"tdMode": "cash"}
        if client_order_id:
            params["clOrdId"] = client_order_id
        if not exp_time_ms:
            return self._exchange.create_market_order(pair, side, size, params=params)
        self._load_markets()
        saved = self._exchange.headers
        self._exchange.headers = {**(saved or {}), "expTime": str(int(exp_time_ms))}
        try:
            return self._exchange.create_market_order(pair, side, size, params=params)
        finally:
            self._exchange.headers = saved

    def fetch_order_by_client_id(self, symbol: str, inst_type: str, client_order_id: str) -> dict:
        if not self._is_live:
            raise RuntimeError(
                "fetch_order_by_client_id requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        return self._exchange.fetch_order(None, self.order_pair(symbol, inst_type), params={"clOrdId": client_order_id})

    def fetch_fills_page(self, inst_type: str, begin_ms: int, end_ms: int, limit: int, after: str = "", history: bool = False) -> list:
        if not self._is_live:
            raise RuntimeError(
                "fetch_fills_page requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        params = {
            "instType": "SPOT" if inst_type == "spot" else "SWAP",
            "begin": str(int(begin_ms)),
            "end": str(int(end_ms)),
            "limit": str(int(limit)),
        }
        if after:
            params["after"] = str(after)
        if history:
            resp = self._exchange.privateGetTradeFillsHistory(params)
        else:
            resp = self._exchange.privateGetTradeFills(params)
        if not isinstance(resp, dict) or str(resp.get("code")) != "0":
            raise RuntimeError(f"OKX fills query failed: {resp!r}")
        data = resp.get("data")
        if not isinstance(data, list):
            raise RuntimeError(f"OKX fills query returned no list: {resp!r}")
        return data

    def fetch_order_trades(self, symbol: str, inst_type: str, order_id: str) -> list:
        if not self._is_live:
            raise RuntimeError(
                "fetch_order_trades requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        return self._exchange.fetch_order_trades(order_id, self.order_pair(symbol, inst_type))

    def market_close(self, symbol: str, sz: float | None = None) -> dict:
        orders = self.market_close_orders(symbol, sz)
        return orders[0] if orders else {}

    def market_close_orders(self, symbol: str, sz: float | None = None) -> list:
        if not self._is_live:
            raise RuntimeError(
                "market_close requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        pair = f"{symbol}/USDT:USDT"
        positions = self._exchange.fetch_positions([pair])
        results = []
        for pos in positions:
            contracts = float(pos.get("contracts", 0) or 0)
            if contracts > 0:
                pos_side = pos.get("side", "")
                close_side = "sell" if pos_side == "long" else "buy"
                close_sz = contracts
                if sz is not None:
                    if sz <= 0:
                        continue
                    close_sz = min(float(sz), contracts)
                    if close_sz <= 0:
                        continue
                try:
                    results.append(self._exchange.create_market_order(
                        pair, close_side, close_sz,
                        params={"tdMode": "cross", "reduceOnly": True}
                    ))
                except Exception as e:
                    if not results:
                        raise
                    raise OKXCloseOrdersError(f"close order {len(results) + 1} failed after {len(results)} close orders were sent: {e}", results) from e
        return results

    def get_account_balance(self) -> float:
        if not self._is_live:
            raise RuntimeError(
                "get_account_balance requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        bal = self._exchange.fetch_balance()
        total = bal.get("total") or {}
        try:
            return float(total.get("USDT") or 0.0)
        except (TypeError, ValueError):
            return 0.0

    def get_account_equity_and_upnl(self) -> Tuple[float, float]:
        if not self._is_live:
            raise RuntimeError(
                "get_account_equity_and_upnl requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        bal = self._exchange.fetch_balance()
        total = bal.get("total") or {}
        try:
            eq = float(total.get("USDT") or 0.0)
        except (TypeError, ValueError):
            eq = 0.0
        cash_bal = _okx_usdt_cash_balance(bal.get("info"))
        upnl = (eq - cash_bal) if cash_bal is not None else 0.0
        return eq, upnl

    def get_account_bills(self, since_ms: int = 0, page_limit: int = 100,
                          max_bills: int = 10000) -> Tuple[list, bool]:
        if not self._is_live:
            raise RuntimeError(
                "get_account_bills requires live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)"
            )
        collected = {}
        cursor = int(since_ms or 0)
        capped = False
        for _ in range(max(1, max_bills // max(1, page_limit)) + 2):
            page = self._exchange.fetch_ledger(code=None, since=cursor, limit=page_limit) or []
            if not page:
                break
            before = len(collected)
            for entry in page:
                bill = _normalize_okx_bill(entry)
                key = bill["bill_id"] or f"{bill['type']}:{bill['ts_ms']}:{bill['trade_id']}"
                collected[key] = bill
            added = len(collected) - before
            if len(collected) >= max_bills:
                capped = True
                break
            if len(page) < page_limit:
                break
            page_last_ts = max((int(e.get("timestamp") or 0) for e in page), default=cursor)
            if page_last_ts <= cursor and added == 0:
                capped = True
                break
            cursor = page_last_ts
        else:
            capped = True
        bills = sorted(collected.values(), key=lambda b: b["ts_ms"])
        if len(bills) > max_bills:
            bills = bills[:max_bills]
        return bills, capped


    def get_vol_metrics(self, underlying: str) -> Tuple[float, float]:
        try:
            ohlcv = self._exchange.fetch_ohlcv(underlying + "/USDT", "1d", limit=90)
        except Exception as e:
            raise option_data.unavailable("volatility unavailable: daily history read failed", e) from e
        return option_data.realized_vol_metrics(option_data.daily_closes(ohlcv), 365)

    def get_real_expiry(self, underlying: str, target_dte: int) -> Tuple[str, int]:
        self._load_markets()
        from datetime import datetime, timezone
        now = datetime.now(timezone.utc)

        expiries = set()
        for market in self._exchange.markets.values():
            if (market.get("type") == "option"
                    and market.get("base", "").upper() == underlying.upper()
                    and market.get("active", True)):
                exp = market.get("expiry")
                if exp:
                    expiries.add(int(exp))

        if not expiries:
            from datetime import timedelta
            syn = now + timedelta(days=target_dte)
            return syn.strftime("%Y-%m-%d"), target_dte

        best_exp = None
        best_diff = float("inf")
        best_dte = 0
        for exp_ts in expiries:
            exp_dt = datetime.fromtimestamp(exp_ts / 1000, tz=timezone.utc)
            dte = (exp_dt - now).days
            if dte < 0:
                continue
            diff = abs(dte - target_dte)
            if diff < best_diff:
                best_diff = diff
                best_exp = exp_dt
                best_dte = dte

        if best_exp is None:
            from datetime import timedelta
            syn = now + timedelta(days=target_dte)
            return syn.strftime("%Y-%m-%d"), target_dte

        return best_exp.strftime("%Y-%m-%d"), best_dte

    def get_real_strike(self, underlying: str, expiry: str,
                        option_type: str, target_strike: float) -> float:
        self._load_markets()
        from datetime import datetime, timezone

        exp_dt = datetime.strptime(expiry, "%Y-%m-%d").replace(tzinfo=timezone.utc)
        exp_start = int(exp_dt.timestamp() * 1000)
        exp_end = exp_start + 86400 * 1000

        strikes = []
        for market in self._exchange.markets.values():
            if (market.get("type") == "option"
                    and market.get("base", "").upper() == underlying.upper()
                    and market.get("optionType") == option_type
                    and market.get("active", True)):
                mkt_exp = market.get("expiry")
                if mkt_exp and exp_start <= int(mkt_exp) < exp_end:
                    strike = market.get("strike")
                    if strike:
                        strikes.append(float(strike))

        if not strikes:
            if underlying.upper() == "BTC":
                return round(target_strike / 1000) * 1000
            elif underlying.upper() == "ETH":
                return round(target_strike / 100) * 100
            return round(target_strike / 50) * 50

        return min(strikes, key=lambda s: abs(s - target_strike))

    def get_premium_and_greeks(self, underlying: str, option_type: str,
                                strike: float, expiry: str, dte: float,
                                spot: float, vol: Optional[float] = None) -> Tuple[float, float, dict]:
        from datetime import datetime, timezone
        try:
            self._load_markets()
        except Exception as e:
            raise option_data.unavailable("option quote unavailable: okx markets read failed", e) from e
        exp_dt = datetime.strptime(expiry, "%Y-%m-%d").replace(tzinfo=timezone.utc)
        exp_start = int(exp_dt.timestamp() * 1000)
        exp_end = exp_start + 86400 * 1000

        matched = False
        last_error = None
        for sym, market in (self._exchange.markets or {}).items():
            if (market.get("type") == "option"
                    and market.get("base", "").upper() == underlying.upper()
                    and market.get("optionType") == option_type
                    and float(market.get("strike") or 0) == strike
                    and market.get("active", True)):
                mkt_exp = market.get("expiry")
                if mkt_exp and exp_start <= int(mkt_exp) < exp_end:
                    matched = True
                    try:
                        ticker = self._exchange.fetch_ticker(sym)
                    except Exception as e:
                        print(f"[okx] option ticker read failed for {sym}: {e}", file=sys.stderr)
                        last_error = e
                        continue
                    mark = ticker.get("last") or ticker.get("close") or 0
                    if not option_data.is_finite_positive(mark):
                        continue
                    premium_usd = float(mark) * spot
                    premium_pct = float(mark)
                    greeks = {
                        "delta": ticker.get("info", {}).get("delta", 0),
                        "gamma": ticker.get("info", {}).get("gamma", 0),
                        "theta": ticker.get("info", {}).get("theta", 0),
                        "vega": ticker.get("info", {}).get("vega", 0),
                    }
                    greeks = {k: float(v or 0) for k, v in greeks.items()}
                    return premium_pct, premium_usd, greeks
        if last_error is not None:
            raise option_data.unavailable("option quote unavailable: okx ticker read failed", last_error) from last_error
        if not matched:
            raise option_data.OptionDataUnavailable("option quote unavailable: no listed okx option matches")
        raise option_data.OptionDataUnavailable("option quote unavailable: okx mark is not positive")

    def _exchange_call(self, name: str, params: dict):
        if self._offline_url:
            return self._offline_call(name, params)
        fn = getattr(self._exchange, name, None)
        if fn is None:
            raise RuntimeError(f"OKX client has no {name}")
        return fn(params or {})

    def _offline_call(self, name: str, params: dict):
        body = json.dumps({"method": name, "params": params or {}}).encode()
        req = urllib.request.Request(self._offline_url, data=body, headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                payload = json.loads(resp.read().decode())
        except urllib.error.HTTPError as exc:
            raise RuntimeError(f"OKX offline fixture {name} failed: HTTP {exc.code}") from exc
        if not isinstance(payload, dict):
            raise RuntimeError(f"OKX offline fixture {name} returned {payload!r}")
        return payload

    @staticmethod
    def _okx_data(resp, what: str) -> list:
        if not isinstance(resp, dict) or str(resp.get("code")) != "0":
            raise RuntimeError(f"OKX {what} refused: {resp!r}")
        data = resp.get("data")
        if not isinstance(data, list):
            raise RuntimeError(f"OKX {what} returned no data list")
        return data

    def _require_live_stop(self):
        if not self._is_live:
            raise RuntimeError("OKX stop commands require live mode (set OKX_API_KEY, OKX_API_SECRET, OKX_PASSPHRASE)")

    def stop_preflight(self, inst_id: str, planned_contracts: str = "") -> dict:
        self._require_live_stop()
        cfg = self._okx_data(self._exchange_call("privateGetAccountConfig", {}), "account config")
        if len(cfg) != 1 or not isinstance(cfg[0], dict):
            raise RuntimeError("OKX account config did not return one record")
        pos_mode = str(cfg[0].get("posMode") or "")
        positions = self._okx_data(self._exchange_call("privateGetAccountPositions", {"instType": "SWAP"}), "positions")
        own, others, liq, liq_known, pos_contracts, pos_side, cross = _read_stop_position(positions, inst_id)
        orders = self._okx_data(self._exchange_call("privateGetTradeOrdersPending", {"instType": "SWAP", "instId": inst_id}), "open orders")
        algos = self._okx_data(self._exchange_call("privateGetTradeOrdersAlgoPending", {"instType": "SWAP", "instId": inst_id, "ordType": "conditional"}), "open algos")
        public = self.public_stop_reference(inst_id, planned_contracts or pos_contracts or "0", round_entry=bool(planned_contracts))
        balance = self._okx_data(self._exchange_call("privateGetAccountBalance", {}), "balance")
        equity = _usdt_equity(balance)
        fee = self._taker_fee(inst_id)
        flat = own is None
        return {
            **public,
            "pos_mode": pos_mode if cfg[0].get("acctLv") in ("2", "3") else "unsupported_account_mode",
            "flat": flat,
            "cross": cross if not flat else True,
            "open_orders": len(orders),
            "open_algos": len(algos),
            "other_positions": others,
            "equity": equity,
            "fee": fee,
            "liq_px": liq,
            "liq_known": liq_known,
            "pos_contracts": pos_contracts,
            "pos_side": pos_side,
        }

    def public_stop_reference(self, inst_id: str, planned_contracts: str, round_entry: bool = False) -> dict:
        inst = self._okx_data(self._exchange_call("publicGetPublicInstruments", {"instType": "SWAP", "instId": inst_id}), "instruments")
        if len(inst) != 1 or not isinstance(inst[0], dict) or inst[0].get("instId") != inst_id:
            raise RuntimeError(f"OKX instruments did not return {inst_id}")
        row = inst[0]
        for field in ("tickSz", "lotSz", "minSz", "ctVal", "state"):
            if not isinstance(row.get(field), str) or row.get(field) == "":
                raise RuntimeError(f"OKX instrument {inst_id} field {field} is missing")
        if row["state"] != "live":
            raise RuntimeError(f"OKX instrument {inst_id} state is {row['state']}")
        ticker = self._okx_data(self._exchange_call("publicGetPublicMarkPrice", {"instType": "SWAP", "instId": inst_id}), "mark price")
        if len(ticker) != 1 or not isinstance(ticker[0], dict) or ticker[0].get("instId") != inst_id:
            raise RuntimeError(f"OKX ticker did not return {inst_id}")
        mark = ticker[0].get("markPx")
        if not isinstance(mark, str) or mark == "":
            raise RuntimeError(f"OKX ticker {inst_id} has no markPx")
        family = row.get("instFamily")
        if not isinstance(family, str) or family == "":
            raise RuntimeError(f"OKX instrument {inst_id} has no instFamily")
        tiers = self._okx_data(self._exchange_call("publicGetPublicPositionTiers", {"instType": "SWAP", "tdMode": "cross", "instFamily": family}), "position tiers")
        contracts = planned_contracts or row["minSz"]
        if round_entry:
            from decimal import ROUND_FLOOR
            qty, lot, minimum = (Decimal(value) for value in (contracts, row["lotSz"], row["minSz"]))
            if not all(item.is_finite() and item > 0 for item in (qty, lot, minimum)):
                raise RuntimeError("OKX stop size parameters must be finite and positive")
            qty = (qty / lot).to_integral_value(rounding=ROUND_FLOOR) * lot
            if qty < minimum:
                raise RuntimeError("OKX stop size is below the instrument minimum")
            contracts = format(qty, "f")
        mmr = _tier_mmr(tiers, contracts)
        return {"mark": mark, "tick": row["tickSz"], "lot": row["lotSz"], "min_sz": row["minSz"], "ct_val": row["ctVal"],
                "mmr": mmr, "contracts": contracts}

    def _taker_fee(self, inst_id: str) -> str:
        rows = self._okx_data(self._exchange_call("privateGetAccountTradeFee", {"instType": "SWAP", "instFamily": inst_id.removesuffix("-SWAP")}), "trade fee")
        if len(rows) != 1 or not isinstance(rows[0], dict) or not isinstance(rows[0].get("taker"), str):
            raise RuntimeError("OKX trade fee did not return a taker rate")
        taker = Decimal(rows[0]["taker"])
        if not taker.is_finite():
            raise RuntimeError("OKX taker fee is not finite")
        fee = -taker if taker < 0 else Decimal("0")
        return format(fee, "f")

    def stop_place(self, inst_id: str, position_side: str, contracts: str, trigger: str, algo_client_id: str) -> dict:
        self._require_live_stop()
        if position_side not in ("long", "short"):
            raise RuntimeError("OKX stop side must be long or short")
        body = {
            "instId": inst_id,
            "tdMode": "cross",
            "side": "sell" if position_side == "long" else "buy",
            "posSide": "net",
            "ordType": "conditional",
            "sz": str(contracts),
            "algoClOrdId": algo_client_id,
            "slTriggerPx": str(trigger),
            "slOrdPx": "-1",
            "slTriggerPxType": "mark",
            "reduceOnly": True,
            "cxlOnClosePos": True,
        }
        rows = self._okx_data(self._exchange_call("privatePostTradeOrderAlgo", body), "place stop")
        if len(rows) != 1 or not isinstance(rows[0], dict):
            raise RuntimeError(f"OKX place stop returned {rows!r}")
        row = rows[0]
        if str(row.get("sCode")) != "0" or not isinstance(row.get("algoId"), str) or row.get("algoId") == "":
            raise RuntimeError(f"OKX place stop was not accepted: {row!r}")
        if row.get("algoClOrdId") not in ("", None, algo_client_id):
            raise RuntimeError(f"OKX place stop returned algoClOrdId {row.get('algoClOrdId')!r}")
        return {"algo_id": row["algoId"], "algo_client_id": algo_client_id, "trigger_px": str(trigger), "sz": str(contracts)}

    def stop_read(self, inst_id: str, algo_client_id: str) -> dict:
        self._require_live_stop()
        try:
            reply = self._exchange_call("privateGetTradeOrderAlgo", {"algoClOrdId": algo_client_id})
        except ccxt.OrderNotFound:
            return {"algo_state": "absent"}
        if isinstance(reply, dict) and str(reply.get("code")) == "51603":
            return {"algo_state": "absent"}
        rows = self._okx_data(reply, "read stop")
        if len(rows) != 1:
            raise RuntimeError(f"OKX returned {len(rows)} stops for {algo_client_id}")
        row = rows[0]
        if not isinstance(row, dict) or row.get("instId") != inst_id or row.get("algoClOrdId") != algo_client_id:
            raise RuntimeError("OKX stop read returned a different instrument or client ID")
        order_ids = row.get("ordIdList") or []
        if not isinstance(order_ids, list) or any(not isinstance(order_id, str) or not order_id for order_id in order_ids):
            raise RuntimeError("OKX stop read returned invalid child order IDs")
        order_id = row.get("ordId")
        if order_id:
            if not isinstance(order_id, str):
                raise RuntimeError("OKX stop read returned an invalid child order ID")
            order_ids = [*order_ids, order_id]
        state = str(row.get("state") or "")
        if state not in ("live", "effective", "canceled", "order_failed", "partially_effective"):
            raise RuntimeError(f"OKX stop {algo_client_id} state {state!r} is not a known terminal or live state")
        return {
            "algo_state": state,
            "order_ids": list(dict.fromkeys(order_ids)),
            "algo_id": str(row.get("algoId") or ""),
            "trigger_px": str(row.get("slTriggerPx") or ""),
            "sz": str(row.get("sz") or ""),
            "algo_client_id": algo_client_id,
        }

    def stop_amend(self, inst_id: str, algo_id: str, algo_client_id: str, trigger: str, contracts: str) -> dict:
        self._require_live_stop()
        body = {
            "instId": inst_id,
            "algoId": algo_id,
            "algoClOrdId": algo_client_id,
            "newSz": str(contracts),
            "newSlTriggerPx": str(trigger),
            "newSlOrdPx": "-1",
            "newSlTriggerPxType": "mark",
            "cxlOnFail": False,
        }
        rows = self._okx_data(self._exchange_call("privatePostTradeAmendAlgos", body), "amend stop")
        if len(rows) != 1 or str(rows[0].get("sCode")) != "0":
            raise RuntimeError(f"OKX amend stop was not accepted: {rows!r}")
        return {"algo_id": algo_id, "trigger_px": str(trigger), "sz": str(contracts)}

    def stop_cancel(self, inst_id: str, algo_id: str, algo_client_id: str) -> dict:
        self._require_live_stop()
        body = [{"instId": inst_id, "algoId": algo_id, "algoClOrdId": algo_client_id}]
        rows = self._okx_data(self._exchange_call("privatePostTradeCancelAlgos", body), "cancel stop")
        if len(rows) != 1 or str(rows[0].get("sCode")) != "0":
            raise RuntimeError(f"OKX cancel stop was not accepted: {rows!r}")
        return {"algo_id": algo_id, "algo_client_id": algo_client_id}

    def stop_reduce(self, inst_id: str, position_side: str, contracts: str, client_id: str, exp_time_ms: int):
        self._require_live_stop()
        size = Decimal(contracts)
        if position_side not in ("long", "short") or not size.is_finite() or size <= 0 or not client_id or exp_time_ms <= 0:
            raise RuntimeError("OKX emergency reduce parameters are invalid")
        body = {"instId": inst_id, "tdMode": "cross", "side": "sell" if position_side == "long" else "buy",
                "posSide": "net", "ordType": "market", "sz": contracts, "reduceOnly": True, "clOrdId": client_id}
        saved = self._exchange.headers
        self._exchange.headers = {**(saved or {}), "expTime": str(exp_time_ms)}
        try:
            rows = self._okx_data(self._exchange_call("privatePostTradeOrder", body), "emergency reduce")
        finally:
            self._exchange.headers = saved
        if len(rows) != 1 or not isinstance(rows[0], dict) or str(rows[0].get("sCode")) != "0":
            raise RuntimeError("OKX did not confirm submission of the emergency reduce")

    def stop_reduce_fill(self, inst_id: str, client_id: str) -> dict:
        self._require_live_stop()
        try:
            reply = self._exchange_call("privateGetTradeOrder", {"instId": inst_id, "clOrdId": client_id})
        except ccxt.OrderNotFound:
            return {"absent": True}
        if isinstance(reply, dict) and str(reply.get("code")) == "51603":
            return {"absent": True}
        rows = self._okx_data(reply, "emergency reduce order")
        if len(rows) != 1 or not isinstance(rows[0], dict):
            raise RuntimeError("OKX returned no unique emergency reduce order")
        row = rows[0]
        if (row.get("instId") != inst_id or row.get("clOrdId") != client_id or row.get("reduceOnly") not in (True, "true")
                or row.get("state") not in ("filled", "canceled") or not row.get("ordId")):
            raise RuntimeError("OKX did not prove a terminal emergency reduce order with a USDT fee")
        qty = Decimal(row["accFillSz"])
        if row["state"] == "canceled" and qty == 0:
            return {"side": row.get("side"), "qty": "0", "ord_id": row["ordId"]}
        if row.get("feeCcy") != "USDT":
            raise RuntimeError("OKX reduce fill has no USDT fee evidence")
        return {"fill_id": "order:" + row["ordId"], "ord_id": row["ordId"], "side": row.get("side"),
                "qty": row.get("accFillSz"), "px": row.get("avgPx"), "fee": row.get("fee")}

    def stop_child_terminal(self, inst_id: str, order_id: str) -> bool:
        rows = self._okx_data(self._exchange_call("privateGetTradeOrder", {"instId": inst_id, "ordId": order_id}), "stop child order")
        if len(rows) != 1 or not isinstance(rows[0], dict):
            raise RuntimeError("OKX returned no unique stop child order")
        order = rows[0]
        if order.get("instId") != inst_id or order.get("ordId") != order_id or order.get("reduceOnly") not in (True, "true"):
            raise RuntimeError("OKX did not prove the stop child order identity")
        return order.get("state") in ("filled", "canceled")

    def stop_fills(self, inst_id: str, order_id: str) -> list:
        self._require_live_stop()
        if not order_id:
            raise RuntimeError("OKX stop fills require a child order ID")
        params = {"instType": "SWAP", "instId": inst_id, "ordId": order_id}
        rows = self._okx_data(self._exchange_call("privateGetTradeFills", params), "fills")
        if not rows:
            rows = self._okx_data(self._exchange_call("privateGetTradeFillsHistory", params), "fills history")
        out = []
        for row in rows:
            if not isinstance(row, dict) or row.get("instId") != inst_id or row.get("ordId") != order_id:
                continue
            trade_id = row.get("tradeId")
            if not isinstance(trade_id, str) or trade_id == "":
                raise RuntimeError(f"OKX fill for {inst_id} has no tradeId")
            out.append({
                "fill_id": trade_id,
                "side": str(row.get("side") or ""),
                "qty": str(row.get("fillSz") or ""),
                "px": str(row.get("fillPx") or ""),
                "fee": str(row.get("fee") or "0"),
                "ord_id": str(row.get("ordId") or ""),
            })
        return out

    def arm_reference(self, inst_id: str) -> dict:
        self._require_live_stop()
        pos = self.stop_position(inst_id)
        if pos["flat"] or not pos["cross"] or pos["other_positions"] or pos["pos_side"] not in ("long", "short"):
            raise RuntimeError("the filled position is not one exclusive cross net swap")
        public = self.public_stop_reference(inst_id, pos["pos_contracts"])
        balance = self._okx_data(self._exchange_call("privateGetAccountBalance", {}), "balance")
        out = dict(pos)
        out.update(public)
        out["equity"] = _usdt_equity(balance)
        out["fee"] = self._taker_fee(inst_id)
        return out

    def stop_position(self, inst_id: str) -> dict:
        self._require_live_stop()
        positions = self._okx_data(self._exchange_call("privateGetAccountPositions", {"instType": "SWAP", "instId": inst_id}), "position")
        own, others, liq, liq_known, pos_contracts, pos_side, cross = _read_stop_position(positions, inst_id)
        return {
            "flat": own is None,
            "cross": cross if own is not None else True,
            "other_positions": others,
            "liq_px": liq,
            "liq_known": liq_known,
            "pos_contracts": pos_contracts,
            "pos_side": pos_side,
        }


def _usdt_equity(rows: list) -> str:
    if len(rows) != 1 or not isinstance(rows[0], dict) or not isinstance(rows[0].get("details"), list):
        raise RuntimeError("OKX balance did not return USDT details")
    for detail in rows[0]["details"]:
        if isinstance(detail, dict) and detail.get("ccy") == "USDT":
            fields = [detail.get(key) for key in ("eq", "cashBal")]
            if all(isinstance(value, str) and value for value in fields):
                values = [Decimal(value) for value in fields]
                if all(value.is_finite() and value > 0 for value in values):
                    return format(min(values), "f")
    raise RuntimeError("OKX balance has no positive USDT equity")


def _tier_mmr(tiers: list, contracts: str) -> str:
    size = Decimal(contracts or "0")
    chosen = None
    for tier in tiers:
        if not isinstance(tier, dict):
            continue
        try:
            lo = Decimal(str(tier.get("minSz")))
            hi = Decimal(str(tier.get("maxSz")))
            mmr = Decimal(str(tier.get("mmr")))
        except Exception as exc:
            raise RuntimeError(f"OKX position tier {tier!r} is not usable") from exc
        if not mmr.is_finite() or mmr <= 0 or mmr >= 1:
            continue
        if lo <= size <= hi:
            chosen = mmr
            break
    if chosen is None:
        raise RuntimeError(f"OKX position tiers have no row for {contracts} contracts")
    return format(chosen, "f")


def _read_stop_position(rows: list, inst_id: str):
    own = None
    others = 0
    for row in rows:
        if not isinstance(row, dict):
            raise RuntimeError("OKX position row is not an object")
        pos = row.get("pos")
        if not isinstance(pos, str):
            raise RuntimeError("OKX position pos is not text")
        qty = Decimal(pos)
        if not qty.is_finite():
            raise RuntimeError("OKX position size is not finite")
        if qty == 0:
            continue
        if row.get("instId") != inst_id:
            others += 1
            continue
        if own is not None:
            raise RuntimeError(f"OKX returned more than one position for {inst_id}")
        own = row
    if own is None:
        return None, others, "", True, "0", "", True
    if str(own.get("posSide") or "") != "net":
        raise RuntimeError(f"OKX position {inst_id} posSide is {own.get('posSide')!r}, not net")
    if str(own.get("mgnMode") or "") != "cross":
        cross = False
    else:
        cross = True
    pos = Decimal(own["pos"])
    side = "long" if pos > 0 else "short"
    liq = own.get("liqPx")
    if not isinstance(liq, str):
        return own, others, "", False, format(abs(pos), "f"), side, cross
    return own, others, liq, True, format(abs(pos), "f"), side, cross
