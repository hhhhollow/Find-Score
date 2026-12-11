import io
import json
import plistlib
import subprocess
import sys
import tempfile
import time
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import patch

from grade_monitor import service


class LaunchdRuntimeTests(unittest.TestCase):
    def test_render_prefers_stable_project_virtualenv_python(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            project_python = root / ".venv" / "bin" / "python"
            project_python.parent.mkdir(parents=True)
            project_python.write_text("#!/bin/sh\n", encoding="utf-8")
            project_python.chmod(0o755)

            with (
                patch.object(service, "BASE_DIR", root),
                patch.object(service.sys, "platform", "darwin"),
            ):
                payload = plistlib.loads(service.render_plist(20))

        self.assertEqual(payload["ProgramArguments"][0], str(project_python.absolute()))
        self.assertEqual(
            payload["ProgramArguments"][1:],
            ["-m", "grade_monitor.cli", "check"],
        )

    def test_definition_health_rejects_missing_python(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            definition = root / "agent.plist"
            missing_python = root / "missing-python"
            definition.write_bytes(
                plistlib.dumps(
                    {
                        "ProgramArguments": [
                            str(missing_python),
                            "-m",
                            "grade_monitor.cli",
                            "check",
                        ]
                    }
                )
            )

            with patch.object(service, "BASE_DIR", root):
                healthy, message = service._definition_health(definition)

        self.assertFalse(healthy)
        self.assertIn("后台 Python 不可用", message)
        self.assertIn("find-score restart", message)

    def test_definition_health_rejects_stale_interpreter(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            expected = root / ".venv" / "bin" / "python"
            expected.parent.mkdir(parents=True)
            expected.write_text("#!/bin/sh\n", encoding="utf-8")
            expected.chmod(0o755)

            stale = root / "old-python"
            stale.write_text("#!/bin/sh\n", encoding="utf-8")
            stale.chmod(0o755)

            definition = root / "agent.plist"
            definition.write_bytes(
                plistlib.dumps(
                    {
                        "ProgramArguments": [
                            str(stale),
                            "-m",
                            "grade_monitor.cli",
                            "check",
                        ]
                    }
                )
            )

            with patch.object(service, "BASE_DIR", root):
                healthy, message = service._definition_health(definition)

        self.assertFalse(healthy)
        self.assertIn("后台 Python 已过期", message)
        self.assertIn(str(expected), message)

    def test_service_python_falls_back_to_current_interpreter(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with patch.object(service, "BASE_DIR", root):
                self.assertEqual(
                    service._service_python(),
                    Path(sys.executable).absolute(),
                )

    def test_status_service_returns_nonzero_when_stale_or_unhealthy(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            status_path = root / "status.json"
            log_path = root / "grade_monitor.log"
            loaded_ok = subprocess.CompletedProcess(["launchctl"], 0, stdout="", stderr="")
            not_loaded = subprocess.CompletedProcess(["launchctl"], 3, stdout="", stderr="")

            def run_status(launchctl_result: subprocess.CompletedProcess[str]) -> tuple[int, str]:
                buf = io.StringIO()
                with (
                    patch.object(service, "_run", return_value=launchctl_result),
                    patch.object(service, "_definition_health", return_value=(True, "ok")),
                    patch.object(service, "load_config", return_value={"interval_minutes": 20}),
                    patch.object(service, "LOG_FILE", log_path),
                    patch("grade_monitor.storage.STATUS_FILE", status_path),
                    redirect_stdout(buf),
                ):
                    return service.status_service(), buf.getvalue()

            # Fresh install without status.json does not fail status
            code, out = run_status(loaded_ok)
            self.assertEqual(code, 0)
            self.assertIn("尚无查询记录", out)

            # Fresh HEALTHY status returns 0
            status_path.write_text(
                json.dumps(
                    {
                        "status": "HEALTHY",
                        "last_success_at": time.strftime("%Y-%m-%d %H:%M:%S"),
                    }
                ),
                encoding="utf-8",
            )
            code, out = run_status(loaded_ok)
            self.assertEqual(code, 0)
            self.assertIn("🟢 HEALTHY", out)

            # Stale HEALTHY status returns 1
            status_path.write_text(
                json.dumps({"status": "HEALTHY", "last_success_at": "2020-01-01 00:00:00"}),
                encoding="utf-8",
            )
            code, out = run_status(loaded_ok)
            self.assertEqual(code, 1)
            self.assertIn("🟡 STALE", out)

            # Unloaded launchd keeps exit code 3
            code, _ = run_status(not_loaded)
            self.assertEqual(code, 3)

            # UNHEALTHY status returns 1
            status_path.write_text(
                json.dumps({"status": "UNHEALTHY", "last_error": "网络超时"}),
                encoding="utf-8",
            )
            code, out = run_status(loaded_ok)
            self.assertEqual(code, 1)
            self.assertIn("🔴 UNHEALTHY", out)


if __name__ == "__main__":
    unittest.main()
