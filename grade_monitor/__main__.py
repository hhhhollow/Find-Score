"""Run one grade check and exit."""

import json
import logging
import math
import os
import re
import sys
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from logging.handlers import RotatingFileHandler
from typing import Literal

from requests import RequestException

from .config import AppConfig, ConfigError, load_config
from .health import handle_failure, record_success
from .notify import send_bark
from .session import (
    ApiError,
    Grade,
    JwxtSession,
    SessionExpired,
    SsoVerificationRequired,
)
from .storage import (
    CACHE_FILE,
    COOKIES_FILE,
    LOG_FILE,
    LockContentionError,
    atomic_write_json,
    instance_lock,
)

log = logging.getLogger("find-score")
_YEAR_NAMES = ["大一", "大二", "大三", "大四", "大五", "大六", "大七"]
_SEM_NAMES = {"1": "第一学期", "2": "第二学期", "3": "小学期"}


def configure_logging() -> None:
    if log.handlers:
        return
    log.setLevel(logging.INFO)
    formatter = logging.Formatter(
        "%(asctime)s %(levelname)s %(message)s",
        "%Y-%m-%d %H:%M:%S",
    )
    if sys.stderr.isatty():
        console = logging.StreamHandler()
        console.setFormatter(formatter)
        log.addHandler(console)
    file_handler = RotatingFileHandler(
        LOG_FILE,
        maxBytes=2 * 1024 * 1024,
        backupCount=2,
        encoding="utf-8",
    )
    file_handler.setFormatter(formatter)
    log.addHandler(file_handler)


@dataclass(frozen=True)
class CheckReport:
    status: Literal["initialized", "unchanged", "changed"]
    summary: str
    total_courses: int
    weighted_average: float | None
    changed_count: int = 0


def _cache_key(grade: Grade) -> str:
    term = str(grade.get("_termCode") or "").strip()
    course = (
        str(grade.get("courseNo") or "").strip()
        or str(grade.get("WID") or "").strip()
        or str(grade.get("courseName") or "").strip()
    )
    return f"{term}|{course}"


def _resolve_grade_entries(
    grades: Sequence[Grade],
    old_snapshot: Mapping[str, str] | None,
) -> list[tuple[str, Grade]]:
    groups: dict[str, list[tuple[int, Grade]]] = {}
    for index, grade in enumerate(grades):
        groups.setdefault(_cache_key(grade), []).append((index, grade))

    resolved: dict[int, str] = {}
    used_keys: set[str] = set()
    for base_key, group in groups.items():
        if len(group) == 1:
            index, _ = group[0]
            resolved[index] = base_key
            used_keys.add(base_key)
            continue

        # Preserve an existing base_key entry so legacy caches do not re-alert.
        legacy_index: int | None = None
        if old_snapshot is not None and base_key in old_snapshot:
            legacy_score = old_snapshot[base_key]
            legacy_index = next(
                (idx for idx, g in group if str(g.get("score", "")) == legacy_score),
                None,
            )
            if legacy_index is None:
                legacy_index = next(
                    (
                        idx
                        for idx, g in group
                        if not (
                            str(g.get("WID") or "").strip()
                            and f"{base_key}|{str(g.get('WID') or '').strip()}" in old_snapshot
                        )
                    ),
                    group[0][0],
                )
            resolved[legacy_index] = base_key
            used_keys.add(base_key)

        for pos, (index, grade) in enumerate(group, start=1):
            if index == legacy_index:
                continue
            wid = str(grade.get("WID") or "").strip()
            candidate = f"{base_key}|{wid}" if wid else f"{base_key}#{pos}"
            key = candidate
            suffix = 2
            while key in used_keys:
                key = f"{candidate}#{suffix}"
                suffix += 1
            resolved[index] = key
            used_keys.add(key)

    return [(resolved[index], grade) for index, grade in enumerate(grades)]


def load_cache() -> dict[str, str] | None:
    try:
        with open(CACHE_FILE, encoding="utf-8") as file:
            data = json.load(file)
    except FileNotFoundError:
        return None
    except ValueError:
        log.warning("成绩缓存损坏，将重新建立基线")
        return None

    if not isinstance(data, dict) or not all(
        isinstance(key, str) and isinstance(value, str)
        for key, value in data.items()
    ):
        log.warning("成绩缓存格式无效，将重新建立基线")
        return None
    return data


