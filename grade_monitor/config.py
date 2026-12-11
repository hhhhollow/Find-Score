"""Single-user configuration."""

import json
import math
from pathlib import Path
from typing import NotRequired, TypedDict
from urllib.parse import urlsplit

from .storage import CONFIG_FILE

DEFAULT_INTERVAL_MINUTES = 20
DEFAULT_ALERT_COOLDOWN_HOURS = 6.0
DEFAULT_ALERT_FAILURE_THRESHOLD = 2


class JwxtConfig(TypedDict):
    username: str
    password: str


class BarkConfig(TypedDict):
    key: str
    server: str
    group: str
    sound: str
    ttl: NotRequired[int]


class AppConfig(TypedDict):
    jwxt: JwxtConfig
    bark: BarkConfig
    interval_minutes: int
    alert_cooldown_hours: NotRequired[float]
    alert_failure_threshold: NotRequired[int]
    heartbeat_url: NotRequired[str]


class ConfigError(ValueError):
    """Invalid or missing configuration."""


def _text(value: object, field: str, *, strip: bool = True) -> str:
    if not isinstance(value, str):
        raise ConfigError(f"{field} 必须是非空字符串")
    result = value.strip() if strip else value
    if not result:
        raise ConfigError(f"{field} 必须是非空字符串")
    return result


def _positive_int(value: object, field: str) -> int:
    if isinstance(value, bool):
        raise ConfigError(f"{field} 必须是正整数")

    if isinstance(value, int):
        result = value
    elif isinstance(value, float):
        if not math.isfinite(value) or not value.is_integer():
            raise ConfigError(f"{field} 必须是正整数")
        result = int(value)
    elif isinstance(value, str):
        try:
            result = int(value.strip())
        except ValueError as error:
            raise ConfigError(f"{field} 必须是正整数") from error
    else:
        raise ConfigError(f"{field} 必须是正整数")

    if result <= 0:
        raise ConfigError(f"{field} 必须是正整数")
    return result


def _positive_float(value: object, field: str) -> float:
    if isinstance(value, bool) or not isinstance(value, (str, int, float)):
        raise ConfigError(f"{field} 必须是正数")

    try:
        result = float(value)
    except (ValueError, OverflowError) as error:
        raise ConfigError(f"{field} 必须是正数") from error

    if not math.isfinite(result) or result <= 0:
        raise ConfigError(f"{field} 必须是正数")
    return result


def _https_url(
    value: object,
    field: str,
    *,
    allow_query: bool = False,
    scheme_hint: str = "",
) -> str:
    url = _text(value, field)
    if not allow_query:
        url = url.rstrip("/")
    if any(character.isspace() for character in url):
        raise ConfigError(f"{field} 必须是有效的 https URL")
    try:
        parsed = urlsplit(url)
        port = parsed.port
    except ValueError as error:
        raise ConfigError(f"{field} 必须是有效的 https URL") from error
    if parsed.scheme.lower() != "https" or not parsed.hostname or port == 0:
        raise ConfigError(f"{field} 必须是有效的 https URL{scheme_hint}")
    if parsed.username is not None or parsed.password is not None:
        raise ConfigError(f"{field} 不能包含用户名或密码")
    if parsed.fragment or (not allow_query and parsed.query):
        disallowed = "fragment" if allow_query else "query 或 fragment"
        raise ConfigError(f"{field} 不能包含 {disallowed}")
    return url


def load_config(path: Path = CONFIG_FILE) -> AppConfig:
    try:
        with open(path, encoding="utf-8") as file:
            raw = json.load(file)
    except FileNotFoundError as error:
        raise ConfigError(f"配置文件不存在: {path}") from error
    except UnicodeDecodeError as error:
        raise ConfigError("配置文件必须使用 UTF-8 编码") from error
    except ValueError as error:
        raise ConfigError(f"配置文件不是有效 JSON: {error}") from error

    if not isinstance(raw, dict):
        raise ConfigError("配置根节点必须是对象")

    jwxt = raw.get("jwxt")
    bark = raw.get("bark")
    if not isinstance(jwxt, dict):
        raise ConfigError("jwxt 必须是对象")
    if not isinstance(bark, dict):
        raise ConfigError("bark 必须是对象")

    key = _text(bark.get("key"), "bark.key").strip("/")
    if not key:
        raise ConfigError("bark.key 必须是非空字符串")
    if any(character in key for character in "/?#"):
        raise ConfigError("bark.key 必须是单段 key")

    cooldown_raw = raw.get("alert_cooldown_hours", DEFAULT_ALERT_COOLDOWN_HOURS)
    alert_cooldown = _positive_float(cooldown_raw, "alert_cooldown_hours")
    threshold_raw = raw.get("alert_failure_threshold", DEFAULT_ALERT_FAILURE_THRESHOLD)
    alert_failure_threshold = _positive_int(threshold_raw, "alert_failure_threshold")

    config: AppConfig = {
        "jwxt": {
            "username": _text(jwxt.get("username"), "jwxt.username"),
            "password": _text(jwxt.get("password"), "jwxt.password", strip=False),
        },
        "bark": {
            "key": key,
            "server": _https_url(
                bark.get("server", "https://api.day.app"),
                "bark.server",
                scheme_hint="（明文 http 会泄露 Bark key 与成绩内容）",
            ),
            "group": _text(bark.get("group", "Find-Score"), "bark.group"),
            "sound": _text(bark.get("sound", "bell"), "bark.sound"),
        },
        "interval_minutes": _positive_int(
            raw.get("interval_minutes", DEFAULT_INTERVAL_MINUTES),
            "interval_minutes",
        ),
        "alert_cooldown_hours": alert_cooldown,
        "alert_failure_threshold": alert_failure_threshold,
    }
    if "ttl" in bark:
        ttl = bark["ttl"]
        if type(ttl) is not int or ttl < 0:
            raise ConfigError("bark.ttl 必须是非负整数")
        config["bark"]["ttl"] = ttl
    if "heartbeat_url" in raw:
        config["heartbeat_url"] = _https_url(
            raw["heartbeat_url"],
            "heartbeat_url",
            allow_query=True,
        )
    return config
