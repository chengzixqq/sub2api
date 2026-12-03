from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("fork_overlap_report.py")


class ForkOverlapReportTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.repo = Path(self.temp.name)
        self.git("init", "-q")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.com")
        self.write("overlap.txt", "one\ntwo\nthree\n")
        self.write("space name.txt", "old\n")
        self.write("fork-only.txt", "old\n")
        self.write("upstream-only.txt", "old\n")
        self.git("add", ".")
        self.git("commit", "-qm", "base")
        self.base = self.git("rev-parse", "HEAD")
        self.git("checkout", "-qb", "upstream")
        self.write("overlap.txt", "upstream one\nupstream two\nthree\n")
        self.write("space name.txt", "upstream\n")
        self.write("upstream-only.txt", "upstream\n")
        self.git("add", ".")
        self.git("commit", "-qm", "upstream")
        self.upstream = self.git("rev-parse", "HEAD")
        self.git("checkout", "-qb", "fork", self.base)
        self.write("overlap.txt", "fork one\nfork two\nthree\n")
        self.write("space name.txt", "fork\n")
        self.write("fork-only.txt", "fork\n")
        self.git("add", ".")
        self.git("commit", "-qm", "fork")

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, text=True).strip()

    def write(self, name, content):
        (self.repo / name).write_text(content)

    def run_report(self, *args):
        return subprocess.run(["python3", str(SCRIPT), *args], cwd=self.repo,
                              text=True, capture_output=True)

    def test_reports_only_overlap_sorted_by_changed_lines(self):
        result = self.run_report(self.base, self.upstream)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("overlap.txt", result.stdout)
        self.assertIn("space name.txt", result.stdout)
        self.assertLess(result.stdout.index("overlap.txt"), result.stdout.index("space name.txt"))
        self.assertNotIn("fork-only.txt", result.stdout)
        self.assertNotIn("upstream-only.txt", result.stdout)
        self.assertIn("2/2", result.stdout)
        self.assertIn("1/1", result.stdout)

    def test_handles_binary_files_and_missing_revision(self):
        self.git("checkout", "-q", "upstream")
        (self.repo / "binary.dat").write_bytes(b"\0upstream")
        self.git("add", ".")
        self.git("commit", "-qm", "upstream binary")
        upstream = self.git("rev-parse", "HEAD")
        self.git("checkout", "-q", "fork")
        (self.repo / "binary.dat").write_bytes(b"\0fork")
        self.git("add", ".")
        self.git("commit", "-qm", "fork binary")
        result = self.run_report(self.base, upstream)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("binary.dat", result.stdout)
        self.assertIn("binary", result.stdout)
        result = self.run_report("missing-revision", upstream)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("git", result.stderr.lower())


if __name__ == "__main__":
    unittest.main()
