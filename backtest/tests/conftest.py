import fcntl
import os
import re
import shutil
import subprocess
import sys

import pytest

BACKTEST_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if BACKTEST_DIR not in sys.path:
    sys.path.insert(0, BACKTEST_DIR)
SCHEDULER_DIR = os.path.join(os.path.dirname(BACKTEST_DIR), "scheduler")


def _no_scheduler_bin(reason):
    if os.environ.get("CI") == "true":
        pytest.fail(reason)
    pytest.skip(reason)


@pytest.fixture(scope="session")
def scheduler_bin(tmp_path_factory):
    from tune_live_exit import VALIDATOR_ENV

    explicit = os.environ.get(VALIDATOR_ENV)
    if explicit:
        return explicit
    go = shutil.which("go")
    if not go:
        _no_scheduler_bin("no Go toolchain to build the scheduler validator")
    with open(os.path.join(SCHEDULER_DIR, "go.mod")) as fh:
        want = next(tuple(int(x) for x in line.split()[1].split(".")[:2]) for line in fh if line.startswith("go "))
    env = dict(os.environ, GOTOOLCHAIN="local")
    got = subprocess.run([go, "env", "GOVERSION"], capture_output=True, text=True, env=env).stdout.strip()
    m = re.match(r"go(\d+)\.(\d+)", got)
    if not m or tuple(int(x) for x in m.groups()) < want:
        _no_scheduler_bin(f"local Go {got!r} is older than the scheduler's go.mod")
    shared = tmp_path_factory.getbasetemp()
    if os.environ.get("PYTEST_XDIST_WORKER"):
        shared = shared.parent
    out = shared / "go-trader"
    with open(shared / "go-trader.lock", "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if not out.exists():
            part = shared / "go-trader.tmp"
            proc = subprocess.run([go, "-C", SCHEDULER_DIR, "build", "-o", str(part), "."],
                                  capture_output=True, text=True, timeout=900, env=env)
            if proc.returncode != 0:
                _no_scheduler_bin(f"scheduler build failed: {proc.stderr[-400:]}")
            part.rename(out)
    return str(out)
