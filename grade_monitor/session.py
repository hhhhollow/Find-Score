"""BISTU SSO login and grade API access."""

import json
import logging
import re
import ssl
import time
import urllib.parse
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Any, TypedDict

import requests
from requests.adapters import BaseAdapter, HTTPAdapter
from requests.cookies import CookieConflictError, RequestsCookieJar
from urllib3.util.retry import Retry

from .crypto import encrypt_sm2
from .storage import atomic_write_json
from .tls import (
    build_ssl_context,
    discover_missing_intermediates,
    is_missing_issuer_ssl_error,
)

log = logging.getLogger("find-score")

SSO_HOST = "https://sso.bistu.edu.cn"
SSO_LOGIN_URL = f"{SSO_HOST}/login"
SSO_RULES_URL = f"{SSO_HOST}/api/reset/rules"
SSO_SUBMIT_URL = f"{SSO_HOST}/username-password/login"

JWXT_HOST = "jwxt.bistu.edu.cn"
JWXT_BASE = f"https://{JWXT_HOST}"
TRUSTED_DOMAIN = "bistu.edu.cn"
JWXT_SERVICE = f"{JWXT_BASE}/jwapp/sys/yjsrzfwapp/bistuLogin/casLogin.do"
CJZHCXAPP = f"{JWXT_BASE}/jwapp/sys/cjzhcxapp"
CXWDCJ_URL = f"{CJZHCXAPP}/modules/wdcj/cxwdcj.do"
DETAILS_URL = f"{CJZHCXAPP}/api/wdcj/details.do"
USER_AGENT = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
    "AppleWebKit/537.36 (KHTML, like Gecko) "
    "Chrome/124.0.0.0 Safari/537.36"
)
GRADE_PAGE_SIZE = 200
MAX_GRADE_PAGES = 100
CONNECT_TIMEOUT = 5.0
READ_TIMEOUT = 10.0
REQUEST_TIMEOUT: tuple[float, float] = (CONNECT_TIMEOUT, READ_TIMEOUT)
AUTH_TIMEOUT: tuple[float, float] = (CONNECT_TIMEOUT, 15.0)
_TRANSIENT_STATUSES = {502, 503, 504}


class Grade(TypedDict, total=False):
    _termCode: str
    courseNo: str
    courseName: str
    score: str
    credit: str
    WID: str
    _hasItemScores: bool
    usualScore: str
    finalScore: str


class GradeItemScore(TypedDict, total=False):
    code: str
    value: str


class GradeDetails(TypedDict, total=False):
    itemScores: list[GradeItemScore]


class SessionExpired(Exception):
    """The current login session is no longer valid."""


class ApiError(RuntimeError):
    """The grade system returned an invalid business response."""


class SsoLoginError(RuntimeError):
    """SSO 登录失败（认证或网络异常）。"""


class SsoVerificationRequired(SsoLoginError):
    """SSO 触发人机验证码、多因子认证或设备确认等风控。"""


def _text(value: object, default: str = "") -> str:
    if value is None:
        return default
    result = str(value)
    return result if result else default


def _build_ssl_context(extra_pems: Sequence[str] = ()) -> ssl.SSLContext:
    return build_ssl_context(extra_pems=extra_pems)


class UntrustedUrlError(requests.exceptions.InvalidURL):
    """Refused to send a request to a non-HTTPS or non-BISTU URL."""


_DNS_HOST_RE = re.compile(r"^[a-z0-9-]+(?:\.[a-z0-9-]+)*$")


def _is_trusted_host(host: str | None) -> bool:
    if not host:
        return False
    host = host.lower().removesuffix(".")
    if not _DNS_HOST_RE.fullmatch(host):
        return False
    return host == TRUSTED_DOMAIN or host.endswith("." + TRUSTED_DOMAIN)


