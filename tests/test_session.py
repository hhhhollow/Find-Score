import json
import ssl
import unittest
import urllib.parse
from unittest.mock import Mock, patch

import requests
from requests.adapters import HTTPAdapter

from grade_monitor.session import (
    GRADE_PAGE_SIZE,
    REQUEST_TIMEOUT,
    ApiError,
    JwxtSession,
    SsoLoginError,
    SsoVerificationRequired,
    _build_session,
)


def _grade_payload(rows: list[object]) -> dict:
    return {"code": "0", "datas": {"cxwdcj": {"rows": rows}}}


class SessionResponseTests(unittest.TestCase):
    def test_missing_rows_is_api_error(self) -> None:
        client = object.__new__(JwxtSession)
        client._post_json = Mock(return_value={"code": "0", "datas": {}})

        with self.assertRaisesRegex(ApiError, "rows"):
            client.fetch_all_grades()

    def test_empty_rows_is_valid_api_shape(self) -> None:
        client = object.__new__(JwxtSession)
        client._post_json = Mock(return_value=_grade_payload([]))

        self.assertEqual(client.fetch_all_grades(), [])

    def test_non_object_row_is_api_error(self) -> None:
        client = object.__new__(JwxtSession)
        client._post_json = Mock(return_value=_grade_payload(["bad"]))

        with self.assertRaisesRegex(ApiError, "rows"):
            client.fetch_all_grades()

    def test_fetch_all_grades_paginates_past_200(self) -> None:
        first_page = [
            {
                "XNXQDM": "2025-2026-2",
                "KCH": f"C{index:03d}",
                "KCM": f"Course {index}",
                "XSZCJ": "90",
                "WID": f"W{index:03d}",
            }
            for index in range(GRADE_PAGE_SIZE)
        ]
        second_page = [
            {
                "XNXQDM": "2025-2026-2",
                "KCH": "C200",
                "KCM": "Course 200",
                "XSZCJ": "91",
                "WID": "W200",
            }
        ]
        client = object.__new__(JwxtSession)
        client._post_json = Mock(
            side_effect=[_grade_payload(first_page), _grade_payload(second_page)]
        )

        grades = client.fetch_all_grades()

        self.assertEqual(len(grades), GRADE_PAGE_SIZE + 1)
        self.assertEqual(grades[-1]["courseNo"], "C200")
        self.assertEqual(client._post_json.call_count, 2)
        self.assertEqual(
            client._post_json.call_args_list[1].args[1]["pageNumber"],
            "2",
        )

    def test_repeated_page_is_rejected(self) -> None:
        page = [
            {
                "XNXQDM": "2025-2026-2",
                "KCH": f"C{index:03d}",
                "XSZCJ": "90",
                "WID": f"W{index:03d}",
            }
            for index in range(GRADE_PAGE_SIZE)
        ]
        client = object.__new__(JwxtSession)
        client._post_json = Mock(
            side_effect=[_grade_payload(page), _grade_payload(page)]
        )

        with self.assertRaisesRegex(ApiError, "重复页面"):
            client.fetch_all_grades()

    def test_sso_handshake_extracts_flow_key(self) -> None:
        client = object.__new__(JwxtSession)
        client.session = Mock()
        cookie_payload = {
            "code": 600901,
            "msg": "没找到TGC",
            "data": {"flowKey": "flow.123456", "service": "https://jwxt.bistu.edu.cn/..."},
        }
        client.session.cookies.get.return_value = urllib.parse.quote(json.dumps(cookie_payload))
        response = Mock(status_code=302)
        client.session.get.return_value = response

        flow_key = client._fetch_sso_handshake()
        self.assertEqual(flow_key, "flow.123456")

    def test_sso_handshake_detects_captcha_risk(self) -> None:
        client = object.__new__(JwxtSession)
        client.session = Mock()
        cookie_payload = {
            "code": 600902,
            "data": {"captcha": "aliyun", "flowKey": "flow.123456"},
        }
        client.session.cookies.get.return_value = urllib.parse.quote(json.dumps(cookie_payload))
        client.session.get.return_value = Mock(status_code=302)

        with self.assertRaises(SsoVerificationRequired):
            client._fetch_sso_handshake()

    def test_sso_handshake_missing_cookie_raises(self) -> None:
        client = object.__new__(JwxtSession)
        client.session = Mock()
        client.session.cookies.get.return_value = None
        client.session.get.return_value = Mock(status_code=200)

        with self.assertRaises(SsoLoginError):
            client._fetch_sso_handshake()

    def test_sso_public_key_success(self) -> None:
        client = object.__new__(JwxtSession)
        client.session = Mock()
        resp = Mock(status_code=200)
        resp.json.return_value = {
            "code": 200,
            "data": {"encrypt": {"algorithm": "sm2", "publicKey": "BN6l0...="}},
        }
        client.session.get.return_value = resp

        self.assertEqual(client._fetch_public_key(), "BN6l0...=")

    def test_sso_submit_login_risk_control_raises_verification(self) -> None:
        client = object.__new__(JwxtSession)
        client.username = "2024012345"
        client.password = "secret"
        client.session = Mock()
        resp = Mock(status_code=200)
        resp.json.return_value = {
            "code": 160065,
            "msg": "请先完成滑动验证码",
            "data": {"captcha": "aliyun"},
        }
        client.session.post.return_value = resp

        with (
            patch("grade_monitor.session.encrypt_sm2", return_value="fake-cipher"),
            self.assertRaises(SsoVerificationRequired),
        ):
            client._submit_login("flow.123", "fake-pub")

    def test_sso_submit_login_bad_credentials_raises_login_error(self) -> None:
        client = object.__new__(JwxtSession)
        client.username = "2024012345"
        client.password = "wrong"
        client.session = Mock()
        resp = Mock(status_code=200)
        resp.json.return_value = {
            "code": 170002,
            "msg": "用户名或密码错误",
            "data": None,
        }
        client.session.post.return_value = resp

        with (
            patch("grade_monitor.session.encrypt_sm2", return_value="fake-cipher"),
            self.assertRaises(SsoLoginError),
        ):
            client._submit_login("flow.123", "fake-pub")

    def test_register_app_context_fails_closed(self) -> None:
        client = object.__new__(JwxtSession)
        client.session = Mock()
        client.session.get.side_effect = requests.RequestException("network")
        self.assertFalse(client._register_app_context())

        client.session.get.side_effect = None
        client.session.get.return_value = Mock(status_code=500)
        self.assertFalse(client._register_app_context())

        client.session.get.return_value = Mock(status_code=200)
        self.assertTrue(client._register_app_context())
        self.assertFalse(client.session.get.call_args.kwargs["allow_redirects"])

    def test_session_adapter_does_not_retry_post(self) -> None:
        session = _build_session()
        try:
            retry = session.get_adapter("https://").max_retries
            self.assertIn("GET", retry.allowed_methods)
            self.assertNotIn("POST", retry.allowed_methods)
        finally:
            session.close()

    def test_grade_post_retries_transient_status(self) -> None:
        client = object.__new__(JwxtSession)
        client.session = Mock()

        transient = Mock(status_code=503, headers={})
        success = Mock(
            status_code=200,
            headers={"Content-Type": "application/json"},
        )
        success.json.return_value = {"code": "0"}
        client.session.post.side_effect = [transient, success]

        with patch("grade_monitor.session.time.sleep") as sleep:
            payload = client._post_json("https://example.invalid/query", {"a": "b"})

        self.assertEqual(payload, {"code": "0"})
        self.assertEqual(client.session.post.call_count, 2)
        sleep.assert_called_once_with(1)

    def test_grade_post_bounds_timeout_and_retries(self) -> None:
        client = object.__new__(JwxtSession)
        client.session = Mock()
        client.session.post.side_effect = requests.ReadTimeout("timed out")

        with (
            patch("grade_monitor.session.time.sleep") as sleep,
            self.assertRaises(requests.ReadTimeout),
        ):
            client._post_json("https://example.invalid/query", {"a": "b"})

        self.assertEqual(client.session.post.call_count, 2)
        self.assertEqual(
            client.session.post.call_args.kwargs["timeout"],
            REQUEST_TIMEOUT,
        )
        sleep.assert_called_once_with(1)

    def test_malformed_details_is_api_error(self) -> None:
        client = object.__new__(JwxtSession)
        client._post_json = Mock(
            return_value={
                "code": "0",
                "datas": {"details": {"itemScores": ["bad"]}},
            },
        )

        with self.assertRaisesRegex(ApiError, "itemScores"):
            client.fetch_grade_details("wid")

    def test_session_adapter_configures_ssl_context(self) -> None:
        session = _build_session()
        try:
            self.assertFalse(session.trust_env)
            adapter = session.get_adapter("https://")
            self.assertIsNotNone(getattr(adapter, "_ssl_context", None))
        finally:
            session.close()

    def test_adapter_recovers_from_missing_issuer_via_aia_and_retries_once(self) -> None:
        session = _build_session()
        self.addCleanup(session.close)
        adapter = session.get_adapter("https://")
        request = requests.Request("POST", "https://jwxt.bistu.edu.cn/test").prepare()

        missing_cert_err = ssl.SSLCertVerificationError(
            1,
            "certificate verify failed: unable to get local issuer certificate",
        )
        missing_cert_err.verify_code = 20
        ssl_error = requests.exceptions.SSLError(missing_cert_err)
        ok_response = Mock(status_code=200)
        new_ctx = Mock()

        with (
            patch.object(HTTPAdapter, "send", side_effect=[ssl_error, ok_response]) as super_send,
            patch(
                "grade_monitor.session.discover_missing_intermediates",
                return_value=["-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----"],
            ) as discover,
            patch("grade_monitor.session._build_ssl_context", return_value=new_ctx),
            patch.object(adapter.poolmanager, "clear") as clear_pool,
        ):
            resp = adapter.send(request)

        self.assertIs(resp, ok_response)
        self.assertEqual(super_send.call_count, 2)
        discover.assert_called_once_with("jwxt.bistu.edu.cn", 443)
        clear_pool.assert_called_once()
        self.assertIs(adapter._ssl_context, new_ctx)

    def test_adapter_does_not_loop_or_chase_non_issuer_ssl_errors(self) -> None:
        session = _build_session()
        self.addCleanup(session.close)
        adapter = session.get_adapter("https://")
        request = requests.Request("GET", "https://jwxt.bistu.edu.cn/test").prepare()

        expired_err = ssl.SSLCertVerificationError(1, "certificate has expired")
        expired_err.verify_code = 10
        with (
            patch.object(
                HTTPAdapter,
                "send",
                side_effect=requests.exceptions.SSLError(expired_err),
            ),
            patch("grade_monitor.session.discover_missing_intermediates") as discover,
            self.assertRaises(requests.exceptions.SSLError),
        ):
            adapter.send(request)
        discover.assert_not_called()

        missing_err = ssl.SSLCertVerificationError(1, "unable to get local issuer certificate")
        missing_err.verify_code = 20
        with (
            patch.object(
                HTTPAdapter,
                "send",
                side_effect=requests.exceptions.SSLError(missing_err),
            ),
            patch(
                "grade_monitor.session.discover_missing_intermediates",
                return_value=[],
            ) as discover,
            self.assertRaises(requests.exceptions.SSLError),
        ):
            adapter.send(request)
        discover.assert_called_once_with("jwxt.bistu.edu.cn", 443)

    def test_login_uses_valid_tgc_without_password_submission(self) -> None:
        client = JwxtSession("2024012345", "secret")
        self.addCleanup(client.close)
        client.session.cookies.set("TGC", "TGT-valid", domain=".sso.bistu.edu.cn", path="/")
        client.session.cookies.set("_WEU", "stale", domain="jwxt.bistu.edu.cn", path="/jwapp/")

        tgc_redirect = Mock(
            status_code=302,
            headers={
                "Location": "https://jwxt.bistu.edu.cn/jwapp/sys/yjsrzfwapp/bistuLogin/casLogin.do?ticket=ST-123"
            },
        )
        ticket_consumed = Mock(
            status_code=200,
            url="https://jwxt.bistu.edu.cn/jwapp/sys/homeapp/index.do",
        )
        app_context = Mock(status_code=200)

        with (
            patch.object(
                client.session,
                "get",
                side_effect=[tgc_redirect, ticket_consumed, app_context],
            ),
            patch.object(client, "_fetch_sso_handshake") as handshake,
            patch.object(client, "_save_cookies") as save_cookies,
        ):
            self.assertTrue(client.login())
            handshake.assert_not_called()
            save_cookies.assert_called_once()
            self.assertEqual(client.session.cookies.get("TGC"), "TGT-valid")
            self.assertIsNone(client.session.cookies.get("_WEU"))

    def test_login_falls_back_to_password_when_tgc_expired(self) -> None:
        client = JwxtSession("2024012345", "secret")
        self.addCleanup(client.close)
        client.session.cookies.set("TGC", "TGT-expired", domain=".sso.bistu.edu.cn", path="/")

        tgc_redirect = Mock(
            status_code=302,
            headers={"Location": "https://sso.bistu.edu.cn?timestamp=123"},
        )
        with (
            patch.object(client.session, "get", return_value=tgc_redirect),
            patch.object(client, "_fetch_sso_handshake", return_value="flow.1") as handshake,
            patch.object(client, "_fetch_public_key", return_value="pub"),
            patch.object(
                client,
                "_submit_login",
                return_value="https://jwxt.bistu.edu.cn/casLogin.do?ticket=ST-456",
            ),
            patch.object(client, "_consume_ticket", return_value=True) as consume,
        ):
            self.assertTrue(client.login())
            handshake.assert_called_once()
            consume.assert_called_once_with(
                "https://jwxt.bistu.edu.cn/casLogin.do?ticket=ST-456"
            )


if __name__ == "__main__":
    unittest.main()
