import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest


CHECKER = Path(__file__).with_name("check_pnpm_audit_exceptions.py")


class AuditExceptionsTest(unittest.TestCase):
    def check(self, audit, exceptions="exceptions: []\n"):
        with TemporaryDirectory() as directory:
            audit_path = Path(directory) / "audit.json"
            audit_path.write_text(json.dumps(audit), encoding="utf-8")
            exceptions_path = Path(directory) / "exceptions.yml"
            exceptions_path.write_text(exceptions, encoding="utf-8")
            return subprocess.run(
                [sys.executable, str(CHECKER), "--audit", str(audit_path),
                 "--exceptions", str(exceptions_path)],
                capture_output=True, text=True,
            )

    def test_rejects_invalid_audit_payloads(self):
        for payload in (
            {"error": {"code": "ERR_PNPM_AUDIT_BAD_RESPONSE"}},
            {"error": "audit failed", "metadata": {}, "advisories": {}},
            [],
            {},
            {"advisories": {}},
            {"metadata": {}},
            {"metadata": [], "advisories": {}},
            {"metadata": {}, "advisories": []},
            {"metadata": {}, "vulnerabilities": {"example": None}},
            {"metadata": {}, "advisories": {"1": {"severity": "high"}}},
        ):
            with self.subTest(payload=payload):
                result = self.check(payload)
                self.assertEqual(result.returncode, 1)
                self.assertIn("Invalid audit report", result.stderr)

    def test_accepts_clean_pnpm_and_npm_reports(self):
        for key in ("advisories", "vulnerabilities"):
            with self.subTest(key=key):
                result = self.check({
                    "metadata": {"vulnerabilities": {"high": 0, "critical": 0}},
                    key: {},
                })
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_reports_unused_exception_as_warning(self):
        result = self.check(
            {"metadata": {}, "advisories": {}},
            """exceptions:
  - package: example
    advisory: GHSA-example
    severity: high
    mitigation: Upgrade when a patch is available.
    expires_on: "2999-01-01"
    owner: maintainers
""",
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Unused audit exception: example [GHSA-example]", result.stderr)

    def test_rejects_high_advisories_without_exceptions(self):
        for report in (
            {"advisories": {"123": {
                "module_name": "example", "severity": "high",
                "github_advisory_id": "GHSA-example",
            }}},
            {"vulnerabilities": {"example": {
                "severity": "high", "via": [{"source": 123, "title": "Example"}],
            }}},
        ):
            with self.subTest(report=report):
                result = self.check({"metadata": {}, **report})
                self.assertEqual(result.returncode, 1)
                self.assertIn("example (high)", result.stderr)


if __name__ == "__main__":
    unittest.main()
