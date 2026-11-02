These are actual Workers AI responses from synthetic local images on 2026-11-02,
using `clairic-row-v2-candidate`, Poppler 24.02.0 and the dedicated Chekky stash
keys. They contain no private receipt content, account IDs or credentials.

`live-synthetic-discovery-v2.json` came from the generated
`duplicate-weight-discount` case. It has a valid header and no discovered rows.
`live-synthetic-rows-v2.json` came from `identical-rows`. Discovery returned one
garbled span for two identical printed rows; the second pass returned incorrect
quantity and unit price. They demonstrate API shape and a quality limitation,
not accurate item extraction. Current conversion keeps these uncertain candidate
values separate from null adapter-facing item values.

Original requests, sources, renderer and source hashes, execution metadata and
full experiment responses remain in private experiment storage. Replaying these
two files is a parser regression check, not a new live measurement.
