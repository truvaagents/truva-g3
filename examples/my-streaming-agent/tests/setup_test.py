"""Offline setup regressions; no cluster, provider or network calls.

Run: python3 examples/my-streaming-agent/tests/setup_test.py
"""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

SOURCE = Path(__file__).resolve().parents[1]


class SetupTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        root = Path(self.temp.name)
        self.agent = root / "examples" / "my-streaming-agent"
        self.helper = self.agent.parent / "k8-deployment"
        self.agent.mkdir(parents=True)
        self.helper.mkdir()
        shutil.copyfile(SOURCE / "setup.sh", self.agent / "setup.sh")
        shutil.copyfile(SOURCE.parent / "k8-deployment" / "setup-env-lib.sh", self.helper / "setup-env-lib.sh")
        self.bin = root / "bin"
        self.bin.mkdir()
        self.calls = root / "calls"
        self.env = dict(os.environ, PATH=str(self.bin) + os.pathsep + os.environ["PATH"],
                        TRUVAG3_CONTAINER_RUNTIME="docker", SETUP_CALLS=str(self.calls))
        for name in ["docker", "kind", "kubectl"]:
            self.command(name, 'printf "%s %s\\n" "' + name + '" "$*" >> "$SETUP_CALLS"\n'
                         'if [ "$*" = "config current-context" ]; then echo kind-fixture; fi\n'
                         'if [ "$*" = "get clusters" ]; then echo fixture; fi\n')

    def command(self, name, body):
        path = self.bin / name
        path.write_text("#!/bin/bash\n" + body)
        path.chmod(0o700)

    def run_setup(self, verb, **env):
        return subprocess.run(["bash", str(self.agent / "setup.sh"), verb],
                              cwd=self.agent, env=dict(self.env, **env), text=True, capture_output=True)

    def test_unimplemented_deployment_stops_before_mutation(self):
        result = self.run_setup("full-deploy")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("authoring scaffold", result.stdout)
        self.assertFalse((self.agent / ".env").exists())
        calls = self.calls.read_text() if self.calls.exists() else ""
        self.assertNotIn("create", calls)
        self.assertNotIn("apply", calls)
        self.assertNotIn("build", calls)

    def test_smoke_is_read_only_and_propagates_failures(self):
        self.command("curl", r'''
printf 'curl %s\n' "$*" >> "$SETUP_CALLS"
case "$*" in
  *"/$CURL_FAIL_PATH"*) if [ -n "$CURL_FAIL_PATH" ]; then exit 22; fi ;;
esac
case "$*" in
  *OPTIONS*)
    echo 'HTTP/1.1 204 No Content'
    echo "Access-Control-Allow-Origin: ${CURL_ORIGIN:-http://chat.localhost}"
    echo 'Access-Control-Allow-Methods: GET, POST, OPTIONS'
    echo "Access-Control-Allow-Headers: ${CURL_HEADERS:-Content-Type, Accept, X-User-ID}"
    ;;
  *) echo '{"status":"ok"}' ;;
esac
''')
        success = self.run_setup("test")
        self.assertEqual(success.returncode, 0, success.stdout + success.stderr)
        calls = self.calls.read_text()
        self.assertNotIn("/chat/session", calls)
        self.assertNotIn("-X POST", calls)
        for failure in [{"CURL_FAIL_PATH": "health"}, {"CURL_FAIL_PATH": "ready"},
                        {"CURL_HEADERS": "Content-Type, Accept"}, {"CURL_ORIGIN": "http://wrong.localhost"}]:
            with self.subTest(failure=failure):
                self.assertNotEqual(self.run_setup("test", **failure).returncode, 0)

    def test_every_deployment_prepares_skills_before_workload(self):
        (self.agent / "main.go").write_text("package main\n")
        (self.helper / "setup-env-lib.sh").write_text(r'''
truvag3_check_prerequisites() { :; }
truvag3_load_env() { :; }
truvag3_create_cluster() { :; }
truvag3_setup_infra() { :; }
truvag3_build_docker() { :; }
truvag3_load_to_kind() { :; }
truvag3_create_secret() { :; }
truvag3_create_configmap() { :; }
truvag3_verify_ingress() { :; }
truvag3_prepare_agent_skills() { echo skills-prepare >> "$SETUP_CALLS"; }
truvag3_sync_agent_skills() { return 42; }
truvag3_check_agent_skills() { return 43; }
''')
        for verb in ["deploy", "full-deploy", "rebuild", "rollout"]:
            with self.subTest(verb=verb):
                self.calls.write_text("")
                result = self.run_setup(verb)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                calls = self.calls.read_text()
                self.assertLess(calls.index("skills-prepare"), calls.index("kubectl apply -f " + str(self.agent / "k8-deployment.yaml")))
                self.assertLess(calls.index("skills-prepare"), calls.index("rollout restart"))
        self.assertEqual(self.run_setup("skills-sync").returncode, 42)
        self.assertEqual(self.run_setup("skills-check").returncode, 43)


if __name__ == "__main__":
    unittest.main()
