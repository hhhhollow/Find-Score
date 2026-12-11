"""Monitor health, failure alerts and recovery notifications."""

import logging
import math
import time
from collections.abc import Mapping
from dataclasses import dataclass
from datetime import UTC, datetime
from urllib.parse import urlsplit

from requests import RequestException

from .config import (
    DEFAULT_ALERT_COOLDOWN_HOURS,
    DEFAULT_ALERT_FAILURE_THRESHOLD,
    DEFAULT_INTERVAL_MINUTES,
    AppConfig,
)
from .notify import send_alert, send_heartbeat, send_recovery
from .session import SsoVerificationRequired
from .storage import load_status, save_status

log = logging.getLogger("find-score")
STALE_INTERVAL_MULTIPLIER = 3


@dataclass(frozen=True)
class HealthSummary:
    state: str
    is_healthy: bool
    is_stale: bool
    threshold_minutes: int
    detail: str | None = None


def _parse_timestamp(value: object) -> datetime | None:
    if not isinstance(value, str):
        return None
    text = value.strip()
    if not text:
        return None
    try:
        return datetime.fromisoformat(text)
    except ValueError:
        return None


def _format_duration(seconds: float) -> str:
    minutes = max(0, int(seconds // 60))
    if minutes < 60:
        return f"{minutes} 分钟"
    hours, rem_minutes = divmod(minutes, 60)
    if hours < 24:
        return f"{hours} 小时 {rem_minutes} 分钟" if rem_minutes else f"{hours} 小时"
    days, rem_hours = divmod(hours, 24)
    return f"{days} 天 {rem_hours} 小时" if rem_hours else f"{days} 天"


def evaluate_health(
    status: Mapping[str, object],
    interval_minutes: int = DEFAULT_INTERVAL_MINUTES,
    *,
    now: float | None = None,
) -> HealthSummary:
    threshold_minutes = max(1, interval_minutes) * STALE_INTERVAL_MULTIPLIER
    threshold_seconds = threshold_minutes * 60
    raw_state = str(status.get("status") or "UNKNOWN")
    parsed = _parse_timestamp(status.get("last_success_at"))

    if parsed is None:
        if raw_state == "HEALTHY":
            return HealthSummary(
                state="STALE",
                is_healthy=False,
                is_stale=True,
                threshold_minutes=threshold_minutes,
                detail="缺少有效的上次成功时间",
            )
        return HealthSummary(
            state=raw_state,
            is_healthy=False,
            is_stale=False,
            threshold_minutes=threshold_minutes,
        )

    now_ts = time.time() if now is None else now
    if parsed.tzinfo is None:
        now_dt = datetime.fromtimestamp(now_ts)
    else:
        now_dt = datetime.fromtimestamp(now_ts, tz=UTC)
    age_seconds = (now_dt - parsed).total_seconds()
    is_stale = age_seconds >= threshold_seconds
    stale_detail = (
        f"距上次成功已 {_format_duration(age_seconds)}，超过 {threshold_minutes} 分钟阈值"
        if is_stale
        else None
    )

    if raw_state == "HEALTHY":
        if is_stale:
            return HealthSummary(
                state="STALE",
                is_healthy=False,
                is_stale=True,
                threshold_minutes=threshold_minutes,
                detail=stale_detail,
            )
        return HealthSummary(
            state="HEALTHY",
            is_healthy=True,
            is_stale=False,
            threshold_minutes=threshold_minutes,
        )

    if raw_state == "UNHEALTHY":
        return HealthSummary(
            state="UNHEALTHY",
            is_healthy=False,
            is_stale=is_stale,
            threshold_minutes=threshold_minutes,
            detail=stale_detail,
        )

    return HealthSummary(
        state="STALE" if is_stale else raw_state,
        is_healthy=False,
        is_stale=is_stale,
        threshold_minutes=threshold_minutes,
        detail=stale_detail,
    )


def format_health_status(health: HealthSummary) -> str:
    icon = "🟢" if health.is_healthy else ("🟡" if health.state == "STALE" else "🔴")
    if health.detail:
        return f"{icon} {health.state}（{health.detail}）"
    return f"{icon} {health.state}"


def _safe_float(value: object, default: float = 0.0) -> float:
    try:
        if value is None:
            return default
        result = float(value)  # type: ignore[arg-type]
        return result if math.isfinite(result) else default
    except (TypeError, ValueError, OverflowError):
        return default


def _safe_int(value: object, default: int = 0) -> int:
    try:
        if value is None:
            return default
        if isinstance(value, float):
            return int(value) if math.isfinite(value) else default
        return int(value)  # type: ignore[arg-type]
    except (TypeError, ValueError):
        return default


ALERT_COOLDOWN_SECONDS = int(DEFAULT_ALERT_COOLDOWN_HOURS * 3600)


def record_success(cfg: AppConfig | None = None) -> None:
    now_iso = time.strftime("%Y-%m-%d %H:%M:%S")
    status = load_status()

    last_status = str(status.get("status") or "HEALTHY")
    last_notified = _safe_float(status.get("last_error_notified_at"), 0.0)
    last_error = str(status.get("last_error") or "").strip()
    failures = _safe_int(status.get("consecutive_failures"), 0)

    if last_status == "UNHEALTHY" and last_notified > 0 and cfg is not None:
        title = "🟢 Find-Score 恢复正常"
        lines = ["教务系统查询已恢复正常。"]
        if last_error:
            summary = last_error.splitlines()[0][:80]
            lines.append(f"已恢复异常：{summary}")
        if failures > 1:
            lines.append(f"持续异常次数：{failures} 次")
        text = "\n".join(lines)

        try:
            bark = cfg["bark"]
            sent = send_recovery(
                bark["key"],
                text,
                title=title,
                server=bark["server"],
                group=bark["group"],
                sound=bark.get("sound", "bell"),
                ttl=bark.get("ttl"),
            )
            if sent:
                log.info("已发送恢复正常通知 (Bark)")
            else:
                log.warning("恢复正常通知发送失败 (Bark 接口返回失败)")
        except (KeyError, TypeError, ValueError, RequestException) as notify_err:
            log.warning("发送恢复正常通知发生错误: %s", notify_err)

    status["status"] = "HEALTHY"
    status["last_success_at"] = now_iso
    status["consecutive_failures"] = 0
    status["last_error"] = None
    status["last_error_notified_at"] = 0
    save_status(status)

    heartbeat_url = cfg.get("heartbeat_url") if cfg is not None else None
    if heartbeat_url:
        host = urlsplit(heartbeat_url).hostname or "heartbeat"
        try:
            if send_heartbeat(heartbeat_url):
                log.info("已发送外部心跳 (%s)", host)
            else:
                log.warning("外部心跳发送失败 (%s)", host)
        except (TypeError, ValueError, RequestException) as heartbeat_err:
            # Never log heartbeat_err text because it may include the secret heartbeat URL.
            log.warning("发送外部心跳发生错误 (%s): %s", host, type(heartbeat_err).__name__)


def handle_failure(error: Exception, cfg: AppConfig | None = None) -> None:
    now = time.time()
    now_iso = time.strftime("%Y-%m-%d %H:%M:%S")
    status = load_status()

    last_status = str(status.get("status") or "HEALTHY")
    if last_status == "HEALTHY":
        last_notified = 0.0
        failures = 1
        status["last_error_notified_at"] = 0
    else:
        last_notified = _safe_float(status.get("last_error_notified_at"), 0.0)
        failures = _safe_int(status.get("consecutive_failures"), 0) + 1

    status["status"] = "UNHEALTHY"
    status["last_error"] = str(error)
    status["last_error_at"] = now_iso
    status["consecutive_failures"] = failures

    cooldown = ALERT_COOLDOWN_SECONDS
    if cfg and "alert_cooldown_hours" in cfg:
        cooldown = _safe_float(cfg["alert_cooldown_hours"], DEFAULT_ALERT_COOLDOWN_HOURS) * 3600

    threshold = DEFAULT_ALERT_FAILURE_THRESHOLD
    if cfg and "alert_failure_threshold" in cfg:
        threshold = max(
            1,
            _safe_int(cfg["alert_failure_threshold"], DEFAULT_ALERT_FAILURE_THRESHOLD),
        )

    if last_notified <= 0:
        should_notify = isinstance(error, SsoVerificationRequired) or failures >= threshold
    else:
        should_notify = (now - last_notified) >= cooldown

    if should_notify and cfg is not None:
        if isinstance(error, SsoVerificationRequired):
            title = "⚠️ Find-Score 风控告警"
            text = (
                "教务系统会话已失效且触发风控验证（滑块/验证码/MFA）。\n"
                "自动重登受阻，请在浏览器中登录后执行 'find-score cookie -i' 导入 Cookie。"
            )
        else:
            title = "⚠️ Find-Score 监控异常"
            text = f"成绩监控运行失败：{error}\n若持续失败请检查网络或执行 'find-score check' 排查。"

        try:
            bark = cfg["bark"]
            sent = send_alert(
                bark["key"],
                text,
                title=title,
                server=bark["server"],
                group=bark["group"],
                sound="alarm",
                ttl=bark.get("ttl"),
            )
            if sent:
                status["last_error_notified_at"] = now
                log.info("已发送异常告警通知 (Bark)")
            else:
                log.warning("异常告警通知发送失败 (Bark 接口返回失败)")
        except (KeyError, TypeError, ValueError, RequestException) as notify_err:
            log.warning("发送异常告警通知发生错误: %s", notify_err)

    save_status(status)
