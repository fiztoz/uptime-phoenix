"""Unit tests for the fail-closed govulncheck gate (issue #225)."""

from datetime import date
import copy
import json
from pathlib import Path
import re
import tempfile
import unittest

import govulncheck_gate as gate

# Release versions only: vMAJOR.MINOR.PATCH. Pseudo-versions and pre-releases
# are rejected so a downgrade to an affected v0.58 line cannot sneak through.
_GO_RELEASE_VERSION = re.compile(r"^v(\d+)\.(\d+)\.(\d+)$")


def parse_go_release_version(version: str) -> tuple[int, int, int]:
    match = _GO_RELEASE_VERSION.fullmatch(version)
    if match is None:
        raise ValueError(f"not a vMAJOR.MINOR.PATCH Go release version: {version!r}")
    return int(match.group(1)), int(match.group(2)), int(match.group(3))


def required_module_version(go_mod: str, module: str) -> str:
    """Return the version required for module from a go.mod body."""
    versions: list[str] = []
    in_require = False
    for raw in go_mod.splitlines():
        line = raw.split("//", 1)[0].rstrip()
        if not line.strip():
            continue
        if not in_require and line.startswith("require ("):
            in_require = True
            continue
        if in_require:
            if line.strip() == ")":
                in_require = False
                continue
            parts = line.split()
            if len(parts) >= 2 and parts[0] == module:
                versions.append(parts[1])
            continue
        if line.startswith("require "):
            parts = line.split()
            if len(parts) >= 3 and parts[1] == module:
                versions.append(parts[2])
    if not versions:
        raise ValueError(f"go.mod has no require line for {module}")
    unique = set(versions)
    if len(unique) > 1:
        raise ValueError(f"go.mod has conflicting require versions for {module}: {versions}")
    return versions[0]


def make_stream(*entries):
    return "\n".join(json.dumps(entry, indent=2) for entry in entries) + "\n"


ECHO_OSV_6872 = {
    "osv": {
        "id": "GO-2026-6872",
        "aliases": ["CVE-2026-118653", "GHSA-246p-cpwv-v3jq"],
        "summary": "Rate Limiter Bypass via Spoofed X-Forwarded-For Header in Default Configuration in github.com/labstack/echo",
    }
}

ECHO_FINDING_6872 = {
    "finding": {
        "osv": "GO-2026-6872",
        "trace": [
            {
                "module": "github.com/labstack/echo/v4",
                "version": "v4.16.3",
                "package": "github.com/labstack/echo/v4",
                "function": "New",
            }
        ],
    }
}

FIXABLE_FINDING = {
    "finding": {
        "osv": "GO-2026-6865",
        "fixed_version": "v1.20.2",
        "trace": [
            {
                "module": "github.com/klauspost/compress",
                "version": "v1.20.1",
                "package": "github.com/klauspost/compress/fse",
                "function": "Decompress",
            }
        ],
    }
}

ECHO_SCOPE = {
    "GO-2026-6872": {
        "id": "GO-2026-6872",
        "module": "github.com/labstack/echo/v4",
        "versions": {"v4.16.3"},
    }
}

ECHO_6872_CONFIG = """
[[IgnoredVulns]]
id = "GO-2026-6872"
ignoreUntil = 2026-12-05
reason = "Echo 4.16.3 fixes GHSA-246p-cpwv-v3jq upstream; vuln.go.dev omits fixed version on v4."
"""


def echo_finding(module: str, version: str) -> dict:
    finding = copy.deepcopy(ECHO_FINDING_6872)
    finding["finding"]["trace"][0]["module"] = module
    finding["finding"]["trace"][0]["version"] = version
    return finding


MODULE_ONLY_FINDING = {
    "finding": {
        "osv": "GO-2026-5932",
        "fixed_version": "v0.58.1",
        "trace": [
            {
                "module": "golang.org/x/crypto",
                "version": "v0.58.0",
            }
        ],
    }
}


