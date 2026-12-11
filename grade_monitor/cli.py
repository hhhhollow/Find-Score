"""Unified command-line interface for Find-Score."""

import argparse
import json
import os
import sys
import time
from collections.abc import Sequence
from importlib.metadata import PackageNotFoundError, version
from urllib.parse import urlsplit

import requests

from .__main__ import main as check_main
from .config import ConfigError, load_config
from .health import evaluate_health, format_health_status
from .notify import send_bark
from .service import main as service_main
from .session import (
    JWXT_HOST,
    TRUSTED_DOMAIN,
    _build_session,
    normalize_cookie_domain,
    set_secure_cookie,
)
from .storage import (
    CONFIG_FILE,
    COOKIES_FILE,
    LOG_FILE,
    LockContentionError,
    atomic_write_json,
    instance_lock,
    load_status,
)

_SERVICE_ACTIONS = ("start", "stop", "restart", "status", "render")


def _version() -> str:
    try:
        return version("find-score")
    except PackageNotFoundError:
        return "dev"


def _mask_username(username: str) -> str:
    if len(username) <= 4:
        return "*" * len(username)
    prefix_len = min(4, max(1, len(username) - 3))
    hidden_len = len(username) - prefix_len - 2
    return f"{username[:prefix_len]}{'*' * hidden_len}{username[-2:]}"


def _show_config() -> int:
    print(f"配置文件: {CONFIG_FILE}")
    try:
        cfg = load_config()
    except (ConfigError, OSError) as error:
        print(f"配置状态: 无效 ({error})", file=sys.stderr)
        return 1

    print("配置状态: 有效")
    print(f"学号: {_mask_username(cfg['jwxt']['username'])}")
    print(f"查询间隔: {cfg['interval_minutes']} 分钟")
    cooldown = cfg.get("alert_cooldown_hours")
    if cooldown is not None:
        print(f"告警冷却: {cooldown:g} 小时")
    threshold = cfg.get("alert_failure_threshold")
    if threshold is not None:
        print(f"告警阈值: 连续失败 {threshold} 次")
    bark = cfg["bark"]
    print(f"Bark: {bark['server']} | {bark['group']} | {bark['sound']}")
    heartbeat_url = cfg.get("heartbeat_url")
    if heartbeat_url:
        parsed_heartbeat = urlsplit(heartbeat_url)
        origin = f"{parsed_heartbeat.scheme}://{parsed_heartbeat.netloc.rsplit('@', 1)[-1]}"
        print(f"外部心跳: {origin}")

    try:
        status = load_status()
    except OSError as error:
        print(f"读取健康状态失败：{error}", file=sys.stderr)
        return 1
    if status:
        health = evaluate_health(status, cfg["interval_minutes"])
        print(f"健康状态: {format_health_status(health)}")
        if status.get("last_success_at"):
            print(f"上次成功: {status['last_success_at']}")
        if status.get("last_error"):
            print(f"最近异常: {status['last_error']}")
    return 0


def _show_logs(lines: int) -> int:
    try:
        content = LOG_FILE.read_text(encoding="utf-8", errors="replace").splitlines()
    except FileNotFoundError:
        print(f"暂无日志: {LOG_FILE}")
        return 0
    except OSError as error:
        print(f"读取日志失败: {error}", file=sys.stderr)
        return 1

    selected = content[-lines:] if lines else content
    if selected:
        print("\n".join(selected))
    return 0


def _test_notify() -> int:
    try:
        cfg = load_config()
    except (ConfigError, OSError) as error:
        print(f"❌ 配置加载失败: {error}", file=sys.stderr)
        return 1

    bark = cfg["bark"]
    print(f"正在向 Bark 发送测试通知: {bark['server']} (Group: {bark['group']})...")
    ok = send_bark(
        text="这是一条来自 Find-Score 的测试通知，通道工作正常！🎉",
        title="Find-Score 测试通知",
        **bark,
    )
    if ok:
        print("✅ Bark 测试通知发送成功！请检查手机端 Bark。")
        return 0
    else:
        print("❌ Bark 测试通知发送失败，请检查 key 与网络连接。", file=sys.stderr)
        return 1


