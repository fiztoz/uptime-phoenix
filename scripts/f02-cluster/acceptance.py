#!/usr/bin/env python3
"""F02 (#385) deployed-federation acceptance against a throwaway cluster.

Usage: acceptance.py RUN_DIR all|split RESULTS_JSON

Talks only to the private kubeconfig and context recorded by
provision-k3s-calico.sh, and only in the f02-<mode> namespace that deploy.sh
created and labelled for this run. Each API replica is reached through its
own kubectl port-forward, so a change made through one replica is observed
through the other. Phoenix reaches the receivers through their real ClusterIP
Services; nothing is rewritten to loopback.

The results file records outcomes, counts and field names. It never holds
passwords, API keys, session tokens, identity tokens, receiver payloads or
cluster addresses. Stdlib only. Exits 1 if any check fails.
"""
import copy
import json
import os
import queue as queuelib
import re
import secrets
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone
from pathlib import Path

PROTO = "2025-11-25"
ECS_TOOL = "ext__storage__ecs_namespace_summary"
KAFKA_TOOL = "ext__queue__kafka_clusters_summary"
COMBINED = "phoenix_investigate_monitor_with_extensions"
THRESHOLD_TOOL = "ext__queue__kafka_set_threshold"
FED_TOOLS = {ECS_TOOL, KAFKA_TOOL}
RECEIVER_READ_TOOLS = {"ecs_namespace_summary", "kafka_clusters_summary"}
ECS_KEYS = {"source", "trace_id", "observed_at", "metered_at", "poll_ok", "inventory_ok", "complete",
            "used_bytes", "quota_bytes", "bucket_count", "at_quota_buckets", "stale_buckets"}
KAFKA_KEYS = {"source", "trace_id", "configured_clusters", "fresh_clusters", "storage_covered_clusters",
              "topics_covered_clusters", "oldest_fresh_poll_at", "newest_fresh_poll_at", "total_bytes",
              "topics", "complete"}
ECS_USED_BYTES = 4096          # ecs_cluster_receiver_test.go fixture
KAFKA_TOTAL_BYTES = 70         # two fixture clusters of 35 bytes
KAFKA_CLUSTER_BYTES = 35
PRIVATE_MARKER = "fixture-private-"   # namespace / cluster identities the summaries must drop
FED_ENV = [{"name": "MCP_ECS_FEDERATION_EXTENSION_ID", "value": "storage"},
           {"name": "MCP_KAFKA_FEDERATION_EXTENSION_ID", "value": "queue"}]
IDLE_WAIT = 95                 # > the gateway transport's 90s IdleConnTimeout
# readTool (internal/adapters/mcp/server.go) reports any source failure of a
# single summary as "read unavailable"; only the combined tool names the
# source status (timed_out / unavailable).
SOURCE_FAILURES = {"read unavailable"}
EXT = {
    "storage": {"tool": ECS_TOOL, "receiver_tool": "ecs_namespace_summary", "port": 80, "path": "/storage"},
    "queue": {"tool": KAFKA_TOOL, "receiver_tool": "kafka_clusters_summary", "port": 8080, "path": "/kafka"},
}

OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
_ids = iter(range(1, 1 << 30))


def now():
    return datetime.now(timezone.utc)


def load_env(path):
    out = {}
    for line in Path(path).read_text().splitlines():
        if "=" in line and not line.startswith("#"):
            k, v = line.split("=", 1)
            out.setdefault(k, v)
    return out


def http(method, url, body=None, headers=None, timeout=30):
    data = None
    h = dict(headers or {})
    if body is not None:
        data = json.dumps(body).encode()
        h.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, method=method, headers=h)
    try:
        with OPENER.open(req, timeout=timeout) as resp:
            return resp.status, resp.headers.get("Content-Type", ""), resp.read()
    except urllib.error.HTTPError as e:
        return e.code, e.headers.get("Content-Type", ""), e.read()
    except (urllib.error.URLError, TimeoutError, ConnectionError, OSError) as e:
        return 0, "", type(e).__name__.encode()


def parse_body(ctype, raw):
    if not raw:
        return None
    text = raw.decode("utf-8", "replace")
    if "text/event-stream" in ctype or text.startswith(("event:", "data:")):
        data = [ln[5:].strip() for ln in text.splitlines() if ln.startswith("data:")]
        text = data[-1] if data else ""
    try:
        return json.loads(text)
    except ValueError:
        return None


def auth_headers(auth):
    if auth is None:
        return {}
    kind, value = auth
    if kind == "bearer":
        return {"Authorization": "Bearer " + value}
    if kind == "key":
        return {"X-API-Key": value}
    if kind == "authkey":
        return {"Authorization": "ApiKey " + value}
    raise ValueError(kind)


def outcome(status, body):
    """Summarise a JSON-RPC tools/call response without copying its data."""
    if status != 200:
        return {"http": status}
    if not isinstance(body, dict):
        return {"http": status, "body": "not json"}
    if "error" in body:
        return {"rpc_error": body["error"].get("code"), "message": str(body["error"].get("message", ""))[:120]}
    result = body.get("result") or {}
    if result.get("isError"):
        texts = [c.get("text", "")[:120] for c in result.get("content", []) if c.get("type") == "text"]
        return {"is_error": True, "text": texts, "structured": "structuredContent" in result}
    return {"ok": True}


def contains_id(obj, wanted):
    """True if a dict anywhere in obj names wanted as id or monitor_id."""
    if isinstance(obj, dict):
        return obj.get("id") == wanted or obj.get("monitor_id") == wanted or any(contains_id(v, wanted) for v in obj.values())
    if isinstance(obj, list):
        return any(contains_id(v, wanted) for v in obj)
    return False


def structured(body):
    return ((body or {}).get("result") or {}).get("structuredContent")


class PortForward:
    def __init__(self, h, target, port, ns=None):
        self.target = target
        cmd = h.kubectl_cmd(ns or h.ns) + ["port-forward", "--address", "127.0.0.1", target, f":{port}"]
        self.proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=h.env)
        lines = queuelib.Queue()
        threading.Thread(target=lambda: [lines.put(ln) for ln in self.proc.stdout], daemon=True).start()
        deadline = time.time() + 30
        while time.time() < deadline:
            try:
                line = lines.get(timeout=1)
            except queuelib.Empty:
                if self.proc.poll() is not None:
                    break
                continue
            m = re.search(r"127\.0\.0\.1:(\d+) ->", line)
            if m:
                self.port = int(m.group(1))
                return
        self.close()
        raise RuntimeError(f"port-forward to {target} did not start")

    def close(self):
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(5)
            except subprocess.TimeoutExpired:
                self.proc.kill()


