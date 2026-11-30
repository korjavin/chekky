# Reviewed image publication

ck-00h.19 publishes `ghcr.io/korjavin/chekky` on GitHub-hosted Linux amd64,
using the existing digest-pinned Dockerfile unchanged. Never build or put Go or
Docker build caches on the production target. This workflow needs no production
credentials, private receipts, bot access, or Portainer access.

Publication has two stages. First, merge the independently reviewed, CI-green
publisher code into **main**, keeping .19 in progress. The workflow must exist
on the default branch before it can run. That merge's own push run (find it with
`gh run list --workflow publish-image.yml --event push`) is the first publication;
for an older reviewed SHA, dispatch instead. Verify the run's artifact and
registry bytes, and retain the proof.
Until that succeeds, the publisher has code validation only, not publishing
proof. An early .19 proof image is **not the launch image**: ck-00h.15 must
verify publication evidence for the final reviewed main SHA after .7 and all final
runtime dependencies merge (its push run, or a dispatch if that run is missing). No branch, PR, prerelease, or unreviewed image qualifies
for launch. Successful publication does not establish runtime readiness.

## Triggers

Two triggers exist, both only on `main`; any other event or ref is refused.

- **Push to main (automatic):** every merge publishes `ghcr.io/korjavin/chekky:<merge sha>`
  with no human action. The source SHA is the pushed head (`github.sha`), and the
  artifact's `event` is `push`. Review and CI are the merge gate here, so there is
  no separate operator confirmation. Runs queue one at a time and are never
  cancelled (`queue: max`, at most 100 pending), so quick merges all publish.
- **Manual dispatch:** republish an older reviewed main commit, as described below.
  The artifact's `event` is `workflow_dispatch`.

The publisher's own pinned-builder test/vet stay the authoritative gate for both.
Publication still does not establish runtime readiness or approve a launch.

## Promotion to the deploy branch