def _cookie_entry(name: object, value: object, domain: object = JWXT_HOST, path: object = "/") -> dict[str, str]:
    cookie_name = str(name).strip()
    if not cookie_name:
        raise ValueError("Cookie 名称不能为空")
    cookie_domain = normalize_cookie_domain(domain)
    if cookie_domain is None:
        raise ValueError(f"Cookie {cookie_name} 的 domain 必须属于 {TRUSTED_DOMAIN}（当前: {domain!r}）")
    return {
        "name": cookie_name,
        "value": str(value),
        "domain": cookie_domain,
        "path": str(path or "/"),
    }


def _parse_cookie_input(raw: str) -> list[dict[str, str]]:
    raw = raw.strip()
    if not raw:
        raise ValueError("输入的 Cookie 不能为空")

    result: list[dict[str, str]] = []
    if raw.startswith(("[", "{")):
        data = json.loads(raw)
        if not data:
            raise ValueError("输入的 Cookie 不能为空")
        if isinstance(data, dict):
            return [_cookie_entry(k, v) for k, v in data.items()]
        for item in data:
            if not isinstance(item, dict) or "name" not in item or "value" not in item:
                raise ValueError("Cookie 数组的每项都必须包含 name 和 value")
            result.append(
                _cookie_entry(
                    item["name"], item["value"], item.get("domain", JWXT_HOST), item.get("path", "/")
                )
            )
        return result

    for part in raw.split(";"):
        part = part.strip()
        if not part or "=" not in part:
            continue
        key, val = part.split("=", 1)
        result.append(_cookie_entry(key, val.strip()))
    if not result:
        raise ValueError("未能解析出任何有效 Cookie，请检查格式")
    return result


def _verify_cookies(cookies_list: list[dict[str, str]], retries: int = 2) -> bool:
    s = _build_session()
    try:
        for c in cookies_list:
            domain = normalize_cookie_domain(c.get("domain", JWXT_HOST))
            if domain is None:
                return False
            set_secure_cookie(s.cookies, c["name"], c["value"], domain, c.get("path", "/"))
        s.headers.update(
            {
                "User-Agent": (
                    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
                    "AppleWebKit/537.36 (KHTML, like Gecko) "
                    "Chrome/124.0.0.0 Safari/537.36"
                ),
                "Referer": "https://jwxt.bistu.edu.cn/jwapp/sys/homeapp/home/index.html?contextPath=/jwapp",
            }
        )
        attempts = max(1, retries)
        for attempt in range(attempts):
            try:
                r = s.post(
                    "https://jwxt.bistu.edu.cn/jwapp/sys/cjzhcxapp/modules/wdcj/cxwdcj.do",
                    data={"pageSize": "1", "pageNumber": "1"},
                    timeout=(5.0, 10.0),
                    allow_redirects=False,
                )
                if r.status_code in (301, 302, 401, 403):
                    return False
                if r.status_code == 200 and "json" in r.headers.get("Content-Type", "").lower():
                    payload = r.json()
                    return isinstance(payload, dict) and payload.get("code") == "0"
            except requests.RequestException:
                if attempt + 1 >= attempts:
                    return False
                time.sleep(1)
            except ValueError:
                return False
        return False
    finally:
        s.close()


def _read_cookie_input() -> str | None:
    """Read cookies from an interactive prompt or a pipe, never from argv."""
    if not sys.stdin.isatty():
        return sys.stdin.read()
    print("请粘贴浏览器中的教务系统 Cookie（支持 JSON 数组或 'k1=v1; k2=v2' 格式）：")
    try:
        return input()
    except (EOFError, KeyboardInterrupt):
        print("\n已取消输入。")
        return None