class Phoenix:
    """One API replica, reached only through its own port-forward."""

    def __init__(self, label, pod, pf):
        self.label, self.pod, self.pf = label, pod, pf

    def api(self, method, path, body=None, auth=None, headers=None, timeout=30):
        h = dict(headers or {})
        h.update(auth_headers(auth))
        status, ctype, raw = http(method, f"http://127.0.0.1:{self.pf.port}{path}", body, h, timeout)
        return status, parse_body(ctype, raw), ctype

    def rpc(self, auth, method, params=None, path="/api/mcp", headers=None, timeout=30):
        h = {"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": PROTO}
        h.update(headers or {})
        body = {"jsonrpc": "2.0", "id": next(_ids), "method": method, "params": params or {}}
        status, parsed, _ = self.api("POST", path, body, auth, h, timeout)
        return status, parsed

    def initialize(self, auth, path="/api/mcp", headers=None):
        return self.rpc(auth, "initialize", {"protocolVersion": PROTO, "capabilities": {},
                                             "clientInfo": {"name": "f02-acceptance", "version": "1"}}, path, headers)

    def tools(self, auth, path="/api/mcp", headers=None):
        status, body = self.rpc(auth, "tools/list", path=path, headers=headers)
        if status == 200 and isinstance(body, dict) and "result" in body:
            return status, sorted(t["name"] for t in body["result"].get("tools", []))
        return status, None

    def call(self, auth, name, args=None, path="/api/mcp", headers=None, timeout=30):
        return self.rpc(auth, "tools/call", {"name": name, "arguments": args or {}}, path, headers, timeout)


