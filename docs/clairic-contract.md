# Clairic typed contract probe

Status, 2026-11-02: authenticated synthetic calls demonstrate the header API.
The ten-camera-image run completed: 10/10 provider conversions, six valid
headers. Agreement with frozen provisional references was 7/10 for total+date
and 6/10 for currency; this is not verified accuracy. Owner revision 12085,
reflected in ck-00h.2, supersedes the earlier
Telegram-photo/10+2 gate. Use the ten supplied camera JPEGs as-is. No extra
uploads, Telegram export, screenshot/PDF or currency collection is required.

Completion requires a real run on those ten, retained private raw evidence, and
a usable typed contract. Report ≥9/10 matching total AND date and 10/10 matching
currency as diagnostic targets. Low agreement does not block integration under
the revised decision. Unavailable, all-null or malformed model output is a
technical blocker. This probe cannot establish compressed-photo quality or close
the separate real-month qualification.

## Primary interface and versions

Checked on 2026-11-02: [model/REST documentation](https://developers.cloudflare.com/workers-ai/models/clairic/),
[input schema](https://developers.cloudflare.com/workers-ai/models/clairic/schema-input.json),
[output schema](https://developers.cloudflare.com/workers-ai/models/clairic/schema-output.json).
The endpoint is `POST /client/v4/accounts/{account_id}/ai/run/@cf/cloudflare/clairic`
with bearer authentication. Request typed fields, not chat messages. Embed
PNG/JPEG/WebP images: at most four, each ≤4 MiB, together ≤8 MiB; body ≤16 MiB.
Lists contain primitive text/number/date values. Text can be a source span;
`return_state_text` requests its indexed text. Consume `value`, never substitute
`guess`; confidence is not accuracy. Reject malformed or truncated headers.

| Component | Pin |
| --- | --- |
| Endpoint / selector | `@cf/cloudflare/clairic` / `clairic` |
| Current instructions/conversion | `clairic-row-v4-candidate` |
| Taxonomy | `chekky-categories-v1` |
| Input schema SHA-256 | `a7eb576906972ac78abf2849f9d036ac60e3aff0f5ffb43d9bcfd27883b9443d` |
| Output schema SHA-256 | `036154181988f7b160a291b71e9b8eeddebb948d4de84937fc47f739eaf0d459` |

No immutable hosted model revision is exposed by the checked interface. The
digests pin observed schema bytes, not the hosted model. Recheck the primary
schemas and version instruction/conversion changes. Every experiment stores
UTC start/end time, git commit and dirty status, Go/Poppler versions, stash key
names, manifest/schema/source hashes, reference dates, exact requests, raw
responses, HTTP status and response usage (including passes/schema tokens).
Inference runs require clean, attributable code. The exact instructions live
in `tools/clairic-probe/contract.go` and the private request files.

The probe reads executable VCS settings with
[`runtime/debug.ReadBuildInfo`](https://pkg.go.dev/runtime/debug#ReadBuildInfo).
An embedded `vcs.revision` must equal checkout HEAD and `vcs.modified` must be
`false`; the checkout must also be clean. Missing, partial, mismatched or dirty
compiled provenance is rejected before credentials or inference. Running an old
binary from a newer clean checkout cannot borrow that checkout's attribution.

Go 1.22's VCS discovery checks for a `.git` directory, so it can omit stamps in
worktrees whose `.git` is a file, even with `-buildvcs=true` (see the
[Go 1.22.2 implementation](https://github.com/golang/go/blob/go1.22.2/src/cmd/go/internal/vcs/vcs.go)).
The documented plain `go run .` path therefore has a narrow Linux fallback:
verify that the actual parent is the installed Go executable, its invocation is
`go run .` in this same directory, the executable is in Go's temporary build
layout, its build-info module matches this probe, and no GOFLAGS/workspace
override is active. That path records `verified_go_run_checkout`, leaves the
embedded binary revision absent, and attributes the invocation to its clean
source checkout. It assumes the normal Go toolchain and unchanged sources
during the invocation; it is not an embedded VCS stamp. Renaming an ordinary
binary or passing a flag cannot enable the fallback. Other platforms or launch
forms require complete embedded VCS metadata.

`go run . -check-provenance` checks this path without reading credentials, source
images or invoking a provider. An unstamped compiled executable fails the same
check. The earlier v3/v4 measurements below used the documented plain `go run .`
workflow, but their retained metadata checked only cwd HEAD/status. Those are
historical checkout-attributed runs, not retroactively verified binary stamps;
their requests, responses and measured agreements remain retained unchanged.

## Run and freeze

The standalone Go 1.22 module has no Go dependencies. From
`tools/clairic-probe`:

```sh
go build ./...
go test -race ./...
go vet ./...
go run . -freeze "$PRIVATE_MANIFEST" -private-output "$FROZEN_DIR"
go run . -manifest "$FROZEN_DIR/frozen-manifest.json" -private-output "$RUN_DIR"
```

Freeze performs no inference. It checks the predeclared corpus and labels,
resolves local source/image paths, hashes all bytes, computes and persists
`reference_date`, and seals the manifest. The run checks the seal and every
source/image hash before its first provider call. A changed corpus or labels
needs a new recorded experiment; never replace difficult cases after scoring.
Each camera source must equal its sole inference image byte-for-byte. One
attachment is one document. There is no cross-photo joining or splitting.
Multi-page PDF rendering belongs to the downstream preprocessor; synthetic PDF
rendering here is only regression tooling.

All output directories must be new, have existing parents, and sit outside any
git checkout (including symlinked parents). Directories are 0700, evidence files
0600. Only aggregate counts and safe constant diagnostics go to the terminal;
filesystem paths and source content are omitted. Raw samples, labels, annotation
responses and provider outputs stay private and outside git/CI.

The only credential keys read are `secrets/chekky/cf-ai-token` and
`secrets/chekky/cf-account-id`, through `kv` into process memory. There is no
account discovery, broad-token fallback, redirect following or HTTP proxy.
No Telegram or deployment operation is part of the probe.

The private manifest contains:

- `experiment_id`: opaque stable ID; `synthetic: false` for the ten-image run.
- `label_status: provisional_machine_reference`, `annotation_model`,
  `annotation_instructions_sha256`, `annotation_raw_sha256`. PM retains the
  actual annotation instructions/raw artifacts privately. The owner authorized
  Anthropic labeling of these ten only; these references are not verified truth.
- `samples`: exactly ten entries, each with opaque `id`, `source`,
  `source_kind: camera_original`, `role: legible`, `images: [source]`,
  `corpus_intake_at` as RFC3339, available `features` and `item_cases`, nullable
  `expected` document fields, and `unresolved_fields` (e.g. `date`). Missing
  references must be marked unresolved. No coverage minimum or more owner
  collection is imposed.

When actual source received time exists, `original_received_at` supplies the
Berlin date. For these camera files, the documented corpus intake timestamp
supplies it instead. Never invent Telegram provenance. The frozen date goes
unchanged into both passes; production must persist the real source received
date and reuse it on replay. Labels are frozen before Clairic inference and
never rewritten using Clairic outputs. Missing/conflicting machine references
stay unresolved; report coverage and agreement, not certified accuracy.

## Exact mapping and safe adapter behavior

Each request has `model: clairic`, `state: ""`, embedded `images`, the stored
`reference_date`, `fields`, and `options: {return_state_text: true}`. Pass 1 asks
for merchant (`text`), document date (`date`), total (`number`, two decimals),
currency (`text`), and ordered full row spans (`list`, `items: text`). There is
no classifier or receipt-count field. Always capture first in the application;
an accidental non-receipt gets the ordinary missing-header outcome.

For every discovered occurrence, pass 2 asks for `row_001_name`,
`row_001_quantity`, `row_001_unit_price`, `row_001_amount`,
`row_001_category_id`, then the next ordinal. Instructions repeat the ordinal
and discovered span; duplicate names are separate occurrences. Never zip
unrelated lists or request object lists. The local bound is 120 rows; exceeding
it is an item limitation and does not invalidate a valid header. No silent page
truncation or automatic chunk merging is implemented.

The REST envelope must have `success: true`, a recognized `result.model`, typed
`answers`, and `truncated: false`. Header conversion returns:

| Field | Conversion |
| --- | --- |
| merchant | Nullable source text; optional for header success |
| document date | Nullable valid ISO date; printed issue/purchase date, not due date |
| total | Nullable exact decimal lexeme, never float64; two significant fractional digits |
| currency | EUR/TRY/USD/GEL; printed EUR/TRY/GEL symbols normalize, ambiguous dollar symbol → null; no language/location guessing or FX |
| header_status | `success` iff valid date + total + supported original currency; otherwise `missing_header` |
| item_status | Separately `partial`, `contract_error`, or `provider_error`; does not alter a valid header |

Malformed/truncated/provider failures are operator failures, not bad-photo
outcomes. Only a valid completed response with missing usable headers yields the
application’s saved-but-unreadable outcome. Missing quantities stay null, never
default to one. Candidate quantities/unit prices retain at most six fractional
digits; exponents and excess scale are rejected, not rounded.

**Row safety is unproven.** Live synthetic extraction produced missing/garbled
spans and incorrect numeric quantities/prices. The probe retains these as
private `candidate_items` for evaluation; adapter-facing `items` have only the
ordinal, null name/quantity/prices, and `other`. Never promote those candidates
to trusted rows based only on confidence. A valid header remains successful.
Downstream revisions must preserve item quality separately and keep raw evidence
and source/page/version provenance. This probe remains Clairic-only. The owner
subsequently authorized a separate Haiku item/category pass in .12/.6; that
adapter is outside this proof and does not change these historical measurements.

Category IDs are integer fields with a closed instruction table, then local
validation: 1 groceries, 2 household, 3 personal_care, 4 health, 5 dining,
6 transport, 7 car, 8 housing_utilities, 9 clothing, 10 electronics,
11 subscriptions, 12 leisure, 13 travel, 14 education, 15 other. Invalid, missing,
null or wrong-type codes map to `other`. A parser regression demonstrates the
invalid-code fallback. A captured synthetic row demonstrates a live non-other
candidate assignment, while its numeric fields remain unsafe.

## Evidence and metrics

Initial legacy attempt: seven synthetic requests all returned HTTP 401/error
10000 using the then-available `secrets/cf-worker-token` and designated account
key. It preceded experiment metadata recording and is not scored evidence.
The current probe does not read that token or retry it.

Authenticated exploratory v2 run, 2026-11-02: eight synthetic cases completed,
zero provider/parser failures; five of six synthetic receipt cases matched
date+total (one intentionally omits both), six of six currency labels matched,
two extra controls produced no header success, and zero fully exact documents
including every item field. The empty-image control is a synthetic non-receipt,
not evidence about unreadable real receipts. The 70-line receipt yielded only
two candidate rows; the identical-two-row receipt yielded one garbled span and
incorrect quantity/unit price. This is measured exploratory evidence, not the
ten-camera experiment or production accuracy. The run used uncommitted v2 code;
its dirty status, requests and metadata are retained privately. Current
conversion quarantines the unsafe candidates instead of exporting their values.

`testdata/` contains two actual synthetic responses for parser replay; no private
receipt appears there. `go run . -generate "$SYNTHETIC_DIR"` reproducibly creates
eight synthetic PDF/image cases via `pdftoppm -png -r 100` (observed Poppler
24.02.0): repeated names, identical rows, fractional weight, discount/Pfand,
missing values, 70 rows, two-page invoice, currencies, and extra controls.
Freeze and run these separately with `synthetic: true`; they can never set the
real-profile `gate_passed` flag.
Generated synthetic-v3 references now include the exact printed row spans before
freeze, including separate identical occurrences. Perfect known-answer rows can
therefore be traced and scored; this is a local regression, not model accuracy.

Private-run summary reports all ten in the agreement denominator, reference
coverage/unresolved fields, valid headers, date+total/currency agreement,
provider/parser failures, row-call outcomes and item-contract errors. Failed
header samples retain their frozen expected row/case denominator with zero
returned rows; completed cases are counted once. Labeled candidate rows use
ordered source-span matching, one occurrence at a time, to count row recall,
traceable/no-crossed attributes and category agreement. Correct row recall is
`correct_rows / expected_rows`; category agreement is
`correct_categories / evaluated_categories`, reported with both counts. Strict
span comparison can undercount OCR variants; it cannot certify safety from
machine labels. Record absent long/repeat/weight/discount/currency coverage
explicitly. No item coverage or diagnostic accuracy threshold is a completion
gate under the owner revision. `gate_passed` means all ten header conversions
completed, at least one valid header demonstrated the live contract, and no
attempted API call or item-contract conversion failed. Header success stays
independent of those item outcomes.
All-null, unavailable or malformed results remain a concrete blocker.

Measured camera v3 experiment at commit `88ca778`, clean working tree:

| Measurement | Result |
| --- | --- |
| Authenticated typed conversions / technical failures | 10/10 / 0 |
| Row calls | 2; both HTTP 200 and valid typed row responses (usage/raw responses retained privately) |
| Valid headers | 6/10 |
| Matching date / total / both | 7/10 / 8/10 / 7/10 |
| Matching currency | 6/10 |
| Resolved reference date / total / currency coverage | 10/10 / 9/10 / 9/10 |
| Unresolved reference flags (including item fields) | 20 |
| Raw item candidates / reference item rows | 2 / 58 across eight item-labeled documents |
| Source-span traceability / category agreement | Unmeasured: references have neither source-span nor category labels |
| Calls / usage passes per call | 12 / 2–3 |
| Schema tokens per call | 887–1302 |

One total and four currencies were null. Neither numeric diagnostic target was
met. Row recall is not certified by the unlabelled source spans; the strict
evaluator records zero proven correct rows, which must not be presented as a
verified 0% accuracy measurement. No unverified row values enter adapter-facing
items. Machine reference currencies cover EUR (8), USD (1), GEL (1); TRY is absent.
Available reference tags include long receipts (2), repeated names (2), deposit
(1), and multiple tax rates (1); weighted goods and discounts are absent.
Camera images were used unchanged. Compressed Telegram images, real screenshot,
real PDF and real unreadable-control quality remain unmeasured, without becoming
new collection prerequisites. Synthetic coverage is described separately above.
Header/currency and item-discovery quality are follow-up tuning work, not a
claim that this extraction is accurate. The live protocol and safe nullable
conversion are demonstrated under the owner-directed completion criterion.

V4 adds explicit `call_attempts`, `call_failures`, `row_call_attempts`,
`row_call_failures`, and `item_contract_errors`, plus per-field match and null
counts. A failed row call preserves header status but is visible and prevents
the probe's completion flag. The misleading exact-document metric is removed:
adapter item values intentionally remain null. `doc_date` in unresolved flags
maps to `date`; unknown flag names are rejected at freeze.

The same frozen ten-image corpus was run again at clean commit `4adf53a`
(v4, after the reporting fix and upstream foundation merge). All agreement,
header, null and candidate counts matched the v3 run. The directly emitted
counters were 12 call attempts, 2 row-call attempts, **0 call failures,
0 row-call failures and 0 item-contract errors**. Thus both measured row calls
returned parseable typed candidates; their problem is extraction quality, not
an unreported failed request. The first experiment and its raw evidence remain
retained separately; no labels or samples were replaced between runs.

The upstream foundation boundary is `internal/contracts.Attempt` through
`internal/extraction.AttemptWriter`: the adapter supplies actual `SourceID`,
`Model`, `PromptVersion`, persisted `ReferenceDate`, creation time and private
raw outputs. Its `completed` status records provider execution, not header
success. Downstream .6 adds separate header/item fields and must retain both
pass outputs and their versions rather than treating a partial item result as
header failure. This standalone proof introduces no application adapter or
storage migration.

The freeze command also imports PM's `documents`/`annotation` export directly:
`expected.doc_date` becomes `date`, `qty` becomes quantity, and `line_total`
becomes amount. It does not infer a unit price from the quantity-unit label or
invent source spans/category references. It preserves unresolved-field names,
annotation/source hashes, and the original reference-manifest bytes privately.
Absent item span/category references mean traceability/category agreement cannot
be established from those labels; report that gap rather than fabricating labels.
