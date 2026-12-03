# Launch packaging and rollout handoff

This package prepares one Linux amd64 Go process for a Portainer **Docker
Standalone** stack. It does not deploy, publish an image, or certify the launch
worker. Actual rollout is ck-00h.15. Target selection comes from the owner's
current instruction, confirmed with Dex; never reuse endpoint, registry, disk or
capacity facts from a different Portainer server. Host paths and endpoint IDs
belong in private operator configuration, not this repository.

## Runtime alignment gate

Publish and deploy a reviewed merged runtime that includes ck-00h.7, rather than
the historical packaging-only base. `cmd/chekky` accepts the Haiku-only interface
below, validates credentials before local I/O, recovers immutable originals and
composes extraction, independent verified R2 archival and brief tentative Russian
receipt replies. Clairic/CF-AI runtime configuration is not required. No PDF
renderer or replay command is a launch prerequisite. The historical Clairic probe
and its separate dependencies remain excluded from the image. Runtime integration
tests do not establish actual deployment, external-host storage or live R2 health;
ck-00h.15 must prove those rollout gates.

The launch architecture contract confirms this interface. These are
references, never values. Existing Telegram names are reused. The merged launch
runtime must validate and use the Anthropic and R2 settings shown here.

| Variable | Contract |
| --- | --- |
| `CHEKKY_IMAGE` | Reviewed image `registry/repository@sha256:...`; no floating tag at rollout. Branch `deploy` pins it literally (below) |
| `CHEKKY_HOST_DATA_DIR` | Explicit canonical **existing** directory on approved external mount |
| `CHEKKY_TELEGRAM_BOT_TOKEN` | Stash-sourced Telegram credential |
| `CHEKKY_ALLOWED_GROUP_IDS` | Comma-separated signed negative int64 chat IDs; dedicated receipt group |
| `CHEKKY_DATA_DIR` | Fixed `/data` inside container: SQLite, originals, lock and work state |
| `CHEKKY_TIMEZONE` | Fixed `Europe/Berlin` |
| `CHEKKY_MODEL` | Fixed `claude-haiku-5-5`; only runtime extraction model |
| `CHEKKY_ANTHROPIC_API_KEY` | Stash-sourced Anthropic credential |
| `CHEKKY_R2_ENDPOINT` | Account-specific HTTPS R2 S3 endpoint (account embedded in endpoint) |
| `CHEKKY_R2_BUCKET` | Private bucket chosen by owner/Dex; public access disabled |
| `CHEKKY_R2_ACCESS_KEY_ID`, `CHEKKY_R2_SECRET_ACCESS_KEY` | Bucket-scoped Object Read & Write credentials from stash |
| `CHEKKY_R2_PREFIX` | Optional object-key prefix, empty by default |

There is no new required provider selector, separate account-ID setting, CF AI
credential, public port, reverse proxy, domain, or external queue. If .7 changes
this contract, reconcile the template and runtime before rollout, not via an
untracked extra setting. All durable writes must stay under `/data`; root is
read-only. No tmpfs is provided: temporary work must also use the external disk.

## Pinned image build

Run from the repository root on a development/build machine, not the production
host. The module declares Go 1.22 and uses pure-Go SQLite; build uses a newer
compatible pinned compiler without changing `go.mod` or dependencies.

```sh
docker build --platform linux/amd64 --tag chekky:packaging .
docker image inspect chekky:packaging
```

Both FROM references pin the **linux/amd64 manifest** verified using
`docker buildx imagetools inspect` on 2026-11-03:

| Stage | Registry reference | amd64 digest |
| --- | --- | --- |
| Build | `docker.io/library/golang:1.27.3-bookworm` | `sha256:e482b31b5d30c31f9e495f4b8cbdf41429b2d74955dfbcd9c0a904483d738390` |
| Runtime | `gcr.io/distroless/static-debian13:nonroot` | `sha256:336e53e9941facdb69b755e6fd2c63f5400abd3b1ba47bb17ebafc2b1547cebd` |