def is_trusted_url(url: str) -> bool:
    """Only HTTPS URLs on *.bistu.edu.cn (default port) may receive session cookies."""
    try:
        parsed = urllib.parse.urlsplit(url)
        port = parsed.port
    except ValueError:
        return False
    return (
        parsed.scheme.lower() == "https"
        and parsed.username is None
        and parsed.password is None
        and port in (None, 443)
        and _is_trusted_host(parsed.hostname)
    )


def normalize_cookie_domain(domain: object) -> str | None:
    """Return a cookie domain restricted to bistu.edu.cn, or None if unsafe.

    An empty domain would make http.cookiejar send the cookie to every host.
    """
    if not isinstance(domain, str):
        return None
    value = domain.strip().lower()
    if value.startswith("..") or value.endswith("."):
        return None
    host = value.removeprefix(".")
    if not _is_trusted_host(host):
        return None
    return value


def _is_jwxt_url(url: str) -> bool:
    return is_trusted_url(url) and urllib.parse.urlsplit(url).hostname == JWXT_HOST


_TICKET_RE = re.compile(r"(ticket=)[^&\s'\"]+", re.IGNORECASE)


def redact_ticket(text: object) -> str:
    """Hide one-time CAS tickets from error messages, logs and push notifications."""
    return _TICKET_RE.sub(r"\1***", str(text))


class _RefusePlainHTTPAdapter(BaseAdapter):
    """Refuse every plain-HTTP request (including redirects) so cookies never leak."""

    def send(self, request: requests.PreparedRequest, *args: Any, **kwargs: Any) -> requests.Response:
        raise UntrustedUrlError(f"拒绝发送明文 HTTP 请求: {redact_ticket(request.url)}", request=request)

    def close(self) -> None:
        return None


class _BistuHTTPAdapter(HTTPAdapter):
    """HTTPAdapter with strict TLS verification and automatic AIA chain recovery."""

    def __init__(self, *args: Any, **kwargs: Any) -> None:
        self._ssl_context = _build_ssl_context()
        self._aia_attempted: set[tuple[str, int]] = set()
        super().__init__(*args, **kwargs)

    def init_poolmanager(self, *args: Any, **kwargs: Any) -> Any:
        kwargs["ssl_context"] = self._ssl_context
        return super().init_poolmanager(*args, **kwargs)

    def proxy_manager_for(self, *args: Any, **kwargs: Any) -> Any:
        kwargs["ssl_context"] = self._ssl_context
        return super().proxy_manager_for(*args, **kwargs)

    def _refresh_missing_intermediates(self, host: str, port: int) -> bool:
        key = (host.lower(), port)
        if key in self._aia_attempted:
            return False
        self._aia_attempted.add(key)

        pems = discover_missing_intermediates(host, port)
        if not pems:
            return False

        self._ssl_context = _build_ssl_context(extra_pems=pems)
        self.poolmanager.connection_pool_kw["ssl_context"] = self._ssl_context
        self.poolmanager.clear()
        for proxy_pool in self.proxy_manager.values():
            proxy_pool.connection_pool_kw["ssl_context"] = self._ssl_context
            proxy_pool.clear()
        log.info("已通过 AIA 自动补全并缓存 %s 的中间证书 (%d 张)", host, len(pems))
        return True

    def send(
        self,
        request: requests.PreparedRequest,
        stream: bool = False,
        timeout: Any = None,
        verify: bool | str = True,
        cert: Any = None,
        proxies: dict[str, str] | None = None,
    ) -> requests.Response:
        if not is_trusted_url(request.url or ""):
            raise UntrustedUrlError(
                f"拒绝向非 BISTU HTTPS 地址发送请求: {redact_ticket(request.url)}",
                request=request,
            )
        try:
            return super().send(
                request,
                stream=stream,
                timeout=timeout,
                verify=verify,
                cert=cert,
                proxies=proxies,
            )
        except requests.exceptions.SSLError as error:
            if verify is not True or not is_missing_issuer_ssl_error(error):
                raise
            parsed = urllib.parse.urlsplit(request.url or "")
            host = parsed.hostname
            port = parsed.port or 443
            if parsed.scheme.lower() != "https" or not host:
                raise
            if not self._refresh_missing_intermediates(host, port):
                raise
            return super().send(
                request,
                stream=stream,
                timeout=timeout,
                verify=verify,
                cert=cert,
                proxies=proxies,
            )


