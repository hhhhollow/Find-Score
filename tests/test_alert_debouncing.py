import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from requests import RequestException

from grade_monitor.__main__ import _fetch_grades, main
from grade_monitor.health import handle_failure, record_success
from grade_monitor.session import SessionExpired, SsoVerificationRequired
from grade_monitor.storage import (
    LockContentionError,
    instance_lock,
    load_status,
    save_status,
)


class AlertDebouncingTests(unittest.TestCase):
    def setUp(self) -> None:
        directory = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.enterContext(
            patch("grade_monitor.storage.STATUS_FILE", directory / "status.json")
        )
        self.alert = self.enterContext(
            patch("grade_monitor.health.send_alert", return_value=True)
        )
        self.recovery = self.enterContext(
            patch("grade_monitor.health.send_recovery", return_value=True)
        )
        self.cfg = {
            "bark": {
                "key": "test_key",
                "server": "https://api.day.app",
                "group": "Find-Score",
                "ttl": 600,
            }
        }

    def test_unreadable_health_status_is_preserved(self) -> None:
        with (
            patch("builtins.open", side_effect=PermissionError),
            patch("grade_monitor.health.save_status") as save,
            self.assertRaises(PermissionError),
        ):
            record_success()
        save.assert_not_called()

    def test_alert_at_failure_threshold(self) -> None:
        for settings, threshold in [({}, 2), ({"alert_failure_threshold": 3}, 3)]:
            with self.subTest(settings=settings):
                save_status(
                    {
                        "status": "HEALTHY",
                        "consecutive_failures": "invalid",
                        "last_error_notified_at": "invalid",
                    }
                )
                self.alert.reset_mock()
                for count in range(1, threshold + 1):
                    handle_failure(RuntimeError("网络超时"), self.cfg | settings)
                    status = load_status()
                    self.assertEqual(status["status"], "UNHEALTHY")
                    self.assertEqual(status["consecutive_failures"], count)
                    if count < threshold:
                        self.alert.assert_not_called()
                        self.assertEqual(status["last_error_notified_at"], 0)
                self.alert.assert_called_once()
                self.assertGreater(load_status()["last_error_notified_at"], 0)

    def test_alert_cooldown(self) -> None:
        for settings, hours in [({}, 6), ({"alert_cooldown_hours": 2}, 2)]:
            for elapsed in (hours - 1, hours + 1):
                with self.subTest(settings=settings, elapsed=elapsed):
                    previous = time.time() - elapsed * 3600
                    save_status(
                        {
                            "status": "UNHEALTHY",
                            "consecutive_failures": 50,
                            "last_error_notified_at": previous,
                        }
                    )
                    self.alert.reset_mock()
                    handle_failure(RuntimeError("持续故障"), self.cfg | settings)
                    status = load_status()
                    self.assertEqual(status["status"], "UNHEALTHY")
                    self.assertEqual(status["consecutive_failures"], 51)
                    if elapsed < hours:
                        self.alert.assert_not_called()
                        self.assertEqual(status["last_error_notified_at"], previous)
                    else:
                        self.alert.assert_called_once()
                        self.assertGreater(status["last_error_notified_at"], previous)

    def test_sso_verification_triggers_immediate_alert(self) -> None:
        handle_failure(SsoVerificationRequired("验证码"), self.cfg)
        self.alert.assert_called_once()
        self.assertIn("风控", self.alert.call_args.kwargs["title"])
        self.assertEqual(self.alert.call_args.kwargs["ttl"], 600)
        self.assertIn("Cookie", self.alert.call_args.args[1])

    def test_recovery_notification(self) -> None:
        for previous_error in ("网络超时", " \n"):
            with self.subTest(previous_error=previous_error):
                save_status(
                    {
                        "status": "UNHEALTHY",
                        "last_error": previous_error,
                        "consecutive_failures": 3,
                        "last_error_notified_at": 1,
                    }
                )
                self.recovery.reset_mock()
                record_success(self.cfg)
                self.recovery.assert_called_once()
                push = self.recovery.call_args
                self.assertEqual(push.args[0], "test_key")
                self.assertEqual(push.kwargs["title"], "🟢 Find-Score 恢复正常")
                self.assertEqual(push.kwargs["sound"], "bell")
                self.assertEqual(push.kwargs["ttl"], 600)
                self.assertIn("持续异常次数：3 次", push.args[1])
                self.assertEqual(
                    "已恢复异常" in push.args[1], bool(previous_error.strip())
                )
                status = load_status()
                self.assertEqual(status["status"], "HEALTHY")
                self.assertEqual(status["consecutive_failures"], 0)
                self.assertEqual(status["last_error_notified_at"], 0)
                self.assertIsNone(status["last_error"])

    def test_recovery_resets_status_without_notification(self) -> None:
        for state, notified, cfg in [
            ("HEALTHY", 0, self.cfg),
            ("UNHEALTHY", 0, self.cfg),
            ("UNHEALTHY", "invalid", self.cfg),
            ("UNHEALTHY", 1, None),
        ]:
            with self.subTest(
                state=state, notified=notified, configured=cfg is not None
            ):
                save_status(
                    {
                        "status": state,
                        "consecutive_failures": "invalid",
                        "last_error": "网络超时",
                        "last_error_notified_at": notified,
                    }
                )
                record_success(cfg)
                self.recovery.assert_not_called()
                status = load_status()
                self.assertEqual(status["status"], "HEALTHY")
                self.assertEqual(status["consecutive_failures"], 0)
                self.assertIsNone(status["last_error"])
                self.assertEqual(status["last_error_notified_at"], 0)

    def test_recovery_push_failure_still_resets_status(self) -> None:
        save_status({"status": "UNHEALTHY", "last_error_notified_at": 1})
        self.recovery.side_effect = RequestException("offline")
        with self.assertLogs("find-score", level="WARNING"):
            record_success(self.cfg)
        self.recovery.assert_called_once()
        self.assertEqual(load_status()["status"], "HEALTHY")
        self.assertEqual(load_status()["last_error_notified_at"], 0)


