#!/usr/bin/env python3
"""Offline tests of the actual release shell steps, with inert transport/CLI fixtures.

Download fixtures can substitute only the expected digest in the extracted step.
It does not execute or qualify the published wfctl binary or release artifacts.
"""

import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest


ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = ROOT / ".github/workflows/release.yml"
WFCTL_SHA256 = "046b445cf14ba53d7b4185b43ebd20528a7c118b33dcb8a7c38cd5094e274fb0"
WFCTL_URL = "https://github.com/GoCodeAlone/workflow/releases/download/v0.63.2/wfctl-linux-amd64"


def release_job():
    lines = WORKFLOW.read_text().splitlines()
    if lines.count("  release:") != 1:
        raise AssertionError("expected one release job")
    start = lines.index("  release:") + 1
    end = next((i for i in range(start, len(lines))
                if re.fullmatch(r"  [A-Za-z0-9_-]+:", lines[i])), len(lines))
    return lines[start:end]


def release_step(marker):
    """Select one unique step from the release job, rejecting ambiguous input."""
    job = release_job()
    if job.count(marker) != 1:
        raise AssertionError("expected one release step: " + marker)
    start = job.index(marker) + 1
    end = next((i for i in range(start, len(job))
                if job[i].startswith("      - ")), len(job))
    return job[start:end]


def run_step(name):
    """Read the literal shell body, not a separately maintained implementation."""
    lines = release_step("      - name: " + name)
    if lines.count("        run: |") != 1:
        raise AssertionError("expected one literal run block: " + name)
    run = lines.index("        run: |") + 1
    body = []
    for line in lines[run:]:
        if line and not line.startswith("          "):
            break
        body.append(line[10:])
    if not body:
        raise AssertionError("empty release run step: " + name)
    return "\n".join(body) + "\n"


class ReleaseWorkflowTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="crm release fixture ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.bin = self.root / "fixture-bin"
        self.bin.mkdir()
        self.runner = self.root / "runner temp"
        self.runner.mkdir()
        self.cwd = self.root / "checkout"
        (self.cwd / "dist").mkdir(parents=True)
        self.payload = self.root / "payload"
        self.log = self.root / "invocation.json"
        self.operations = self.root / "permission-operations.jsonl"
        self.executable(self.payload, """
            import os, pathlib
            pathlib.Path(os.environ['FIXTURE_LOG']).write_text('download executed')
        """)
        self.env = {
            "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
            "HOME": str(self.root), "TMPDIR": str(self.root),
            "RUNNER_TEMP": str(self.runner), "FIXTURE_PAYLOAD": str(self.payload),
            "FIXTURE_LOG": str(self.log), "FIXTURE_MODE": "success",
            "FIXTURE_ARCH": "x86_64", "FIXTURE_EXIT": "0",
            "FIXTURE_OPERATIONS": str(self.operations),
        }
        self.executable(self.bin / "curl", """
            import os, pathlib, sys
            args = sys.argv[1:]
            if args[-1] != os.environ['FIXTURE_URL']:
                sys.exit(90)
            output = pathlib.Path(args[args.index('-o') + 1])
            mode = os.environ['FIXTURE_MODE']
            if mode == 'error': sys.exit(22)
            if mode == 'partial':
                output.write_bytes(b'partial')
                sys.exit(22)
            output.write_bytes(pathlib.Path(os.environ['FIXTURE_PAYLOAD']).read_bytes())
        """)
        self.env["FIXTURE_URL"] = WFCTL_URL
        for command in ("chmod", "install"):
            actual = shutil.which(command)
            if actual is None:
                raise AssertionError("missing installed tool: " + command)
            # Record permission-changing operations, then run the real host tool.
            self.executable(self.bin / command, """
                import json, os, pathlib, sys
                with pathlib.Path(os.environ['FIXTURE_OPERATIONS']).open('a') as log:
                    log.write(json.dumps(sys.argv) + '\\n')
                os.execv(ACTUAL, [ACTUAL, *sys.argv[1:]])
            """.replace("ACTUAL", repr(actual)))
        self.executable(self.bin / "uname", """
            import os
            print(os.environ['FIXTURE_ARCH'])
        """)
        self.cli = self.runner / "wfctl-bin/wfctl"
        self.cli.parent.mkdir()
        self.executable(self.cli, """
            import json, os, pathlib, sys
            pathlib.Path(os.environ['FIXTURE_LOG']).write_text(json.dumps(sys.argv[1:]))
            sys.exit(int(os.environ['FIXTURE_EXIT']))
        """)

    def executable(self, path, body):
        path.write_text("#!" + sys.executable + "\n" + textwrap.dedent(body).lstrip())
        path.chmod(0o755)

    def execute(self, body):
        body = body.replace("${{ secrets.GITHUB_TOKEN }}", "offline-fixture-token")
        body = body.replace("${{ runner.temp }}", str(self.runner))
        return subprocess.run(
            ["bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", body],
            cwd=self.cwd, env=self.env, capture_output=True, text=True, timeout=8,
        )

    def install(self, expected=None):
        self.cli.unlink()
        body = run_step("Install wfctl v0.63.2")
        if expected is None:
            expected = hashlib.sha256(self.payload.read_bytes()).hexdigest()
        # Substitute only the reviewed expected digest, not the checksum command.
        return self.execute(body.replace(WFCTL_SHA256, expected))

    def assert_install_rejected(self, result):
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse(self.cli.exists(), "unverified wfctl was installed")
        self.assertFalse(self.log.exists(), "unverified wfctl was invoked")
        self.assertFalse(self.operations.exists(), "permissions changed before verification")
        self.assertEqual(list(self.runner.glob("wfctl-download.*")), [])

    def artifact(self, *, arch="amd64", exists=True, empty=False, executable=True):
        binary = self.cwd / "dist/linux fixture/workflow-plugin-crm"
        binary.parent.mkdir(exist_ok=True)
        if exists:
            binary.write_bytes(b"" if empty else b"inert plugin fixture\n")
            binary.chmod(0o755 if executable else 0o644)
        entry = {"name": "workflow-plugin-crm", "type": "Binary", "goos": "linux",
                 "goarch": arch, "path": str(binary)}
        (self.cwd / "dist/artifacts.json").write_text(json.dumps([entry]))
        return binary, entry

    def verify(self):
        return self.execute(run_step("Verify capabilities (runtime truth-check)"))

    def assert_verify_rejected(self, result):
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse(self.log.exists(), "verifier ran without a valid binary")

    def test_production_asset_pin(self):
        body = run_step("Install wfctl v0.63.2")
        self.assertEqual(body.count(WFCTL_SHA256), 1)
        self.assertIn(WFCTL_URL, body)

    def test_valid_download_installs_after_verification(self):
        result = self.install()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.cli.read_bytes(), self.payload.read_bytes())
        self.assertTrue(os.access(self.cli, os.X_OK))
        self.assertFalse(self.log.exists())
        self.assertEqual(list(self.runner.glob("wfctl-download.*")), [])

    def test_mismatched_checksum_rejected(self):
        self.assert_install_rejected(self.install(expected="0" * 64))

    def test_empty_download_rejected(self):
        expected = hashlib.sha256(self.payload.read_bytes()).hexdigest()
        self.payload.write_bytes(b"")
        self.assert_install_rejected(self.install(expected=expected))

    def test_production_digest_rejects_synthetic_payload(self):
        self.assert_install_rejected(self.install(expected=WFCTL_SHA256))

    def test_failed_download_rejected(self):
        self.env["FIXTURE_MODE"] = "error"
        self.assert_install_rejected(self.install())

    def test_partial_failed_download_rejected(self):
        self.env["FIXTURE_MODE"] = "partial"
        self.assert_install_rejected(self.install())

    def test_valid_linux_binary_arguments(self):
        binary, _ = self.artifact()
        result = self.verify()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(self.log.read_text()),
                         ["plugin", "verify-capabilities", "--binary", str(binary), "."])

    def test_arm64_artifact_selection(self):
        self.env["FIXTURE_ARCH"] = "aarch64"
        binary, _ = self.artifact(arch="arm64")
        self.assertEqual(self.verify().returncode, 0)
        self.assertEqual(json.loads(self.log.read_text())[3], str(binary))

    def test_empty_inventory_rejected(self):
        (self.cwd / "dist/artifacts.json").write_text("[]")
        self.assert_verify_rejected(self.verify())

    def test_wrong_architecture_rejected(self):
        self.artifact(arch="arm64")
        self.assert_verify_rejected(self.verify())

    def test_missing_inventory_rejected(self):
        self.assert_verify_rejected(self.verify())

    def test_malformed_inventory_rejected(self):
        (self.cwd / "dist/artifacts.json").write_text("{")
        self.assert_verify_rejected(self.verify())

    def test_missing_binary_file_rejected(self):
        self.artifact(exists=False)
        self.assert_verify_rejected(self.verify())

    def test_empty_binary_file_rejected(self):
        self.artifact(empty=True)
        self.assert_verify_rejected(self.verify())

    def test_nonexecutable_binary_rejected(self):
        self.artifact(executable=False)
        self.assert_verify_rejected(self.verify())

    def test_directory_instead_of_binary_rejected(self):
        binary, _ = self.artifact(exists=False)
        binary.mkdir()
        self.assert_verify_rejected(self.verify())

    def test_null_binary_path_rejected(self):
        _, entry = self.artifact()
        entry["path"] = None
        (self.cwd / "dist/artifacts.json").write_text(json.dumps([entry]))
        self.assert_verify_rejected(self.verify())

    def test_ambiguous_binary_selection_rejected(self):
        _, entry = self.artifact()
        (self.cwd / "dist/artifacts.json").write_text(json.dumps([entry, entry]))
        self.assert_verify_rejected(self.verify())

    def test_verifier_failure_propagates(self):
        self.artifact()
        self.env["FIXTURE_EXIT"] = "7"
        self.assertEqual(self.verify().returncode, 7)
        self.assertTrue(self.log.exists())

    def test_release_go_matches_qualified_toolchain(self):
        step = release_step("      - uses: actions/setup-go@v6")
        self.assertIn("          go-version: '1.27.4'", step)
        self.assertFalse(any("go-version-file:" in line for line in step))

    def test_guards_are_unconditional_and_fail_the_release(self):
        job = release_job()
        self.assertFalse(any(line.startswith("    continue-on-error:") for line in job))
        for name in ("Install wfctl v0.63.2", "Verify capabilities (runtime truth-check)"):
            step = release_step("      - name: " + name)
            self.assertIn("        shell: bash", step)
            self.assertFalse(any(line.startswith(("        if:", "        continue-on-error:"))
                                 for line in step), name)
        publish = release_step("      - name: Publish GitHub release")
        self.assertIn("        if: ${{ success() }}", publish)
        self.assertFalse(any(line.startswith("        continue-on-error:") for line in publish))

    def test_release_phase_order(self):
        job = release_job()
        markers = [
            "      - name: Install wfctl v0.63.2",
            "      - name: Validate plugin contract for publish (pre-build)",
            "      - uses: goreleaser/goreleaser-action@v7",
            "      - name: Verify capabilities (runtime truth-check)",
            "      - name: Verify shipped plugin.json carries tag (post-build)",
            "      - name: Publish GitHub release",
        ]
        for marker in markers:
            self.assertEqual(job.count(marker), 1)
        positions = [job.index(marker) for marker in markers]
        self.assertEqual(positions, sorted(positions))


if __name__ == "__main__":
    unittest.main(verbosity=2)