def _build_session() -> requests.Session:
    """Build a session that automatically retries GET requests only.

    Credential submission is a POST and must never be retried by urllib3.
    Read-only grade POST requests have their own explicit retry loop below.
    """
    session = requests.Session()
    session.trust_env = False
    retry = Retry(
        total=2,
        connect=2,
        read=1,
        status=2,
        backoff_factor=0.5,
        status_forcelist=sorted(_TRANSIENT_STATUSES),
        allowed_methods=frozenset({"GET"}),
    )
    adapter = _BistuHTTPAdapter(max_retries=retry)
    session.mount("https://", adapter)
    session.mount("http://", _RefusePlainHTTPAdapter())
    return session


def set_secure_cookie(
    jar: RequestsCookieJar,
    name: str,
    value: str,
    domain: str,
    path: str = "/",
) -> None:
    """Store a cookie that is only ever sent over HTTPS."""
    jar.set(name, value, domain=domain, path=path or "/", secure=True)


class JwxtSession:
    def __init__(
        self,
        username: str,
        password: str,
        cookies_path: Path | None = None,
    ):
        self.username = username
        self.password = password
        self.cookies_path = cookies_path
        self.session = _build_session()
        self.session.headers.update(
            {
                "User-Agent": USER_AGENT,
                "Referer": f"{JWXT_BASE}/jwapp/sys/homeapp/home/index.html?contextPath=/jwapp",
            }
        )
        if cookies_path and cookies_path.exists():
            self._load_cookies()

    def close(self) -> None:
        self.session.close()

    def __enter__(self) -> "JwxtSession":  # noqa: PYI034 -- Python 3.10 has no typing.Self
        return self

    def __exit__(self, _exc_type: object, _exc_value: object, _traceback: object) -> None:
        self.close()

    def _load_cookies(self) -> None:
        if self.cookies_path is None:
            return
        try:
            with open(self.cookies_path, encoding="utf-8") as file:
                data = json.load(file)
            if isinstance(data, list):
                for cookie in data:
                    if not isinstance(cookie, dict):
                        continue
                    name = str(cookie.get("name", ""))
                    domain = normalize_cookie_domain(cookie.get("domain"))
                    if not name or domain is None:
                        log.warning("忽略 domain 不属于 %s 的 Cookie: %s", TRUSTED_DOMAIN, name)
                        continue
                    set_secure_cookie(
                        self.session.cookies,
                        name,
                        str(cookie.get("value", "")),
                        domain,
                        str(cookie.get("path") or "/"),
                    )
            elif isinstance(data, dict):
                for key, val in data.items():
                    set_secure_cookie(self.session.cookies, str(key), str(val), JWXT_HOST)
            else:
                raise TypeError("cookie 文件必须是数组或字典")
        except (OSError, ValueError, TypeError, KeyError):
            self.session.cookies.clear()

    def _save_cookies(self) -> None:
        if not self.cookies_path:
            return
        data = [
            {
                "name": cookie.name,
                "value": cookie.value,
                "domain": cookie.domain,
                "path": cookie.path,
                "secure": True,
            }
            for cookie in self.session.cookies
            if normalize_cookie_domain(cookie.domain) is not None
        ]
        atomic_write_json(self.cookies_path, data)

    def _get_cookie(self, name: str) -> str | None:
        try:
            return self.session.cookies.get(name)
        except CookieConflictError:
            values = [cookie.value for cookie in self.session.cookies if cookie.name == name and cookie.value]
            return values[-1] if values else None

    def _fetch_sso_handshake(self) -> str:
        """访问 SSO 登录页，提取 flowKey。"""
        try:
            response = self.session.get(
                SSO_LOGIN_URL,
                params={"service": JWXT_SERVICE},
                allow_redirects=False,
                timeout=REQUEST_TIMEOUT,
            )
        except requests.RequestException as err:
            raise SsoLoginError(f"访问 SSO 登录页失败: {err}") from err

        cookie_info_raw = self._get_cookie("COOKIE_INFO")
        if not cookie_info_raw and response.status_code in (301, 302, 303, 307):
            loc = response.headers.get("Location")
            if loc:
                try:
                    self.session.get(urllib.parse.urljoin(SSO_HOST, loc), timeout=REQUEST_TIMEOUT)
                    cookie_info_raw = self._get_cookie("COOKIE_INFO")
                except requests.RequestException:
                    pass

        if not cookie_info_raw:
            raise SsoLoginError("SSO 握手失败：未获取到 COOKIE_INFO")

        try:
            info = json.loads(urllib.parse.unquote(cookie_info_raw))
        except (ValueError, TypeError) as err:
            raise SsoLoginError("SSO 握手失败：COOKIE_INFO 解析失败") from err

        if not isinstance(info, dict):
            raise SsoLoginError("SSO 握手响应结构异常")

        data = info.get("data")
        if isinstance(data, dict):
            if data.get("captcha") or data.get("mfa"):
                raise SsoVerificationRequired(
                    f"SSO 触发风控验证 ({data.get('captcha') or data.get('mfa')})"
                )
            flow_key = data.get("flowKey")
            if flow_key and isinstance(flow_key, str):
                return flow_key

        raise SsoLoginError(f"SSO 握手未返回有效的 flowKey (code={info.get('code')})")

    def _fetch_public_key(self) -> str:
        """获取国密 SM2 公钥。"""
        try:
            response = self.session.get(SSO_RULES_URL, timeout=REQUEST_TIMEOUT)
            response.raise_for_status()
            payload = response.json()
        except requests.RequestException as err:
            raise SsoLoginError(f"获取 SSO 规则配置失败: {err}") from err
        except ValueError as err:
            raise SsoLoginError("SSO 规则配置返回了无效 JSON") from err

        if not isinstance(payload, dict) or payload.get("code") != 200:
            code = payload.get("code") if isinstance(payload, dict) else "?"
            raise SsoLoginError(f"获取 SSO 规则配置失败 (code={code})")

        data = payload.get("data")
        encrypt_info = data.get("encrypt") if isinstance(data, dict) else None
        public_key = encrypt_info.get("publicKey") if isinstance(encrypt_info, dict) else None
        if not public_key or not isinstance(public_key, str):
            raise SsoLoginError("SSO 规则配置未返回有效 publicKey")

        return public_key

    def _submit_login(self, flow_key: str, public_key: str) -> str:
        """提交国密 SM2 加密的凭据，返回 Ticket 消费服务链接。"""
        try:
            encrypted_password = encrypt_sm2(self.password, public_key)
        except Exception as err:
            raise SsoLoginError(f"国密 SM2 密码加密失败: {err}") from err

        payload = {
            "flowKey": flow_key,
            "username": self.username,
            "password": encrypted_password,
        }
        try:
            response = self.session.post(
                SSO_SUBMIT_URL,
                json=payload,
                timeout=AUTH_TIMEOUT,
            )
            response.raise_for_status()
            res = response.json()
        except requests.RequestException as err:
            raise SsoLoginError(f"提交 SSO 凭据网络异常: {err}") from err
        except ValueError as err:
            raise SsoLoginError("SSO 登录响应非 JSON") from err

        if not isinstance(res, dict):
            raise SsoLoginError("SSO 登录响应结构异常")

        code = res.get("code")
        msg = str(res.get("msg", ""))
        data = res.get("data")

        if code == 666666 and isinstance(data, dict):
            service_url = data.get("service")
            if not service_url or not isinstance(service_url, str):
                raise SsoLoginError("SSO 登录成功但未返回 service URL")
            return service_url

        if isinstance(data, dict) and (data.get("captcha") or data.get("mfa")):
            raise SsoVerificationRequired(
                f"SSO 触发人机验证码或风控 ({data.get('captcha') or data.get('mfa')}): {msg}"
            )
        if any(kw in msg for kw in ("验证码", "滑动", "人机", "二次验证", "MFA", "常用设备", "设备")):
            raise SsoVerificationRequired(f"SSO 触发人机验证码或风控: {msg}")

        raise SsoLoginError(f"SSO 登录失败 (code={code}): {msg}")

    def _register_app_context(self) -> bool:
        try:
            response = self.session.get(
                f"{CJZHCXAPP}/*default/index.do",
                params={"THEME": "indigo", "forceApp": "cjzhcxapp"},
                timeout=REQUEST_TIMEOUT,
                allow_redirects=False,
            )
        except requests.RequestException:
            return False
        return 200 <= response.status_code < 300

    def _clear_jwxt_cookies(self) -> None:
        to_remove = [
            (cookie.domain, cookie.path, cookie.name)
            for cookie in self.session.cookies
            if "jwxt.bistu.edu.cn" in (cookie.domain or "")
        ]
        for domain, path, name in to_remove:
            self.session.cookies.clear(domain=domain, path=path, name=name)

    def _consume_ticket(self, service_target: str) -> bool:
        service_target = urllib.parse.urljoin(SSO_HOST, service_target)
        # 密码登录返回的是 SSO 上的相对地址（/login?service=...），随后 302 到教务系统；
        # 起点只允许 *.bistu.edu.cn 的 HTTPS 地址，终点必须是教务系统。
        if not is_trusted_url(service_target):
            raise SsoLoginError("SSO 返回的 service 地址不是 BISTU HTTPS 地址，已拒绝")

        try:
            response = self.session.get(service_target, allow_redirects=True, timeout=AUTH_TIMEOUT)
            response.raise_for_status()
        except requests.RequestException as err:
            raise SsoLoginError(f"消费 SSO Ticket 失败: {redact_ticket(err)}") from err

        if not _is_jwxt_url(response.url or "") or not self._register_app_context():
            final_url = urllib.parse.urlsplit(response.url or "")
            raise SsoLoginError(
                f"教务系统会话注册失败 (当前地址: {final_url.scheme}://{final_url.hostname}{final_url.path})"
            )

        self._save_cookies()
        return True

    def _try_tgc_login(self) -> bool:
        """若存在有效的 SSO TGC Cookie，直接换取 CAS Ticket 续期教务会话。"""
        if not self._get_cookie("TGC"):
            return False

        self._clear_jwxt_cookies()
        try:
            response = self.session.get(
                SSO_LOGIN_URL,
                params={"service": JWXT_SERVICE},
                allow_redirects=False,
                timeout=REQUEST_TIMEOUT,
            )
        except requests.RequestException:
            return False

        if response.status_code not in (301, 302, 303, 307):
            return False

        loc = urllib.parse.urljoin(SSO_HOST, response.headers.get("Location") or "")
        if not _is_jwxt_url(loc) or "ticket=" not in urllib.parse.urlsplit(loc).query:
            return False

        try:
            return self._consume_ticket(loc)
        except SsoLoginError:
            return False

    def login(self) -> bool:
        """优先尝试使用 TGC 免密续期，失败则执行全新 SSO 登录流程。"""
        if self._try_tgc_login():
            return True

        self.session.cookies.clear()
        flow_key = self._fetch_sso_handshake()
        public_key = self._fetch_public_key()
        service_target = self._submit_login(flow_key, public_key)
        return self._consume_ticket(service_target)


    def _post_json(
        self,
        url: str,
        data: dict[str, str] | None = None,
        retries: int = 2,
    ) -> dict[str, object]:
        """POST an idempotent grade query with explicit bounded retries."""
        attempts = max(1, retries)
        for attempt in range(attempts):
            try:
                response = self.session.post(
                    url,
                    data=data or {},
                    timeout=REQUEST_TIMEOUT,
                    allow_redirects=False,
                )
            except requests.RequestException:
                if attempt + 1 >= attempts:
                    raise
                time.sleep(2**attempt)
                continue

            if response.status_code in _TRANSIENT_STATUSES and attempt + 1 < attempts:
                time.sleep(2**attempt)
                continue
            if response.status_code in (301, 302, 401, 403):
                raise SessionExpired(f"HTTP {response.status_code}")

            response.raise_for_status()
            if "json" not in response.headers.get("Content-Type", "").lower():
                raise SessionExpired("non-JSON response")
            try:
                payload = response.json()
            except ValueError as error:
                raise ApiError("API 返回了无效 JSON") from error
            if not isinstance(payload, dict):
                raise ApiError("API 响应顶层必须是对象")
            return payload

        raise ApiError("成绩查询重试耗尽")

    def _fetch_grade_page(self, page_number: int) -> list[Mapping[str, object]]:
        data = self._post_json(
            CXWDCJ_URL,
            {
                "pageSize": str(GRADE_PAGE_SIZE),
                "pageNumber": str(page_number),
            },
        )
        if data.get("code") != "0":
            raise ApiError(f"成绩列表接口失败 (code={data.get('code', '?')})")
        datas = data.get("datas")
        result = datas.get("cxwdcj") if isinstance(datas, dict) else None
        if not isinstance(result, dict) or not isinstance(result.get("rows"), list):
            raise ApiError("成绩列表接口响应缺少 datas.cxwdcj.rows")

        rows = result["rows"]
        if not all(isinstance(row, Mapping) for row in rows):
            raise ApiError("成绩列表接口 rows 必须全部是对象")
        return [row for row in rows if isinstance(row, Mapping)]

    def fetch_all_grades(self) -> list[Grade]:
        """Fetch all pages instead of silently truncating at the first 200 rows."""
        raw_rows: list[Mapping[str, object]] = []
        seen_pages: set[tuple[tuple[str, str, str, str], ...]] = set()

        for page_number in range(1, MAX_GRADE_PAGES + 1):
            rows = self._fetch_grade_page(page_number)
            signature = tuple(
                (
                    _text(row.get("WID")),
                    _text(row.get("KCH")),
                    _text(row.get("XNXQDM")),
                    _text(row.get("XSZCJ")),
                )
                for row in rows
            )
            if rows and signature in seen_pages:
                raise ApiError("成绩列表分页返回了重复页面")
            seen_pages.add(signature)
            raw_rows.extend(rows)

            if len(rows) < GRADE_PAGE_SIZE:
                break
        else:
            raise ApiError(f"成绩列表超过 {MAX_GRADE_PAGES} 页，已停止查询")

        grades: list[Grade] = []
        for row in raw_rows:
            grades.append(
                {
                    "_termCode": _text(row.get("XNXQDM")),
                    "courseNo": _text(row.get("KCH")),
                    "courseName": _text(row.get("KCM"), "未知课程"),
                    "score": _text(row.get("XSZCJ")),
                    "credit": _text(row.get("XF")),
                    "WID": _text(row.get("WID")),
                    "_hasItemScores": bool(row.get("FXCJ")),
                }
            )
        return grades

    def fetch_grade_details(self, wid: str) -> GradeDetails:
        if not wid:
            return {}
        data = self._post_json(DETAILS_URL, {"WID": wid})
        if data.get("code") != "0":
            raise ApiError(f"成绩详情接口失败 (code={data.get('code', '?')})")
        datas = data.get("datas")
        details = datas.get("details") if isinstance(datas, dict) else None
        if not isinstance(details, dict):
            raise ApiError("成绩详情接口响应缺少 datas.details")
        item_scores = details.get("itemScores")
        if item_scores is None:
            return {}
        if not isinstance(item_scores, list) or not all(
            isinstance(item, Mapping) for item in item_scores
        ):
            raise ApiError("成绩详情接口 itemScores 必须是对象数组")
        return {
            "itemScores": [
                {
                    "code": _text(item.get("code")),
                    "value": _text(item.get("value")),
                }
                for item in item_scores
                if isinstance(item, Mapping)
            ]
        }
