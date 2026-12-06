"""Render the ticket registration and verify which pods get each Secret key."""
import base64
import json
import re
import subprocess
import unittest

CHART = "charts/uptime-phoenix"


def render(values, template):
    return subprocess.run(
        ["helm", "template", "test", CHART, "-f", "-", "-s", "templates/" + template],
        input=json.dumps(values), text=True, capture_output=True, check=False,
    )


class ExtensionTicketChart(unittest.TestCase):
    def setUp(self):
        self.ext = {
            "id": "kafka", "path": "/kafka", "image": "test", "title": "Kafka",
            "launchMode": "ticket-v1",
            "launchTicket": {"secretName": "kafka-ticket", "previousKey": "retiring"},
        }
        self.values = {
            "config": {"publicUrl": "https://phoenix.test", "env": [
                {"name": "TRUSTED_PROXY_CIDRS", "value": "10.0.0.2/32"}]},
            "extensions": [self.ext],
        }

    def manifest(self, template):
        result = render(self.values, template)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout

    def catalog(self):
        secret = self.manifest("secret.yaml")
        value = re.search(r'^  extensions-json: "([A-Za-z0-9+/=]+)"$', secret, re.M)
        self.assertIsNotNone(value)
        return json.loads(base64.b64decode(value.group(1)))

    def test_separate_mounts(self):
        catalog = self.catalog()
        self.assertEqual(catalog[0]["launchMode"], "ticket-v1")
        self.assertNotIn("kafka-ticket", json.dumps(catalog))
        api = self.manifest("deployment.yaml")
        self.assertIn('path: "kafka/previous"', api)
        self.assertIn('path: "kafka/current"', api)
        self.assertNotIn('key: "session"', api)
        receiver = self.manifest("deployment-extension.yaml")
        self.assertIn("PHOENIX_LAUNCH_REDEEM_URL", receiver)
        self.assertIn("https://phoenix.test/api/internal/extension-launch/v1/redeem", receiver)
        self.assertIn('key: "session"', receiver)
        self.assertNotIn('"retiring"', receiver)
        self.values.update({"mode": "split", "database": {"engine":"mariadb"},
                            "mariadb": {"enabled": True}, "valkey": {"enabled": True}})
        self.assertIn('path: "kafka/current"', self.manifest("deployment-api.yaml"))
        self.assertNotIn("extension-launch-keys", self.manifest("deployment-worker.yaml"))

    def test_ingress_default(self):
        self.ext.pop("launchTicket")
        self.ext.pop("launchMode")
        self.assertNotIn("launchMode", self.catalog()[0])
        self.assertNotIn("PHOENIX_LAUNCH_", self.manifest("deployment-extension.yaml"))
        self.assertNotIn("extension-launch-keys", self.manifest("deployment.yaml"))

    def test_invalid_opt_in(self):
        for props, reason in [
            ({"launchMode":"unknown"}, "launchMode"),
            ({"launchTicket":{}}, "secretName"),
            ({"launchTicket":{"secretName":"x","sessionKey":"receiver"}}, "distinct"),
            ({"path":"/kafka/"}, "canonical"),
            ({"env":[{"name":"PHOENIX_LAUNCH_ORIGIN","value":"other"}]}, "override"),
        ]:
            with self.subTest(reason=reason):
                values = dict(self.values, extensions=[dict(self.ext, **props)])
                result = render(values, "deployment.yaml")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(reason, result.stderr)


if __name__ == "__main__":
    unittest.main()
