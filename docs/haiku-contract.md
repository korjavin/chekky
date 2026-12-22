# Versioned Haiku contracts

The current receipt operation reads headers and items together without Clairic:
**haiku-receipt-v1** for photos and **haiku-pdf-receipt-v1** for native PDFs.
The following **haiku-items-v1**
section and its measurements describe the historical ck-00h.12 item-only
operation; that entrypoint, schema, synthetic capture and evidence are preserved.
The native PDF adapter/storage contract is documented separately in
[native-pdf-contract.md](native-pdf-contract.md). ck-00h.22 selects the PDF pipeline
from stored `application/pdf` metadata consistently in reconcile, claim and
output, including one-time saved-deferred-PDF backfill. Actual production rollout
and live upgrade evidence remain outstanding in ck-00h.24.

## Historical item-only contract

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
to preprocessing, not this adapter. This historical image operation performs no
local resizing and sends no native PDF request.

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

## Full receipt operation — haiku-receipt-v1, 2026-11-03

`Client.ExtractReceipt(ctx, Input)` makes ONE bounded Haiku request for nullable
`merchant`, `date`, exact decimal string `total`, `currency`, and ordered `rows`.
In photo mode, prompt and schema versions are both `haiku-receipt-v1`; taxonomy
remains `categories-v1`. `Client.Extract` retains the historical item-only operation.
The runtime-selected PDF branch uses `haiku-pdf-receipt-v1` prompt/schema versions and
`original-pdf-as-is-v1` input, as described in the
[native PDF contract](native-pdf-contract.md).
The shared transport retains direct destination/no environment proxies, redirect
refusal, independent deadline, response/request bounds, refusal/truncation,
duplicate/case-alias and JSON-depth safety. Neither operation uses Clairic.