class Harness:
    def __init__(self, run_dir, mode, out):
        self.run_dir, self.mode, self.out = Path(run_dir), mode, Path(out)
        state = load_env(self.run_dir / "state.env")
        self.k3s, self.kubeconfig, self.cluster = state["F02_K3S_BIN"], state["F02_KUBECONFIG"], state["F02_CLUSTER_NAME"]
        self.ns = f"f02-{mode}"
        self.release = "f02all" if mode == "all" else "f02s"
        self.fullname = f"{self.release}-uptime-phoenix"
        self.bootstrap_password = load_env(self.run_dir / "secrets" / f"{mode}.env")["F02_BOOTSTRAP_PASSWORD"]
        self.helm = os.environ.get("HELM", "helm")
        self.chart = str(Path(__file__).resolve().parents[2] / "charts" / "uptime-phoenix")
        self.env = {k: v for k, v in os.environ.items()
                    if k.lower() not in ("https_proxy", "http_proxy", "no_proxy", "all_proxy")}
        self.env["KUBECONFIG"] = self.kubeconfig
        self.results, self.phases, self.notes = [], {}, {}
        self.forwards, self.replicas = [], []
        self.debug_seq = 0
        self.started = now()

    # -- plumbing ---------------------------------------------------------
    def kubectl_cmd(self, ns=None):
        cmd = [self.k3s, "kubectl", "--kubeconfig", self.kubeconfig, "--context", self.cluster]
        return cmd + (["-n", ns] if ns else [])

    def kc(self, *args, ns=True, check=True, stdin=None, timeout=300):
        namespace = self.ns if ns is True else (ns or None)
        p = subprocess.run(self.kubectl_cmd(namespace) + list(args), input=stdin, capture_output=True,
                           text=True, env=self.env, timeout=timeout)
        if check and p.returncode:
            raise RuntimeError(f"kubectl {args[0]} failed: {p.stderr.strip()[-300:]}")
        return p

    def check(self, cid, ok, detail=None):
        self.results.append({"id": cid, "mode": self.mode, "ok": bool(ok), "detail": detail})
        print(f"[{'PASS' if ok else 'FAIL'}] {self.mode} {cid}" + (f" :: {json.dumps(detail)[:300]}" if detail is not None else ""), flush=True)
        return ok

    def observe(self, cid, detail):
        self.results.append({"id": cid, "mode": self.mode, "ok": None, "detail": detail})
        print(f"[NOTE] {self.mode} {cid} :: {json.dumps(detail)[:300]}", flush=True)

    def phase(self, name):
        harness = self

        class _Phase:
            def __enter__(self):
                harness.phases[name] = [now(), None]

            def __exit__(self, *exc):
                harness.phases[name][1] = now()
        return _Phase()

    def guard(self):
        ctx = self.kc("config", "current-context", ns=None).stdout.strip()
        if ctx != self.cluster:
            raise SystemExit("refusing: kubeconfig context is not this run's cluster")
        label = self.kc("get", "namespace", self.ns, "-o", "jsonpath={.metadata.labels.f02\\.run}", ns=None).stdout
        if label != self.cluster:
            raise SystemExit(f"refusing: namespace {self.ns} is not labelled for this run")

    def api_pods(self):
        out = self.kc("get", "pods", "-l", f"app.kubernetes.io/instance={self.release},app.kubernetes.io/name=uptime-phoenix,uptime-phoenix.io/extension-gateway=true",
                      "-o", "json").stdout
        pods = [p for p in json.loads(out)["items"]
                if p["metadata"].get("deletionTimestamp") is None and p["status"].get("phase") == "Running"
                and all(c.get("ready") for c in p["status"].get("containerStatuses", []))]
        return sorted(p["metadata"]["name"] for p in pods)

    def connect_replicas(self):
        for pf in self.forwards:
            pf.close()
        self.forwards, self.replicas = [], []
        pods = self.api_pods()
        if len(pods) < 2:
            raise RuntimeError(f"need two ready API replicas, found {len(pods)}")
        for label, pod in zip(("A", "B"), pods[:2]):
            pf = PortForward(self, f"pod/{pod}", 3000)
            self.forwards.append(pf)
            self.replicas.append(Phoenix(label, pod, pf))
        return self.replicas

    def receiver_pod(self, ext_id):
        return self.kc("get", "pods", "-l", f"app.kubernetes.io/instance={self.release},app.kubernetes.io/component=extension-{ext_id}",
                       "-o", "jsonpath={.items[0].metadata.name}").stdout.strip()

    def set_delay(self, ext_id, ms):
        pf = PortForward(self, f"pod/{self.receiver_pod(ext_id)}", 9090)
        try:
            status, _, _ = http("POST", f"http://127.0.0.1:{pf.port}/delay?ms={ms}")
        finally:
            pf.close()
        return status

    def claims(self):
        lines = []
        for ext_id in EXT:
            out = self.kc("logs", self.receiver_pod(ext_id), "--since-time", self.started.strftime("%Y-%m-%dT%H:%M:%SZ")).stdout
            for raw in out.splitlines():
                if not raw.startswith("{"):
                    continue
                try:
                    rec = json.loads(raw)
                except ValueError:
                    continue
                if rec.get("f02") == "claims":
                    rec["_ext"] = ext_id
                    rec["_time"] = datetime.fromisoformat(rec["time"].replace("Z", "+00:00"))
                    lines.append(rec)
        return lines

    def in_phase(self, rec, name):
        start, end = self.phases[name]
        return start <= rec["_time"] <= (end or now())

    def probe_from_pod(self, pod, script):
        """Run busybox in an ephemeral container sharing the pod's network namespace."""
        container = self.kc("get", "pod", pod, "-o", "jsonpath={.spec.containers[0].name}").stdout.strip()
        self.debug_seq += 1
        name = f"f02dbg{self.debug_seq}"
        custom = self.run_dir / "debug-custom.json"
        custom.write_text(json.dumps({"securityContext": {"runAsUser": 65532, "runAsGroup": 65532}}))
        self.kc("debug", f"pod/{pod}", "--image=docker.io/library/busybox:1.36", "--image-pull-policy=Never",
                f"--target={container}", f"--container={name}", "--profile=restricted", f"--custom={custom}",
                "--", "sh", "-c", script)
        for _ in range(60):
            st = self.kc("get", "pod", pod, "-o", f"jsonpath={{.status.ephemeralContainerStatuses[?(@.name==\"{name}\")].state.terminated.exitCode}}").stdout
            if st != "":
                break
            time.sleep(1)
        return self.kc("logs", pod, "-c", name).stdout

    def svc_host(self, ext_id):
        return f"{self.fullname}-ext-{ext_id}.{self.ns}.svc.cluster.local"

    def http_probe_script(self, targets):
        parts = []
        for label, url in targets:
            parts.append(f"if wget -q -T 3 -O /dev/null {url}; then echo 'PROBE {label} ok'; else echo 'PROBE {label} fail'; fi")
        return "; ".join(parts)

    @staticmethod
    def probe_results(output):
        return dict(re.findall(r"^PROBE (\S+) (ok|fail)$", output, re.M))

    def helm_upgrade(self, env):
        cmd = [self.helm, "upgrade", self.release, self.chart, "-n", self.ns, "--kube-context", self.cluster,
               "--reuse-values", "--set-json", "config.env=" + json.dumps(env), "--wait", "--timeout", "600s"]
        p = subprocess.run(cmd, capture_output=True, text=True, env=self.env, timeout=900)
        if p.returncode:
            raise RuntimeError("helm upgrade failed: " + p.stderr.strip()[-300:])
        deploy = f"deploy/{self.fullname}-api"
        if self.mode == "all":
            self.kc("scale", deploy, "--replicas=2")
        self.kc("rollout", "status", deploy, "--timeout=300s")
        for _ in range(60):
            if len(self.api_pods()) >= 2 and not self.terminating_api_pods():
                break
            time.sleep(2)

    def terminating_api_pods(self):
        out = self.kc("get", "pods", "-l", f"app.kubernetes.io/instance={self.release},app.kubernetes.io/name=uptime-phoenix", "-o", "json").stdout
        return [p for p in json.loads(out)["items"] if p["metadata"].get("deletionTimestamp")]

    # -- fixture ----------------------------------------------------------
    def setup(self):
        A = self.replicas[0]
        status, body, _ = A.api("POST", "/api/auth/login", {"username": "f02-admin", "password": self.bootstrap_password})
        if status != 200:
            raise RuntimeError(f"admin login failed: {status}")
        self.admin = ("bearer", body["token"])
        suffix = secrets.token_hex(3)
        self.users = {}
        for role in ("reader", "writer"):
            password = secrets.token_urlsafe(24)
            status, body, _ = A.api("POST", "/api/users", {"username": f"f02-{role}-{suffix}", "password": password,
                                                           "is_admin": False, "can_create_api_keys": True}, self.admin)
            if status not in (200, 201):
                raise RuntimeError(f"create {role}: {status} {body}")
            uid = body.get("id") or (body.get("user") or {}).get("id")
            status, login, _ = A.api("POST", "/api/auth/login", {"username": f"f02-{role}-{suffix}", "password": password})
            if status != 200:
                raise RuntimeError(f"{role} login failed: {status}")
            self.users[role] = {"id": uid, "session": ("bearer", login["token"])}
        push_token = secrets.token_hex(16)
        status, body, _ = A.api("POST", "/api/monitors", {"name": f"f02-fixture-push-{suffix}", "type": "push", "interval": 60,
                                                          "config": {"push_token": push_token}}, self.admin)
        if status not in (200, 201):
            raise RuntimeError(f"create monitor: {status} {body}")
        self.monitor_id = body["id"]
        status, _, _ = A.api("GET", f"/api/push/{push_token}?status=up&msg=f02")
        self.check("fixture.push_heartbeat_accepted", status == 200, {"http": status})
        levels = {"reader": "read", "writer": "write"}
        for role, user in self.users.items():
            status, _, _ = A.api("PUT", f"/api/users/{user['id']}/permissions", {"monitor_ids": [self.monitor_id], "groups": []}, self.admin)
            self.check(f"fixture.{role}_monitor_grant", status == 200, {"http": status})
            status = self.set_grants(role, ["storage", "queue"], levels[role])
            self.check(f"fixture.{role}_extension_grants", status == 200, {"http": status, "level": levels[role]})
        self.keys = {
            "reader": self.make_key("reader", ["mcp:read", "ext:storage:read", "ext:queue:read"]),
            "writer": self.make_key("writer", ["mcp", "ext:storage", "ext:queue"]),
        }

    def set_grants(self, role, ext_ids, level="read", via=None):
        via = via or self.replicas[0]
        status, _, _ = via.api("PUT", f"/api/users/{self.users[role]['id']}/extension-access",
                               {"grants": [{"extension_id": e, "level": level} for e in ext_ids]}, self.admin)
        return status

    def make_key(self, role, scopes, via=None):
        via = via or self.replicas[0]
        expires = (now() + timedelta(days=1)).replace(microsecond=0).isoformat().replace("+00:00", "Z")
        status, body, _ = via.api("POST", "/api/me/api-keys", {"name": f"f02-{role}-{secrets.token_hex(2)}", "scopes": scopes,
                                                                "expires_at": expires}, self.users[role]["session"])
        if status != 201:
            raise RuntimeError(f"create {role} key: {status} {body}")
        return {"id": body["api_key"]["id"], "auth": ("key", body["key"]), "raw": body["key"], "scopes": scopes}

    # -- checks -----------------------------------------------------------
    def check_ecs(self, cid, status, body):
        data = structured(body)
        ok = outcome(status, body).get("ok") and isinstance(data, dict)
        detail = {"outcome": outcome(status, body)}
        if ok:
            detail.update(keys_extra=sorted(set(data) - ECS_KEYS), used_bytes=data.get("used_bytes"), source=data.get("source"),
                          complete=data.get("complete"), private_marker=PRIVATE_MARKER in json.dumps(body))
            ok = (not detail["keys_extra"] and data.get("used_bytes") == ECS_USED_BYTES and data.get("source") == "storage"
                  and data.get("complete") is True and not detail["private_marker"])
        return self.check(cid, ok, detail)

    def check_kafka(self, cid, status, body):
        data = structured(body)
        ok = outcome(status, body).get("ok") and isinstance(data, dict)
        detail = {"outcome": outcome(status, body)}
        if ok:
            detail.update(keys_extra=sorted(set(data) - KAFKA_KEYS), total_bytes=data.get("total_bytes"), source=data.get("source"),
                          configured=data.get("configured_clusters"), fresh=data.get("fresh_clusters"),
                          complete=data.get("complete"), private_marker=PRIVATE_MARKER in json.dumps(body))
            ok = (not detail["keys_extra"] and data.get("total_bytes") == KAFKA_TOTAL_BYTES and data.get("source") == "queue"
                  and data.get("configured_clusters") == data.get("fresh_clusters") == 2 and data.get("complete") is True
                  and not detail["private_marker"])
        return self.check(cid, ok, detail)

    def combined(self, P, auth, ext_ids=("storage", "queue")):
        return P.call(auth, COMBINED, {"monitor_id": self.monitor_id, "extension_ids": list(ext_ids)})

    def check_combined(self, cid, status, body, expect):
        data = structured(body)
        detail = {"outcome": outcome(status, body)}
        ok = bool(detail["outcome"].get("ok")) and isinstance(data, dict)
        if ok:
            exts = {e.get("extension_id"): e for e in data.get("extensions") or []}
            detail["monitor_id_matches"] = (data.get("monitor") or {}).get("monitor_id") == self.monitor_id
            detail["observations"] = len((data.get("monitor") or {}).get("observations") or [])
            detail["statuses"] = {k: v.get("status") for k, v in exts.items()}
            detail["private_marker"] = PRIVATE_MARKER in json.dumps(body)
            ok = detail["monitor_id_matches"] and not detail["private_marker"] and set(exts) == set(expect)
            for ext_id, want in expect.items():
                got = exts.get(ext_id, {})
                ok = ok and got.get("status") in want
                if got.get("status") == "available":
                    if ext_id == "storage":
                        ok = ok and (got.get("ecs") or {}).get("used_bytes") == ECS_USED_BYTES
                    else:
                        ok = ok and (got.get("kafka") or {}).get("total_bytes") == KAFKA_TOTAL_BYTES
                else:
                    ok = ok and not got.get("ecs") and not got.get("kafka")
        return self.check(cid, ok, detail)

    def federated(self):
        reader, writer = self.keys["reader"]["auth"], self.keys["writer"]["auth"]
        cookie = {"Cookie": "f02_probe=1"}
        with self.phase("federated"):
            for P in self.replicas:
                p = f"federated.{P.label}"
                status, body = P.initialize(reader)
                self.check(f"{p}.initialize", status == 200 and ((body or {}).get("result") or {}).get("serverInfo", {}).get("name") == "uptime-phoenix",
                           {"http": status, "protocol": ((body or {}).get("result") or {}).get("protocolVersion")})
                status, names = P.tools(reader)
                ext_names = sorted(n for n in names or [] if n.startswith("ext__"))
                self.check(f"{p}.reader_tools_list", status == 200 and set(ext_names) == FED_TOOLS and COMBINED in (names or [])
                           and not any("threshold" in n for n in names or []), {"http": status, "ext_tools": ext_names, "count": len(names or [])})
                self.check_ecs(f"{p}.reader_ecs_summary", *P.call(reader, ECS_TOOL, headers=cookie))
                self.check_kafka(f"{p}.reader_kafka_summary", *P.call(reader, KAFKA_TOOL, headers=cookie))
                self.check_combined(f"{p}.reader_combined", *self.combined(P, reader),
                                    {"storage": {"available"}, "queue": {"available"}})
                status, body = P.call(reader, "phoenix_list_monitors", {})
                self.check(f"{p}.reader_core_list_monitors", outcome(status, body).get("ok") and contains_id(structured(body), self.monitor_id),
                           {"outcome": outcome(status, body)})
                status, body = P.call(reader, "phoenix_list_extensions", {})
                listed = sorted(e.get("id") for e in (structured(body) or {}).get("extensions", []) or [] if isinstance(e, dict)) if isinstance(structured(body), dict) else None
                self.check(f"{p}.reader_list_extensions", outcome(status, body).get("ok") and "storage" in json.dumps(structured(body)) and "queue" in json.dumps(structured(body)),
                           {"outcome": outcome(status, body), "ids": listed})
                # A write-capable owner (write grants, mcp + ext write scopes) gets the same two summaries.
                status, names = P.tools(writer)
                ext_names = sorted(n for n in names or [] if n.startswith("ext__"))
                self.check(f"{p}.writer_tools_list_read_only", status == 200 and set(ext_names) == FED_TOOLS
                           and not any("threshold" in n for n in names or []), {"http": status, "ext_tools": ext_names})
                status, body = P.call(writer, THRESHOLD_TOOL, {"cluster": "f02", "topic": "f02"})
                self.check(f"{p}.writer_threshold_name_refused", not outcome(status, body).get("ok"), {"outcome": outcome(status, body)})
                self.check_ecs(f"{p}.writer_ecs_summary", *P.call(writer, ECS_TOOL))
                self.check_kafka(f"{p}.writer_kafka_summary", *P.call(writer, KAFKA_TOOL))
                # Session JWTs are not federated principals.
                for role, auth in (("admin", self.admin), ("reader", self.users["reader"]["session"])):
                    status, names = P.tools(auth)
                    self.check(f"{p}.{role}_session_no_federated_tools", status == 200 and not any(n.startswith("ext__") for n in names or [])
                               and COMBINED not in (names or []), {"http": status})
                status, body = P.call(self.users["reader"]["session"], ECS_TOOL)
                self.check(f"{p}.reader_session_federated_call_refused", not outcome(status, body).get("ok"), {"outcome": outcome(status, body)})

    def direct(self):
        reader, writer = self.keys["reader"], self.keys["writer"]
        with self.phase("direct"):
            for P in self.replicas:
                p = f"direct.{P.label}"
                path = "/api/extensions/storage/call/mcp"
                hdr = {"Cookie": "f02_probe=1"}
                status, body = P.initialize(reader["auth"], path, hdr)
                self.check(f"{p}.storage_initialize", status == 200 and "result" in (body or {}), {"http": status})
                status, names = P.tools(reader["auth"], path, hdr)
                self.check(f"{p}.storage_reader_tools", status == 200 and "ecs_namespace_summary" in (names or []), {"http": status, "count": len(names or [])})
                status, body = P.call(reader["auth"], "ecs_namespace_summary", path=path, headers=hdr)
                data = structured(body) or {}
                self.check(f"{p}.storage_reader_read", outcome(status, body).get("ok") and data.get("namespace_used_bytes") == ECS_USED_BYTES,
                           {"outcome": outcome(status, body), "namespace_used_bytes": data.get("namespace_used_bytes")})
                path = "/api/extensions/queue/call/mcp"
                auth = ("authkey", reader["raw"])
                status, names = P.tools(auth, path, hdr)
                self.check(f"{p}.queue_reader_tools", status == 200 and "kafka_clusters_summary" in (names or [])
                           and "kafka_set_threshold" not in (names or []), {"http": status, "count": len(names or [])})
                status, body = P.call(auth, "kafka_clusters_summary", path=path, headers=hdr)
                totals = sorted(c.get("total_bytes") for c in (structured(body) or {}).get("clusters", []) or [])
                self.check(f"{p}.queue_reader_read", outcome(status, body).get("ok") and totals == [KAFKA_CLUSTER_BYTES, KAFKA_CLUSTER_BYTES],
                           {"outcome": outcome(status, body), "cluster_total_bytes": totals})
                status, names = P.tools(writer["auth"], path)
                self.observe(f"{p}.queue_writer_direct_tools", {"http": status, "has_set_threshold": "kafka_set_threshold" in (names or []),
                                                               "note": "direct gateway carries the owner's write identity; never called"})

    def check_claims(self, prefix="claims"):
        recs = self.claims()
        uid = {str(u["id"]): role for role, u in self.users.items()}
        def aud_ok(rec):
            aud = rec.get("aud")
            return aud == rec["_ext"] or (isinstance(aud, list) and aud == [rec["_ext"]])
        bad_verify = [r for r in recs if not r.get("verified")]
        forwarded = [r for r in recs if r.get("authorization_forwarded") or r.get("api_key_forwarded") or r.get("cookie_forwarded")]
        calls = [r for r in recs if r.get("mcp_method") == "tools/call"]
        self.check(f"{prefix}.all_verified", recs and not bad_verify, {"lines": len(recs), "unverified": len(bad_verify)})
        self.check(f"{prefix}.audience_issuer", all(aud_ok(r) and r.get("iss") == "uptime-phoenix" for r in recs),
                   {"bad": len([r for r in recs if not (aud_ok(r) and r.get("iss") == "uptime-phoenix")])})
        self.check(f"{prefix}.subject_is_key_owner", all(r.get("sub") in uid and r.get("kind") == "api_key" for r in recs),
                   {"subjects": sorted({uid.get(r.get("sub"), "other") for r in recs}), "kinds": sorted({str(r.get("kind")) for r in recs})})
        self.check(f"{prefix}.no_credentials_forwarded", not forwarded, {"forwarded": len(forwarded)})
        self.check(f"{prefix}.read_tools_only", all(r.get("tool") in RECEIVER_READ_TOOLS for r in calls),
                   {"tools": sorted({r.get("tool") for r in calls})})
        fed = [r for r in recs if self.in_phase(r, "federated")]
        fed_writer = [r for r in fed if uid.get(r.get("sub")) == "writer"]
        self.check(f"{prefix}.federated_read_ceiling", fed and fed_writer and all(r.get("scopes") == "read" for r in fed),
                   {"lines": len(fed), "writer_lines": len(fed_writer), "scopes": sorted({r.get("scopes") for r in fed})})
        direct = [r for r in recs if self.in_phase(r, "direct")]
        dw = {r.get("scopes") for r in direct if uid.get(r.get("sub")) == "writer"}
        dr = {r.get("scopes") for r in direct if uid.get(r.get("sub")) == "reader"}
        self.check(f"{prefix}.direct_scopes_follow_grant", dw == {"read write"} and dr == {"read"},
                   {"writer_scopes": sorted(dw), "reader_scopes": sorted(dr)})

    def network(self):
        ep = {}
        for ext_id in EXT:
            svc = f"{self.fullname}-ext-{ext_id}"
            slices = json.loads(self.kc("get", "endpointslices", "-l", f"kubernetes.io/service-name={svc}", "-o", "json").stdout)["items"]
            addrs = [a for s in slices for e in s.get("endpoints") or [] if (e.get("conditions") or {}).get("ready") for a in e.get("addresses", [])]
            pod_ip = self.kc("get", "pod", self.receiver_pod(ext_id), "-o", "jsonpath={.status.podIP}").stdout
            ports = sorted({p.get("port") for s in slices for p in s.get("ports") or []})
            ep[ext_id] = {"ready_endpoints": len(addrs), "matches_receiver_pod": addrs == [pod_ip], "ports": ports}
        self.check("network.endpoints", all(v["ready_endpoints"] == 1 and v["matches_receiver_pod"] and v["ports"] == [EXT[k]["port"]] for k, v in ep.items()), ep)
        cluster_ips = {e: self.kc("get", "svc", f"{self.fullname}-ext-{e}", "-o", "jsonpath={.spec.clusterIP}").stdout for e in EXT}
        targets = [(e, f"http://{self.svc_host(e)}:{EXT[e]['port']}{EXT[e]['path']}/health/ready") for e in EXT]
        script = "; ".join(f"echo DNS {e} $(nslookup {self.svc_host(e)} | sed -n '/^Name:/,$p' | awk '/^Address/ {{print $2}}')" for e in EXT)
        script += "; " + self.http_probe_script(targets)
        for P in self.replicas:
            out = self.probe_from_pod(P.pod, script)
            dns = dict(re.findall(r"^DNS (\S+) (\S*)$", out, re.M))
            probes = self.probe_results(out)
            self.check(f"network.{P.label}.dns_resolves_cluster_ip", all(dns.get(e) == cluster_ips[e] for e in EXT),
                       {e: dns.get(e) == cluster_ips[e] for e in EXT})
            self.check(f"network.{P.label}.receiver_traffic_allowed", all(probes.get(e) == "ok" for e in EXT), probes)
        # Design gap probe: any namespace may reach the receivers (ingress from namespaceSelector: {}).
        alien_ns = f"f02-alien-{self.mode}"
        self.kc("create", "namespace", alien_ns, ns=None, check=False)
        self.kc("label", "namespace", alien_ns, f"f02.run={self.cluster}", "--overwrite", ns=None)
        targets.append(("api", f"http://{self.fullname}.{self.ns}.svc.cluster.local:3000/api/health"))
        pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "f02-alien-probe", "namespace": alien_ns},
               "spec": {"restartPolicy": "Never", "securityContext": {"runAsUser": 65532, "runAsGroup": 65532, "runAsNonRoot": True},
                        "containers": [{"name": "probe", "image": "docker.io/library/busybox:1.36", "imagePullPolicy": "Never",
                                        "command": ["sh", "-c", self.http_probe_script(targets)],
                                        "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}}}]}}
        self.kc("apply", "-f", "-", stdin=json.dumps(pod), ns=None)
        self.kc("wait", "-n", alien_ns, "pod/f02-alien-probe", "--for=jsonpath={.status.phase}=Succeeded", "--timeout=120s", ns=None, check=False)
        probes = self.probe_results(self.kc("logs", "-n", alien_ns, "f02-alien-probe", ns=None).stdout)
        self.observe("policy_gap.other_namespace_reachability", {"from": "unrelated namespace", **probes,
                                                                 "note": "receiver and API ingress admit any namespace; not API-only isolation"})

    def record_policy(self):
        pols = json.loads(self.kc("get", "networkpolicy", "-o", "json").stdout)["items"]
        summary = {}
        for p in pols:
            spec = p["spec"]
            def peers(rules, key):
                out = []
                for r in rules or []:
                    who = [("ns:" + json.dumps(x.get("namespaceSelector"), sort_keys=True) if "namespaceSelector" in x else "")
                           + ("pod:" + json.dumps(x.get("podSelector"), sort_keys=True) if "podSelector" in x else "")
                           + ("cidr" if "ipBlock" in x else "") for x in r.get(key) or []] or ["any"]
                    ports = sorted(f"{x.get('protocol', 'TCP')}/{x.get('port', '*')}" for x in r.get("ports") or []) or ["all"]
                    out.append({"peers": who, "ports": ports})
                return out
            summary[p["metadata"]["name"]] = {"selects": spec.get("podSelector", {}).get("matchLabels", {}),
                                              "types": spec.get("policyTypes"),
                                              "ingress": peers(spec.get("ingress"), "from"),
                                              "egress": peers(spec.get("egress"), "to")}
        self.notes["effective_policies"] = summary
        self.observe("policy.effective", {"policies": sorted(summary)})

    def ingress_paths(self, cid, expect_kafka=True):
        pf = PortForward(self, "svc/traefik", 80, ns="kube-system")
        try:
            got = {}
            for label, path in (("dashboard", "/"), ("api_health", "/api/health"), ("storage", "/storage/health/ready"), ("kafka", "/kafka/health/ready")):
                status, ctype, raw = http("GET", f"http://127.0.0.1:{pf.port}{path}", headers={"Host": "phoenix.f02.test"})
                got[label] = status if label != "dashboard" else (status, "text/html" in ctype)
        finally:
            pf.close()
        ok = got["dashboard"] == (200, True) and got["api_health"] == 200 and got["storage"] == 200 and (got["kafka"] == 200) == expect_kafka
        return self.check(cid, ok, got)

    def deny(self, ext_id):
        other = "queue" if ext_id == "storage" else "storage"
        name = f"{self.fullname}-ext-{ext_id}"
        original = json.loads(self.kc("get", "networkpolicy", name, "-o", "json").stdout)
        for k in ("resourceVersion", "uid", "creationTimestamp", "managedFields", "generation", "selfLink"):
            original["metadata"].pop(k, None)
        original.pop("status", None)
        denied = copy.deepcopy(original)
        ports = denied["spec"]["ingress"][0].get("ports")
        # Replace the allow rule that admits the API pods with one that admits
        # only the ingress controller's namespace. The receiver stays
        # ingress-isolated; nothing is deleted and no deny rule is added.
        denied["spec"]["ingress"] = [{"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "kube-system"}}}], "ports": ports}]
        self.check(f"deny.{ext_id}.isolation_kept", "Ingress" in denied["spec"]["policyTypes"] and denied["spec"]["podSelector"] == original["spec"]["podSelector"],
                   {"policyTypes": denied["spec"]["policyTypes"], "rule": "ingress from kube-system only"})
        self.kc("replace", "-f", "-", stdin=json.dumps(denied))
        try:
            # Calico does not cut established keep-alive connections; let the
            # gateway's pooled connections to this receiver idle out first.
            time.sleep(IDLE_WAIT)
            reader = self.keys["reader"]["auth"]
            with self.phase(f"deny-{ext_id}"):
                for P in self.replicas:
                    p = f"deny.{ext_id}.{P.label}"
                    status, names = P.tools(reader)
                    ext_names = sorted(n for n in names or [] if n.startswith("ext__"))
                    self.check(f"{p}.only_denied_tool_hidden", status == 200 and ext_names == [EXT[other]["tool"]] and COMBINED in (names or []),
                               {"http": status, "ext_tools": ext_names})
                    status, body = P.call(reader, EXT[ext_id]["tool"])
                    o = outcome(status, body)
                    self.check(f"{p}.denied_source_fails", o.get("is_error") and not o.get("structured") and set(o.get("text", [])) <= SOURCE_FAILURES, {"outcome": o})
                    check_other = self.check_ecs if other == "storage" else self.check_kafka
                    check_other(f"{p}.other_source_works", *P.call(reader, EXT[other]["tool"]))
                    self.check_combined(f"{p}.combined_partial", *self.combined(P, reader),
                                        {ext_id: {"timed_out", "unavailable"}, other: {"available"}})
                    status, body = P.call(reader, "phoenix_list_monitors", {})
                    self.check(f"{p}.core_works", outcome(status, body).get("ok"), {"outcome": outcome(status, body)})
                    status, body = P.call(reader, EXT[ext_id]["receiver_tool"], path=f"/api/extensions/{ext_id}/call/mcp", timeout=20)
                    self.check(f"{p}.direct_denied_fails", not outcome(status, body).get("ok"), {"outcome": outcome(status, body)})
                    status, body = P.call(reader, EXT[other]["receiver_tool"], path=f"/api/extensions/{other}/call/mcp")
                    self.check(f"{p}.direct_other_works", outcome(status, body).get("ok"), {"outcome": outcome(status, body)})
                out = self.probe_from_pod(self.replicas[0].pod, self.http_probe_script(
                    [(e, f"http://{self.svc_host(e)}:{EXT[e]['port']}{EXT[e]['path']}/health/ready") for e in EXT]))
                probes = self.probe_results(out)
                self.check(f"deny.{ext_id}.network_from_api_pod", probes.get(ext_id) == "fail" and probes.get(other) == "ok", probes)
                self.ingress_paths(f"deny.{ext_id}.ingress_controller_still_admitted")
        finally:
            self.kc("replace", "-f", "-", stdin=json.dumps(original))
        reader = self.keys["reader"]["auth"]
        for P in self.replicas:
            p = f"restore.{ext_id}.{P.label}"
            status, names = P.tools(reader)
            self.check(f"{p}.tools_back", status == 200 and set(n for n in names or [] if n.startswith("ext__")) == FED_TOOLS, {"http": status})
            (self.check_ecs if ext_id == "storage" else self.check_kafka)(f"{p}.source_recovered", *P.call(reader, EXT[ext_id]["tool"]))
            self.check_combined(f"{p}.combined_recovered", *self.combined(P, reader), {"storage": {"available"}, "queue": {"available"}})

    def revocation(self):
        A, B = self.replicas
        # Key: delete through A, the next call through B must be refused.
        key = self.make_key("reader", ["mcp:read", "ext:storage:read", "ext:queue:read"])
        status, names = B.tools(key["auth"])
        self.check("revoke.key.names_cached_on_B", status == 200 and FED_TOOLS <= set(names or []), {"http": status})
        status, _, _ = A.api("DELETE", f"/api/me/api-keys/{key['id']}", auth=self.users["reader"]["session"])
        self.check("revoke.key.deleted_via_A", status in (200, 204), {"http": status})
        for name in (ECS_TOOL, KAFKA_TOOL):
            status, body = B.call(key["auth"], name)
            self.check(f"revoke.key.B_refuses_{name}", status == 401 and not structured(body), {"outcome": outcome(status, body)})
        status, body = self.combined(B, key["auth"])
        self.check("revoke.key.B_refuses_combined", status == 401, {"outcome": outcome(status, body)})
        # Grant: drop storage through A; B must refuse the cached ECS name and keep Kafka.
        reader = self.keys["reader"]["auth"]
        status, names = B.tools(reader)
        self.check("revoke.grant.names_cached_on_B", status == 200 and FED_TOOLS <= set(names or []), {"http": status})
        self.check("revoke.grant.changed_via_A", self.set_grants("reader", ["queue"]) == 200)
        status, body = B.call(reader, ECS_TOOL)
        o = outcome(status, body)
        self.check("revoke.grant.B_refuses_cached_ecs", (o.get("is_error") and not o.get("structured")) or "rpc_error" in o, {"outcome": o})
        self.check_kafka("revoke.grant.B_other_source_still_works", *B.call(reader, KAFKA_TOOL))
        status, body = self.combined(B, reader)
        self.check("revoke.grant.B_combined_withheld", not outcome(status, body).get("ok"), {"outcome": outcome(status, body)})
        status, names = B.tools(reader)
        self.check("revoke.grant.B_list_drops_ecs", status == 200 and ECS_TOOL not in (names or []) and KAFKA_TOOL in (names or []), {"http": status})
        self.check("revoke.grant.restored_via_A", self.set_grants("reader", ["storage", "queue"]) == 200)
        self.check_ecs("revoke.grant.B_recovers", *B.call(reader, ECS_TOOL))

    def in_flight(self):
        A, B = self.replicas
        reader = self.keys["reader"]["auth"]

        def during(call, revoke, at=0.8):
            box = {}
            t = threading.Thread(target=lambda: box.update(res=call()))
            t.start()
            time.sleep(at)
            revoke()
            t.join(30)
            return box.get("res", (0, None))

        status = self.set_delay("storage", 2000)
        if not self.check("inflight.receiver_delay_set", status == 204, {"http": status, "delay_ms": 2000}):
            return
        try:
            with self.phase("inflight-control"):
                self.check_ecs("inflight.control_without_revocation", *B.call(reader, ECS_TOOL))
            with self.phase("inflight-grant"):
                status, body = during(lambda: B.call(reader, ECS_TOOL), lambda: self.set_grants("reader", ["queue"]))
                o = outcome(status, body)
                self.check("inflight.grant_revoked_withholds_data", o.get("is_error") and not o.get("structured") and o.get("text") == ["permission denied"], {"outcome": o})
            self.set_grants("reader", ["storage", "queue"])
            key = self.make_key("reader", ["mcp:read", "ext:storage:read", "ext:queue:read"])
            with self.phase("inflight-key"):
                status, body = during(lambda: B.call(key["auth"], ECS_TOOL),
                                      lambda: A.api("DELETE", f"/api/me/api-keys/{key['id']}", auth=self.users["reader"]["session"]))
                o = outcome(status, body)
                self.check("inflight.key_revoked_withholds_data", o.get("is_error") and not o.get("structured") and o.get("text") == ["permission denied"], {"outcome": o})
            with self.phase("inflight-combined"):
                status, body = during(lambda: self.combined(B, reader), lambda: self.set_grants("reader", ["queue"]))
                o = outcome(status, body)
                self.check("inflight.combined_revoked_withholds_all", not o.get("ok") and not structured(body), {"outcome": o})
            self.set_grants("reader", ["storage", "queue"])
        finally:
            self.check("inflight.receiver_delay_cleared", self.set_delay("storage", 0) == 204)
        recs = [r for r in self.claims() if r.get("_ext") == "storage" and r.get("mcp_method") == "tools/call"]
        for name in ("inflight-control", "inflight-grant", "inflight-key", "inflight-combined"):
            hits = [r for r in recs if self.in_phase(r, name)]
            self.check(f"{name}.receiver_answered_after_delay", hits and all(r.get("status") == 200 and r.get("delay_ms") == 2000 for r in hits),
                       {"calls": len(hits), "statuses": sorted({r.get("status") for r in hits}), "delay_ms": sorted({r.get("delay_ms") for r in hits})})

    def rollback(self):
        reader = self.keys["reader"]["auth"]
        before = {P.label: P.pod for P in self.replicas}
        self.helm_upgrade([])
        self.connect_replicas()
        self.check("rollback.new_pods", all(P.pod not in before.values() for P in self.replicas), {"replicas": len(self.replicas)})
        env = json.loads(self.kc("get", f"deploy/{self.fullname}-api", "-o", "json").stdout)["spec"]["template"]["spec"]["containers"][0].get("env") or []
        self.check("rollback.federation_env_removed", not any(e["name"].startswith("MCP_") and "FEDERATION" in e["name"] for e in env))
        for P in self.replicas:
            p = f"rollback.{P.label}"
            status, names = P.tools(reader)
            self.check(f"{p}.no_federated_names", status == 200 and not any(n.startswith("ext__") for n in names or []) and COMBINED not in (names or []), {"http": status})
            for name in (ECS_TOOL, KAFKA_TOOL, COMBINED):
                status, body = P.call(reader, name, {"monitor_id": self.monitor_id, "extension_ids": ["storage"]} if name == COMBINED else {})
                o = outcome(status, body)
                self.check(f"{p}.cached_{name}_fails", not o.get("ok") and not structured(body), {"outcome": o})
            status, body, _ = P.api("GET", "/api/extensions", auth=self.users["reader"]["session"])
            ids = sorted(e.get("id") for e in body or [] if isinstance(e, dict)) if isinstance(body, list) else None
            self.check(f"{p}.catalog_kept", status == 200 and ids == ["queue", "storage"], {"http": status, "ids": ids})
            status, body, _ = P.api("GET", f"/api/users/{self.users['reader']['id']}/extension-access", auth=self.admin)
            grants = sorted(f"{g.get('extension_id')}:{g.get('level')}" for g in (body or {}).get("grants", []))
            self.check(f"{p}.grants_kept", status == 200 and grants == ["queue:read", "storage:read"], {"grants": grants})
            status, body = P.call(reader, "ecs_namespace_summary", path="/api/extensions/storage/call/mcp")
            self.check(f"{p}.direct_storage_read", outcome(status, body).get("ok") and (structured(body) or {}).get("namespace_used_bytes") == ECS_USED_BYTES,
                       {"outcome": outcome(status, body)})
            status, names = P.tools(reader, "/api/extensions/queue/call/mcp")
            self.check(f"{p}.direct_queue_discovery", status == 200 and "kafka_clusters_summary" in (names or []), {"http": status})
            status, body = P.call(reader, "kafka_clusters_summary", path="/api/extensions/queue/call/mcp")
            self.check(f"{p}.direct_queue_read", outcome(status, body).get("ok"), {"outcome": outcome(status, body)})
        self.helm_upgrade(FED_ENV)
        self.connect_replicas()
        for P in self.replicas:
            status, names = P.tools(reader)
            self.check(f"reenable.{P.label}.names_back", status == 200 and FED_TOOLS <= set(names or []) and COMBINED in (names or []), {"http": status})
            self.check_ecs(f"reenable.{P.label}.ecs", *P.call(reader, ECS_TOOL))
            self.check_kafka(f"reenable.{P.label}.kafka", *P.call(reader, KAFKA_TOOL))

    def topology(self):
        pods = json.loads(self.kc("get", "pods", "-o", "json").stdout)["items"]
        summary = sorted(f"{p['metadata']['labels'].get('app.kubernetes.io/component', p['metadata']['labels'].get('app.kubernetes.io/name', '?'))}:"
                         f"{'ready' if all(c.get('ready') for c in p['status'].get('containerStatuses', [])) else p['status'].get('phase')}"
                         for p in pods if not p["metadata"].get("deletionTimestamp"))
        self.notes["pods"] = summary
        self.check("topology.two_api_replicas", len(self.api_pods()) >= 2, {"pods": summary})
        if self.mode == "split":
            worker = self.kc("get", f"deploy/{self.fullname}-worker", "-o", "jsonpath={.status.readyReplicas}").stdout
            self.check("topology.split_worker_ready", worker == "1", {"ready_replicas": worker})
        for P in self.replicas:
            status, _, ctype = P.api("GET", "/")
            self.check(f"topology.{P.label}.dashboard_served", status == 200 and "text/html" in ctype, {"http": status})

    def run(self):
        self.guard()
        self.connect_replicas()
        try:
            self.topology()
            self.setup()
            self.federated()
            self.direct()
            self.check_claims()
            self.record_policy()
            self.network()
            self.ingress_paths("ingress.paths_before_deny")
            for ext_id in ("queue", "storage"):
                self.deny(ext_id)
            self.ingress_paths("ingress.paths_after_restore")
            self.revocation()
            self.in_flight()
            self.rollback()
            self.check_claims("claims_whole_run")
        except Exception as e:  # noqa: BLE001 - record the abort, then fail the run
            self.check("harness.aborted", False, {"error": f"{type(e).__name__}: {str(e)[:300]}"})
        finally:
            for pf in self.forwards:
                pf.close()
            failed = [r["id"] for r in self.results if r["ok"] is False]
            report = {"mode": self.mode, "namespace": self.ns, "started": self.started.isoformat(), "finished": now().isoformat(),
                      "passed": sum(1 for r in self.results if r["ok"] is True), "failed": failed,
                      "notes": self.notes, "results": self.results}
            self.out.parent.mkdir(parents=True, exist_ok=True)
            self.out.write_text(json.dumps(report, indent=1, default=str))
            print(f"{self.mode}: {report['passed']} passed, {len(failed)} failed -> {self.out}")
        return 1 if failed else 0


def main():
    if len(sys.argv) != 4 or sys.argv[2] not in ("all", "split"):
        print(__doc__.split("\n\n")[1], file=sys.stderr)
        return 2
    return Harness(*sys.argv[1:]).run()


if __name__ == "__main__":
    sys.exit(main())