class GovulncheckGateTests(unittest.TestCase):
    def write_config(self, body: str) -> Path:
        handle = tempfile.NamedTemporaryFile("w", suffix=".toml", delete=False)
        handle.write(body)
        handle.close()
        path = Path(handle.name)
        self.addCleanup(path.unlink, missing_ok=True)
        return path

    def test_allows_unfixed_symbol_finding_covered_by_active_exception(self):
        cfg = self.write_config(ECHO_6872_CONFIG)
        ignores = gate.load_ignores(cfg, today=date(2026, 11, 7))
        stream = make_stream(ECHO_OSV_6872, ECHO_FINDING_6872, MODULE_ONLY_FINDING)
        blocked, suppressed = gate.evaluate_stream(stream, ignores, ECHO_SCOPE)
        self.assertEqual(blocked, [])
        self.assertEqual(sorted(suppressed), ["GO-2026-6872"])

    def test_rejects_listed_finding_at_older_affected_version(self):
        ignores = gate.load_ignores(self.write_config(ECHO_6872_CONFIG), today=date(2026, 11, 7))
        for version in ("v4.16.2", "v4.15.0"):
            with self.subTest(version=version):
                stream = make_stream(ECHO_OSV_6872, echo_finding("github.com/labstack/echo/v4", version))
                blocked, suppressed = gate.evaluate_stream(stream, ignores, ECHO_SCOPE)
                self.assertEqual(suppressed, set())
                self.assertEqual([f["osv"] for f in blocked], ["GO-2026-6872"])

    def test_rejects_listed_finding_in_mismatched_module(self):
        ignores = gate.load_ignores(self.write_config(ECHO_6872_CONFIG), today=date(2026, 11, 7))
        for module in ("github.com/labstack/echo", "github.com/labstack/echo/v5", "example.com/fork/echo/v4"):
            with self.subTest(module=module):
                stream = make_stream(ECHO_OSV_6872, echo_finding(module, "v4.16.3"))
                blocked, suppressed = gate.evaluate_stream(stream, ignores, ECHO_SCOPE)
                self.assertEqual(suppressed, set())
                self.assertEqual([f["osv"] for f in blocked], ["GO-2026-6872"])

    def test_rejects_listed_finding_without_scope_entry(self):
        ignores = gate.load_ignores(self.write_config(ECHO_6872_CONFIG), today=date(2026, 11, 7))
        stream = make_stream(ECHO_OSV_6872, ECHO_FINDING_6872)
        blocked, suppressed = gate.evaluate_stream(stream, ignores, {})
        self.assertEqual(suppressed, set())
        self.assertEqual([f["osv"] for f in blocked], ["GO-2026-6872"])

    def test_rejects_scope_without_ignore_entry(self):
        scope = self.write_config(
            """
[[Scope]]
id = "GO-2026-6875"
module = "github.com/labstack/echo/v4"
versions = ["v4.16.3"]
"""
        )
        ignores = gate.load_ignores(self.write_config(ECHO_6872_CONFIG), today=date(2026, 11, 7))
        with self.assertRaisesRegex(ValueError, "no IgnoredVulns entry"):
            gate.load_scopes(scope, ignores)

    def test_rejects_scope_without_versions(self):
        scope = self.write_config(
            """
[[Scope]]
id = "GO-2026-6872"
module = "github.com/labstack/echo/v4"
versions = []
"""
        )
        ignores = gate.load_ignores(self.write_config(ECHO_6872_CONFIG), today=date(2026, 11, 7))
        with self.assertRaisesRegex(ValueError, "invalid Scope entry"):
            gate.load_scopes(scope, ignores)

    def test_rejects_expired_exception_in_config(self):
        cfg = self.write_config(
            """
[[IgnoredVulns]]
id = "GO-2026-6872"
ignoreUntil = 2026-11-01
reason = "Expired exception must fail closed."
"""
        )
        with self.assertRaisesRegex(ValueError, "expired"):
            gate.load_ignores(cfg, today=date(2026, 11, 7))

    def test_rejects_exception_with_empty_or_missing_reason(self):
        # Every exception must explain itself. Owner and tracking issue live in
        # the reason/comments as documentation; the gate enforces only a
        # non-empty reason and a valid, unexpired ignoreUntil.
        for reason_line in ('reason = ""\n', 'reason = "   "\n', ""):
            with self.subTest(reason_line=reason_line):
                cfg = self.write_config(
                    '[[IgnoredVulns]]\nid = "GHSA-fc5q-39xc-vjpf"\nignoreUntil = 2026-12-18\n' + reason_line
                )
                with self.assertRaisesRegex(ValueError, "invalid IgnoredVulns entry"):
                    gate.load_ignores(cfg, today=date(2026, 11, 18))

    def test_exception_is_still_valid_on_its_ignore_until_date(self):
        # The gate accepts the ignoreUntil date itself; osv-scanner treats that
        # date as already expired, so CI goes red on ignoreUntil, not the day after.
        cfg = self.write_config(
            '[[IgnoredVulns]]\nid = "GHSA-fc5q-39xc-vjpf"\nignoreUntil = 2026-12-18\nreason = "Build-time only."\n'
        )
        self.assertIn("GHSA-fc5q-39xc-vjpf", gate.load_ignores(cfg, today=date(2026, 12, 18)))
        with self.assertRaisesRegex(ValueError, "expired"):
            gate.load_ignores(cfg, today=date(2026, 12, 19))

    def test_rejects_symbol_finding_with_available_fixed_version_even_if_listed(self):
        cfg = self.write_config(
            """
[[IgnoredVulns]]
id = "GO-2026-6865"
ignoreUntil = 2026-12-05
reason = "Must not suppress a symbol finding that has a fixed_version."
"""
        )
        ignores = gate.load_ignores(cfg, today=date(2026, 11, 7))
        stream = make_stream(FIXABLE_FINDING)
        blocked, suppressed = gate.evaluate_stream(stream, ignores, ECHO_SCOPE)
        self.assertEqual(suppressed, set())
        self.assertEqual(len(blocked), 1)
        self.assertEqual(blocked[0]["osv"], "GO-2026-6865")

    def test_rejects_unlisted_symbol_finding(self):
        cfg = self.write_config("")
        ignores = gate.load_ignores(cfg, today=date(2026, 11, 7))
        stream = make_stream(ECHO_OSV_6872, ECHO_FINDING_6872)
        blocked, suppressed = gate.evaluate_stream(stream, ignores, ECHO_SCOPE)
        self.assertEqual(suppressed, set())
        self.assertEqual(len(blocked), 1)
        self.assertEqual(blocked[0]["osv"], "GO-2026-6872")

    def test_repository_osv_scanner_toml_is_valid_today(self):
        repo_cfg = Path(__file__).resolve().parent.parent / "osv-scanner.toml"
        ignores = gate.load_ignores(repo_cfg, today=date(2026, 12, 2))
        self.assertNotIn("GO-2026-6872", ignores)
        self.assertNotIn("GO-2026-6875", ignores)
        self.assertNotIn("GO-2026-5932", ignores)
        self.assertEqual(ignores, {})

    def test_repository_has_no_govulncheck_exceptions_and_x_crypto_at_least_v0_59_0(self):
        root = Path(__file__).resolve().parent.parent
        ignores = gate.load_ignores(root / "osv-scanner.toml", today=date(2026, 12, 2))
        scopes = gate.load_scopes(root / "govulncheck-scope.toml", ignores)
        go_mod = (root / "go.mod").read_text(encoding="utf-8")
        self.assertNotIn("GO-2026-6872", scopes)
        self.assertNotIn("GO-2026-6875", scopes)
        self.assertNotIn("GO-2026-5932", scopes)
        self.assertEqual(scopes, {})
        self.assertIn("github.com/labstack/echo/v4 v4.16.6", go_mod)
        minimum = "v0.59.0"
        version = required_module_version(go_mod, "golang.org/x/crypto")
        self.assertGreaterEqual(
            parse_go_release_version(version),
            parse_go_release_version(minimum),
            f"go.mod requires golang.org/x/crypto {version}; need >= {minimum} "
            f"(GO-2026-5932 is fixed in {minimum}, which deletes x/crypto/openpgp)",
        )