Primary contracts rechecked: [Haiku model and image inputs](https://platform.claude.com/docs/en/models/haiku-5-5/overview),
[Messages API](https://platform.claude.com/docs/en/api/messages), and
[structured outputs](https://platform.claude.com/docs/en/build-with-claude/structured-outputs).
The receipt schema uses nine nullable unions, below the documented 16-parameter
union limit. An `end_turn` response still needs local validation; refusal or
`max_tokens` is a provider failure even when a JSON prefix looks usable.

Headers are validated independently. Merchant must be nonblank, valid UTF-8,
at most 512 bytes, without NUL/newlines. Date must be an actual YYYY-MM-DD date.
Total uses the existing exact decimal grammar (at most 12 integer digits and
6 fractional digits, optional minus, no exponent/grouping). Currency checks
three uppercase ASCII letters; this is lexical validation, not certification
of an ISO assignment or correct reading. Invalid fields become unknown and
retain field/code/raw quarantine evidence; usable neighboring fields survive.
Nulls stay unknown. No default EUR, zero, quantity 1, inferred payment state,
balancing row, inferred amount or arithmetic is introduced. Row validation,
duplicate occurrences, original ordinals, category fallback/raw category and
quarantine retain the item-only rules.

The independent meanings are:

| Signal | Meaning |
| --- | --- |
| `StructuralValid` | Required receipt shape and bounded rows validated locally; individual rejected values remain quarantined |
| `ReportedComplete` | Model's own claim only |
| `Provenance.Coverage` | Caller-supplied image coverage, separate from what the model read; zero for PDFs |
| `Provenance.Document.WholeOriginalIncluded` | For PDFs, all original bytes included in the serialized raw request; no claim of server receipt or page understanding |
| `Quality` | Always `machine_prediction_unverified`; factual/exhaustive completeness is unverified |
| `Useful()` | At least one accepted merchant/date/total or named row, regardless of missing headers, model flag, coverage or quarantined neighbors |

`Status=useful` accepts header-only and item-only results. `empty` means valid,
model-reported complete, fully covered input with no useful fields and no
quarantine; currency alone is not useful. `partial` without useful values
retains incomplete/quarantined evidence for operator handling, without claiming
an unreadable photo. `error` covers provider/auth/rate-limit/refusal/truncation
or contract failures, all operator-only. `unsupported` covers saved input that
cannot be processed within the photo image type/size/dimension limits, or a PDF
that exceeds the local original/request byte bound. Only the latter emits typed
`PDFRejection` with `PDFRejectRequestSize`, a nonretryable failure and no useful
fields. Unverified provider PDF errors remain operator-only; see the
[native PDF rejection policy](native-pdf-contract.md#bounds-and-rejection-policy).

### Source and worker integration

`extraction.OriginalReceiptInput(storedSource, originalBytes)` verifies byte size
and SHA-256 against immutable source metadata, computes the original received
Berlin `reference_date`, detects MIME, and passes the exact original bytes as
one image with `original-as-is-v1`. This unchanged photo constructor routes PDF
bytes to unsupported processing without a provider request. There is no
preprocessing, URL download, chunk merging or cross-photo operation. The Haiku
boundary retains its existing four-image limits for future explicitly versioned
derivatives. Photo persistence accepts only the matching `haiku-receipt-v1`
prompt/schema and `original-as-is-v1` input with exactly one evidence image whose
actual SHA-256 equals the stored source. Unsupported photo-mode originals retain
their actual byte hash without inference.

For stored `application/pdf` sources, ck-00h.22 selects the separate
`extraction.OriginalPDFReceiptInput`, which verifies the same stored
original/hash/size/reference date and supplies one whole original PDF through
`Input.Document`. PDF persistence accepts only the matching
`haiku-pdf-receipt-v1` prompt/schema and `original-pdf-as-is-v1` input, with
`Provenance.Document` bound to the stored hash/byte size, zero images and zero
image coverage. Local byte-bound rejections retain document hash/size with
`WholeOriginalIncluded=false` and no raw request. Both dispatches require the
adapter's unchanged write seal, including failures/rejections; undefined or
mixed contract versions are rejected. See the
[native PDF contract](native-pdf-contract.md) for the exported PDF interface.

The photo call order is below; the ck-00h.22 source policy selects the PDF
constructor and distinct PDF pipeline version for stored `application/pdf`:

1. Load/verify saved source bytes; build `OriginalReceiptInput`.
2. `Store.BeginReceiptAttempt(ctx, sourceID, attemptKey)` reserves a source-bound
   pending journal entry before inference. Use the returned original date.
3. Call `Client.ExtractReceipt` once. Even on its returned error, retain the
   accompanying typed result and call `FinishReceiptAttempt(ctx, attempt.ID, result)`.
4. Use the returned `ReceiptRecord.Summary` only after durable completion.
   `ActiveReceiptResult(ctx, sourceID)` reads last useful; `ReceiptResult(ctx, id)`
   reads any finished attempt; missing records return `sql.ErrNoRows`.

`ReceiptSummary` contains exact nullable signed extracted headers,
`effective_currency`, `effective_spend`,
accepted named-row count, quarantine counts, usefulness/status/failure,
independent completeness/coverage/validity, and a tentative category. The latter
is the most frequent known item
category, excluding `other`; ties and no known category give null. Counts mean
rows read, never total rows on the receipt. `Headers.Currency` stays nullable
extraction evidence, including when an amount exists. After existing usefulness
classification, useful summaries expose `effective_currency` from the shared
`currency.Resolve` policy: a valid extracted code with `extracted` provenance,
otherwise EUR with `defaulted` provenance. Non-useful summaries have no effective
currency. This derived projection does not change extracted fields or raw
evidence; consumers must reuse it as described in [the technical docs](technical.md).
For useful results, shared `spend.Resolve` exposes `effective_spend` as exact
expense `amount` plus `sign_normalized` provenance. It removes only a validated
leading minus, preserving precision (`-0.00` becomes `0.00`); absent/rejected
totals remain absent. `Headers.Total`, stored total, raw evidence and item/discount
signs stay unchanged. Future month (.8) and replay (.10) consumers must use both
shared projections and retain their provenance. Expense magnitude does not classify
bank direction or refunds; refund accounting needs explicit future classification
before aggregation. Neither projection changes usefulness or result versions.
Provider diagnostics must never become bad-photo replies.
`partial` without useful data is not a valid empty-photo reply condition.

### Durable storage, migration 003

`003_receipt_results.sql` follows immutable 001/002. The current ledger assigns
source metadata **004** to .16 and durable work/archive/notification ledger
**005** to .17; .7 runtime integration owns no migration. No source fields or
original pending capture journal fingerprints change. Legacy `attempts` remain
untouched. A conflict between legacy reference dates and original received Berlin
date blocks a new receipt attempt rather than rewriting historical data.

`receipt_attempts` is an append-only start journal, unique on source/idempotence
key. A key is 1–128 ASCII letters/digits/`.`/`_`/`:`/`-`. Reusing it returns the
same start; each genuinely new provider execution needs a new key. Orphan starts
survive crashes and appear in `PendingReceiptAttempts`; worker scheduling is .7.
Start reservation is idempotence of persistence, not a provider exactly-once
guarantee after an ambiguous crash.

`receipt_results` appends one completion per start. It retains original source
identity/hash/date, raw request and response, hashes (including null vs empty),
requested/returned model, API/prompt/schema/taxonomy/preprocessor versions and
prompt/schema hashes, usage, timestamps, accepted/quarantined rows and headers.
Money columns are nullable TEXT; quantity/row money remain exact nullable
strings in the versioned JSON. All receipt bodies and result JSON are private.
`FinishReceiptAttempt` requires an unmodified typed result issued by the adapter;
its private integrity seal rejects caller-fabricated/edited accepted fields and
arbitrary JSON at the write boundary. Loaded history is for reading, not a new
provider completion. Identical repeated completion is idempotent; conflicting
evidence for an already completed start is rejected. Provider execution must
start at or after reservation; a pre-existing response cannot complete a new
start. Unique result hashes and nonempty provider message IDs prevent the same
response from completing multiple starts or double-counting usage.

One transaction inserts completion and advances `active_receipt_results` only
for useful output. Activation uses the reserved attempt sequence, not response
arrival time: an old late completion cannot overwrite newer useful data. Failed,
empty, unsupported or unusable partial retries retain prior useful result AND
its original provenance. SQL append-only/source/usefulness/stale-update guards
back the typed API; no two-provider/component activation system exists.

### Verification and bounded live evidence

Synthetic tests cover single-call headers+items, header-only/item-only/empty,
nullable amounts/currency, exact decimals/duplicate rows, invalid values and
quarantine, failures/refusals/truncation, version isolation and typed writes.
Storage tests use real immutable blob capture, check restart/pending journals,
source preservation, raw/version/null fidelity, two-connection concurrency,
stale completion rejection and prior-good preservation. Existing safety tests
continue to run. The released .12 synthetic API capture is unchanged;
`receipt-synthetic.json` captures the new live envelope structure, with all
content/IDs/signatures/usage replaced by invented synthetic values.

The test-only `internal/extraction/haiku/testdata/smoke` harness is deliberately
outside the runtime/cmd surface. It reuses the established .12 executable gate
(expected package/name adjusted, same tests): embedded clean VCS match or actual
Go parent/same package cwd/plain `go run .` with no overlays/workspaces. The gate
runs BEFORE private input, output creation or stash. It pins the already
authorized frozen manifest hash, reads only its first original image, makes one
call without retry, and prints aggregate counts only. Raw/hash/version/build
evidence is retained in new 0700/0600 paths outside every checkout. No secret is
written, logged or embedded. This proves the contract, not accuracy or coverage.

The bounded smoke at commit `b44ab1c` used **one** existing original and **one**
API request: 4 accepted headers and 4 accepted named items, 0 quarantined headers
or items, structurally valid/useful, model-reported complete=false, input coverage
complete=true. Usage: 6,067 input and 1,024 output tokens, 0 cache tokens. This
demonstrates headers+items in one response without a numeric quality gate. No
accuracy, exhaustive item count or category correctness was measured or claimed.
Executable attribution passed `verified_go_run_checkout` on the clean committed
tree using the actual Go parent gate; private evidence retains build metadata,
executable hash, manifest/source hashes, raw request/response and result hashes.

The photo live evidence above does not establish live PDF item extraction. The
native PDF adapter/storage evidence is documented in
[native-pdf-contract.md](native-pdf-contract.md): its single synthetic smoke proved
headers only, with two null-name candidates quarantined and zero accepted rows.
ck-00h.22 implements source-aware PDF scheduling, saved-deferred backfill and
native-result output; it is code/offline integration only. Actual production
rollout and saved-real-PDF/R2/restart evidence remain outstanding in ck-00h.24.
The separate ck-00h.15 transient-retry evidence gap is not waived by this work.
Replay, tuning/quality experiments and other deployment qualifications retain
their own scope.

## Orientation probe, 2026-12-22 (ck-00h.30)

The owner had no frozen ten, so `go run . -photos <private list> -output <new
private dir> -budget 20m` reads only the owner's two photos: A, which got the
cannot-read reply, and B. It runs them through the production `ExtractReceipt` path.
The list names two JPEGs by SHA-256. List and photos must be private (no
group/other bits) and outside every checkout. The run covers 8 variants
(current prompt or the probe-only hint, at 0/90/180/270 degrees clockwise) x 2
photos x 3 repeats, a hard cap of 48 calls in one process. It uses the same
provenance, output, stash-in-memory and no-retry gates as above.
Turned copies are re-encoded at JPEG quality 95 with no EXIF, hashed as sent,
and labelled `probe-rotate-<deg>-v1`. They are checked against the local image
limits before any call. 0 sends the original bytes. The hint uses its own
prompt version, `probe-receipt-rotation-hint-v1`; production persistence rejects
it, and `receiptPrompt`/`haiku-receipt-v1` are unchanged.

The single run at checkout `ba39718` (`verified_go_run_checkout`) made 48 calls,
with 0 failures and 0 unattempted. Model `claude-haiku-5-5` was requested and
returned, and every call ended `end_turn`. Usage was 157,752 input and 48,112
output tokens, about $0.040, in 289 s. As received, A is 1280x720 px and B is
1920x1080 px, both landscape. Turns are clockwise. Rows are the accepted item
rows per repeat. Each header column gives the number of repeats with the field
non-null, with the number equal to that photo's most common value in brackets.
The table holds counts only, never values.

| Photo | Prompt | Turn | Useful | Rows | Merchant | Date | Total | Currency |
| --- | --- | ---: | --- | --- | --- | --- | --- | --- |
| A | current | 0 | 3/3 | 0/0/0 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| A | current | 90 | 3/3 | 1/1/0 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| A | current | 180 | 3/3 | 1/1/1 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| A | current | 270 | 3/3 | 2/2/2 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| A | hint | 0 | 3/3 | 0/0/0 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| A | hint | 90 | 3/3 | 1/1/1 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| A | hint | 180 | 3/3 | 1/1/1 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| A | hint | 270 | 3/3 | 2/2/2 | 3 (3) | 3 (3) | 3 (3) | 3 (3) |
| B | current | 0 | 3/3 | 1/0/0 | 3 (3) | 3 (3) | 3 (3) | 0 |
| B | current | 90 | 3/3 | 1/2/1 | 3 (3) | 3 (3) | 3 (3) | 0 |
| B | current | 180 | 3/3 | 1/1/1 | 3 (3) | 3 (3) | 2 (2) | 0 |
| B | current | 270 | 3/3 | 2/2/1 | 3 (3) | 3 (3) | 3 (3) | 0 |
| B | hint | 0 | 3/3 | 0/1/0 | 3 (3) | 3 (3) | 3 (2) | 0 |
| B | hint | 90 | 3/3 | 0/1/0 | 3 (3) | 3 (3) | 3 (3) | 0 |
| B | hint | 180 | 3/3 | 0/1/1 | 3 (3) | 3 (3) | 3 (3) | 0 |
| B | hint | 270 | 3/3 | 2/2/2 | 3 (3) | 3 (3) | 3 (3) | 0 |

1. A as received did not reproduce the empty result (0 of 3). Every call was
   useful, with all four headers read and consistent, but none had item rows.
2. A's best turn with the current prompt is 270: 2/2/2 rows against 0/0/0 as
   received, with the same headers. It is consistently better on rows, not on headers.
3. No. The hint leaves A as received at 0/0/0 rows, below A at 270. Headers are
   equal in both.
4. Yes, for B upright and B at 90. With the hint, B upright read one total that
   differs from B's most common total (1 of 3), and B at 90 read fewer rows
   (0/1/0 against 1/2/1). At the best turn, 270, the hint is not worse for
   either photo, and no A cell is worse.

This is agreement between readings of two photos, not accuracy, and not a
statistic. Row counts are what the model returned, not the receipts' item
counts, and there are no references. Raw evidence stays private.
