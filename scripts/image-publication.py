#!/usr/bin/env python3
"""Narrow off-host publisher. No runtime configuration or production access."""
import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile

IMAGE = "ghcr.io/korjavin/chekky"
REPOSITORY = "https://github.com/korjavin/chekky"
PLATFORM = "linux/amd64"
REVISION = "org.opencontainers.image.revision"
SOURCE = "org.opencontainers.image.source"
SHA = re.compile(r"[0-9a-f]{40}")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def source_sha(value):
    require(SHA.fullmatch(value) is not None, "source_sha must be 40 lowercase hex characters")
    return value


def digest(value):
    require(DIGEST.fullmatch(value) is not None, "invalid sha256 digest")
    return value


def run(args, *, env=None, registry=False, operation=None, failure=None):
    label = operation or " ".join(args[:2])
    command_env = dict(os.environ if env is None else env)
    token = command_env.get("GITHUB_TOKEN", "")
    # Local checks never need the publish token, even inside the publish step.
    if not registry:
        command_env.pop("GITHUB_TOKEN", None)
    result = subprocess.run(args, env=command_env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if result.returncode:
        if registry:
            # Never expose registry/helper output, including non-auth failures.
            error = result.stderr.lower() + result.stdout.lower()
            if any(word in error for word in (b"denied", b"unauthorized", b"forbidden")):
                raise ValueError(f"{label}: registry authorization denied (exit {result.returncode}); check this repository's ephemeral package permission and package Actions access; no credential fallback")
            raise ValueError(f"{label} failed (exit {result.returncode}); registry output suppressed")
        diagnostics = result.stdout + b"\n" + result.stderr
        for secret in (token, os.environ.get("GITHUB_TOKEN", "")):
            if secret:
                diagnostics = diagnostics.replace(secret.encode(), b"[REDACTED]")
        if b"\0" in diagnostics:
            detail = "binary output omitted"
        else:
            detail = diagnostics.decode("utf-8", errors="replace")
            detail = "".join(char for char in detail if char in "\n\t" or char.isprintable())
            detail = detail.replace("::", ": :")  # Do not execute log workflow commands.
            detail = ("[earlier output truncated]\n" + detail[-8192:]) if len(detail) > 8192 else detail
        reason = (failure + "; ") if failure else ""
        raise ValueError(f"{reason}{label} failed (exit {result.returncode})\n{detail.strip()}")
    return result.stdout


def git(repository, *args, failure=None):
    return run(["git", "-C", str(repository), *args], operation="git " + args[0], failure=failure).decode().strip()


def validate(repository, value):
    sha = source_sha(value)
    require(git(repository, "cat-file", "-t", sha,
                failure="selected SHA is invalid or not fetched; fetch origin/main history") == "commit",
            "selected object is not a commit")
    require(git(repository, "rev-parse", sha + "^{commit}") == sha, "source resolution changed")
    # Full history comes from the trusted main checkout, with no persisted auth.
    git(repository, "merge-base", "--is-ancestor", sha, "refs/remotes/origin/main",
        failure="selected SHA is not on fetched origin/main history, or origin/main is unavailable")
    require(sha in git(repository, "rev-list", "--first-parent", "refs/remotes/origin/main").splitlines(),
            "selected source must be a main-line commit, not an intermediate PR commit")
    return sha


def bases(source):
    return base_references((source / "Dockerfile").read_text())


def base_references(dockerfile):
    lines = dockerfile.splitlines()
    refs = [line.split()[1] for line in lines if line.startswith("FROM ")]
    require(len(refs) == 2, "expected exactly the existing two Dockerfile stages")
    for ref, prefix in zip(refs, ("docker.io/library/golang:", "gcr.io/distroless/static-")):
        require(ref.startswith(prefix) and "@" in ref, "unexpected Dockerfile base")
        digest(ref.split("@", 1)[1])
    # Keep the shipped build contract explicit; changes need publisher review.
    require("ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOTOOLCHAIN=local" in lines,
            "Dockerfile build environment changed")
    require('RUN go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w -buildid=" -o /out/chekky ./cmd/chekky' in lines,
            "Dockerfile build settings changed")
    return refs


def inspect_config(config, sha):
    require(config["Os"] == "linux" and config["Architecture"] == "amd64", "wrong image platform")
    require(config["Config"]["User"] == "65532:65532", "wrong numeric nonroot identity")
    require(config["Config"]["Entrypoint"] == ["/chekky"], "wrong entrypoint")
    require(not config["Config"].get("Cmd"), "unexpected image command")
    labels = config["Config"].get("Labels") or {}
    require(labels.get(REVISION) == sha and labels.get(SOURCE) == REPOSITORY, "image source/revision mismatch")
    require(not config["Config"].get("ExposedPorts"), "unexpected image ports")
    digest(config["Id"])
    return config["Id"]


def image_config(ref, env=None):
    return json.loads(run(["docker", "image", "inspect", ref], env=env, operation="docker image inspect"))[0]


def exported_config_digest(ref, sha, env=None):
    # .Id is a manifest ID on Docker's containerd store, a config ID on classic
    # stores. Hash Docker's exported config bytes instead of assuming either.
    raw = run(["docker", "image", "save", ref], env=env, operation="docker image save")
    with tarfile.open(fileobj=io.BytesIO(raw)) as archive:
        manifests = json.load(archive.extractfile("manifest.json"))
        require(len(manifests) == 1, "expected one exported image")
        config_bytes = archive.extractfile(manifests[0]["Config"]).read()
    config_id = "sha256:" + hashlib.sha256(config_bytes).hexdigest()
    config = json.loads(config_bytes)
    inspect_config({"Os": config["os"], "Architecture": config["architecture"],
                    "Config": config["config"], "Id": config_id}, sha)
    return config_id


def build(source, state, sha):
    source = source.resolve()
    require(git(source, "rev-parse", "HEAD") == sha, "checkout differs from validated SHA")
    require(not git(source, "status", "--porcelain", "--untracked-files=all"), "source checkout is dirty")
    builder, runtime = bases(source)
    # No host env forwarding, volumes, shared cache or credentials in this container.
    for command in ("test", "vet"):
        run(["docker", "run", "--rm", "--platform", PLATFORM,
             "--mount", f"type=bind,source={source},target=/src,readonly", "--workdir", "/src",
             "--env", "CGO_ENABLED=0", "--env", "GOOS=linux", "--env", "GOARCH=amd64",
             "--env", "GOTOOLCHAIN=local", builder, "go", command, "-mod=readonly",
             "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "./..."],
            operation="pinned-builder go " + command)
        print(f"Pinned builder go {command} passed", flush=True)
    tag = IMAGE + ":" + sha
    run(["docker", "build", "--platform", PLATFORM, "--pull", "--provenance=false", "--sbom=false",
         "--label", REVISION + "=" + sha, "--label", SOURCE + "=" + REPOSITORY,
         "--tag", tag, str(source)])
    inspect_config(image_config(tag), sha)
    config_id = exported_config_digest(tag, sha)
    require(not git(source, "status", "--porcelain", "--untracked-files=all"), "build modified source")
    evidence = {
        "schema_version": 1, "source_sha": sha, "image": IMAGE, "tag": tag,
        "platform": PLATFORM, "builder": builder, "runtime": runtime,
        "dockerfile_sha256": "sha256:" + hashlib.sha256((source / "Dockerfile").read_bytes()).hexdigest(),
        "config_digest": config_id,
    }
    state.write_text(json.dumps(evidence, indent=2) + "\n")
    print("Built and inspected exact source " + sha, flush=True)


def manifest_digest(raw, config_id):
    manifest = json.loads(raw)
    require(manifest.get("schemaVersion") == 2 and "manifests" not in manifest,
            "expected single-platform manifest, not an index")
    require(manifest["config"]["digest"] == config_id, "remote manifest config differs from inspected image")
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def remote(evidence, env=None, expected_digest=None):
    sha = source_sha(evidence["source_sha"])
    require(evidence["image"] == IMAGE and evidence["tag"] == IMAGE + ":" + sha,
            "unexpected registry/repository/tag")
    require(evidence["platform"] == PLATFORM, "wrong evidence platform")
    config_id = digest(evidence["config_digest"])
    ref = IMAGE + "@" + digest(expected_digest) if expected_digest else evidence["tag"]
    raw = run(["docker", "buildx", "imagetools", "inspect", "--raw", ref], env=env,
              registry=True, operation="docker buildx imagetools inspect")
    remote_digest = manifest_digest(raw, config_id)
    if expected_digest:
        require(remote_digest == expected_digest, "immutable manifest digest mismatch")
    immutable = IMAGE + "@" + remote_digest
    # Re-read by digest, then independently inspect the pulled runtime config.
    pinned = run(["docker", "buildx", "imagetools", "inspect", "--raw", immutable], env=env,
                 registry=True, operation="docker buildx imagetools inspect")
    require(manifest_digest(pinned, config_id) == remote_digest, "remote digest changed")
    run(["docker", "pull", "--platform", PLATFORM, immutable], env=env, registry=True)
    config = image_config(immutable, env)
    inspect_config(config, sha)
    require(exported_config_digest(immutable, sha, env) == config_id, "pulled config digest mismatch")
    require(immutable in config.get("RepoDigests", []), "pulled image lacks expected registry digest")
    return remote_digest


def docker_auth(directory):
    # Only helper routing is written. The token stays in inherited process env
    # and flows to Docker/BuildKit over the helper subprocess's private stdout pipe.
    helper_dir = directory / "bin"
    helper_dir.mkdir(mode=0o700)
    helper = helper_dir / "docker-credential-chekky-publication"
    shutil.copyfile(Path(__file__).with_name(helper.name), helper)
    helper.chmod(0o700)
    config_dir = directory / "docker"
    config_dir.mkdir(mode=0o700)
    config = config_dir / "config.json"
    config.write_text(json.dumps({"credHelpers": {"ghcr.io": "chekky-publication"}}) + "\n")
    config.chmod(0o600)
    env = os.environ.copy()
    env["DOCKER_CONFIG"] = str(config_dir)
    env["PATH"] = str(helper_dir) + os.pathsep + env["PATH"]
    return env


def publish(state, output, sha):
    require(os.environ.get("GITHUB_TOKEN") and os.environ.get("GITHUB_ACTOR"), "ephemeral job credentials missing")
    require(os.environ.get("GITHUB_REPOSITORY") == "korjavin/chekky" and
            os.environ.get("GITHUB_REF") == "refs/heads/main" and
            os.environ.get("GITHUB_EVENT_NAME") in ("push", "workflow_dispatch"), "publisher must run from a push or dispatch on main")
    evidence = json.loads(state.read_text())
    require(evidence["source_sha"] == sha and evidence["tag"] == IMAGE + ":" + sha, "build/source binding mismatch")
    inspect_config(image_config(evidence["tag"]), sha)
    require(exported_config_digest(evidence["tag"], sha) == evidence["config_digest"], "local image changed")
    workflow_sha = source_sha(os.environ["GITHUB_SHA"])
    run_id, attempt = os.environ["GITHUB_RUN_ID"], os.environ["GITHUB_RUN_ATTEMPT"]
    require(run_id.isdecimal() and attempt.isdecimal(), "invalid workflow run identity")
    with tempfile.TemporaryDirectory(prefix="chekky-publication-") as temp:
        env = docker_auth(Path(temp))
        run(["docker", "push", evidence["tag"]], env=env, registry=True)
        print("Full-SHA GHCR tag pushed; verifying remote bytes", flush=True)
        evidence["image_digest"] = remote(evidence, env)
    evidence.update({
        "event": os.environ["GITHUB_EVENT_NAME"], "workflow_sha": workflow_sha, "run_id": run_id, "run_attempt": attempt,
        "run_url": REPOSITORY + "/actions/runs/" + run_id,
        "workflow": ".github/workflows/publish-image.yml",
        "checks": ["pinned-builder-test", "pinned-builder-vet", "local-config", "remote-manifest", "pulled-config"],
        "purpose": "publication evidence; launch requires final-runtime same-SHA rollout gates",
    })
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text(json.dumps(evidence, indent=2) + "\n")
    print("Verified " + IMAGE + "@" + evidence["image_digest"], flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    check = commands.add_parser("validate")
    check.add_argument("--repository", type=Path, required=True)
    make = commands.add_parser("build")
    make.add_argument("--source", type=Path, required=True)
    make.add_argument("--state", type=Path, required=True)
    push = commands.add_parser("publish")
    push.add_argument("--state", type=Path, required=True)
    push.add_argument("--output", type=Path, required=True)
    verify = commands.add_parser("verify")
    verify.add_argument("--artifact", type=Path, required=True)
    verify.add_argument("--source-sha", required=True)
    verify.add_argument("--run-id", required=True)
    verify.add_argument("--repository", type=Path, default=Path("."))
    args = parser.parse_args()
    if args.command == "validate":
        sha = validate(args.repository, os.environ.get("DISPATCH_SOURCE_SHA", ""))
        with open(os.environ["GITHUB_OUTPUT"], "a") as output:
            output.write("source_sha=" + sha + "\n")
        print("Validated merged main source " + sha)
    elif args.command == "build":
        build(args.source, args.state, source_sha(os.environ.get("PUBLICATION_SOURCE_SHA", "")))
    elif args.command == "publish":
        publish(args.state, args.output, source_sha(os.environ.get("PUBLICATION_SOURCE_SHA", "")))
    else:
        evidence = json.loads(args.artifact.read_text())
        require(evidence["source_sha"] == source_sha(args.source_sha), "artifact/source SHA mismatch")
        require(evidence["run_id"] == args.run_id and evidence["run_url"] == REPOSITORY + "/actions/runs/" + args.run_id,
                "artifact/run identity mismatch")
        validate(args.repository, args.source_sha)
        dockerfile = run(["git", "-C", str(args.repository), "show", args.source_sha + ":Dockerfile"], operation="git show")
        require(base_references(dockerfile.decode()) == [evidence["builder"], evidence["runtime"]],
                "artifact bases differ from selected source")
        require(evidence["dockerfile_sha256"] == "sha256:" + hashlib.sha256(dockerfile).hexdigest(),
                "artifact Dockerfile differs from selected source")
        result = remote(evidence, expected_digest=digest(evidence["image_digest"]))
        print("Verified " + args.source_sha + " -> " + IMAGE + "@" + result)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, OSError, IndexError, TypeError, tarfile.TarError, AttributeError):
        # Known messages are authored above; unexpected data/OS errors stay redacted.
        error = sys.exc_info()[1]
        print("Publication failed: " + (str(error) if type(error) is ValueError and not isinstance(error, json.JSONDecodeError)
                                       else "invalid publication data or unavailable tool/file"), file=sys.stderr)
        sys.exit(1)
