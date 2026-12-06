"""Exercise the actual Helm rendering for opted-in extension routes and signing keys."""
import base64
import copy
import http.server
import json
import re
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path
from urllib.parse import urlsplit

CHART = Path(__file__).resolve().parents[1] / "charts/uptime-phoenix"
NAME = "gateway-test"
SIGNER = "PHOENIX_EXT_IDENTITY_"


def extension(name, **options):
    return {"id": name, "title": name, "path": "/" + name, "image": "example.invalid/extension", **options}


def render(entries, *, mode="split", extra=None, succeeds=True, helm_options=()):
    values = {"fullnameOverride": NAME, "mode": mode, "database": {"engine": "mariadb"},
              "mariadb": {"enabled": True}, "networkPolicy": {"enabled": True}, "extensions": entries}
    values.update(extra or {})
    result = subprocess.run(["helm", "template", NAME, str(CHART), "--namespace", "fixture", "-f", "-", *helm_options],
                            input=json.dumps(values), text=True, capture_output=True, timeout=30)
    if not succeeds:
        if result.returncode == 0:
            raise AssertionError("invalid gateway values rendered successfully")
        return result.stderr
    if result.returncode:
        raise AssertionError(result.stderr)
    docs = {}
    for raw in re.split(r"^---$", result.stdout, flags=re.M):
        kind = re.search(r"^kind: (.+)$", raw, re.M)
        name = re.search(r"^metadata:\s*\n  name: (.+)$", raw, re.M)
        if kind and name:
            docs[kind.group(1), name.group(1)] = raw
    return docs


def decoded(secret, key):
    encoded = re.search(r'^  ' + re.escape(key) + r': "([^"]+)"$', secret, re.M)
    if not encoded:
        raise AssertionError("missing managed key " + key)
    return base64.b64decode(encoded.group(1), validate=True)


def ref(doc, name):
    found = re.search(r'- name: ' + re.escape(name) +
                      r'\n\s+valueFrom:\n\s+secretKeyRef:\n\s+name: "([^"]+)"\n\s+key: "([^"]+)"', doc)
    if not found:
        raise AssertionError("missing Secret reference " + name)
    return found.groups()


def checksum(doc):
    match = re.search(r"checksum/extension-gateway: ([a-f0-9]{64})", doc)
    return match.group(1) if match else None


