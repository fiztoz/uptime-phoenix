"""Render mcpOAuth values and verify which pods get OAuth and what fails."""
import json
import re
import subprocess
import unittest

CHART = "charts/uptime-phoenix"
CLIENT = {"id": "desktop", "name": "Desktop", "redirectUri": "http://127.0.0.1:33418/callback"}


def render(values, template):
    return subprocess.run(
        ["helm", "template", "test", CHART, "-f", "-", "-s", "templates/" + template],
        input=json.dumps(values), text=True, capture_output=True, check=False,
    )


def env_value(manifest, name):
    match = re.search(r'- name: ' + name + r'\n\s+value: (".*")\n', manifest)
    return None if match is None else json.loads(match.group(1))


class MCPOAuthChart(unittest.TestCase):
    def setUp(self):
        self.values = {
            "config": {"publicUrl": "https://phoenix.test", "env": [
                {"name": "TRUSTED_PROXY_CIDRS", "value": "10.0.0.2/32"}]},
            "mcpOAuth": {"enabled": True, "clients": [dict(CLIENT)]},
        }

    def manifest(self, template):
        result = render(self.values, template)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout

    def refused(self, message):
        result = render(self.values, "deployment.yaml")
        self.assertNotEqual(result.returncode, 0, "rendered: " + result.stdout[:200])
        self.assertIn(message, result.stderr)

    def test_off_by_default(self):
        self.values = {}
        self.assertNotIn("MCP_OAUTH", self.manifest("deployment.yaml"))

    def test_enabled(self):
        api = self.manifest("deployment.yaml")
        self.assertEqual(env_value(api, "MCP_OAUTH_ENABLED"), "true")
        clients = json.loads(env_value(api, "MCP_OAUTH_CLIENTS"))
        self.assertEqual(clients, [{"id": "desktop", "name": "Desktop",
                                    "redirect_uri": "http://127.0.0.1:33418/callback"}])

    def test_split_mode_only_api_pods(self):
        self.values.update({"mode": "split", "database": {"engine": "mariadb"},
                            "mariadb": {"enabled": True}, "valkey": {"enabled": True}})
        self.assertEqual(env_value(self.manifest("deployment-api.yaml"), "MCP_OAUTH_ENABLED"), "true")
        # Workers serve no OAuth routes and do not get config.env's proxy list.
        self.assertNotIn("MCP_OAUTH", self.manifest("deployment-worker.yaml"))

    def test_registry_prepared_while_off(self):
        self.values["mcpOAuth"]["enabled"] = False
        api = self.manifest("deployment.yaml")
        self.assertIsNone(env_value(api, "MCP_OAUTH_ENABLED"))
        self.assertIsNotNone(env_value(api, "MCP_OAUTH_CLIENTS"))

    def test_known_apps(self):
        self.assertNotIn("MCP_OAUTH_KNOWN_APPS", self.manifest("deployment.yaml"))
        self.values["mcpOAuth"]["knownApps"] = True
        self.assertEqual(env_value(self.manifest("deployment.yaml"), "MCP_OAUTH_KNOWN_APPS"), "true")
        self.values["mcpOAuth"] = {"enabled": True}
        api = self.manifest("deployment.yaml")
        self.assertEqual(env_value(api, "MCP_OAUTH_ENABLED"), "true")
        self.assertNotIn("MCP_OAUTH_CLIENTS", api)

    def test_requires_https_origin(self):
        for url in ("", "http://phoenix.test", "https://phoenix.test/phoenix"):
            with self.subTest(url=url):
                self.values["config"]["publicUrl"] = url
                self.refused("config.publicUrl to be an https origin")

    def test_requires_trusted_proxy(self):
        self.values["config"]["env"] = []
        self.refused("TRUSTED_PROXY_CIDRS")

    def test_client_fields(self):
        self.values["mcpOAuth"]["clients"] = [{"id": "desktop", "name": "Desktop", "redirectUrl": "x"}]
        self.refused("unknown field")
        self.values["mcpOAuth"]["clients"] = [{"id": "desktop", "redirectUri": "http://127.0.0.1:1/cb"}]
        self.refused("needs id, name and redirectUri")

    def test_no_duplicate_settings(self):
        self.values["config"]["env"].append({"name": "MCP_OAUTH_ENABLED", "value": "true"})
        self.refused("remove MCP_OAUTH_ENABLED from config.env")


if __name__ == "__main__":
    unittest.main()
