"""Runtime paths and atomic JSON persistence."""

import fcntl
import json
import os
import tempfile
import time
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path
from typing import Any


def resolve_runtime_dir() -> Path:
    configured = os.environ.get("FIND_SCORE_HOME")
    if configured:
        return Path(configured).expanduser().resolve()

    source_root = Path(__file__).resolve().parent.parent
    if (source_root / "config.json").is_file():
        return source_root
    return Path.cwd().resolve()


BASE_DIR = resolve_runtime_dir()
CONFIG_FILE = BASE_DIR / "config.json"
CACHE_FILE = BASE_DIR / "grades_cache.json"
COOKIES_FILE = BASE_DIR / "cookies.json"
STATUS_FILE = BASE_DIR / "status.json"
LOG_FILE = BASE_DIR / "grade_monitor.log"
LOCK_FILE = BASE_DIR / ".grade_monitor.lock"
CA_CACHE_FILE = BASE_DIR / "ca_intermediates.pem"


class LockContentionError(RuntimeError):
    """Raised when another instance of Find-Score is already running."""


@contextmanager
def instance_lock(wait_seconds: float = 0.0) -> Iterator[None]:
    LOCK_FILE.parent.mkdir(parents=True, exist_ok=True)
    deadline = time.monotonic() + max(0.0, wait_seconds)
    with open(LOCK_FILE, "a+", encoding="utf-8") as file:
        while True:
            try:
                fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError as error:
                if time.monotonic() >= deadline:
                    raise LockContentionError("已有 Find-Score 查询正在运行") from error
                time.sleep(0.3)
        file.seek(0)
        file.truncate()
        file.write(str(os.getpid()))
        file.flush()
        yield


def load_status() -> dict[str, Any]:
    try:
        with open(STATUS_FILE, encoding="utf-8") as file:
            data = json.load(file)
            return data if isinstance(data, dict) else {}
    except (FileNotFoundError, ValueError):
        return {}


def save_status(status: Any) -> None:
    atomic_write_json(STATUS_FILE, status)


def atomic_write_text(path: Path, content: str, mode: int = 0o600) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temp_path = tempfile.mkstemp(prefix=path.name + ".", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as file:
            file.write(content)
            file.flush()
            os.fsync(file.fileno())
        os.chmod(temp_path, mode)
        os.replace(temp_path, path)
    finally:
        try:
            os.unlink(temp_path)
        except OSError:
            pass


def atomic_write_json(path: Path, data: Any, mode: int = 0o600) -> None:
    atomic_write_text(
        path,
        json.dumps(data, ensure_ascii=False, indent=2),
        mode=mode,
    )
