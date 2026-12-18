#!/usr/bin/env python3
"""Assert in-release NetworkPolicy egress ports are scoped to this release.

Consumes `helm template` output on stdin. Every egress rule of this chart's
NetworkPolicies that opens an in-cluster-only port (the API's 3000 or the
web container port 8080) must carry a `to:` selector; an unscoped rule
would open that port to every destination. Ports 53/80/443 (DNS and HTTP
monitor checks), the database, the event bus and cloudflared's 7844 edge
port are destination-agnostic by design and are not checked.

With --expect-worker-api, the render must also contain a NetworkPolicy
named *-worker-api that selects component: worker, has only the Egress
policyType, and allows exactly TCP 3000 toward component: api pods (the
split-mode worker's wait-for-api init container). With
--forbid-worker-api, no *-worker-api NetworkPolicy may be rendered.

No YAML dependency: the check walks the rendered text.
"""

import argparse

import re
import sys

IN_RELEASE_PORTS = {"3000", "8080"}


def documents(text):
    doc = []
    for line in text.splitlines():
        if line.strip() == "---":
            if doc:
                yield doc
            doc = []
            continue
        doc.append(line)
    if doc:
        yield doc


def egress_rules(doc):
    """Yield the text lines of each item under spec.egress."""
    for i, line in enumerate(doc):
        m = re.match(r"^(\s*)egress:\s*$", line)
        if not m:
            continue
        base = len(m.group(1))
        rule = None
        for nxt in doc[i + 1:]:
            if not nxt.strip() or nxt.lstrip().startswith("#"):
                continue
            ind = len(nxt) - len(nxt.lstrip(" "))
            if ind <= base and not nxt.lstrip().startswith("- "):
                break
            if ind <= base + 2 and nxt.lstrip().startswith("- "):
                if rule is not None:
                    yield rule
                rule = [nxt]
            elif rule is not None:
                rule.append(nxt)
        if rule is not None:
            yield rule


def metadata_name(doc):
    """Return metadata.name of a rendered document, or ''."""
    in_meta = False
    for line in doc:
        if re.match(r"^metadata:\s*$", line):
            in_meta = True
            continue
        if in_meta:
            if line.strip() and not line.startswith(" "):
                break
            m = re.match(r"^  name:\s*(\S+)\s*$", line)
            if m:
                return m.group(1)
    return ""


def section(doc, key, indent):
    """Return the lines nested under the key at the given indent (excluding it)."""
    out = None
    for line in doc:
        if out is None:
            if re.match(r"^ {%d}%s:\s*$" % (indent, re.escape(key)), line):
                out = []
            continue
        if line.strip() and not line.lstrip().startswith("#"):
            if len(line) - len(line.lstrip(" ")) <= indent:
                break
        out.append(line)
    return out


def items(lines):
    return [l.strip()[2:].strip() for l in lines or [] if l.strip().startswith("- ")]


def meaningful(lines):
    return [l.strip() for l in lines or [] if l.strip() and not l.strip().startswith("#")]


def check_worker_api(doc, name):
    """Assert the *-worker-api policy is exactly worker -> api TCP 3000 egress."""
    errors = []
    spec = section(doc, "spec", 0)
    if spec is None:
        return [f"{name}: no spec"]
    selector = section(spec, "podSelector", 2)
    sel = meaningful(section(selector or [], "matchLabels", 4))
    if "component: worker" not in sel:
        errors.append(f"{name}: podSelector must select component: worker (got {sel})")
    types = items(section(spec, "policyTypes", 2))
    if types != ["Egress"]:
        errors.append(f"{name}: policyTypes must be [Egress] only (got {types})")
    rules = list(egress_rules(doc))
    if len(rules) != 1:
        errors.append(f"{name}: expected exactly one egress rule (got {len(rules)})")
    for rule in rules:
        text = "\n".join(rule)
        ports = re.findall(r"^\s*-?\s*port:\s*(\S+)\s*$", text, re.M)
        protos = re.findall(r"protocol:\s*(\S+)", text)
        if ports != ["3000"] or protos != ["TCP"]:
            errors.append(f"{name}: egress must allow exactly TCP 3000 (ports {ports}, protocols {protos})")
        if not any(re.match(r"^\s*-?\s*to:\s*$", l) for l in rule):
            errors.append(f"{name}: egress to TCP 3000 must be scoped with to:")
            continue
        # The rule's first line is "- to:", so collect the deeper lines after it.
        peers = []
        started = False
        to_indent = 0
        for l in rule:
            if not started:
                if re.match(r"^\s*-?\s*to:\s*$", l):
                    started = True
                    to_indent = len(l) - len(l.lstrip(" "))
                continue
            if l.strip() and not l.strip().startswith("#"):
                if len(l) - len(l.lstrip(" ")) <= to_indent + 2:
                    break
            if l.strip():
                peers.append(l.strip())
        if any(re.match(r"^-?\s*(namespaceSelector|ipBlock):", x) for x in peers):
            errors.append(f"{name}: egress to: must be a podSelector only (got {peers})")
        if not any(re.match(r"^-\s*podSelector:$", x) for x in peers):
            errors.append(f"{name}: egress to: must use podSelector (got {peers})")
        if "component: api" not in peers:
            errors.append(f"{name}: egress to: must select component: api (got {peers})")
        if len([x for x in peers if x.startswith("- ")]) != 1:
            errors.append(f"{name}: egress to: must have exactly one peer (got {peers})")
    return errors


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--expect-worker-api", action="store_true",
                       help="require the split-mode *-worker-api NetworkPolicy (worker -> api TCP 3000)")
    group.add_argument("--forbid-worker-api", action="store_true",
                       help="fail if a *-worker-api NetworkPolicy is rendered")
    args = parser.parse_args()

    errors = []
    policies = 0
    worker_api = []
    for doc in documents(sys.stdin.read()):
        src = next((l for l in doc if l.startswith("# Source:")), "")
        if "/charts/" in src or not any(re.match(r"^kind:\s*NetworkPolicy", l) for l in doc):
            continue
        policies += 1
        name = metadata_name(doc)
        if name.endswith("-worker-api"):
            worker_api.append(name)
            if args.expect_worker_api:
                errors.extend(check_worker_api(doc, name))
        for rule in egress_rules(doc):
            text = "\n".join(rule)
            ports = set(re.findall(r"port:\s*(\d+)", text))
            if ports & IN_RELEASE_PORTS and not re.search(r"^\s*-?\s*to:", text, re.M):
                errors.append(f"{src}: egress rule opens {sorted(ports & IN_RELEASE_PORTS)} to every destination")
    if policies == 0:
        errors.append("no NetworkPolicy rendered; enable networkPolicy.enabled for this check")
    if args.expect_worker_api and len(worker_api) != 1:
        errors.append(f"expected exactly one *-worker-api NetworkPolicy, found {len(worker_api)}")
    if args.forbid_worker_api and worker_api:
        errors.append(f"unexpected *-worker-api NetworkPolicy rendered: {worker_api}")
    suffix = ""
    if args.expect_worker_api:
        suffix = "; worker-api egress is worker -> api TCP 3000"
    elif args.forbid_worker_api:
        suffix = "; no worker-api NetworkPolicy"
    for e in errors:
        print("FAIL:", e, file=sys.stderr)
    if not errors:
        print(f"ok: {policies} NetworkPolicy object(s); in-release egress ports are scoped{suffix}")
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
