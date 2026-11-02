# Haiku item contract

`internal/extraction/haiku` implements the owner-authorized item/category stage
for ck-00h.12. Clairic retains merchant/date/total/currency ownership. Haiku reads
ordered source-derived image bytes independently, with no Clairic candidates,
external links, tools, retrieval, or document-header output. Predictions are
unverified machine extractions. This contract does not establish factual accuracy.

## API verified 2026-11-02

The direct request is `POST https://api.anthropic.com/v1/messages`, authenticated
with a caller-supplied credential and pinned `anthropic-version: 2026-10-21`.
It sends `model: claude-haiku-5-5`, nonstreaming user text/base64 image blocks,
a system prompt, `max_tokens`, and `output_config.format` containing
`type: json_schema` and the row schema. No sampling parameters or tools are sent.
See the [Messages reference](https://platform.claude.com/docs/en/api/http/messages/create)
and [version migration](https://platform.claude.com/docs/en/api/migration-2026-10-21).

The [Haiku overview](https://platform.claude.com/docs/en/models/haiku-5-5/overview)
documents the model ID, 1M context, 128K maximum output and current short-prompt
pricing ($0.10 input/$0.50 output per million tokens). The adapter deliberately
uses much smaller limits. A model alias does not identify immutable weights;
both requested and returned model IDs are retained on every attempt.

[Structured outputs](https://platform.claude.com/docs/en/build-with-claude/structured-outputs)
places JSON in a text block. The sent schema uses required properties, closed
objects and five nullable fields; local validation adds semantic/range bounds.
Refusal and output-token exhaustion may violate that schema. A valid-looking
JSON prefix is never repaired or accepted after truncation. Enum values are
checked locally even when constrained decoding was requested.

[Vision limits](https://platform.claude.com/docs/en/build-with-claude/vision)
include 8000px dimensions and 10 MB encoded images on the direct API. Local
limits are 1–4 JPEG/PNG images, each at most 10,000,000 encoded bytes and 8000px
per dimension, with a 32,000,000-byte request cap. Images are passed as supplied;
the provider may resize internally. Production derivative generation belongs
to preprocessing, not this adapter. There is no local resizing or native PDF
request here.

[API errors](https://platform.claude.com/docs/en/api/errors) distinguish
authentication, permissions, billing, request limits, rate limits and outages.
This stdlib client makes one call, follows no redirects, uses a 90s default
deadline (configurable 1–180s), caps response reads at 2 MiB, and never wraps
provider/transport messages into errors. Error bodies remain private evidence,
with any literal credential echo redacted. Request headers are never retained.
429/408/409/5xx, transport/read failures and incomplete stops are eligible for
caller-controlled retry after recovery; auth/configuration failures require
operator recovery. There is no automatic retry or substitute model.
Default networking clones the standard transport and explicitly disables
environment proxies (`HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`). The destination is
fixed to Anthropic. An explicit caller-supplied transport is a trusted override
for networking/tests: it receives images and credentials and must not log,
proxy or redirect them. Offline tests exercise environment-proxy isolation,
307/308 replay refusal and the independent configured deadline.

## Composition by ck-00h.6

Construct `haiku.New(haiku.Options{APIKey: credential, ...})`; the adapter does not
retrieve credentials from stash or environment. Supply `Extract(ctx, haiku.Input{...})` with:

- The immutable original's lowercase SHA-256 and persisted Berlin
  `ReferenceDate` (`YYYY-MM-DD`), reused for reprocessing.
- `PreprocessorVersion`, ordered `Images` with bytes/MIME/one-based page/tile,
  and `Coverage{ExpectedImages, Complete}`. A caller must report incomplete
  coverage truthfully; the adapter never silently drops images. Up to four
  page/tile images of one attachment are processed together in one request.

This package imports no unfinished preprocessor/domain types. The caller binds
these values to its stored source revision and composes with the independent
Clairic header stage. It must persist each returned result even when `err != nil`.
There is no storage, Telegram, scheduling, config activation or deployment code.

The output object has `complete` and `rows`. Each wire row requires `ordinal`,
`image_index`, `name`, `quantity`, `unit_price`, `line_total`, `category`.
Ordinals must equal one-based wire positions; accepted rows retain those
ordinals even when another row is quarantined. Identical occurrences remain
separate. A non-null image index maps to the caller's image hash/page/tile;
it is machine-predicted evidence, not a verified source span.

Quantity/unit price/line total are nullable **strings**, never floating point.
Local grammar is `-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,6})?`: at most 12 integer
and six fractional digits. Original scale is retained. Exponents, grouping,
commas, numeric JSON values and fabricated arithmetic are rejected. Negative
discount/deposit amounts and null quantities/prices are allowed. Name must be
nonblank and at most 512 UTF-8 bytes. Unknown names are quarantined; no safe
looking placeholder is invented. The maximum is 200 candidate rows and 8192
output tokens (caller may lower both); exceeding the row bound fails the payload.

Taxonomy `categories-v1` is groceries, household, personal_care, health, dining,
transport, car, housing_utilities, clothing, electronics, subscriptions, leisure,
travel, education, other. Invalid codes map to `other`, retaining `RawCategory`
and a fallback count. This fallback supplies no evidence of correct categorization.
Missing/nonstring category fields and malformed/unsupported rows are quarantined
with wire position, local reason code and raw row bytes. Unknown properties,
duplicate JSON keys and malformed envelopes are contract errors.
The token-based duplicate-key walk rejects JSON nesting beyond 64 levels in
both envelope and payload, before traversing further provider-controlled input.

| Status | Meaning | Activation |
| --- | --- | --- |
| `complete` | Nonempty rows, full declared input coverage, provider reports complete, no quarantined rows, valid envelope and `end_turn` | `Activatable()` is true; still unverified predictions |
| `partial` | Provider reports omissions/uncertainty, incomplete input coverage, or quarantined rows | Store separately; keep prior good items |
| `empty` | Fully validated empty list | No new active items; never proof of `not_itemized` |
| `error` | Transport/HTTP/refusal/truncation/envelope/payload failure | No accepted rows; retain raw evidence and prior good items |

`Result.Quality` is always `machine_prediction_unverified`. Complete is a
structural status, not a guarantee that every visible row was found. Failed or
partial retries must not erase prior successful rows or successful headers.
Item failures are operator-only; they must not trigger a better-photo reply.

All results are **private**, including on failure: `RawRequest` contains images,
`RawResponse` contains provider output; neither contains request headers.
Retain source/image hashes and coverage, reference date, request/message IDs,
usage, HTTP/stop reason, timestamps, requested/returned model and
API/prompt/schema/taxonomy/preprocessor versions and prompt/schema hashes.
Response clipping is explicit. Credential values, receipt content, raw rows,
private artifact paths and request headers must never enter logs, CI or GitHub.

## Bounded measurement runner

For a clean checkout, build with `go build -o <binary> ./cmd/haiku-probe` and
invoke from that same checkout:

```text
<binary> -manifest <private-frozen-manifest> -output <NEW-private-directory> -budget 12m
```

Before reading private inputs, retrieving credentials or making calls, the
runner requires a clean checkout and executable provenance. A compiled binary
must have `vcs=git`, `vcs.modified=false`, and an embedded `vcs.revision` equal to
checkout HEAD, with the expected main module/package. Dirty, missing, partial
or mismatched compiled metadata is rejected. The report records the verified
mode and the actual embedded metadata, without inventing values.

Go versions that omit VCS stamps for worktrees can use the explicitly supported
fallback: invoke `go run . -manifest ... -output ... -budget 12m` from
`cmd/haiku-probe` of the clean checkout. Verification checks the actual Linux
parent executable is Go, its command is plain `go run .`, its working directory
matches, and the child has the expected temporary Go-build layout/package.
`GOFLAGS` must be empty and `GOWORK` empty/off; overlays, custom `-exec` and
workspaces are unsupported. Merely renaming a binary or passing a flag cannot
enable fallback. `verified_go_run_checkout` denotes checked source attribution,
not an embedded commit. No missing stamp is retroactively manufactured.

The runner obtains the key from stash in process memory only; the client keeps
an immutable credential string for its lifetime, without claiming secure memory
erasure. It validates all ten
original/image/reference hashes and the labels hash before inference, and uses
the unchanged frozen PM manifest. It uses corpus intake date in Berlin where
real received time is unavailable. References and unresolved flags are never
rewritten. The output parent must exist; existing output directories, checkout
ancestors and symlinked checkout ancestors are refused. New directories/files
are 0700/0600, outside git checkouts. Do not place raw artifacts in a reviewer's
context. Review uses synthetic API fixtures and sanitized aggregates only.

There are at most ten calls, one image each, no retries, 90s/call and 12m default
overall (at most 20m). The runner stops on scope-exposing auth/billing/request/
permission/model errors; raise these to architecture before changing scope.
Unattempted documents remain explicit. Each attempt is saved before continuing.
The report records executable SHA-256, Go build metadata, verified provenance
mode/revision, manifest/annotation evidence hashes and per-attempt hashes.

Agreement uses an ordered subsequence of whitespace-normalized exact names and
exact-rational line amounts. Missing/unresolved labels are excluded; repeated
identical name/amount tuples are explicitly ambiguous and excluded. Predictions
are never deduplicated. Quantity agreement is measured only on those associations
where labeled quantities are known; missing predictions disagree. Category and
source-span agreement remain unmeasured without labels. Unmatched predictions
are not automatically false positives. No label is created from predictions,
no provisional-label agreement is called certified accuracy, and no numeric
quality threshold gates delivery.

## Frozen-ten live result

The historical authorized run at 2026-11-02 23:32 UTC recorded an observed
checkout revision `c194aaf4d4aee7bd9c9a355b55c1b4091012ed2f` and clean state.
That runner recorded a binary hash/build metadata but did **not** enforce that
the binary's embedded revision matched the checkout before inference. Its
attribution is therefore observed-checkout evidence, not verified executable
provenance; the new gate does not retroactively strengthen it. No new paid calls
were made for this correction. The run requested model `claude-haiku-5-5`, API
`2026-10-21`, prompt `haiku-items-v1`, schema `haiku-rows-v1`, taxonomy
`categories-v1`, preprocessor `camera-as-is-v1`, and corpus-intake reference date
`2026-11-02`. All ten originals were sent unchanged and independently of Clairic.

| Observation | Count |
| --- | ---: |
| Calls / successful / failed / unattempted | 10 / 10 / 0 / 0 |
| Complete / partial / empty documents | 4 / 5 / 1 |
| Candidate / accepted / quarantined rows | 12 / 11 / 1 |
| Null quantity / unit price / line total / image evidence among accepted rows | 1 / 2 / 0 / 0 |
| Category fallbacks | 0 |
| Provisional reference rows / eligible / unknown or unresolved / ambiguous | 58 / 47 / 11 / 0 |
| Ordered exact-name-and-amount associations | 9 |
| Unmatched eligible references / unmatched predictions | 38 / 2 |
| Associated labeled quantities compared / agreed | 8 / 8 |
| Existing unresolved reference flags retained | 20 |
| Category / source-span agreement | unmeasured: no labels |
| Reported input / output tokens | 58,560 / 7,042 |
| Cache creation / cache read tokens | 0 / 0 |
| Estimated token cost / elapsed time | $0.009377 / 45.111s |

All calls ended with `end_turn` and returned the requested model ID. Accepted
populated rows demonstrate the usable image-to-items contract. Sparse row yield
and model-reported completeness remain limitations; no claim of 58-row recall
or production accuracy follows. The complete status does not certify that omitted
rows do not exist. Existing provisional Opus references were frozen before this
pass, not corrected from Haiku predictions. Missing unit-price/category/span
labels prevent corresponding quality measurement. The Clairic baseline remains
unchanged. No new samples, owner chores or quality threshold were introduced.

Private evidence is retained separately with 0700 directories/0600 files.
Content-free evidence identifiers:

```text
input manifest SHA-256: cd6b4a3dc4efd344540b361cb0f3c52ad2bd7d295c03ce08a2ed6a7f6f186ff9
frozen labels SHA-256: eade4b53f5e1563a3af3c0f5b202e4189d59b71fdbab301feff6be09860a9ade
executable SHA-256: 5faf373408720948ca4771605b8441356af70e820c6b316219f6e21d2a1e420f
prompt SHA-256: afb350dae7acf25602600bdc18ec9c29855ad7cdea30b72dd7bb33bcd5a963c2
schema SHA-256: 186c35fe3c80f30a7d1ae441bfc97fb1dbf3d9052e1457bc8b3cd07ee5b31c13
```

The private report retains individual attempt hashes, source/image hashes,
request/message IDs, raw bodies, timestamps, usage and executable build metadata.
Runtime configuration, durable component histories/activation, preprocessing,
replay and month qualification remain with their owning beads. This bead ships
only the adapter, bounded measurement runner, synthetic tests and this contract.