class CheckFailureTests(unittest.TestCase):
    def setUp(self) -> None:
        directory = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.enterContext(
            patch("grade_monitor.storage.LOCK_FILE", directory / "check.lock")
        )
        self.enterContext(
            patch("grade_monitor.storage.STATUS_FILE", directory / "status.json")
        )
        self.enterContext(patch("grade_monitor.__main__.configure_logging"))
        self.enterContext(patch("grade_monitor.__main__.load_config", return_value={}))

    def test_session_expiry_is_logged_and_recorded_under_lock(self) -> None:
        def assert_locked(*_args):
            with self.assertRaises(LockContentionError), instance_lock():
                pass

        error = SessionExpired("重新登录后会话仍无效")
        with (
            patch("grade_monitor.__main__.check_once", side_effect=error),
            patch(
                "grade_monitor.__main__.handle_failure", side_effect=assert_locked
            ) as failure,
            self.assertLogs("find-score", level="ERROR") as logs,
        ):
            self.assertEqual(main(), 1)
        failure.assert_called_once_with(error, {})
        self.assertEqual(logs.records[0].getMessage(), str(error))
        self.assertIsNone(logs.records[0].exc_info)

    def test_status_write_error_returns_failure(self) -> None:
        with (
            patch(
                "grade_monitor.__main__.check_once", side_effect=RuntimeError("offline")
            ),
            patch("grade_monitor.health.save_status", side_effect=OSError("disk full")),
            self.assertLogs("find-score", level="ERROR") as logs,
        ):
            self.assertEqual(main(), 1)
            self.assertIn("disk full", logs.output[-1])

    def test_lock_contention_skips_query_and_status_update(self) -> None:
        with instance_lock(), patch("grade_monitor.__main__.check_once") as check:
            self.assertEqual(main(), 0)
        check.assert_not_called()
        self.assertEqual(load_status(), {})

    def test_fetch_grades_wraps_repeated_session_expired(self) -> None:
        client = Mock()
        client.fetch_all_grades.side_effect = [
            SessionExpired("HTTP 302"),
            SessionExpired("non-JSON"),
        ]
        client.login.return_value = True
        with self.assertRaisesRegex(SessionExpired, "重新登录后会话仍无效"):
            _fetch_grades(client)


if __name__ == "__main__":
    unittest.main()
