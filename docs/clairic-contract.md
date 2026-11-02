# Clairic contract experiment — live gate BLOCKED

Status as of 2026-11-02: **candidate contract only; not proven feasible**. Seven
synthetic image requests reached Workers AI but all failed authentication. No
successful extraction response, row association, category accuracy, private-sample
accuracy, or receipt boundary behavior has been observed. Downstream application
work must keep this gate open. Local parser tests are not model evidence.

Prerequisites: a stash token with Workers AI access and an approved, labeled
representative corpus outside git. The corpus must explicitly be approved for
upload to Workers AI. Do not substitute unrelated private files. The owner’s
month acceptance remains separate: at least 90% of receipts must have both exact
total and document date, including failed extractions in the denominator.

## Official interface checked

Primary sources checked on 2026-11-02:

- [Clairic model and REST example](https://developers.cloudflare.com/workers-ai/models/clairic/).
- [Input JSON schema](https://developers.cloudflare.com/workers-ai/models/clairic/schema-input.json).
- [Output JSON schema](https://developers.cloudflare.com/workers-ai/models/clairic/schema-output.json).

The endpoint is `POST /client/v4/accounts/{account_id}/ai/run/@cf/cloudflare/clairic`.
It uses bearer authentication and typed `fields`, not chat messages. Images are
embedded PNG/JPEG/WebP: at most four, each at most 4 MiB, together at most 8 MiB;
the JSON body limit is 16 MiB. Render PDFs locally first. Primitive lists accept
text, numbers, or dates; object lists have no documented support. Text answers
refer to source spans. Request `options.return_state_text` to retain the indexed
text when images supply the source. Consume `answers.<field>.value`, including
null; never substitute `guess` or interpret confidence as measured accuracy.
Reject truncated results. These are documented properties, not live findings.

## Version pins and reproducibility

| Component | Pin |
| --- | --- |
| Model endpoint | `@cf/cloudflare/clairic` |
| Request selector | `clairic` |
| Instructions and conversion | `clairic-row-v1-candidate` in `tools/clairic-probe/contract.go` |
| Categories | `chekky-categories-v1` |
| Input schema SHA-256 | `a7eb576906972ac78abf2849f9d036ac60e3aff0f5ffb43d9bcfd27883b9443d` |
| Output schema SHA-256 | `036154181988f7b160a291b71e9b8eeddebb948d4de84937fc47f739eaf0d459` |

The preview endpoint has no immutable model revision in the checked interface.
The schema digests pin the observed bytes; they do not freeze the hosted model.
Record the git commit, execution date, source hashes, exact request instructions,
and every raw response for each experiment. Recheck the primary schemas and bump
the candidate version on instruction/schema/conversion changes before acceptance.

The probe is a standalone Go 1.22 module with no Go dependencies. It creates
deterministic ASCII PDF sources, rendered locally by Poppler `pdftoppm -png -r
100` (observed renderer: Poppler 24.02.0). Record `pdftoppm -v` when comparing image hashes across renderer versions.
Synthetic sources and expectations are defined in `fixtures.go`; no private
source or raw response belongs in this repository.

From `tools/clairic-probe`:

```sh
go build ./...
go test ./...
go vet ./...
go run . -generate "$CORPUS_DIR"
go run . -manifest "$CORPUS_DIR/manifest.json" -private-output "$EVIDENCE_DIR"
```

Both directories must be new directories with existing parents, outside all git
checkouts. The probe creates them with mode 0700 and JSON/PDF evidence with mode
0600. Secrets are read from stash into memory through `kv`, never flags carrying
values, files, terminal output, or CI. Default stash keys are
`secrets/chekky/cf-ai-token` and `secrets/chekky/cf-account-id`; `-token-key` and
`-account-key` select existing stash keys. An explicitly empty account key asks
the API for exactly one accessible account. Redirects and HTTP proxies are
disabled. No Telegram calls or production deployment occur.

A private manifest has `approved_for_workers_ai: true`, `synthetic: false`, and a
`samples` array. Each entry has an opaque `id`, `images` paths relative to the
manifest (or absolute paths), and an `expected` document. Approval applies to
every listed image; this flag records approval, it does not obtain it. Labels
must be supplied by the corpus owner. See the generated synthetic manifest for
the exact document shape. Unlabeled cases are counted as samples but cannot
establish accuracy. Nothing from the manifest is printed.

## Candidate two-pass request

Every request has exactly this outer shape (image bytes omitted here):

```json
{
  "model": "clairic",
  "state": "",
  "images": [{"content_type": "image/png", "base64": "<local image bytes>"}],
  "fields": {"merchant": {"type": "text", "instructions": "Merchant or invoice supplier name. Null if absent."}},
  "options": {"return_state_text": true}
}
```

Pass 1 requests merchant, printed document date, printed final total, printed
currency, integer document kind, integer receipt count, and a single ordered
`rows` list of full text spans. Discovery must preserve duplicate occurrences,
weight/price continuations, discounts, and deposits. The source code defines the
complete exact instructions; private `discovery-request.json` records what was
actually sent. Do not zip separately extracted name/quantity/price lists.

For each discovered occurrence, pass 2 requests `row_001_name`,
`row_001_quantity`, `row_001_unit_price`, `row_001_amount`, and
`row_001_category_id`, then the equivalent fields for each subsequent index.
Every field repeats the ordinal and the discovered span. An item has one row
index even when its name matches another item. This is a hypothesis about model
behavior: local named fields alone cannot prove that the model respects the
association. A full live row-by-row comparison is still required.

Workers AI REST responses must be a successful envelope with `result.model`,
`result.answers`, and `result.truncated: false`. Answers have the requested
primitive type and a `value` that can be null. No successful live response fixture
is available yet. Unit tests construct parser inputs only; they do not mock a
successful API or claim a captured response.

## Conversion for the downstream adapter

| Input | Candidate output / guard |
| --- | --- |
| kind 1 / 2 / 3 or null | receipt / non_receipt / unreadable_candidate |
| receipt count | Require exactly one for a receipt; otherwise explicit segmentation required |
| merchant / document date | Nullable string / valid ISO calendar date; no received-date fallback |
| total and line amount | Nullable exact JSON number lexeme, at most two significant fractional digits |
| quantity / unit price | Nullable exact decimal, at most six significant fractional digits; never default quantity to 1 |
| currency | Preserve printed three-letter code; EUR symbol → EUR, TRY symbol → TRY, ambiguous dollar symbol → null; no FX |
| rows | Ordered occurrence identities; 120-row local experiment limit, no silent truncation |
| missing item value | Null; never infer unit price from amount or total |
| category ID | Integer 1–15 below; null, wrong type, missing or unknown ID → other |
| discounts / deposits | Separate rows, signed amount as printed; do not force reconciliation to total |

The probe rejects numeric exponents and excess decimal scale instead of rounding.
It never decodes money into floating point. Decimal equivalence in evaluation
uses exact rational arithmetic. The probe’s two-decimal amounts cover EUR/TRY/USD;
other currency scales require a deliberate future contract change.

The fixed ID order is 1 groceries, 2 household, 3 personal_care, 4 health,
5 dining, 6 transport, 7 car, 8 housing_utilities, 9 clothing, 10 electronics,
11 subscriptions, 12 leisure, 13 travel, 14 education, 15 other. These are
instructions to a number field, followed by local validation. Classification
must happen after immutable capture in the application; none of these results
authorizes rejecting or rewriting the original. Never infer whether an invoice
has been paid.

The adapter must attach source/page provenance, immutable original hashes,
model/schema/instruction/taxonomy versions and private raw outputs to revisions.
It must integrate with the foundation contracts delivered separately by ck-00h.1.
The standalone module deliberately imports no application packages.

## Boundaries, evidence, and remaining work

Synthetic coverage includes duplicate names with different amounts, a fractional
weight, discount/Pfand, absent date/total/currency/quantity, a 70-row receipt,
locally rendered two-page invoice with repeated item names and a separate due
date, EUR/TRY/USD, a non-receipt, and a blank unreadable candidate.

The experiment uploads all pages together only within the documented image
bounds. Never take the first four pages of a longer document. Receipt count must
distinguish separate receipts from invoice continuation pages; this remains
unproven. More pages or rows need explicit segmentation with page/receipt links
and overlap reconciliation; the current probe rejects them. Long receipt image
resolution, duplicated rows, category assignment, image-to-text spans, and
cross-page item identity all require live measurement. Do not turn this candidate
into an automatic production adapter until those measurements exist.

Observed run, 2026-11-02: seven synthetic cases attempted, zero completed
extractions, zero exact documents, and zero correct date-and-total cases out of
five synthetic receipt cases (failures included). All requests failed provider
authentication (HTTP 401, Cloudflare error 10000 in all seven); this measures prerequisite failure, not model quality. No
private samples were uploaded or evaluated. Public artifacts contain aggregate
counts only. Raw request/response evidence is retained privately outside git.

Each successful case is compared against labels for document fields and every
ordered item field/category. Date-and-total accuracy has all labeled receipt
cases in its denominator, including provider, parser and boundary failures;
missing expected date/total cannot count as correct. The CLI exits nonzero on
provider/contract failures or any labeled document mismatch. Its stdout is only
an aggregate summary. A zero exit on unlabeled input is transport/conversion
completion and cannot close the acceptance gate.

Resume with the approved token and labeled private corpus, retain the raw
outputs privately, inspect row associations against labels, and record sanitized
per-feature counts and actual private accuracy here. This is still required for
ck-00h.2; ck-00h.10 owns the later full-month qualification.
