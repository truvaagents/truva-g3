"""Exercise the real .env loader and rollout wiring without a cluster or credential."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

TOOL = Path(__file__).resolve().parents[1]


class AppSetupTest(unittest.TestCase):
    def test_rollout_from_template_and_switch_to_pat(self):
        with tempfile.TemporaryDirectory() as work:
            work = Path(work)
            for source in ("setup.sh", ".env.example"):
                shutil.copy(TOOL / source, work)
            shutil.copytree(TOOL / "profiles", work / "profiles")
            kubectl = work / "kubectl"
            kubectl.write_text(
                "#!/usr/bin/env python3\n"
                "import json, os, sys\n"
                "with open(os.environ['KUBE_CALLS'], 'a') as log:\n"
                "    log.write(json.dumps(sys.argv[1:]) + '\\n')\n"
                "if '-f' in sys.argv and '-' in sys.argv: sys.stdin.read()\n"
            )
            kubectl.chmod(0o755)
            calls = work / "calls"
            env = {"PATH": str(work) + os.pathsep + os.environ["PATH"],
                   "HOME": str(work), "TRUVAG3_ROOT": str(TOOL.parents[1]),
                   "KUBE_CALLS": str(calls)}
            def setup(verb, ok=True):
                run = subprocess.run(["./setup.sh", verb], cwd=work, env=env,
                                     capture_output=True, text=True)
                self.assertEqual(run.returncode == 0, ok, run.stderr)
                return run.stdout + run.stderr

            setup("init-config")
            config = work / ".env"
            template = config.read_text()
            key = work / "outside a checkout.pem"
            key.write_text("fixture file contents")
            app = template.replace("GITHUB_APP_ID=\n", "GITHUB_APP_ID=123\n").replace(
                "GITHUB_APP_INSTALLATION_ID=\n", "GITHUB_APP_INSTALLATION_ID=456\n"
            ).replace("GITHUB_APP_PRIVATE_KEY_FILE=\n", f'GITHUB_APP_PRIVATE_KEY_FILE="{key}"\n')
            config.write_text(app)
            log = setup("rollout")
            args = [json.loads(line) for line in calls.read_text().splitlines()]
            key_arg = f"--from-file=private-key.pem={key}"
            self.assertEqual(sum(key_arg in row for row in args), 1)
            self.assertTrue(any("--from-literal=GITHUB_APP_PRIVATE_KEY_FILE=/var/run/secrets/github-app/private-key.pem" in row for row in args))
            self.assertFalse(any(str(key) in str(row) for row in args if key_arg not in row))
            self.assertNotIn(key.read_text(), log + str(args))
            calls.unlink()
            config.write_text(app.replace("GITHUB_TOKEN=\n", "GITHUB_TOKEN=fixture\n"))
            setup("rollout", ok=False)
            self.assertFalse(calls.exists())
            config.write_text(template.replace("GITHUB_TOKEN=\n", "GITHUB_TOKEN=fixture\n"))
            setup("rollout")
            self.assertNotIn("--from-file=private-key.pem=", calls.read_text())
            self.assertIn("--from-literal=GITHUB_APP_PRIVATE_KEY_FILE=", calls.read_text())
