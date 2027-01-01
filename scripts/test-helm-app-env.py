"""Render config.env and the PodMonitor, and check which pods they reach."""
import json
import re
import subprocess
import unittest

CHART = "charts/uptime-phoenix"
SPLIT = {"mode": "split", "database": {"engine": "mariadb"}, "mariadb": {"enabled": True},
         "valkey": {"enabled": True}, "web": {"split": True}}


def manifest(values, template):
    result = subprocess.run(
        ["helm", "template", "test", CHART, "-f", "-", "-s", "templates/" + template],
        input=json.dumps(values), text=True, capture_output=True, check=False,
    )
    if result.returncode:
        raise AssertionError(result.stderr)
    return result.stdout


def env_names(text):
    return re.findall(r"^            - name: \"?(\w+)\"?$", text, re.M)


class ConfigEnv(unittest.TestCase):
    def split(self, template, names):
        env = [{"name": name, "value": "x"} for name in names]
        return manifest({**SPLIT, "config": {"env": env}}, template)

    def test_worker_gets_the_same_settings_as_the_api(self):
        names = ["HEARTBEAT_RETENTION_DAYS", "ESCALATION_POLL_SECONDS", "DB_CONNECT_TIMEOUT_SECONDS", "HTTPS_PROXY"]
        for template in ("deployment-api.yaml", "deployment-worker.yaml"):
            with self.subTest(template=template):
                text = self.split(template, names)
                self.assertEqual([n for n in env_names(text) if n in names], names)

    def test_worker_keeps_secret_references(self):
        entry = {"name": "HTTPS_PROXY", "valueFrom": {"secretKeyRef": {"name": "proxy", "key": "url"}}}
        text = manifest({**SPLIT, "config": {"env": [entry]}}, "deployment-worker.yaml")
        self.assertRegex(text, r"HTTPS_PROXY\"?\n\s+valueFrom:\n\s+secretKeyRef:\n\s+key: \"?url\"?\n\s+name: \"?proxy\"?\n")

    def test_worker_keeps_its_role(self):
        api_only = ["MODE", "HOST", "PORT", "WORKER_ID", "SHARD_LEASE_TTL", "TRUSTED_PROXY_CIDRS", "BOOTSTRAP_PASSWORD",
                    "MCP_AUTOMATION_ENABLED", "OIDC_CLIENT_SECRET", "WEBAUTHN_RP_ID", "WS_ALLOWED_ORIGINS",
                    "PROBE_SSH_PREFLIGHT_ENABLED", "PROBE_SSH_INSTALL_ENABLED", "PROBE_STAGE_AUTHORITY_KEY_FILE"]
        text = self.split("deployment-worker.yaml", api_only)
        self.assertEqual([n for n in env_names(text) if n in api_only], ["MODE"])
        self.assertRegex(text, r'- name: MODE\n\s+value: "worker"\n')
        api = env_names(self.split("deployment-api.yaml", api_only))
        self.assertEqual(set(api_only) - set(api), set())


class PodMonitor(unittest.TestCase):
    def render(self, values):
        return manifest({**values, "prometheus": {"apiKey": "phx_ci", "podMonitor": {"enabled": True}}}, "podmonitor.yaml")

    def test_signs_in_the_way_the_endpoint_accepts(self):
        self.assertRegex(self.render({}), r"authorization:\n\s+type: ApiKey\n\s+credentials:\n")

    def test_scrapes_the_api_only(self):
        for values in ({}, SPLIT):
            text = self.render(values)
            self.assertRegex(text, r"- key: component\n\s+operator: NotIn\n\s+values: \[web, worker, cloudflared\]\n")
        # The labels that the expression relies on.
        for template, component in (("deployment-web.yaml", "web"), ("deployment-worker.yaml", "worker"), ("deployment-api.yaml", "api")):
            self.assertIn("\n        component: %s\n" % component, manifest(SPLIT, template))


if __name__ == "__main__":
    unittest.main()
