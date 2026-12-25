
import sqlite3
import json
import os
from datetime import datetime
from typing import Optional

import pandas as pd

OHLCV_CACHE_DB_ENV = "GO_TRADER_OHLCV_CACHE_DB"


def _resolve_default_db_path() -> str:
    configured = os.environ.get(OHLCV_CACHE_DB_ENV)
    if configured is None:
        return os.path.join(os.path.dirname(__file__), "trading_bot.db")
    configured = configured.strip()
    if not configured:
        raise RuntimeError(f"{OHLCV_CACHE_DB_ENV} must not be blank")
    return os.path.abspath(os.path.expanduser(configured))


DB_PATH = _resolve_default_db_path()

_SCHEMA_READY: set = set()


def _connect(db_path: str) -> sqlite3.Connection:
    try:
        conn = sqlite3.connect(db_path)
    except sqlite3.Error as exc:
        raise sqlite3.OperationalError(
            f"cannot open SQLite cache {db_path}: {exc}") from exc
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute("PRAGMA foreign_keys=ON")
    return conn


def get_connection(db_path: str = DB_PATH) -> sqlite3.Connection:
    if db_path not in _SCHEMA_READY:
        init_db(db_path)
    return _connect(db_path)


def init_db(db_path: str = DB_PATH):
    conn = _connect(db_path)
    conn.executescript("""
        CREATE TABLE IF NOT EXISTS ohlcv (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            exchange TEXT NOT NULL,
            symbol TEXT NOT NULL,
            timeframe TEXT NOT NULL,
            timestamp INTEGER NOT NULL,
            open REAL NOT NULL,
            high REAL NOT NULL,
            low REAL NOT NULL,
            close REAL NOT NULL,
            volume REAL NOT NULL,
            UNIQUE(exchange, symbol, timeframe, timestamp)
        );

        CREATE INDEX IF NOT EXISTS idx_ohlcv_lookup
            ON ohlcv(exchange, symbol, timeframe, timestamp);

        CREATE TABLE IF NOT EXISTS funding_rates (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            exchange TEXT NOT NULL,
            coin TEXT NOT NULL,
            timestamp INTEGER NOT NULL,
            rate REAL NOT NULL,
            UNIQUE(exchange, coin, timestamp)
        );

        CREATE INDEX IF NOT EXISTS idx_funding_lookup
            ON funding_rates(exchange, coin, timestamp);

        CREATE TABLE IF NOT EXISTS funding_coverage (
            exchange TEXT NOT NULL,
            coin TEXT NOT NULL,
            start_ts INTEGER NOT NULL,
            end_ts INTEGER NOT NULL,
            UNIQUE(exchange, coin, start_ts)
        );

        CREATE TABLE IF NOT EXISTS funding_venue_gaps (
            exchange TEXT NOT NULL,
            coin TEXT NOT NULL,
            timestamp INTEGER NOT NULL CHECK (timestamp % 3600000 = 0),
            observed_through_ms INTEGER NOT NULL,
            recorded_at_ms INTEGER NOT NULL,
            UNIQUE(exchange, coin, timestamp)
        );

        CREATE TABLE IF NOT EXISTS backtest_results (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            strategy_name TEXT NOT NULL,
            symbol TEXT NOT NULL,
            timeframe TEXT NOT NULL,
            start_date TEXT NOT NULL,
            end_date TEXT NOT NULL,
            initial_capital REAL NOT NULL,
            final_capital REAL NOT NULL,
            total_return_pct REAL,
            annual_return_pct REAL,
            sharpe_ratio REAL,
            sortino_ratio REAL,
            max_drawdown_pct REAL,
            win_rate REAL,
            profit_factor REAL,
            total_trades INTEGER,
            params TEXT,  -- JSON string of strategy parameters
            created_at TEXT DEFAULT (datetime('now')),
            trades_json TEXT  -- JSON string of all trades
        );
    """)
    _migrate_funding_coverage_to_intervals(conn)
    _migrate_backtest_results_close_validation(conn)
    _migrate_backtest_results_funding(conn)
    _migrate_backtest_results_margin_model(conn)
    _migrate_backtest_results_strategy_engine(conn)
    conn.commit()
    conn.close()
    _SCHEMA_READY.add(db_path)


