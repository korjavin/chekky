# Native original PDF receipt contract

Native PDF adapter/storage interface and ck-00h.22 runtime integration. The
runtime selects this pipeline from stored `application/pdf` metadata; no operator
opt-in is required. Photo pipeline versions, jobs and output identities remain
unchanged. This is code/offline integration; actual production rollout and live
upgrade evidence remain outstanding in ck-00h.24.

`Client.ExtractReceipt(ctx, haiku.Input)`, `haiku.ReceiptResult` and
`Store.FinishReceiptAttempt` keep their signatures. Construct PDF input with
`extraction.OriginalPDFReceiptInput(source, original) (haiku.Input, error)`.
It requires a stored original with matching ID, byte length, SHA256 and original
receive time. The reference date remains the receive date in Europe/Berlin,
including DST; it never becomes the execution date. Format validation belongs
to the provider, so even a corrupt stored PDF is bound to its actual bytes.

The exported versions are:

| Export | Value |
| --- | --- |
| `haiku.PDFReceiptPromptVersion` | `haiku-pdf-receipt-v1` |
| `haiku.PDFReceiptSchemaVersion` | `haiku-pdf-receipt-v1` |
| `haiku.PDFOriginalInputVersion` | `original-pdf-as-is-v1` |
| `extraction.PDFOriginalInputVersion` | alias of the Haiku input version |

ck-00h.22 chooses source-specific pipeline/job versions consistently in
reconcile, claim and output. Stored `application/pdf` sources use
`haiku-pdf-receipt-v1.original-pdf-as-is-v1.categories-v1`; photos retain
`haiku-receipt-v1.original-as-is-v1.categories-v1`. Authorized saved PDFs,
including old DONE unsupported PDFs, receive one new version-keyed extraction
job through normal durable enqueue. Historical jobs/results/attempt budgets and
completed archive work remain unchanged. A durable semantic PDF-upgrade identity
permits one native recognition outcome after the old deferred notice without
resetting text-send budgets or blindly resending ambiguous attempts.
Selecting the photo constructor still returns the
historical unsupported-photo result for PDF bytes; it does not enable PDFs.
`OriginalReceiptInput`, its versions, the historical item probe, and the photo
prompt/schema/request remain unchanged.

`Input.Document *haiku.Document` holds local `Bytes []byte` and
`MediaType: "application/pdf"`. It is mutually exclusive with `Images`.
Missing/mixed input, a different hash, a wrong input version, or image Coverage
on a PDF is a programmer/provenance error (`Status="error"`), never invalid-PDF
guidance. .22 selects documents from source metadata; the constructor does not
claim to sniff, parse or certify their format.

## Transmission and evidence

Exactly one base64 `application/pdf` document block contains every original
byte. One text block supplies the original reference date and row bound. The
Messages request includes receipt instructions and `output_config.format`
JSON schema. No URL, Files API, tools, local rendering, page counting,
decompression, tiling, chunking, splitting or resource fetching is implemented.

`Provenance.Document *haiku.DocumentEvidence` is omitted when nil and contains
`SHA256`, `ByteSize` and `WholeOriginalIncluded`. The flag means that the complete
serialized `RawRequest` was constructed within the application limit and contains
all original bytes. It remains true on a subsequent transport/provider failure;
it makes no server-receipt or page-understanding claim. Local size/provenance
rejections retain the actual document hash/length with the flag false and no raw
request. `Images` stays nil and `Coverage` stays zero for PDFs.

The PDF schema requires row `image_index=null`; the local validator quarantines
any invented index. Row `Evidence` is nil. No page association is exported in
v1. Headers and exact decimal item fields retain their existing nullable
semantics and category taxonomy. Useful full or partial predictions can be
stored; empty/uncertain predictions retain their distinct statuses. Neither a
useful result, `ReportedComplete`, nor whole-original inclusion certifies factual
completeness. Currency/spend projections remain application responsibilities.

Storage dispatches only the known matching photo or PDF prompt/schema/input
versions. Every write still needs the adapter's unchanged private seal, matching
attempt source/hash/reference date and execution timestamps. PDF evidence must
match the stored original hash and size even for locally rejected inputs.
Photo validation stays strict. Optional new JSON fields use `omitempty`, so
historical photo JSON/result hashes remain readable without migration or
re-sealing. Results are append-only; empty/failure/rejection never erase last
useful output.

## Bounds and rejection policy

Application limits remain 20,000,000 original bytes and 32,000,000 serialized
request bytes, including base64, instructions and schema. Existing row, token,
response and time bounds apply. The current fixed contract fits the 20MB bound
below 32MB; an exact serialized-boundary transport test protects future growth.