def _handle_cookie(args: argparse.Namespace) -> int:
    if getattr(args, "raw_cookie", None):
        print(
            "❌ 出于安全考虑不再支持在命令行参数中传入 Cookie（会留在 shell 历史和进程列表中）。\n"
            "   请执行 `find-score cookie -i` 后粘贴，或 `pbpaste | find-score cookie -i`。\n"
            "   建议从 shell 历史中删除刚才的命令。",
            file=sys.stderr,
        )
        return 2

    if getattr(args, "clear", False):
        with instance_lock(wait_seconds=15.0):
            try:
                COOKIES_FILE.unlink()
                print(f"🗑️ 已删除本地 Cookie 文件: {COOKIES_FILE}")
            except FileNotFoundError:
                print(f"本地 Cookie 文件不存在: {COOKIES_FILE}")
        return 0

    if getattr(args, "import_cookie", False):
        raw = _read_cookie_input()
        if raw is None:
            return 1

        try:
            parsed = _parse_cookie_input(raw)
        except ValueError as err:
            print(f"❌ 解析失败: {err}", file=sys.stderr)
            return 1

        print("正在校验 Cookie 有效性...")
        if not _verify_cookies(parsed):
            print(
                "❌ Cookie 校验失败，未覆盖本地 Cookie；请重新登录教务系统后再导入。",
                file=sys.stderr,
            )
            return 1

        with instance_lock(wait_seconds=15.0):
            atomic_write_json(COOKIES_FILE, parsed)
        print(f"💾 已成功保存 {len(parsed)} 个 Cookie 至: {COOKIES_FILE}")
        print("✅ 校验成功：Cookie 有效，教务系统鉴权通过！")
        return 0

    # Default: show cookie status
    print(f"Cookie 文件: {COOKIES_FILE}")
    try:
        with open(COOKIES_FILE, encoding="utf-8") as file:
            data = json.load(file)
            modified = os.fstat(file.fileno()).st_mtime
    except FileNotFoundError:
        print("状态: 未创建 (尚未登录或已清理)")
        return 0
    except (OSError, ValueError) as err:
        print(f"状态: 文件损坏 ({err})", file=sys.stderr)
        return 1

    if isinstance(data, dict):
        names = list(data)
    elif isinstance(data, list):
        names = [c.get("name") for c in data if isinstance(c, dict) and "name" in c]
    else:
        print("状态: 格式无效 (必须为 JSON 列表或对象)")
        return 1

    has_weu = "_WEU" in names
    has_gssid = "GS_SESSIONID" in names
    mtime = time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(modified))

    print(f"最后更新: {mtime}")
    print(f"包含项 ({len(names)}): {', '.join(str(n) for n in names)}")
    print(f"关键凭据: _WEU={'✅' if has_weu else '❌'}, GS_SESSIONID={'✅' if has_gssid else '❌'}")
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="find-score",
        description="BISTU 成绩查询与 macOS 后台监控",
    )
    parser.add_argument("--version", action="version", version=f"%(prog)s {_version()}")

    subparsers = parser.add_subparsers(dest="command")
    check_parser = subparsers.add_parser("check", help="立即查询一次成绩")
    check_parser.add_argument(
        "--manual",
        action="store_true",
        help="手动查询模式：输出简洁结果摘要并短暂等待并发锁",
    )
    check_parser.add_argument(
        "--notify-always",
        action="store_true",
        help="无成绩变化时也发送 Bark 回执通知",
    )
    for action in _SERVICE_ACTIONS:
        subparsers.add_parser(action, help=f"后台任务: {action}")

    logs = subparsers.add_parser("logs", help="查看应用日志")
    logs.add_argument("-n", "--lines", type=int, default=30, help="显示最后 N 行（默认 30；0 表示全部）")
    subparsers.add_parser("config", help="检查配置并显示非敏感摘要")
    subparsers.add_parser("test-notify", help="向 Bark 发送一条测试通知")

    cookie_parser = subparsers.add_parser("cookie", help="查看、导入或清理本地会话 Cookie")
    cookie_actions = cookie_parser.add_mutually_exclusive_group()
    cookie_actions.add_argument(
        "-i", "--import",
        dest="import_cookie",
        action="store_true",
        help="导入 Cookie（交互粘贴，或通过管道输入：pbpaste | find-score cookie -i）",
    )
    cookie_parser.add_argument(
        "raw_cookie",
        nargs="?",
        default=None,
        help=argparse.SUPPRESS,
    )
    cookie_actions.add_argument(
        "--clear",
        action="store_true",
        help="删除本地已保存的 Cookie",
    )
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    if args.command is None:
        return check_main()
    if args.command == "check":
        if args.manual or args.notify_always:
            return check_main(manual=args.manual, notify_always=args.notify_always)
        return check_main()
    if args.command in _SERVICE_ACTIONS:
        return service_main([args.command])
    if args.command == "logs":
        if args.lines < 0:
            parser.error("--lines 不能为负数")
        return _show_logs(args.lines)
    if args.command == "config":
        return _show_config()
    if args.command == "test-notify":
        return _test_notify()
    if args.command == "cookie":
        try:
            return _handle_cookie(args)
        except (LockContentionError, OSError) as error:
            print(f"❌ Cookie 操作失败：{error}", file=sys.stderr)
            return 1

    parser.error(f"未知命令: {args.command}")
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
