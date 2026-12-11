"""Monitor health, failure alerts and recovery notifications."""

import logging
import math
import time

from requests import RequestException

from .config import (
    DEFAULT_ALERT_COOLDOWN_HOURS,
    DEFAULT_ALERT_FAILURE_THRESHOLD,
    AppConfig,
)
from .notify import send_alert, send_recovery
from .session import SsoVerificationRequired
from .storage import load_status, save_status

log = logging.getLogger("find-score")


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