`ReceiptResult.PDFRejection *haiku.PDFInputRejection` is omitted when nil.
Its `Reason` is `haiku.PDFRejectionReason`, with exported constants:

| Constant | Value | Emitted in v1 |
| --- | --- | --- |
| `PDFRejectRequestSize` | `request_size` | Local original/request byte bound |
| `PDFRejectPageLimit` | `page_limit` | Reserved pending verified provider discriminator |
| `PDFRejectContextLimit` | `context_limit` | Reserved pending verified provider discriminator |
| `PDFRejectInvalidDocument` | `invalid_document` | Reserved pending verified provider discriminator |
| `PDFRejectEncryptedDocument` | `encrypted_document` | Reserved pending verified provider discriminator |

Only the combination `Status="unsupported"`, nonnil/nonretryable `Failure`,
no useful fields, `PDFRejection != nil` and matching PDF provenance is terminal
input guidance. .22 maps these enum values to fixed localized text. Provenance
errors and all other failures stay operator-only. Failure codes contain no
document/provider content. Private raw request/response evidence is retained
under the existing privacy boundary; echoed credentials are redacted.

The [official API error contract](https://platform.claude.com/docs/en/api/errors)
defines generic `invalid_request_error` for 400, which may also indicate an
account spend limit. It does not specify stable PDF-specific subcodes. No
message-based page/context/invalid/encrypted mapping is enabled. Candidate
wordings are negative tests, not claimed captured provider fixtures. Even the
documented 413 `request_too_large` remains an operator failure here pending live
rejection evidence. Authentication, rate limits, network errors, refusal,
truncation and unknown errors retain their existing classification. A refusal
is never an invalid document. Adding a provider rejection mapping requires a
primary error contract, strict fixtures and bounded live evidence; guessing to
make a smoke pass is forbidden.

## Provider verification and bounded smoke

Verified 2026-11-03: [PDF support](https://platform.claude.com/docs/en/build-with-claude/pdf-support)
documents base64 document blocks and standard unencrypted PDFs, with a
first-party 128MB request ceiling and 600 pages (100 below 1M context).
The [model overview](https://platform.claude.com/docs/en/models/overview)
lists `claude-haiku-5-5` with 1M context. These are provider ceilings, never
authority to raise the application's stricter byte limits.
[Structured outputs](https://platform.claude.com/docs/en/build-with-claude/structured-outputs)
documents JSON schema through `output_config.format`, including null fields;
refusal and token truncation can still prevent a valid output.

One authorized two-page synthetic native-PDF request on the configured model
returned HTTP 200, requested/returned `claude-haiku-5-5`, API `2026-10-21`,
structurally valid useful output, with 4,617 input and 172 output tokens.
`WholeOriginalIncluded=true`. There were no retries or model/provider changes.
The response supplied two candidate rows, both with null names and null amount
fields; both were quarantined with local code `row_name`, leaving zero accepted
items. `ReportedComplete=true` is the model's claim only. Checking the captured
evidence confirmed no `row_schema`, `row_ordinal` or `row_evidence` rejection.
This proves the transport/schema/header contract, not live item extraction or
exhaustive recognition. A sanitized offline nullable-name regression fixture
retains that behavior without weakening the existing named-row validator.
The two-page smoke does
not experimentally validate the provider's advertised maximum page/context
limits or any rejection discriminator. Raw evidence is restricted outside Git.

Synthetic source SHA256:
`947ca85226cdef24b1597f4d9b9127eb11483feb1108a80e5cd9e5847a774c59`.
Serialized request SHA256:
`44cab64a203708376927eef6e0981684f681a5c2f5a3e762a313243252124fd7`.
Response SHA256:
`e0d47a296bc705787db5c759db6e396ed21416afc9dfb6cebc3918d48cd0e731`.

`testdata/pdffixture` creates synthetic text and image-only multipage PDFs for
offline byte-binding tests. `testdata/pdfsmoke` is an explicit one-call runner,
not part of tests or runtime. Re-running it needs separate authorization; this
adapter bead's one authorized call has already been used. That smoke performed
no live Telegram, saved-document backfill or production rollout. The ck-00h.22
runtime/backfill implementation and offline upgrade tests do not establish
production completion; ck-00h.24 owns actual rollout and saved-real-PDF/R2/restart
evidence. The ck-00h.15 transient-retry evidence gap remains separate. No numeric
quality gate or additional live call is introduced here.