def _migrate_funding_coverage_to_intervals(conn: sqlite3.Connection):
    row = conn.execute(
        "SELECT sql FROM sqlite_master WHERE type='table' AND name='funding_coverage'"
    ).fetchone()
    if not row or not row[0]:
        return
    normalized = row[0].lower().replace(" ", "").replace("\n", "")
    if "unique(exchange,coin)" not in normalized:
        return
    conn.executescript("""
        DROP TABLE funding_coverage;
        CREATE TABLE funding_coverage (
            exchange TEXT NOT NULL,
            coin TEXT NOT NULL,
            start_ts INTEGER NOT NULL,
            end_ts INTEGER NOT NULL,
            UNIQUE(exchange, coin, start_ts)
        );
    """)


def _migrate_backtest_results_close_validation(conn: sqlite3.Connection):
    columns = {row[1] for row in conn.execute("PRAGMA table_info(backtest_results)")}
    if "close_validation_json" in columns:
        return
    try:
        conn.execute("ALTER TABLE backtest_results ADD COLUMN close_validation_json TEXT")
    except sqlite3.OperationalError as exc:
        if "duplicate column name" not in str(exc).lower():
            raise


def _migrate_backtest_results_funding(conn: sqlite3.Connection):
    columns = {row[1] for row in conn.execute("PRAGMA table_info(backtest_results)")}
    if "funding_json" in columns:
        return
    try:
        conn.execute("ALTER TABLE backtest_results ADD COLUMN funding_json TEXT")
    except sqlite3.OperationalError as exc:
        if "duplicate column name" not in str(exc).lower():
            raise


def _migrate_backtest_results_margin_model(conn: sqlite3.Connection):
    columns = {row[1] for row in conn.execute("PRAGMA table_info(backtest_results)")}
    if "margin_model_json" in columns:
        return
    try:
        conn.execute("ALTER TABLE backtest_results ADD COLUMN margin_model_json TEXT")
    except sqlite3.OperationalError as exc:
        if "duplicate column name" not in str(exc).lower():
            raise


def _migrate_backtest_results_strategy_engine(conn: sqlite3.Connection):
    columns = {row[1] for row in conn.execute("PRAGMA table_info(backtest_results)")}
    if "strategy_engine_json" in columns:
        return
    try:
        conn.execute("ALTER TABLE backtest_results ADD COLUMN strategy_engine_json TEXT")
    except sqlite3.OperationalError as exc:
        if "duplicate column name" not in str(exc).lower():
            raise


def store_ohlcv(df: pd.DataFrame, exchange: str, symbol: str, timeframe: str,
                db_path: str = DB_PATH):
    conn = get_connection(db_path)
    rows = []
    for _, row in df.iterrows():
        rows.append((
            exchange, symbol, timeframe,
            int(row["timestamp"]),
            float(row["open"]), float(row["high"]),
            float(row["low"]), float(row["close"]),
            float(row["volume"])
        ))
    conn.executemany("""
        INSERT OR REPLACE INTO ohlcv
        (exchange, symbol, timeframe, timestamp, open, high, low, close, volume)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
    """, rows)
    conn.commit()
    conn.close()


def load_ohlcv(exchange: str, symbol: str, timeframe: str,
               start_ts: Optional[int] = None, end_ts: Optional[int] = None,
               db_path: str = DB_PATH) -> pd.DataFrame:
    conn = get_connection(db_path)
    query = "SELECT timestamp, open, high, low, close, volume FROM ohlcv WHERE exchange=? AND symbol=? AND timeframe=?"
    params = [exchange, symbol, timeframe]

    if start_ts is not None:
        query += " AND timestamp >= ?"
        params.append(start_ts)
    if end_ts is not None:
        query += " AND timestamp <= ?"
        params.append(end_ts)

    query += " ORDER BY timestamp ASC"
    df = pd.read_sql_query(query, conn, params=params)
    conn.close()

    if not df.empty:
        df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms")
        df.set_index("datetime", inplace=True)

    return df


_FUNDING_HOUR_MS = 3_600_000


def store_funding_rates(records: list, exchange: str, coin: str,
                        db_path: str = DB_PATH):
    if not records:
        return
    store_funding_fetch(exchange, coin, records, [], db_path=db_path)


