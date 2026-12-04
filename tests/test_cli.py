import io
import json
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import patch

import requests

from grade_monitor import cli


class CliTests(unittest.TestCase):
    def test_no_command_runs_one_check(self) -> None:
        with patch.object(cli, "check_main", return_value=7) as check:
            self.assertEqual(cli.main([]), 7)
        check.assert_called_once_with()

    def test_check_command_runs_one_check(self) -> None:
        with patch.object(cli, "check_main", return_value=0) as check:
            self.assertEqual(cli.main(["check"]), 0)
        check.assert_called_once_with()

    def test_check_command_passes_manual_and_notify_flags(self) -> None:
        with patch.object(cli, "check_main", return_value=0) as check:
            self.assertEqual(cli.main(["check", "--manual"]), 0)
        check.assert_called_once_with(manual=True, notify_always=False)

        with patch.object(cli, "check_main", return_value=0) as check:
            self.assertEqual(cli.main(["check", "--manual", "--notify-always"]), 0)
        check.assert_called_once_with(manual=True, notify_always=True)

    def test_service_commands_are_routed(self) -> None:
        for action in ("start", "stop", "restart", "status", "render"):
            with self.subTest(action=action):
                with patch.object(cli, "service_main", return_value=0) as service:
                    self.assertEqual(cli.main([action]), 0)
                service.assert_called_once_with([action])

    def test_config_output_redacts_credentials(self) -> None:
        config = {
            "jwxt": {"username": "2024012345", "password": "secret-password"},
            "bark": {
                "key": "secret-bark-key",
                "server": "https://api.day.app",
                "group": "Find-Score",
                "sound": "bell",
            },
            "interval_minutes": 20,
        }
        output = io.StringIO()
        with (
            patch.object(cli, "load_config", return_value=config),
            redirect_stdout(output),
        ):
            self.assertEqual(cli.main(["config"]), 0)

        text = output.getvalue()
        self.assertIn("2024****45", text)
        self.assertNotIn("secret-password", text)
        self.assertNotIn("secret-bark-key", text)

    def test_logs_show_requested_tail(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "grade_monitor.log"
            path.write_text("one\ntwo\nthree\n", encoding="utf-8")
            output = io.StringIO()
            with patch.object(cli, "LOG_FILE", path), redirect_stdout(output):
                self.assertEqual(cli.main(["logs", "--lines", "2"]), 0)

        self.assertEqual(output.getvalue(), "two\nthree\n")

    def test_test_notify_success(self) -> None:
        config = {
            "jwxt": {"username": "2024012345", "password": "secret-password"},
            "bark": {
                "key": "secret-bark-key",
                "server": "https://api.day.app",
                "group": "Find-Score",
                "sound": "bell",
            },
            "interval_minutes": 20,
        }
        with (
            patch.object(cli, "load_config", return_value=config),
            patch.object(cli, "send_bark", return_value=True) as send_mock,
        ):
            self.assertEqual(cli.main(["test-notify"]), 0)
            send_mock.assert_called_once()

    def test_cookie_status_command(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            cookie_path = Path(directory) / "cookies.json"
            cookie_path.write_text(
                '[{"name": "_WEU", "value": "xyz"}, {"name": "GS_SESSIONID", "value": "123"}]',
                encoding="utf-8",
            )
            output = io.StringIO()
            with patch.object(cli, "COOKIES_FILE", cookie_path), redirect_stdout(output):
                self.assertEqual(cli.main(["cookie"]), 0)

            text = output.getvalue()
            self.assertIn("_WEU=✅", text)
            self.assertIn("GS_SESSIONID=✅", text)

    def test_cookie_import_command(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            cookie_path = Path(directory) / "cookies.json"
            output = io.StringIO()
            with (
                patch.object(cli, "COOKIES_FILE", cookie_path),
                patch.object(cli, "_verify_cookies", return_value=True),
                patch.object(cli, "_read_cookie_input", return_value="_WEU=foo; GS_SESSIONID=bar"),
                redirect_stdout(output),
            ):
                ret = cli.main(["cookie", "-i"])
                self.assertEqual(ret, 0)
                self.assertTrue(cookie_path.is_file())

            text = output.getvalue()
            self.assertIn("已成功保存", text)
            self.assertIn("校验成功", text)

    def test_cookie_import_failure_preserves_existing_session(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            cookie_path = Path(directory) / "cookies.json"
            original = '[{"name": "_WEU", "value": "working"}]'
            cookie_path.write_text(original, encoding="utf-8")

            with (
                patch.object(cli, "COOKIES_FILE", cookie_path),
                patch.object(cli, "_verify_cookies", return_value=False),
                patch.object(cli, "_read_cookie_input", return_value="_WEU=expired; GS_SESSIONID=bad"),
            ):
                ret = cli.main(["cookie", "-i"])

            self.assertEqual(ret, 1)
            self.assertEqual(cookie_path.read_text(encoding="utf-8"), original)

    def test_cookie_on_command_line_is_refused(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            cookie_path = Path(directory) / "cookies.json"
            with (
                patch.object(cli, "COOKIES_FILE", cookie_path),
                patch.object(cli, "_verify_cookies") as verify,
                redirect_stderr(io.StringIO()) as err,
            ):
                ret = cli.main(["cookie", "-i", "_WEU=foo"])

            self.assertEqual(ret, 2)
            self.assertIn("不再支持", err.getvalue())
            verify.assert_not_called()
            self.assertFalse(cookie_path.exists())

    def test_cookie_import_reads_piped_stdin(self) -> None:
        fake_stdin = io.StringIO('[{"name": "_WEU", "value": "x", "domain": "jwxt.bistu.edu.cn"}]\n')
        fake_stdin.isatty = lambda: False  # type: ignore[method-assign]
        with patch.object(sys, "stdin", fake_stdin):
            raw = cli._read_cookie_input()
        self.assertIsNotNone(raw)
        self.assertEqual(cli._parse_cookie_input(raw or "")[0]["name"], "_WEU")

    def test_cookie_import_rejects_foreign_or_empty_domain(self) -> None:
        for domain in ("", "evil.com", "bistu.edu.cn.evil.com", "notbistu.edu.cn"):
            with self.subTest(domain=domain), self.assertRaisesRegex(ValueError, "domain"):
                cli._parse_cookie_input(
                    json.dumps([{"name": "TGC", "value": "x", "domain": domain}])
                )

        parsed = cli._parse_cookie_input(
            json.dumps([{"name": "TGC", "value": "x", "domain": ".sso.bistu.edu.cn"}])
        )
        self.assertEqual(parsed[0]["domain"], ".sso.bistu.edu.cn")

    def test_cookie_clear_command(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            cookie_path = Path(directory) / "cookies.json"
            cookie_path.write_text("[]", encoding="utf-8")
            output = io.StringIO()
            with patch.object(cli, "COOKIES_FILE", cookie_path), redirect_stdout(output):
                ret = cli.main(["cookie", "--clear"])
                self.assertEqual(ret, 0)
                self.assertFalse(cookie_path.exists())

    @patch("grade_monitor.cli.time.sleep")
    @patch("requests.Session.post")
    def test_verify_cookies_retries_on_network_error(
        self,
        mock_post: unittest.mock.MagicMock,
        mock_sleep: unittest.mock.MagicMock,
    ) -> None:
        mock_success = unittest.mock.MagicMock()
        mock_success.status_code = 200
        mock_success.headers = {"Content-Type": "application/json;charset=UTF-8"}
        mock_success.json.return_value = {"code": "0"}

        mock_post.side_effect = [requests.RequestException("Connection reset"), mock_success]

        cookies = [{"name": "_WEU", "value": "xyz"}]
        result = cli._verify_cookies(cookies, retries=2)
        self.assertTrue(result)
        self.assertEqual(mock_post.call_count, 2)
        mock_sleep.assert_called_once_with(1)

    @patch("grade_monitor.cli.time.sleep")
    @patch("requests.Session.post")
    def test_verify_cookies_aborts_on_auth_failure(
        self,
        mock_post: unittest.mock.MagicMock,
        mock_sleep: unittest.mock.MagicMock,
    ) -> None:
        mock_unauth = unittest.mock.MagicMock()
        mock_unauth.status_code = 401

        mock_post.return_value = mock_unauth

        cookies = [{"name": "_WEU", "value": "xyz"}]
        result = cli._verify_cookies(cookies, retries=2)
        self.assertFalse(result)
        self.assertEqual(mock_post.call_count, 1)
        mock_sleep.assert_not_called()


if __name__ == "__main__":
    unittest.main()
