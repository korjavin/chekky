#!/usr/bin/env python3
"""Offline adversarial checks; no registry, Docker daemon or real credentials."""
import hashlib
from contextlib import redirect_stdout
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

sys.dont_write_bytecode = True
DIRECTORY = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("publication", DIRECTORY / "image-publication.py")
PUB = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(PUB)
SYNTHETIC_SHA = "a" * 40
CONFIG_ID = "sha256:" + "b" * 64
SYNTHETIC_TOKEN = "synthetic-only-never-a-real-token"


def config():
    return {"Os": "linux", "Architecture": "amd64", "Id": CONFIG_ID,
            "Config": {"User": "65532:65532", "Entrypoint": ["/chekky"],
                       "Labels": {PUB.REVISION: SYNTHETIC_SHA, PUB.SOURCE: PUB.REPOSITORY}}}


def evidence():
    return {"source_sha": SYNTHETIC_SHA, "image": PUB.IMAGE,
            "tag": PUB.IMAGE + ":" + SYNTHETIC_SHA, "config_digest": CONFIG_ID,
            "platform": "linux/amd64"}


class PublicationTests(unittest.TestCase):
    def test_reject_dispatch_injection_without_touching_output(self):
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / "output"
            sentinel = Path(temp) / "sentinel"
            for bad in ("main", "a" * 7, "A" * 40, "a" * 39, "a" * 41,
                        "a" * 40 + "\nother=value", "$(touch " + str(sentinel) + ")", "--help", "refs/pull/1/head"):
                env = os.environ | {"DISPATCH_SOURCE_SHA": bad, "GITHUB_OUTPUT": str(output)}
                result = subprocess.run([sys.executable, str(DIRECTORY / "image-publication.py"),
                                         "validate", "--repository", temp], env=env, capture_output=True)
                self.assertNotEqual(result.returncode, 0, bad)
                self.assertFalse(output.exists())
                self.assertFalse(sentinel.exists())
                self.assertNotIn(bad.encode(), result.stderr)
                self.assertIn(b"source_sha must be 40 lowercase hex characters", result.stderr)

    def test_real_git_rejects_divergent_commit_and_accepts_merged_history(self):
        with tempfile.TemporaryDirectory() as temp:
            repo = Path(temp)
            def git(*args):
                return subprocess.check_output(["git", "-C", temp, *args], stderr=subprocess.DEVNULL).decode().strip()
            git("init", "-b", "main")
            git("-c", "user.name=Synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "--allow-empty", "-m", "base")
            base = git("rev-parse", "HEAD")
            git("checkout", "-b", "unmerged")
            git("-c", "user.name=Synthetic", "-c", "user.email=synthetic@example.invalid", "commit", "--allow-empty", "-m", "branch")
            branch = git("rev-parse", "HEAD")
            git("update-ref", "refs/remotes/origin/main", base)
            self.assertEqual(PUB.validate(repo, base), base)
            with self.assertRaisesRegex(ValueError, "selected SHA is not on fetched origin/main history.*git merge-base"):
                PUB.validate(repo, branch)
            with self.assertRaisesRegex(ValueError, "selected SHA is invalid or not fetched;.*git cat-file"):
                PUB.validate(repo, "f" * 40)
            git("update-ref", "refs/remotes/origin/main", branch)
            self.assertEqual(PUB.validate(repo, branch), branch)
            git("checkout", "main")
            git("-c", "user.name=Synthetic", "-c", "user.email=synthetic@example.invalid",
                "merge", "--no-ff", "unmerged", "-m", "reviewed merge")
            merged = git("rev-parse", "HEAD")
            git("update-ref", "refs/remotes/origin/main", merged)
            self.assertEqual(PUB.validate(repo, merged), merged)
            self.assertEqual(PUB.validate(repo, base), base)
            with self.assertRaisesRegex(ValueError, "intermediate PR commit"):
                PUB.validate(repo, branch)

    def test_auth_protocol_pipe_only_fixed_host_no_storage_and_no_disk_token(self):
        with tempfile.TemporaryDirectory() as temp:
            env = PUB.docker_auth(Path(temp)) | {"GITHUB_ACTOR": "synthetic-actor", "GITHUB_TOKEN": SYNTHETIC_TOKEN}
            helper = Path(temp) / "bin/docker-credential-chekky-publication"
            # This synthetic protocol harness captures the private pipe in memory.
            result = subprocess.run([str(helper), "get"], input=b"ghcr.io\n", env=env, capture_output=True)
            self.assertEqual(result.returncode, 0)
            self.assertEqual(json.loads(result.stdout), {"Username": "synthetic-actor", "Secret": SYNTHETIC_TOKEN})
            self.assertEqual(result.stderr, b"")
            for host in (b"evil.example", b"ghcr.io.evil.example", b"https://ghcr.io", b" ghcr.io", b"ghcr.io\nmalicious"):
                result = subprocess.run([str(helper), "get"], input=host, env=env, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout + result.stderr, b"")
            for operation in ("store", "erase", "list"):
                result = subprocess.run([str(helper), operation], input=b"ghcr.io", env=env, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout + result.stderr, b"")
            with (Path(temp) / "diagnostic").open("wb") as out:
                result = subprocess.run([str(helper), "get"], input=b"ghcr.io", env=env, stdout=out, stderr=subprocess.PIPE)
            self.assertNotEqual(result.returncode, 0)
            for path in Path(temp).rglob("*"):
                if path.is_file() and path != helper:
                    self.assertNotIn(SYNTHETIC_TOKEN, path.read_text())
            self.assertEqual(json.loads((Path(env["DOCKER_CONFIG"]) / "config.json").read_text()),
                             {"credHelpers": {"ghcr.io": "chekky-publication"}})

    def test_reject_wrong_revision_identity_entrypoint_platform(self):
        self.assertEqual(PUB.inspect_config(config(), SYNTHETIC_SHA), CONFIG_ID)
        for field, value in (("Architecture", "arm64"), ("Os", "windows")):
            bad = config()
            bad[field] = value
            with self.assertRaises(ValueError):
                PUB.inspect_config(bad, SYNTHETIC_SHA)
        for field, value in (("User", "root"), ("User", "0:0"), ("Entrypoint", ["sh", "-c", "/chekky"]),
                             ("Cmd", ["other"]), ("ExposedPorts", {"80/tcp": {}}),
                             ("Labels", {PUB.REVISION: "c" * 40, PUB.SOURCE: PUB.REPOSITORY})):
            bad = config()
            bad["Config"][field] = value
            with self.assertRaises(ValueError):
                PUB.inspect_config(bad, SYNTHETIC_SHA)

    def test_remote_digest_config_and_source_binding(self):
        raw = json.dumps({"schemaVersion": 2, "config": {"digest": CONFIG_ID}, "layers": []}).encode()
        expected = "sha256:" + hashlib.sha256(raw).hexdigest()
        pulled = config() | {"RepoDigests": [PUB.IMAGE + "@" + expected]}
        calls = []
        def docker(args, **kwargs):
            calls.append(args)
            if args[1:4] == ["buildx", "imagetools", "inspect"]:
                self.assertTrue(kwargs["registry"])
                return raw
            if args[1:3] == ["image", "inspect"]:
                return json.dumps([pulled]).encode()
            if args[1] == "pull":
                self.assertTrue(kwargs["registry"])
                return b""
            self.fail("unexpected Docker command")
        with patch.object(PUB, "run", side_effect=docker), patch.object(PUB, "exported_config_digest", return_value=CONFIG_ID):
            self.assertEqual(PUB.remote(evidence()), expected)
            self.assertEqual(calls[1][-1], PUB.IMAGE + "@" + expected)
            self.assertEqual(calls[2][-1], PUB.IMAGE + "@" + expected)
            with self.assertRaises(ValueError):
                PUB.remote(evidence(), expected_digest="sha256:" + "0" * 64)
            pulled["Config"]["Labels"][PUB.REVISION] = "c" * 40
            with self.assertRaises(ValueError):
                PUB.remote(evidence())
        for bad in (dict(image="evil.example/chekky"), dict(tag=PUB.IMAGE + ":latest"),
                    dict(platform="linux/arm64"), dict(config_digest="invalid")):
            with patch.object(PUB, "run") as command:
                with self.assertRaises(ValueError):
                    PUB.remote(evidence() | bad)
                command.assert_not_called()
        with self.assertRaises(ValueError):
            PUB.manifest_digest(raw, "sha256:" + "0" * 64)
        with self.assertRaises(ValueError):
            PUB.manifest_digest(b'{"schemaVersion":2,"manifests":[]}', CONFIG_ID)

    def test_config_hash_uses_exported_bytes_not_store_dependent_image_id(self):
        # Classic Docker save names the config at the root; containerd's OCI
        # layout uses blobs/sha256. Neither layout's hash depends on inspect .Id.
        body = json.dumps({"os": "linux", "architecture": "amd64", "config": config()["Config"]}).encode()
        expected = "sha256:" + hashlib.sha256(body).hexdigest()
        for layout, name, image_id in (("classic", expected[7:] + ".json", expected),
                                       ("containerd", "blobs/sha256/" + expected[7:], "sha256:" + "e" * 64)):
            with self.subTest(store=layout):
                inspected = config() | {"Id": image_id}
                PUB.inspect_config(inspected, SYNTHETIC_SHA)
                stream = io.BytesIO()
                manifest = json.dumps([{"Config": name, "Layers": []}]).encode()
                with tarfile.open(fileobj=stream, mode="w") as archive:
                    for path, data in (("manifest.json", manifest), (name, body)):
                        info = tarfile.TarInfo(path)
                        info.size = len(data)
                        archive.addfile(info, io.BytesIO(data))
                with patch.object(PUB, "run", return_value=stream.getvalue()):
                    self.assertEqual(PUB.exported_config_digest(PUB.IMAGE, SYNTHETIC_SHA), expected)
                    with self.assertRaises(ValueError):
                        PUB.exported_config_digest(PUB.IMAGE, "c" * 40)

    def test_registry_diagnostics_never_echo_token(self):
        for command in (["docker", "push"], ["docker", "pull"], ["docker", "buildx", "imagetools", "inspect"]):
            for diagnostic in (b"denied ", b"connection failure "):
                with self.subTest(command=command, diagnostic=diagnostic):
                    result = subprocess.CompletedProcess(command, 1, SYNTHETIC_TOKEN.encode(),
                                                         diagnostic + SYNTHETIC_TOKEN.encode())
                    with patch.object(PUB.subprocess, "run", return_value=result) as execute:
                        with self.assertRaises(ValueError) as error:
                            PUB.run(command + [PUB.IMAGE + ":" + SYNTHETIC_SHA], registry=True,
                                    env={"GITHUB_TOKEN": SYNTHETIC_TOKEN})
                        self.assertNotIn(SYNTHETIC_TOKEN, str(error.exception))
                        self.assertNotIn("connection failure", str(error.exception))
                        self.assertEqual("registry authorization denied" in str(error.exception), diagnostic == b"denied ")
                        self.assertEqual(execute.call_args.kwargs["env"]["GITHUB_TOKEN"], SYNTHETIC_TOKEN)

    def test_unauthorized_go_test_failure_keeps_test_diagnostics_not_registry_advice(self):
        diagnostic = b"--- FAIL: TestOutputDeniesInvalidOrUnauthorizedTargets\n    output_test.go:141: assertion failed\nFAIL\n"
        result = subprocess.CompletedProcess(["docker", "run"], 1, diagnostic, b"")
        with patch.dict(os.environ, {"GITHUB_TOKEN": SYNTHETIC_TOKEN}), \
             patch.object(PUB.subprocess, "run", return_value=result) as execute:
            with self.assertRaises(ValueError) as error:
                PUB.run(["docker", "run", "synthetic-builder", "go", "test", "./..."], operation="pinned-builder go test")
            message = str(error.exception)
            self.assertIn("pinned-builder go test failed (exit 1)", message)
            self.assertIn("TestOutputDeniesInvalidOrUnauthorizedTargets", message)
            self.assertIn("output_test.go:141: assertion failed", message)
            self.assertNotIn("registry", message)
            self.assertNotIn("package", message)
            self.assertNotIn("GITHUB_TOKEN", execute.call_args.kwargs["env"])

    def test_git_failure_names_subcommand_and_keeps_credential_free_diagnostics(self):
        result = subprocess.CompletedProcess(["git", "-C"], 128, b"", b"fatal: unknown revision HEAD")
        with patch.object(PUB.subprocess, "run", return_value=result):
            with self.assertRaises(ValueError) as error:
                PUB.git(Path("/synthetic-repository"), "rev-parse", "HEAD")
            self.assertIn("git rev-parse failed (exit 128)", str(error.exception))
            self.assertIn("fatal: unknown revision HEAD", str(error.exception))
            self.assertNotIn("git -C failed", str(error.exception))

    def test_local_diagnostics_are_bounded_sanitized_and_token_redacted(self):
        diagnostic = ("x" * 10000 + "\n::error::\x1b[31m forbidden " + SYNTHETIC_TOKEN).encode()
        result = subprocess.CompletedProcess(["docker", "build"], 1, b"", diagnostic)
        with patch.object(PUB.subprocess, "run", return_value=result), \
             patch.dict(os.environ, {"GITHUB_TOKEN": SYNTHETIC_TOKEN}):
            with self.assertRaises(ValueError) as error:
                PUB.run(["docker", "build", "."])
            message = str(error.exception)
            self.assertIn("docker build failed (exit 1)", message)
            self.assertIn("earlier output truncated", message)
            self.assertIn("forbidden [REDACTED]", message)
            self.assertNotIn("registry authorization", message)
            self.assertNotIn("::", message)
            self.assertNotIn("\x1b", message)
            self.assertNotIn(SYNTHETIC_TOKEN, message)
            self.assertLess(len(message), 8500)

    def test_publication_emits_evidence_only_after_remote_checks_and_cleans_auth(self):
        with tempfile.TemporaryDirectory() as temp:
            state, artifact = Path(temp) / "state.json", Path(temp) / "artifact.json"
            state.write_text(json.dumps(evidence()))
            env = {"GITHUB_ACTOR": "synthetic-actor", "GITHUB_TOKEN": SYNTHETIC_TOKEN,
                   "GITHUB_REPOSITORY": "korjavin/chekky", "GITHUB_REF": "refs/heads/main",
                   "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_SHA": "c" * 40,
                   "GITHUB_RUN_ID": "123", "GITHUB_RUN_ATTEMPT": "1"}
            configs = []
            def push(args, *, env, registry):
                self.assertEqual(args, ["docker", "push", PUB.IMAGE + ":" + SYNTHETIC_SHA])
                self.assertTrue(registry)
                configs.append(Path(env["DOCKER_CONFIG"]))
                self.assertNotIn(SYNTHETIC_TOKEN, " ".join(args))
                self.assertNotIn(SYNTHETIC_TOKEN, (configs[-1] / "config.json").read_text())
                return b""
            with redirect_stdout(io.StringIO()), patch.dict(os.environ, env), patch.object(PUB, "image_config", return_value=config()), \
                 patch.object(PUB, "exported_config_digest", return_value=CONFIG_ID), \
                 patch.object(PUB, "run", side_effect=push), patch.object(PUB, "remote", side_effect=ValueError("mismatch")):
                with self.assertRaises(ValueError):
                    PUB.publish(state, artifact, SYNTHETIC_SHA)
                self.assertFalse(artifact.exists())
                self.assertFalse(configs[-1].exists())
            with redirect_stdout(io.StringIO()), patch.dict(os.environ, env), patch.object(PUB, "image_config", return_value=config()), \
                 patch.object(PUB, "exported_config_digest", return_value=CONFIG_ID), \
                 patch.object(PUB, "run", side_effect=push), patch.object(PUB, "remote", return_value="sha256:" + "d" * 64):
                PUB.publish(state, artifact, SYNTHETIC_SHA)
            result = json.loads(artifact.read_text())
            self.assertEqual(result["source_sha"], SYNTHETIC_SHA)
            self.assertEqual(result["run_url"], PUB.REPOSITORY + "/actions/runs/123")
            self.assertEqual(result["event"], "workflow_dispatch")
            self.assertEqual(result["workflow_sha"], "c" * 40)
            self.assertEqual(result["image_digest"], "sha256:" + "d" * 64)
            self.assertNotIn(SYNTHETIC_TOKEN, artifact.read_text() + state.read_text())
            self.assertFalse(configs[-1].exists())

    def test_publication_event_and_ref_guard(self):
        cases = (("push", "refs/heads/main", True), ("workflow_dispatch", "refs/heads/main", True),
                 ("pull_request", "refs/heads/main", False), ("schedule", "refs/heads/main", False),
                 ("push", "refs/heads/feature", False), ("push", "refs/tags/v1", False))
        for event, ref, accepted in cases:
            with self.subTest(event=event, ref=ref), tempfile.TemporaryDirectory() as temp:
                state, artifact = Path(temp) / "state.json", Path(temp) / "artifact.json"
                state.write_text(json.dumps(evidence()))
                env = {"GITHUB_ACTOR": "synthetic-actor", "GITHUB_TOKEN": SYNTHETIC_TOKEN,
                       "GITHUB_REPOSITORY": "korjavin/chekky", "GITHUB_REF": ref,
                       "GITHUB_EVENT_NAME": event, "GITHUB_SHA": "c" * 40,
                       "GITHUB_RUN_ID": "123", "GITHUB_RUN_ATTEMPT": "1"}
                with redirect_stdout(io.StringIO()), patch.dict(os.environ, env), \
                     patch.object(PUB, "image_config", return_value=config()), \
                     patch.object(PUB, "exported_config_digest", return_value=CONFIG_ID), \
                     patch.object(PUB, "run", return_value=b""), \
                     patch.object(PUB, "remote", return_value="sha256:" + "d" * 64):
                    if accepted:
                        PUB.publish(state, artifact, SYNTHETIC_SHA)
                        self.assertEqual(json.loads(artifact.read_text())["event"], event)
                    else:
                        with self.assertRaisesRegex(ValueError, "push or dispatch on main"):
                            PUB.publish(state, artifact, SYNTHETIC_SHA)
                        self.assertFalse(artifact.exists())


if __name__ == "__main__":
    unittest.main()