After a successful **push** run, a second job `promote` writes
`deploy/compose.yaml` to branch `deploy`: main's file at the run's SHA with only
the `image:` line replaced by the verified `ghcr.io/korjavin/chekky@sha256:...`
reference from the publish job. Every other `${...}` stays for Portainer stack
env; no secret or env value enters the branch. Portainer polls `deploy` (see
[deployment](deployment.md#deploy-branch-rollback-and-hold)). Manual dispatch never promotes.

The job alone holds `contents: write` and runs only inline git, nothing from the
checked-out source. It fails, without echoing the value, on anything not matching
`^ghcr\.io/korjavin/chekky@sha256:[0-9a-f]{64}$`. It exits green with a notice
and does not push when `deploy/HOLD` exists on `deploy`, when `deploy` already
pins the image, or when main's head is no longer the run's SHA (a newer run
promotes). It commits on top of the observed `deploy` tip, creating the branch on
the first run, and never force-pushes; the commit message names the source SHA.

## Select and dispatch the reviewed source (manual dispatch)

For a manual dispatch the operator must confirm independent review and green CI for the full selected
commit. Main ancestry proves merged history, not the quality or existence of
review; review is a separate mandatory operator gate. The workflow accepts only
40 lowercase hex characters, confirms ancestry and membership in fetched main's
first-parent history (rejecting intermediate merged PR-branch commits), and
checks out that exact commit with persisted credentials disabled. Publisher code
comes from the dispatched main workflow commit, separately from selected source.
Dispatch only with `--ref main`; other refs are rejected by the job guard.

On a development/operator machine, set `SOURCE_SHA` to the full reviewed merge
SHA of the older commit to republish. Then:

```sh
git fetch origin
git show --no-patch --format=fuller "$SOURCE_SHA"
git merge-base --is-ancestor "$SOURCE_SHA" origin/main
gh workflow run publish-image.yml --repo korjavin/chekky --ref main -f "source_sha=$SOURCE_SHA"
gh run list --repo korjavin/chekky --workflow publish-image.yml --event workflow_dispatch --limit 10 --json databaseId,headSha,status,conclusion,url,createdAt
```

Select the new run from this dispatch; do not assume the last successful run is
the correct source. Set `RUN_ID` to its numeric ID and `RUN_ATTEMPT` to its attempt
(normally `1`), then:

```sh
gh run watch "$RUN_ID" --repo korjavin/chekky --exit-status
gh api "repos/korjavin/chekky/actions/runs/$RUN_ID" --jq '{id,run_attempt,event,head_branch,head_sha,conclusion,html_url}'
gh run download "$RUN_ID" --repo korjavin/chekky --name "image-publication-$SOURCE_SHA-$RUN_ATTEMPT" --dir "publication-$RUN_ID-$RUN_ATTEMPT"
python3 scripts/image-publication.py verify --repository . --artifact "publication-$RUN_ID-$RUN_ATTEMPT/image-publication.json" --source-sha "$SOURCE_SHA" --run-id "$RUN_ID"
```

Use a fresh artifact directory. For a push run, take `RUN_ID` from `gh run list --event push`
and `SOURCE_SHA` is the run's head SHA. Require `push` or `workflow_dispatch`, `main`, successful
conclusion, the expected reviewed publisher `headSha`, matching attempt, and the
artifact's `workflow_sha`, `source_sha`, `run_id`, `run_attempt`, and `run_url`.
The run's head SHA identifies the publisher code; the artifact's source SHA
identifies the exact application source and may differ when publishing an older
reviewed main commit. Execute `verify` using the reviewed publisher helpers. It
checks artifact bases/Dockerfile hash against selected Git source, re-fetches the
immutable manifest, checks its byte digest and config digest, and pulls by digest
to verify revision, source repository, amd64, UID:GID `65532:65532`, `/chekky`
entrypoint and no exposed ports. Never substitute the mutable full-SHA tag for
the resulting `ghcr.io/korjavin/chekky@sha256:...` rollout identity.

## What the run proves

Tests and vet run against the clean selected source, mounted read-only into the
Dockerfile's exact pinned Go builder. Both use `CGO_ENABLED=0`, `GOOS=linux`,
`GOARCH=amd64`, `GOTOOLCHAIN=local`, read-only module resolution, trimmed paths,
disabled VCS metadata and the shipped linker flags. Caches are disposable
container state on the build machine. Only after both pass does Docker build the
existing Dockerfile for `linux/amd64`, adding source and revision labels. The
publisher verifies local config before push, resolves the remote tag's manifest,
hashes its original bytes, re-reads it by immutable digest, pulls by that digest,
and checks config identity and source revision again. Indexes or platform
mismatches fail closed; the build disables optional provenance/SBOM indexes.

The sole uploaded file is `image-publication.json`: source SHA, publisher SHA,
workflow/run URL and attempt, Dockerfile hash, checked builder/runtime references
and digests, platform, image config digest, remote image digest, and completed
checks. It contains no source or receipt material and is retained for 30 days.
Download and retain it with .15's private rollout evidence before expiry. This
artifact is a mapping from a trusted successful Actions run, not an independent
signature or a substitute for review, registry verification or rollout checks.

## Ephemeral publication authorization

Only the publishing step receives the job's ephemeral `GITHUB_TOKEN` in its
environment. Job permissions are `contents:read` and `packages:write`; there is
no long-lived publisher credential. Checkouts use `persist-credentials:false`.
The Docker credential helper accepts only `get` for exactly `ghcr.io`; it refuses
file/terminal output and persistence commands. Docker consumes its credential
JSON through a private subprocess pipe. The private temporary Docker config
contains only `{"credHelpers":{"ghcr.io":"chekky-publication"}}`, never
tokens or auth values, and is removed on exit. No login action or `docker login`
is used. Credentials never enter build arguments, mounts, context, image,
artifact, cache, command arguments or saved diagnostic output. Never invoke the
helper for diagnostics with real credentials, enable shell tracing, dump env,
print Docker auth, or upload broad runner directories.

On a denied push, stop and report the failing run/step and missing authorization.
Check repository Actions policy allows the declared package write permission and
that an existing GHCR package grants this repository Actions write access. The
source label links new packages to the repository. Do not add a broad token,
production key, or make the package public to bypass authorization. Captured
registry push/pull/manifest errors are suppressed; registry authorization errors
get a fixed redacted message. Credential-free git/build/test/vet failures name
the actual operation and show bounded, sanitized diagnostics. Local subprocesses
do not inherit the publish token, and known token values are redacted from their
diagnostics as an extra guard. No successful artifact is uploaded on failure.

Registry **pull** authorization is a separate explicit .15 preflight. Off-target
verification above needs existing authorized read access if the package is
private; it does not create or persist credentials. Before launch, .15 must also
verify the selected target/Portainer can pull the exact artifact digest through
its authorized registry-auth mechanism, using existing stash-held registry read
credentials in memory if required. No secret files or config dumps. Missing
package read permission or Portainer registry association is a precise rollout
blocker; never change visibility or build on the target. This child performs no
live pull preflight, stack operation, bot polling, receipt send, or deployment.

Offline checks: `python3 scripts/image-publication-test.py`. Action pins were
resolved from official releases on 2026-11-03:
[checkout v7.0.1](https://github.com/actions/checkout/releases/tag/v7.0.1),
[upload-artifact v7.0.2](https://github.com/actions/upload-artifact/releases/tag/v7.0.2).
Authentication follows the [GitHub ephemeral package token contract](https://docs.github.com/en/actions/tutorials/publish-packages/publish-docker-images#publishing-images-to-github-packages)
and [Docker credential helper protocol](https://docs.docker.com/reference/cli/docker/login/#credential-helpers).
