"""Bark notification client."""

import time
from urllib.parse import quote, urlsplit

import requests


def send_bark(
    key: str,
    text: str,
    *,
    title: str = "Find-Score",
    server: str = "https://api.day.app",
    group: str = "Find-Score",
    sound: str = "bell",
    ttl: int | None = None,
    level: str | None = None,
    icon: str | None = None,
    retries: int = 3,
) -> bool:
    url = f"{server.rstrip('/')}/{quote(key.strip('/'), safe='')}/"
    payload: dict[str, str | int] = {
        "title": title,
        "body": text,
        "group": group,
        "sound": sound,
    }
    if level:
        payload["level"] = level
    if icon:
        payload["icon"] = icon
    if ttl is not None:
        payload["ttl"] = ttl

    with requests.Session() as session:
        session.trust_env = False
        for attempt in range(max(1, retries)):
            try:
                response = session.post(
                    url,
                    json=payload,
                    timeout=(5.0, 8.0),
                    allow_redirects=False,
                )
                if 200 <= response.status_code < 300:
                    result = response.json()
                    if isinstance(result, dict) and result.get("code") == 200:
                        return True
                if 300 <= response.status_code < 500:
                    return False
            except (requests.RequestException, ValueError):
                pass

            if attempt + 1 < retries:
                time.sleep(2**attempt)

    return False


def send_alert(
    key: str,
    text: str,
    *,
    title: str = "⚠️ Find-Score 异常告警",
    server: str = "https://api.day.app",
    group: str = "Find-Score",
    sound: str = "alarm",
    ttl: int | None = None,
    level: str = "timeSensitive",
    retries: int = 3,
) -> bool:
    """发送高优先级异常/风控告警通知。"""
    return send_bark(
        key,
        text,
        title=title,
        server=server,
        group=group,
        sound=sound,
        level=level,
        ttl=ttl,
        retries=retries,
    )


def send_recovery(
    key: str,
    text: str,
    *,
    title: str = "🟢 Find-Score 恢复正常",
    server: str = "https://api.day.app",
    group: str = "Find-Score",
    sound: str = "bell",
    ttl: int | None = None,
    retries: int = 3,
) -> bool:
    """发送服务自愈与恢复正常通知。"""
    return send_bark(
        key,
        text,
        title=title,
        server=server,
        group=group,
        sound=sound,
        ttl=ttl,
        retries=retries,
    )


def send_heartbeat(url: str, *, retries: int = 2) -> bool:
    """向外部心跳监控地址发送一次成功打卡（HTTPS GET）。"""
    if urlsplit(url).scheme.lower() != "https":
        return False

    with requests.Session() as session:
        session.trust_env = False
        for attempt in range(max(1, retries)):
            try:
                response = session.get(
                    url,
                    timeout=(5.0, 8.0),
                    allow_redirects=False,
                )
                if 200 <= response.status_code < 300:
                    return True
                if 300 <= response.status_code < 500:
                    return False
            except requests.RequestException:
                pass

            if attempt + 1 < retries:
                time.sleep(2**attempt)

    return False


