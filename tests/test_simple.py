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
    _weighted_average,
    check_once,
    load_cache,
    main,
    run_once,
)
from grade_monitor.config import AppConfig, ConfigError, load_config
from grade_monitor.storage import CACHE_FILE


class ConfigTests(unittest.TestCase):
    def setUp(self) -> None:
        directory = self.enterContext(tempfile.TemporaryDirectory())
        self.path = Path(directory) / "config.json"
        self.raw = {
            "jwxt": {"username": "2024012345", "password": "secret"},
            "bark": {"key": "abc"},
            "interval_minutes": 10,
        }

    def load(self) -> AppConfig:
        self.path.write_text(json.dumps(self.raw), encoding="utf-8")
        return load_config(self.path)

    def test_invalid_config_encoding_is_reported(self) -> None:
        self.path.write_bytes(b"\xff")
        with self.assertRaisesRegex(ConfigError, "UTF-8"):
            load_config(self.path)

    def test_single_user_config(self) -> None:
        cfg = self.load()
        self.assertEqual(cfg["jwxt"]["username"], "2024012345")
        self.assertEqual(cfg["bark"]["server"], "https://api.day.app")
        self.assertNotIn("ttl", cfg["bark"])
        self.assertEqual(cfg["interval_minutes"], 10)
        self.assertEqual(cfg["alert_cooldown_hours"], 6.0)
        self.assertEqual(cfg["alert_failure_threshold"], 2)

        self.raw.update(alert_cooldown_hours=2.5, alert_failure_threshold=3)
        self.raw["bark"]["ttl"] = 600
        cfg = self.load()
        self.assertEqual(cfg["bark"]["ttl"], 600)
        self.assertEqual(cfg["alert_cooldown_hours"], 2.5)
        self.assertEqual(cfg["alert_failure_threshold"], 3)

    def test_invalid_alert_settings(self) -> None:
        for field, values in {
            "alert_cooldown_hours": (0, -1, "invalid", True, 10**400),
            "alert_failure_threshold": (0, -1, 1.5, "invalid", True),
        }.items():
            for value in values:
                with self.subTest(field=field, value=value), self.assertRaisesRegex(ConfigError, field):
                    self.raw[field] = value
                    self.load()
            del self.raw[field]

    def test_invalid_bark_settings(self) -> None:
        for bark, message in [
            ({"key": "///"}, "bark.key"),
            ({"ttl": -1}, "bark.ttl"),
            ({"ttl": True}, "bark.ttl"),
            ({"server": "http://api.day.app"}, "https"),
            ({"server": "https://["}, "bark.server"),
            ({"server": "https://:443"}, "bark.server"),
            ({"server": "https://example.com:abc"}, "bark.server"),
            ({"server": "https://example.com:65536"}, "bark.server"),
        ]:
            with self.subTest(bark=bark), self.assertRaisesRegex(ConfigError, message):
                self.raw["bark"] = {"key": "abc"} | bark
                self.load()

    def test_multi_user_config_is_rejected(self) -> None:
        self.raw = {"users": []}
        with self.assertRaises(ConfigError):
            self.load()


class CoreTests(unittest.TestCase):
    def test_cache_read_error_does_not_reset_baseline(self) -> None:
        with patch("builtins.open", side_effect=PermissionError), self.assertRaises(PermissionError):
            load_cache()

    def test_invalid_cache_encoding_uses_corrupt_cache_recovery(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "cache.json"
            path.write_bytes(b"\xff")
            with patch("grade_monitor.__main__.CACHE_FILE", path), self.assertLogs("find-score"):
                self.assertIsNone(load_cache())

    def test_weighted_average(self) -> None:
        grades = [
            {"score": "90", "credit": "2"},
            {"score": "80", "credit": "1"},
        ]
        self.assertAlmostEqual(_weighted_average(grades), 260 / 3)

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
        load_config_mock.return_value = {"jwxt": {"username": "2024012345", "password": "secret"}}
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
        load_config_mock.return_value = {"jwxt": {"username": "2024012345", "password": "secret"}}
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