def _parse_entry_year(student_id: str) -> int:
    match = re.match(r"^(\d{4})", student_id)
    return int(match.group(1)) if match else 2024


def _format_term(term_code: str, entry_year: int) -> str:
    match = re.match(r"(\d{4})-(\d{4})-(\d+)", term_code or "")
    if not match:
        return term_code or ""
    start_year, _, semester = match.groups()
    year_index = int(start_year) - entry_year + 1
    year_name = (
        _YEAR_NAMES[year_index - 1]
        if 1 <= year_index <= len(_YEAR_NAMES)
        else f"第{year_index}学年"
    )
    return year_name + _SEM_NAMES.get(semester, f"第{semester}学期")


def _number(value: object) -> float | None:
    try:
        result = float(str(value).strip())
    except (TypeError, ValueError):
        return None
    return result if math.isfinite(result) else None


def _weighted_average(grades: Sequence[Grade]) -> float | None:
    total = 0.0
    credits = 0.0
    for grade in grades:
        score = _number(grade.get("score"))
        credit = _number(grade.get("credit"))
        if score is None or credit is None or credit <= 0:
            continue
        total += score * credit
        credits += credit
    return total / credits if credits else None


def _enrich_grade(client: JwxtSession, grade: Grade) -> None:
    if not grade.get("_hasItemScores"):
        return
    try:
        details = client.fetch_grade_details(str(grade.get("WID", "")))
    except (RequestException, SessionExpired, ApiError):
        return
    for item in details.get("itemScores", []):
        code = item.get("code")
        if code == "PSCJ":
            grade["usualScore"] = item.get("value", "")
        elif code == "QMCJ":
            grade["finalScore"] = item.get("value", "")


def _format_grade(grade: Grade, entry_year: int, old_score: str | None = None) -> str:
    lines = [str(grade.get("courseName", "未知课程"))]
    term = str(grade.get("_termCode", ""))
    if term:
        lines.append(f"学期：{_format_term(term, entry_year)}")
    usual = grade.get("usualScore")
    if usual not in (None, ""):
        lines.append(f"平时成绩：{usual}")
    final = grade.get("finalScore")
    if final not in (None, ""):
        lines.append(f"期末成绩：{final}")
    score = grade.get("score", "")
    if old_score is None:
        lines.append(f"总成绩：{score}")
    else:
        lines.append(f"总成绩：{old_score} → {score}")
    credit = grade.get("credit")
    if credit not in (None, ""):
        lines.append(f"学分：{credit}")
    return "\n".join(lines)


def _fetch_grades(client: JwxtSession) -> list[Grade]:
    try:
        return client.fetch_all_grades()
    except SessionExpired:
        if not client.login():
            raise RuntimeError("教务系统登录失败")
        try:
            return client.fetch_all_grades()
        except SessionExpired as error:
            raise SessionExpired(f"重新登录后会话仍无效 ({error})") from error


def _send(cfg: AppConfig, text: str, title: str) -> bool:
    return send_bark(text=text, title=title, **cfg["bark"])


