# Synthetic Messages fixture

`message-synthetic.json` preserves the envelope/block/usage structure observed
in the authorized Haiku 5.5 image call on 2026-11-02 with API `2026-10-21`.
All content, IDs, signatures and usage values were replaced with invented
synthetic values. It contains no private receipt transcription or image data.
This is a structure capture with synthetic data, not a factual labeled receipt.

The fixture includes the observed thinking block followed by structured text,
nullable envelope metadata and extended usage fields. Its contract is documented
by the primary [Messages reference](https://platform.claude.com/docs/en/api/http/messages/create)
and [structured output guide](https://platform.claude.com/docs/en/build-with-claude/structured-outputs).
Tests derive truncation/refusal and malformed response cases from this shape;
no private evidence or credential is needed by CI or reviewers.

## Full receipt extension

`receipt-synthetic.json` preserves the envelope shape captured by the authorized
full-receipt smoke on 2026-11-03. Every content value, ID, signature and usage
value is replaced with invented synthetic data; no private transcription or
image data remains. The `smoke/` harness makes exactly one explicitly
invoked call on the first original from the existing authorized, hash-pinned
manifest; it does not run under `go test ./...`. Run its offline provenance
checks explicitly with `go test ./internal/extraction/haiku/testdata/smoke`.
