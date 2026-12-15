import os
import subprocess
import tempfile
import tomllib
import unittest
from pathlib import Path


class ReviewPRTaskTest(unittest.TestCase):
    def test_current_branch_review(self):
        config = Path(__file__).resolve().parents[1] / ".mise.toml"
        task = tomllib.loads(config.read_text())["tasks"]["review-pr"]["run"]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name, body in {
                "gh": 'echo "$@" > lookup\necho "$NUMBER"\nexit "$STATUS"',
                "mise": r"""printf '%s\n' "$@" > args""",
            }.items():
                script = root / name
                script.write_text("#!/bin/sh\n" + body + "\n")
                script.chmod(0o755)

            for number, status, success in [
                ("42", "1", False), ("", "0", False), ("null", "0", False), ("42", "0", True)
            ]:
                with self.subTest(number=number, status=status):
                    env = dict(os.environ, PATH=directory, NUMBER=number, STATUS=status)
                    result = subprocess.run(
                        ["/bin/bash", "-c", task], cwd=root, env=env, capture_output=True
                    )
                    self.assertEqual((root / "lookup").read_text().strip(),
                                     "pr view --json number --jq .number")
                    self.assertEqual(result.returncode == 0, success, result.stderr)
                    args = root / "args"
                    self.assertEqual(args.exists(), success)
                    if success:
                        self.assertEqual(args.read_text().splitlines(), [
                            "exec", "--", "go", "run", "./cmd/hufu", "run",
                            "--team", "hufu-pr", "--new", "review #42",
                        ])
                        args.unlink()


if __name__ == "__main__":
    unittest.main()