def check_once(cfg: AppConfig | None = None, *, notify_always: bool = False) -> CheckReport:
    if cfg is None:
        cfg = load_config()
    jwxt = cfg["jwxt"]

    with JwxtSession(jwxt["username"], jwxt["password"], COOKIES_FILE) as client:
        if not COOKIES_FILE.exists() and not client.login():
            raise RuntimeError("教务系统登录失败")

        grades = _fetch_grades(client)
        if not grades:
            raise RuntimeError("成绩接口返回空列表")

        old_snapshot = load_cache()
        entries = _resolve_grade_entries(grades, old_snapshot)
        new_snapshot = {key: str(grade.get("score", "")) for key, grade in entries}
        average = _weighted_average(grades)

        if old_snapshot is None:
            if not _send(
                cfg,
                f"成绩监控已初始化，已缓存 {len(grades)} 门课程。",
                "Find-Score",
            ):
                raise RuntimeError("Bark 初始化通知失败")
            atomic_write_json(CACHE_FILE, new_snapshot)
            log.info("初始化完成，共 %d 门课程", len(grades))
            return CheckReport(
                status="initialized",
                summary=f"✅ 成绩监控已初始化，已缓存 {len(grades)} 门课程。",
                total_courses=len(grades),
                weighted_average=average,
            )

        new_grades: list[Grade] = []
        updated_grades: list[tuple[Grade, str]] = []
        for key, grade in entries:
            score = str(grade.get("score", ""))
            if key not in old_snapshot:
                new_grades.append(grade)
            elif old_snapshot[key] != score:
                updated_grades.append((grade, old_snapshot[key]))

        if not new_grades and not updated_grades:
            avg_suffix = f"，总加权 {average:.2f}" if average is not None else ""
            summary = f"✅ 查询完成，暂无新成绩（共 {len(grades)} 门{avg_suffix}）"
            log.info("没有成绩变化")
            if notify_always and not _send(cfg, summary, "Find-Score 查询完成"):
                log.warning("手动查询回执通知发送失败 (Bark)")
                summary += "（⚠️ Bark 推送失败）"
            return CheckReport(
                status="unchanged",
                summary=summary,
                total_courses=len(grades),
                weighted_average=average,
            )

        entry_year = _parse_entry_year(jwxt["username"])
        sections: list[str] = []

        if new_grades:
            for grade in new_grades:
                _enrich_grade(client, grade)
            sections.append(
                f"🎓 新成绩 {len(new_grades)} 门\n\n"
                + "\n\n".join(_format_grade(grade, entry_year) for grade in new_grades)
            )

        if updated_grades:
            for grade, _old_score in updated_grades:
                _enrich_grade(client, grade)
            sections.append(
                f"🔄 成绩变更 {len(updated_grades)} 门\n\n"
                + "\n\n".join(
                    _format_grade(grade, entry_year, old_score)
                    for grade, old_score in updated_grades
                )
            )

        if average is not None:
            sections.append(f"📊 总加权平均分：{average:.2f}")

        body = "\n\n".join(sections)
        if not _send(cfg, body, "🎓 成绩提醒"):
            raise RuntimeError("Bark 通知失败；缓存未更新，下次会重试")

        atomic_write_json(CACHE_FILE, old_snapshot | new_snapshot)
        changed_count = len(new_grades) + len(updated_grades)
        log.info("已发送 %d 条成绩变化", changed_count)
        return CheckReport(
            status="changed",
            summary=body,
            total_courses=len(grades),
            weighted_average=average,
            changed_count=changed_count,
        )


def run_once(cfg: AppConfig | None = None) -> bool:
    check_once(cfg)
    return True


def _run_check(cfg: AppConfig, *, manual: bool, notify_always: bool) -> int:
    try:
        report = check_once(cfg, notify_always=notify_always)
    except Exception as error:
        if isinstance(error, (ConfigError, OSError, RuntimeError, SessionExpired)):
            log.error("%s", error)
        else:
            log.exception("查询失败")
        if manual:
            if isinstance(error, SsoVerificationRequired):
                print("⚠️ 教务系统触发风控验证，请在电脑端重新导入 Cookie", file=sys.stderr)
            else:
                print(f"❌ 查询失败：{error}", file=sys.stderr)
        handle_failure(error, cfg)
        return 1

    record_success(cfg)
    if manual:
        print(report.summary)
    return 0


def main(*, manual: bool = False, notify_always: bool = False) -> int:
    os.umask(0o077)
    try:
        configure_logging()
        cfg = load_config()
        with instance_lock(wait_seconds=15.0 if manual else 0.0):
            return _run_check(cfg, manual=manual, notify_always=notify_always)
    except LockContentionError as error:
        log.info("%s，跳过本次执行", error)
        if manual:
            print("⏳ 后台正在查询中，请稍后再试")
        return 0
    except (ConfigError, OSError) as error:
        log.error("运行失败: %s", error)
        if manual:
            print(f"❌ 运行失败：{error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
