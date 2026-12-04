import io
import json
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import MagicMock, patch

from grade_monitor.__main__ import (
    CheckReport,
    LockContentionError,
    _snapshot,
    _weighted_average,
    check_once,
    main,
    run_once,
)
from grade_monitor.config import ConfigError, load_config
from grade_monitor.storage import CACHE_FILE


class CoreTests(unittest.TestCase):
    def test_snapshot_uses_term_and_course(self) -> None:
        grades = [
            {"_termCode": "2025-2026-2", "courseNo": "A01", "score": "90"},
        ]
        self.assertEqual(_snapshot(grades), {"2025-2026-2|A01": "90"})

    def test_weighted_average(self) -> None:
        grades = [
            {"score": "90", "credit": "2"},
            {"score": "80", "credit": "1"},
        ]
        self.assertAlmostEqual(_weighted_average(grades), 260 / 3)

    def test_single_user_config(self) -> None:
        raw = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {"key": "abc"},
            "interval_minutes": 10,
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(raw), encoding="utf-8")
            cfg = load_config(path)
        self.assertEqual(cfg["jwxt"]["username"], "2024012345")
        self.assertEqual(cfg["bark"]["server"], "https://api.day.app")
        self.assertEqual(cfg["interval_minutes"], 10)
        self.assertEqual(cfg["alert_cooldown_hours"], 6.0)
        self.assertEqual(cfg["alert_failure_threshold"], 2)

    def test_custom_alert_cooldown_hours_config(self) -> None:
        raw = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {"key": "abc"},
            "interval_minutes": 10,
            "alert_cooldown_hours": 2.5,
            "alert_failure_threshold": 3,
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(raw), encoding="utf-8")
            cfg = load_config(path)
        self.assertEqual(cfg["alert_cooldown_hours"], 2.5)
        self.assertEqual(cfg["alert_failure_threshold"], 3)

    def test_invalid_alert_cooldown_hours_is_rejected(self) -> None:
        for invalid in (0, -1, "invalid", True):
            with self.subTest(invalid=invalid):
                raw = {
                    "jwxt": {"username": "2024012345", "password": "secret"},
                    "bark": {"key": "abc"},
                    "alert_cooldown_hours": invalid,
                }
                with tempfile.TemporaryDirectory() as directory:
                    path = Path(directory) / "config.json"
                    path.write_text(json.dumps(raw), encoding="utf-8")
                    with self.assertRaisesRegex(ConfigError, "alert_cooldown_hours"):
                        load_config(path)

    def test_invalid_alert_failure_threshold_is_rejected(self) -> None:
        for invalid in (0, -1, 1.5, "invalid", True):
            with self.subTest(invalid=invalid):
                raw = {
                    "jwxt": {"username": "2024012345", "password": "secret"},
                    "bark": {"key": "abc"},
                    "alert_failure_threshold": invalid,
                }
                with tempfile.TemporaryDirectory() as directory:
                    path = Path(directory) / "config.json"
                    path.write_text(json.dumps(raw), encoding="utf-8")
                    with self.assertRaisesRegex(ConfigError, "alert_failure_threshold"):
                        load_config(path)

    def test_empty_bark_key_after_normalization_is_rejected(self) -> None:
        raw = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {"key": "///"},
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(raw), encoding="utf-8")
            with self.assertRaisesRegex(ConfigError, "bark.key"):
                load_config(path)

    def test_multi_user_config_is_rejected(self) -> None:
        raw = {"users": []}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(raw), encoding="utf-8")
            with self.assertRaises(ConfigError):
                load_config(path)

    def test_malformed_bark_server_is_config_error(self) -> None:
        raw = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {"key": "abc", "server": "https://["},
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(raw), encoding="utf-8")
            with self.assertRaisesRegex(ConfigError, "bark.server"):
                load_config(path)

    def test_plain_http_bark_server_is_rejected(self) -> None:
        raw = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {"key": "abc", "server": "http://api.day.app"},
        }
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(raw), encoding="utf-8")
            with self.assertRaisesRegex(ConfigError, "https"):
                load_config(path)

    @patch("grade_monitor.__main__._send")
    @patch("grade_monitor.__main__.atomic_write_json")
    @patch("grade_monitor.__main__.load_cache")
    @patch("grade_monitor.__main__._fetch_grades")
    @patch("grade_monitor.__main__.JwxtSession")
    @patch("grade_monitor.__main__.load_config")
    def test_cache_is_written_only_after_notified_change(
        self,
        load_config_mock: MagicMock,
        session_class: MagicMock,
        fetch_grades_mock: MagicMock,
        load_cache_mock: MagicMock,
        write_json_mock: MagicMock,
        send_mock: MagicMock,
    ) -> None:
        load_config_mock.return_value = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {
                "key": "abc",
                "server": "https://api.day.app",
                "group": "Find-Score",
                "sound": "bell",
            },
            "interval_minutes": 20,
        }
        session_class.return_value.__enter__.return_value.login.return_value = True
        fetch_grades_mock.return_value = [
            {"_termCode": "2025-2026-2", "courseNo": "A01", "score": "90"},
        ]
        load_cache_mock.return_value = {
            "2025-2026-2|A01": "90",
            "2025-2026-2|B01": "80",
        }

        self.assertTrue(run_once())
        write_json_mock.assert_not_called()
        send_mock.assert_not_called()

        fetch_grades_mock.return_value.append(
            {"_termCode": "2025-2026-2", "courseNo": "C01", "score": "95"},
        )
        send_mock.return_value = False
        with self.assertRaisesRegex(RuntimeError, "缓存未更新"):
            run_once()
        write_json_mock.assert_not_called()

        send_mock.return_value = True
        self.assertTrue(run_once())
        self.assertEqual(send_mock.call_count, 2)
        write_json_mock.assert_called_once_with(
            CACHE_FILE,
            {
                "2025-2026-2|A01": "90",
                "2025-2026-2|B01": "80",
                "2025-2026-2|C01": "95",
            },
        )

    def test_logging_setup_failure_returns_error(self) -> None:
        with patch(
            "grade_monitor.__main__.configure_logging",
            side_effect=OSError("log unavailable"),
        ):
            self.assertEqual(main(), 1)

    @patch("grade_monitor.__main__._send")
    @patch("grade_monitor.__main__.load_cache")
    @patch("grade_monitor.__main__._fetch_grades")
    @patch("grade_monitor.__main__.JwxtSession")
    @patch("grade_monitor.__main__.load_config")
    def test_check_once_unchanged_summary_and_optional_notify(
        self,
        load_config_mock: MagicMock,
        session_class: MagicMock,
        fetch_grades_mock: MagicMock,
        load_cache_mock: MagicMock,
        send_mock: MagicMock,
    ) -> None:
        load_config_mock.return_value = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {
                "key": "abc",
                "server": "https://api.day.app",
                "group": "Find-Score",
                "sound": "bell",
            },
            "interval_minutes": 20,
        }
        session_class.return_value.__enter__.return_value.login.return_value = True
        fetch_grades_mock.return_value = [
            {"_termCode": "2025-2026-2", "courseNo": "A01", "score": "90", "credit": "2"},
        ]
        load_cache_mock.return_value = {"2025-2026-2|A01": "90"}

        report = check_once()
        self.assertEqual(report.status, "unchanged")
        self.assertIn("暂无新成绩", report.summary)
        self.assertIn("总加权 90.00", report.summary)
        send_mock.assert_not_called()

        send_mock.return_value = True
        report_notified = check_once(notify_always=True)
        self.assertEqual(report_notified.status, "unchanged")
        self.assertNotIn("Bark 推送失败", report_notified.summary)
        send_mock.assert_called_once()

        send_mock.return_value = False
        report_notify_failed = check_once(notify_always=True)
        self.assertIn("Bark 推送失败", report_notify_failed.summary)

    @patch("grade_monitor.__main__.record_success")
    @patch("grade_monitor.__main__.check_once")
    @patch("grade_monitor.__main__.instance_lock")
    @patch("grade_monitor.__main__.load_config")
    @patch("grade_monitor.__main__.configure_logging")
    def test_manual_main_prints_summary_and_waits_for_lock(
        self,
        _configure_logging: MagicMock,
        load_config_mock: MagicMock,
        instance_lock_mock: MagicMock,
        check_once_mock: MagicMock,
        record_success_mock: MagicMock,
    ) -> None:
        load_config_mock.return_value = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {
                "key": "abc",
                "server": "https://api.day.app",
                "group": "Find-Score",
                "sound": "bell",
            },
            "interval_minutes": 20,
        }
        check_once_mock.return_value = CheckReport(
            status="unchanged",
            summary="✅ 查询完成，暂无新成绩（共 1 门，总加权 90.00）",
            total_courses=1,
            weighted_average=90.0,
        )

        stdout = io.StringIO()
        with redirect_stdout(stdout):
            exit_code = main(manual=True)

        self.assertEqual(exit_code, 0)
        instance_lock_mock.assert_called_once_with(wait_seconds=15.0)
        record_success_mock.assert_called_once()
        self.assertIn("暂无新成绩", stdout.getvalue())

    @patch("grade_monitor.__main__.handle_failure")
    @patch("grade_monitor.__main__.check_once")
    @patch("grade_monitor.__main__.instance_lock")
    @patch("grade_monitor.__main__.load_config")
    @patch("grade_monitor.__main__.configure_logging")
    def test_manual_main_prints_error_and_lock_contention(
        self,
        _configure_logging: MagicMock,
        load_config_mock: MagicMock,
        instance_lock_mock: MagicMock,
        check_once_mock: MagicMock,
        handle_failure_mock: MagicMock,
    ) -> None:
        load_config_mock.return_value = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {
                "key": "abc",
                "server": "https://api.day.app",
                "group": "Find-Score",
                "sound": "bell",
            },
            "interval_minutes": 20,
        }

        instance_lock_mock.side_effect = LockContentionError("busy")
        stdout = io.StringIO()
        with redirect_stdout(stdout):
            self.assertEqual(main(manual=True), 0)
        self.assertIn("后台正在查询中", stdout.getvalue())

        instance_lock_mock.side_effect = None
        check_once_mock.side_effect = RuntimeError("网络超时")
        stderr = io.StringIO()
        with redirect_stderr(stderr):
            self.assertEqual(main(manual=True), 1)
        self.assertIn("网络超时", stderr.getvalue())
        handle_failure_mock.assert_called_once()


if __name__ == "__main__":
    unittest.main()