class GoModVersionTests(unittest.TestCase):
    """Numeric >= comparison for go.mod module versions (not string compare)."""

    def test_parse_release_version(self):
        self.assertEqual(parse_go_release_version("v0.59.0"), (0, 59, 0))
        self.assertEqual(parse_go_release_version("v0.100.0"), (0, 100, 0))
        with self.assertRaisesRegex(ValueError, "not a vMAJOR.MINOR.PATCH"):
            parse_go_release_version("0.59.0")
        with self.assertRaisesRegex(ValueError, "not a vMAJOR.MINOR.PATCH"):
            parse_go_release_version("v0.58.1-0.20261009181718-2f1f834330b2")

    def test_x_crypto_lower_bound_is_numeric_not_lexical(self):
        minimum = parse_go_release_version("v0.59.0")
        self.assertGreaterEqual(parse_go_release_version("v0.59.0"), minimum)
        self.assertGreaterEqual(parse_go_release_version("v0.60.0"), minimum)
        self.assertLess(parse_go_release_version("v0.58.9"), minimum)
        # "v0.100.0" is lexically less than "v0.59.0" ('1' < '5'), but newer.
        self.assertLess("v0.100.0", "v0.59.0")
        self.assertGreater(parse_go_release_version("v0.100.0"), minimum)

    def test_required_module_version_reads_require_block(self):
        go_mod = (
            "module example.com/app\n\n"
            "require (\n"
            "\tgolang.org/x/crypto v0.60.0\n"
            "\tgithub.com/labstack/echo/v4 v4.16.6\n"
            ")\n"
        )
        self.assertEqual(required_module_version(go_mod, "golang.org/x/crypto"), "v0.60.0")
        with self.assertRaisesRegex(ValueError, "no require line"):
            required_module_version(go_mod, "golang.org/x/net")


if __name__ == "__main__":
    unittest.main()