def store_funding_fetch(exchange: str, coin: str, records: list,
                        absent_hours, coverage=None,
                        observed_through_ms: Optional[int] = None,
                        db_path: str = DB_PATH) -> list:
    rate_rows = [(exchange, coin, int(r["time"]), float(r["rate"])) for r in records]
    hours = sorted({int(h) for h in absent_hours})
    for h in hours:
        if h % _FUNDING_HOUR_MS != 0:
            raise ValueError(f"venue-absent hour {h} is not an hour bucket")
    if hours and observed_through_ms is None:
        raise ValueError("venue-absent hours need observed_through_ms")
    if not rate_rows and not hours and coverage is None:
        return []
    conn = get_connection(db_path)
    written = []
    try:
        conn.execute("BEGIN IMMEDIATE")
        if rate_rows:
            conn.executemany(
                "INSERT OR REPLACE INTO funding_rates (exchange, coin, timestamp, rate)"
                " VALUES (?, ?, ?, ?)",
                rate_rows,
            )
            buckets = sorted({(t // _FUNDING_HOUR_MS) * _FUNDING_HOUR_MS
                              for _e, _c, t, _r in rate_rows})
            conn.executemany(
                "DELETE FROM funding_venue_gaps WHERE exchange=? AND coin=? AND timestamp=?",
                [(exchange, coin, b) for b in buckets],
            )
        recorded_at = int(datetime.now().timestamp() * 1000)
        for h in hours:
            cur = conn.execute(
                "INSERT OR IGNORE INTO funding_venue_gaps"
                " (exchange, coin, timestamp, observed_through_ms, recorded_at_ms)"
                " SELECT ?, ?, ?, ?, ? WHERE NOT EXISTS ("
                " SELECT 1 FROM funding_rates WHERE exchange=? AND coin=?"
                " AND timestamp >= ? AND timestamp < ?)",
                (exchange, coin, h, int(observed_through_ms), recorded_at,
                 exchange, coin, h, h + _FUNDING_HOUR_MS),
            )
            if cur.rowcount:
                written.append(h)
        if coverage is not None:
            _merge_funding_coverage(conn, exchange, coin,
                                    int(coverage[0]), int(coverage[1]))
        conn.commit()
    except BaseException:
        conn.rollback()
        raise
    finally:
        conn.close()
    return written


def load_funding_venue_gaps(exchange: str, coin: str,
                            start_ts: Optional[int] = None,
                            end_ts: Optional[int] = None,
                            db_path: str = DB_PATH) -> list:
    conn = get_connection(db_path)
    query = "SELECT timestamp FROM funding_venue_gaps WHERE exchange=? AND coin=?"
    params = [exchange, coin]
    if start_ts is not None:
        query += " AND timestamp >= ?"
        params.append(int(start_ts))
    if end_ts is not None:
        query += " AND timestamp <= ?"
        params.append(int(end_ts))
    query += " ORDER BY timestamp ASC"
    try:
        rows = conn.execute(query, params).fetchall()
    finally:
        conn.close()
    return [int(r[0]) for r in rows]


def load_funding_first_ts(exchange: str, coin: str,
                          db_path: str = DB_PATH) -> Optional[int]:
    return _funding_ts_bound("MIN", exchange, coin, db_path)


def load_funding_last_ts(exchange: str, coin: str,
                         db_path: str = DB_PATH) -> Optional[int]:
    return _funding_ts_bound("MAX", exchange, coin, db_path)


def _funding_ts_bound(fn: str, exchange: str, coin: str, db_path: str) -> Optional[int]:
    conn = get_connection(db_path)
    try:
        row = conn.execute(
            f"SELECT {fn}(timestamp) FROM funding_rates WHERE exchange=? AND coin=?",
            (exchange, coin),
        ).fetchone()
    finally:
        conn.close()
    if not row or row[0] is None:
        return None
    return int(row[0])


def load_funding_rates(exchange: str, coin: str,
                       start_ts: Optional[int] = None,
                       end_ts: Optional[int] = None,
                       db_path: str = DB_PATH) -> pd.DataFrame:
    conn = get_connection(db_path)
    query = "SELECT timestamp, rate FROM funding_rates WHERE exchange=? AND coin=?"
    params = [exchange, coin]
    if start_ts is not None:
        query += " AND timestamp >= ?"
        params.append(start_ts)
    if end_ts is not None:
        query += " AND timestamp <= ?"
        params.append(end_ts)
    query += " ORDER BY timestamp ASC"
    df = pd.read_sql_query(query, conn, params=params)
    conn.close()
    if not df.empty:
        df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms", utc=True)
        df.set_index("datetime", inplace=True)
    return df


def load_funding_coverage(exchange: str, coin: str,
                          db_path: str = DB_PATH) -> list:
    conn = get_connection(db_path)
    rows = conn.execute(
        "SELECT start_ts, end_ts FROM funding_coverage WHERE exchange=? AND coin=?"
        " ORDER BY start_ts ASC",
        (exchange, coin),
    ).fetchall()
    conn.close()
    return [(int(s), int(e)) for s, e in rows]


def _merge_funding_coverage(conn: sqlite3.Connection, exchange: str, coin: str,
                            start_ts: int, end_ts: int):
    rows = conn.execute(
        "SELECT start_ts, end_ts FROM funding_coverage WHERE exchange=? AND coin=?"
        " ORDER BY start_ts ASC",
        (exchange, coin),
    ).fetchall()
    intervals = [(int(s), int(e)) for s, e in rows]
    intervals.append((int(start_ts), int(end_ts)))
    intervals.sort()
    merged = []
    for s, e in intervals:
        if merged and s <= merged[-1][1]:
            merged[-1][1] = max(merged[-1][1], e)
        else:
            merged.append([s, e])
    conn.execute("DELETE FROM funding_coverage WHERE exchange=? AND coin=?",
                 (exchange, coin))
    conn.executemany(
        "INSERT INTO funding_coverage (exchange, coin, start_ts, end_ts)"
        " VALUES (?, ?, ?, ?)",
        [(exchange, coin, s, e) for s, e in merged],
    )


def store_funding_coverage(exchange: str, coin: str,
                           start_ts: int, end_ts: int,
                           db_path: str = DB_PATH):
    conn = get_connection(db_path)
    try:
        conn.execute("BEGIN IMMEDIATE")
        _merge_funding_coverage(conn, exchange, coin, int(start_ts), int(end_ts))
        conn.commit()
    except BaseException:
        conn.rollback()
        raise
    finally:
        conn.close()


def store_backtest_result(result: dict, db_path: str = DB_PATH):
    conn = get_connection(db_path)
    conn.execute("""
        INSERT INTO backtest_results
        (strategy_name, symbol, timeframe, start_date, end_date,
         initial_capital, final_capital, total_return_pct, annual_return_pct,
         sharpe_ratio, sortino_ratio, max_drawdown_pct, win_rate, profit_factor,
         total_trades, params, trades_json, close_validation_json, funding_json,
         margin_model_json, strategy_engine_json)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    """, (
        result.get("strategy_name", ""),
        result.get("symbol", ""),
        result.get("timeframe", ""),
        result.get("start_date", ""),
        result.get("end_date", ""),
        result.get("initial_capital", 0),
        result.get("final_capital", 0),
        result.get("total_return_pct"),
        result.get("annual_return_pct"),
        result.get("sharpe_ratio"),
        result.get("sortino_ratio"),
        result.get("max_drawdown_pct"),
        result.get("win_rate"),
        result.get("profit_factor"),
        result.get("total_trades", 0),
        json.dumps(result.get("params", {})),
        json.dumps(result.get("trades", [])),
        (json.dumps(result["close_validation"], sort_keys=True)
         if result.get("close_validation") is not None else None),
        (json.dumps(result["funding"], sort_keys=True, default=str)
         if result.get("funding") is not None else None),
        (json.dumps(result["margin"], sort_keys=True)
         if result.get("margin") is not None else None),
        (json.dumps(result["strategy_engine"], sort_keys=True)
         if result.get("strategy_engine") is not None else None),
    ))
    conn.commit()
    conn.close()


def get_backtest_results(strategy_name: Optional[str] = None,
                         db_path: str = DB_PATH) -> pd.DataFrame:
    conn = get_connection(db_path)
    query = "SELECT * FROM backtest_results"
    params = []
    if strategy_name:
        query += " WHERE strategy_name = ?"
        params.append(strategy_name)
    query += " ORDER BY created_at DESC, id DESC"
    df = pd.read_sql_query(query, conn, params=params)
    conn.close()
    return df