The [official Go image source](https://github.com/docker-library/golang/blob/41d9b4da70324ae7b6461ac2cc401b06719ff57d/1.27/bookworm/Dockerfile)
identifies the compiler. [Distroless static contents](https://github.com/GoogleContainerTools/distroless/blob/main/base/README.md)
include CA certificates and timezone data. Builds use `GOTOOLCHAIN=local`, CGO
off, read-only module resolution, checksum verification, trimmed paths and no
VCS/build ID metadata. Only the binary is copied into the runtime: no Go tools,
shell, curl, SQLite CLI, renderer or probes. UID:GID is fixed at `65532:65532`.
The Go binary is PID 1 with exec-form entrypoint and SIGTERM; Compose allows 45s
to stop. No shell wrapper or init sidecar is needed. Never scale beyond one
replica or run a second poller against the same bot. Process locking and Telegram
409 handling supplement this operational constraint.

After .7 lands, publish the exact reviewed launch commit through the
[off-host image publisher](image-publication.md) (ck-00h.19; runs automatically on
each push to main, or by manual dispatch of an older main SHA), then retain its
same-SHA digest evidence and verify registry pull authorization in ck-00h.15.
An earlier publisher proof is not the launch image. Reinspect user,
architecture, entrypoint, absence of ports and image contents for that image.

**The publisher's pinned-builder test/vet steps are the authoritative publication
gate** for each exact reviewed source SHA, including after .7 or other runtime
changes. They use the Dockerfile-pinned compiler and shipped build settings.
Root CI currently selects Go 1.22 from `go.mod`; passing it alone does not satisfy
this gate for the shipped Go 1.27.3 binary. Updating root CI is owned separately.

The optional manual equivalents below are for diagnosis on a development/build
machine, not a second publication gate or a substitute for a successful publisher
run. Use the clean selected checkout with no credentials. They match the
publisher's CGO/GOOS/GOARCH and build flags; source is read-only and caches live
only in each disposable builder container.

```sh
CHEKKY_BUILD_IMAGE='docker.io/library/golang:1.27.3-bookworm@sha256:e482b31b5d30c31f9e495f4b8cbdf41429b2d74955dfbcd9c0a904483d738390'
docker run --rm --platform linux/amd64 --mount "type=bind,source=$PWD,target=/src,readonly" --workdir /src --env CGO_ENABLED=0 --env GOOS=linux --env GOARCH=amd64 --env GOTOOLCHAIN=local "$CHEKKY_BUILD_IMAGE" go test -mod=readonly -trimpath -buildvcs=false '-ldflags=-s -w -buildid=' ./...
docker run --rm --platform linux/amd64 --mount "type=bind,source=$PWD,target=/src,readonly" --workdir /src --env CGO_ENABLED=0 --env GOOS=linux --env GOARCH=amd64 --env GOTOOLCHAIN=local "$CHEKKY_BUILD_IMAGE" go vet -mod=readonly -trimpath -buildvcs=false '-ldflags=-s -w -buildid=' ./...
```

Historical packaging verification at base `c172de6` passed: Docker amd64 build,
image/export inspection (CA bundle, Berlin zoneinfo, numeric UID and no shell or
build tools), Compose rendering with synthetic values, and rejection of missing
image/path variables. A local Compose create with an absent bind directory failed
without creating the directory; its test resources were removed individually.
Network-disabled container smoke runs exited during config validation before any
polling. That historical base rejected the launch Haiku selector; it is not a
launch-runtime proof or a substitute for publishing the merged runtime.
Go build/tests/vet and shell syntax checks passed. These checks do not establish
live startup, container SIGTERM completion, external-host storage, R2 or restore
health; those checks require the merged launch runtime and rollout gates below.

## Deploy branch, rollback and HOLD

Every merge to main publishes its image. Unless `deploy` is held or a newer
merge has already reached main, the run then commits to branch `deploy` a
`deploy/compose.yaml` that differs from main's only in the `image:` line, which
pins that run's verified digest ([promotion](image-publication.md#promotion-to-the-deploy-branch)).
Point the Portainer stack at branch `deploy`, path `deploy/compose.yaml`, with
GitOps polling; the remaining `${...}` values still come from stack env. Main's
file keeps `${CHEKKY_IMAGE:?...}` for local rendering.

- **Rollback:** commit on `deploy` an edit of `deploy/compose.yaml` whose
  `image:` line names the previous verified digest. `git revert` of a promotion
  commit works only when an earlier `deploy` commit already held that file: the
  first promotion is a root commit, and reverting it deletes the file Portainer
  reads. The next merge to main promotes again.
- **Hold:** also commit an empty `deploy/HOLD` on `deploy`. While it exists,
  merges still publish but never promote. Delete it to resume; the next merge
  promotes.

## External storage gate (before any stack creation)

Dex must verify the **actual selected Docker host**, its architecture, approved
external device/filesystem identity, mount target, free bytes/inodes and
ownership. Stop if no approved external mount exists; do not substitute root or
a Docker named volume. No automatic local prune or deletion is allowed at launch.

Set these nonsecret operator variables in the host shell from verified facts:
`CHEKKY_HOST_DATA_DIR`, `CHEKKY_APPROVED_MOUNT_TARGET`, and a positive
`CHEKKY_MIN_FREE_BYTES` reserve chosen from measured capacity and expected growth.
No defaults are supplied. Then run on that host:

```sh
findmnt --target "$CHEKKY_HOST_DATA_DIR" --output TARGET,SOURCE,FSTYPE,OPTIONS,MAJ:MIN
df -h -- "$CHEKKY_HOST_DATA_DIR"
df -i -- "$CHEKKY_HOST_DATA_DIR"
stat -c '%u:%g %a' -- "$CHEKKY_HOST_DATA_DIR"
sh deploy/check-storage.sh
```

The script is read-only: it checks canonical existing paths, exact approved
mount target, a device distinct from root, read-write mount, free-byte reserve,
UID:GID `65532:65532`, and mode `0700`. Dex additionally checks device identity,
ACLs, ancestor traversal and actual read/write/fsync/rename as the container UID
(including any user-namespace remapping). Any directory provisioning or
ownership correction happens only after mount approval in rollout, never by
this script. Record private host facts outside GitHub.

Compose uses the long bind syntax with `create_host_path: false`, which
[prevents implicit directory creation](https://docs.docker.com/reference/compose-file/services/#long-syntax-5).
It cannot detect an unmounted disk whose mountpoint directory still exists.
**The host preflight is mandatory**, including after reboot or mount changes.
Before enabling automatic restart, rollout must establish and test host-level
mount ordering (for example a Docker service mount dependency) so Docker cannot
start this container on the underlying root directory. Verify filesystem
identity after reboot; if ordering cannot be guaranteed, keep restart disabled
and require the preflight before manual start. Template restart is deliberately
`"no"` until this is demonstrated. Never remove the bind guard to accommodate an
older Portainer/Compose parser: stop and resolve compatibility instead. Swarm
stacks are unsupported by this template.

## Credential injection and start gate

Values flow **stash → operator's in-memory Portainer API request → stack.Env →
container environment**. Portainer persists Stack Environment in its own config;
Docker administrators can inspect process/container environment. This is not
memory-only secret storage. Do not put values in Compose, `.env`, token files,
command arguments, shell history, CI, logs, screenshots or PR text. No S3
credentials are needed to build, render with synthetic values, or review this
package. Use no live Telegram/Anthropic/R2 calls during packaging.

The rollout operator supplies the template plus Stack Environment through the
correct Portainer API in memory, with no request-body file and no response dump
that could echo secrets. Confirm Standalone engine and parser support for
`create_host_path: false`, `scale: 1`, security options and the stop timeout.
Use `docker compose --env-file /dev/null -f deploy/compose.yaml config --quiet`
for validation in a controlled shell; plain `config` prints expanded secrets.
Do not start until the reviewed merged runtime, external disk checks, private R2 setup,
image publication/pull and the owner's correct target selection all pass.

**Repairing a rejected Anthropic key or model setting:** fix the value in the
Portainer Stack Environment, then redeploy/restart the stack; scans that waited
during the outage are read. Each start retries authorized extraction jobs parked
for auth/config once (the log line `Startup re-arm: N parked extraction job(s)
scheduled.`); a key that is still wrong parks them again until the next start.
R2 archive jobs and other parked jobs still need `chekky -recover-job <job-ID>`
(see the technical doc's operator recovery).

## Rollout verification (ck-00h.15, not performed here)

1. Confirm the image digest and effective UID, read-only root, one process, one
   replica and zero published ports. Verify all durable files are on the approved
   external mount, with sufficient bytes/inodes and restricted access. Check
   bounded Docker logs do not expose receipts, tokens or provider payloads.
2. With authorized live credentials, verify allowlisted capture, byte-for-byte
   immutable local originals, Haiku-only full-receipt extraction and short
   tentative Russian replies; no CF-AI credential or renderer dependency.
3. Send SIGTERM through the stack stop action; require clean exit within 45s,
   without SIGKILL. Restart against the same bind and verify SQLite, hashes,
   update cursor, pending extraction/archive work and notification intent survive.
   Verify no second poller, duplicate summary or local fallback writes.
4. Verify pending R2 upload retries independently after an outage and reaches
   recorded verified key/hash/size/time. Read the remote object privately and
   compare original bytes/hash. Preserve the local copy. R2 originals are **not
   a SQLite database backup**, and no successful-upload claim follows from mere
   acceptance by the S3 upload API.
5. Exercise the isolated restore below and record evidence. Test reboot mount
   ordering before changing restart policy. Missing mount, capacity, credentials
   or provider access is a rollout stop, not permission to change the storage
   design or prune data.

## Minimal backup and restore

Use host tools; none are installed in the runtime. Stop the single service
gracefully and confirm it is stopped before copying. With no writers, make a
restricted backup of the **entire external data directory**, including SQLite,
any `-wal`/`-shm` sidecars, immutable originals and work state. Never copy just a
live SQLite main file or back up DB and originals at different points while
ingestion runs. Keep an immutable copy of the pre-upgrade image digest with the
snapshot; an older binary may reject newer migrations.

Choose an approved separate **fresh empty** backup destination with enough
capacity; never reuse a snapshot directory, where stale WAL/SHM files could
invalidate the new copy. Do not consume the remaining root disk. For example,
after setting the explicit
existing destination `CHEKKY_BACKUP_DIR` and confirming service stop:

```sh
cp -a -- "${CHEKKY_HOST_DATA_DIR:?}/." "${CHEKKY_BACKUP_DIR:?}/"
sqlite3 "${CHEKKY_BACKUP_DIR:?}/chekky.sqlite" 'PRAGMA integrity_check;'
```

Require `ok`, restrict access to receipt content, and retain source-hash evidence
with the backup privately. A local snapshot covers operator mistakes/restarts,
not host loss; R2 protects originals only. A full off-host DB backup policy is a
separate decision, never assumed from R2 archival.

For a restore drill, use a separate empty approved directory on external
storage, with `65532:65532` ownership and `0700` permissions. Copy the entire
stopped snapshot there and check SQLite integrity and original hashes with host
tools. An image startup with no credentials exits before recovery, so it cannot
prove restore health. Keep this inspection offline; do not point a second
Telegram poller at the live bot. For a
real replacement, stop the original stack, retain its directory unchanged,
rerun storage preflight on the restore path, then start only one matching image
with the approved environment. Confirm recovery, cursor/jobs and archive state
before resuming ingestion. Do not restore over a running database or overwrite
the only copy. Actual persistence, R2 and restore evidence belongs to .15.