class GatewayChartTest(unittest.TestCase):
    def setUp(self):
        self.a = extension("one-ext", port=9067, api={"enabled": True, "mcpPath": "/v1/mcp", "maxRequestBytes": 321})
        self.b = extension("two", port=9199, api={"enabled": True}, identityExistingSecret="two-key", identitySecretKey="current")
        self.no = extension("legacy", port=9222)

    def test_isolation_and_routing_in_each_workload(self):
        for mode, suffix in [("all", ""), ("split", "-api")]:
            with self.subTest(mode=mode):
                docs = render([self.a, self.b, self.no], mode=mode, extra={"web": {"split": True}})
                secret = docs["Secret", NAME]
                self.assertEqual(len(decoded(secret, "ext-one-ext-identity-secret")), 48)
                self.assertNotIn("ext-two-identity-secret:", secret)
                entries = json.loads(decoded(secret, "extensions-json"))
                self.assertEqual(entries[0]["gateway"], {"service": NAME + "-ext-one-ext", "namespace": "fixture",
                                 "port": 9067, "mcpPath": "/v1/mcp", "maxRequestBytes": 321})
                self.assertEqual(entries[1]["gateway"]["mcpPath"], "")
                self.assertEqual(entries[1]["gateway"]["maxRequestBytes"], 10 << 20)
                self.assertNotIn("gateway", entries[2])
                self.assertNotIn("identity", json.dumps(entries).lower())
                api = docs["Deployment", NAME + suffix]
                own = (NAME, "ext-one-ext-identity-secret")
                self.assertEqual(ref(api, SIGNER + "ONE_EXT"), own)
                self.assertEqual(ref(api, SIGNER + "TWO"), ("two-key", "current"))
                for (kind, name), raw in docs.items():
                    if kind != "Deployment":
                        continue
                    if raw != api:
                        self.assertNotIn(SIGNER, raw)
                    if name in [NAME + "-ext-one-ext", NAME + "-ext-two"]:
                        expected = own if name.endswith("one-ext") else ("two-key", "current")
                        self.assertEqual(ref(raw, "PHOENIX_IDENTITY_SECRET"), expected)
                        self.assertIn('value: "' + name.split("-ext-", 1)[1] + '"', raw)
                    else:
                        self.assertNotIn("name: PHOENIX_IDENTITY_SECRET", raw)
                policy = docs["NetworkPolicy", NAME + "-gw-egress"]
                self.assertIn('uptime-phoenix.io/extension-gateway: "true"', api)
                self.assertIn('uptime-phoenix.io/extension-gateway: "true"', policy)
                self.assertIn("extension-one-ext", policy)
                self.assertIn("port: 9067", policy)
                self.assertIn("extension-two", policy)
                self.assertIn("port: 9199", policy)
                self.assertNotIn("9222", policy)
                self.assertNotIn("namespaceSelector:", policy)

    def test_rotation_only_rolls_the_affected_consumers(self):
        def signatures(key):
            docs = render([{**self.a, "identitySecret": key}, self.b, self.no])
            self.assertEqual(decoded(docs["Secret", NAME], "ext-one-ext-identity-secret"), key.encode())
            return [checksum(docs["Deployment", NAME + suffix]) for suffix in
                    ["-api", "-ext-one-ext", "-ext-two", "-worker", "-ext-legacy"]]
        before, after = signatures("a" * 32), signatures("b" * 32)
        self.assertEqual([a != b for a, b in zip(before, after)], [True, True, False, False, False])
        self.assertEqual(before, signatures("a" * 32))
        disabled = render([self.no])
        self.assertNotIn(("NetworkPolicy", NAME + "-gw-egress"), disabled)
        self.assertNotIn(SIGNER, disabled["Deployment", NAME + "-api"])
        self.assertNotIn("identity-secret", disabled["Secret", NAME])

    def test_helm_reuses_the_installed_key_on_upgrade(self):
        previous = b"previous-synthetic-fixture-key-123456789"
        expected_path = "/api/v1/namespaces/fixture/secrets/" + NAME
        requests = []

        class Discovery(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                path = urlsplit(self.path).path
                requests.append(path)
                objects = {
                    "/version": {"major":"1", "minor":"31", "gitVersion":"v1.31.0"},
                    "/api": {"kind":"APIVersions", "apiVersion":"v1", "versions":["v1"]},
                    "/apis": {"kind":"APIGroupList", "apiVersion":"v1", "groups":[]},
                    "/api/v1": {"kind":"APIResourceList", "apiVersion":"v1", "groupVersion":"v1",
                                "resources":[{"name":"secrets", "namespaced":True, "kind":"Secret", "verbs":["get"]}]},
                    expected_path: {"kind":"Secret", "apiVersion":"v1", "metadata":{"name":NAME, "namespace":"fixture"},
                                    "data":{"ext-one-ext-identity-secret":base64.b64encode(previous).decode()}},
                }
                body = json.dumps(objects.get(path, {"kind":"Status", "apiVersion":"v1", "status":"Failure",
                                  "reason":"NotFound", "code":404})).encode()
                self.send_response(200 if path in objects else 404)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_):
                pass

        with tempfile.TemporaryDirectory() as directory, http.server.ThreadingHTTPServer(("127.0.0.1", 0), Discovery) as server:
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                kube = Path(directory) / "kubeconfig"
                kube.write_text(json.dumps({"apiVersion":"v1", "kind":"Config", "current-context":"fixture",
                    "clusters":[{"name":"fixture", "cluster":{"server":"http://127.0.0.1:" + str(server.server_port)}}],
                    "contexts":[{"name":"fixture", "context":{"cluster":"fixture", "user":"fixture"}}],
                    "users":[{"name":"fixture", "user":{}}]}))
                kube.chmod(0o600)
                docs = render([self.a], helm_options=("--dry-run=server", "--kubeconfig", str(kube)))
            finally:
                server.shutdown()
                thread.join()
        self.assertIn(expected_path, requests)
        self.assertEqual(decoded(docs["Secret", NAME], "ext-one-ext-identity-secret"), previous)

    def test_invalid_values(self):
        for update, msg in [
            ({"identitySecret": "short"}, "at least 32"),
            ({"identityExistingSecret": "other", "identitySecret": "a"*36}, "mutually exclusive"),
            ({"identitySecretKey": "some"}, "requires identityExistingSecret"),
            ({"port": 0}, "port"), ({"port": 65536}, "port"),
            ({"api": {"enabled": "true"}}, "boolean"),
            ({"api": {"enabled": True, "mcpPath": "/not/../mcp"}}, "path"),
            ({"api": {"enabled": True, "mcpPath": "/api/v1/private"}}, "REST API"),
            ({"api": {"enabled": True, "upstream": "unused"}}, "unsupported"),
            ({"api": {"enabled": True, "maxRequestBytes": 0}}, "maxRequestBytes"),
            ({"api": {"enabled": True, "maxRequestBytes": (64 << 20) + 1}}, "maxRequestBytes"),
            ({"env": [{"name": "PHOENIX_IDENTITY_SECRET", "value": "unused"}]}, "set by the chart"),
            ({"envFromSecret": NAME}, "envFromSecret"),
        ]:
            with self.subTest(update=update):
                self.assertIn(msg, render([{**self.a, **update}], succeeds=False))
        self.assertIn("independent", render([{**self.a, "identitySecret": "same"*10},
                         {**self.b, "identityExistingSecret": "", "identitySecretKey": "", "identitySecret": "same"*10}], succeeds=False))
        other = copy.deepcopy(self.no)
        other["env"] = [{"name": "APPLICATION_KEY", "valueFrom": {"secretKeyRef": {"name": "two-key", "key": "current"}}}]
        self.assertIn("application credentials", render([self.b, other], succeeds=False))
        self.assertIn("reserved", render([self.a], extra={"config": {"env": [{"name": SIGNER+"ONE_EXT", "value": "unused"}]}}, succeeds=False))


if __name__ == "__main__":
    unittest.main()
