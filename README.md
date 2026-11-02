# chekky

A private family Telegram receipt collector: one Go process, host-local SQLite
and immutable files on disk, intended for deployment with Portainer. Cloudflare
Workers AI Clairic is used only for extraction. There is no public HTTP listener,
server database, external queue, or UI.

This foundation initializes storage and exits. Telegram polling, original capture,
preprocessing, extraction requests, workers, reprocessing CLI and deployment are
separate delivery steps; no active bot or extraction runs yet.

Build and check with Go 1.22 or later:

```sh
go build ./...
go test -race ./...
go vet ./...
```

Runtime settings are environment variables, validated before opening storage:

| Setting | Requirement |
| --- | --- |
| `CHEKKY_ALLOWED_GROUP_IDS` | Required comma-separated negative numeric Telegram group IDs; empty/invalid input fails closed |
| `CHEKKY_DATA_DIR` | Required absolute path on a persistent host volume |
| `CHEKKY_PROVIDER` | Required: `cloudflare-workers-ai` |
| `CHEKKY_MODEL` | Required: `@cf/cloudflare/clairic` |
| `CHEKKY_TIMEZONE` | `Europe/Berlin` (default and only accepted zone) |

Secrets live only in stash and runtime memory, injected separately into future
transports. Do not use credential files, commit `.env` files, real receipt samples
or credential-bearing URLs, or log receipt content/provider responses. Receipt
processing may send content only to the approved Workers AI model; Telegram is
the required transport. Ingress and every outgoing action must check the allowlist.

`cmd/chekky` validates settings, opens `chekky.sqlite` in the data directory, applies
embedded migrations, prints a foundation-status line and exits. No credentials
are needed for this initialization. Newly created data directories/files use
0700/0600 permissions. SQLite uses WAL, FULL synchronous writes, foreign keys on
every connection, a five-second busy timeout and immediate write transactions.
Migrations are transactional, contiguous, checksummed and verified again on reopen;
newer/changed schemas are refused. Keep migrations append-only after release.

The schema and contracts in `internal/` are shared by the remaining children:

| Package / tables | Ownership and invariants |
| --- | --- |
| `config` | Non-secret settings and fail-closed group gate, embedded Berlin timezone data |
| `contracts` | Source identities, exact decimal strings, nullable unknown fields, fixed taxonomy-v1 IDs, extraction/job types |
| `telegram` / `inbox`, `telegram_cursor` | Ingress/egress boundary; accepted updates and next offset must commit together, one poller per token |
| `storage` / `sources`, `derivatives` | Immutable original provenance and versioned derivative paths/hashes; blobs stay on disk |
| `documents`, `document_sources` | Receipt identity is separate from attachment occurrence; many-to-many page associations support albums and multiple receipts per source |
| `extraction` / `extraction_attempts`, `attempt_sources`, `line_items`, `sealed_attempts`, `active_results` | Completed append-only revisions with model/prompt/schema/taxonomy versions, raw bytes and structured JSON in SQLite; source/page snapshot per revision |
| `jobs` / `jobs`, `reprocess_batches`, `reprocess_members` | Durable work with dedupe keys, retry availability and expiring ownership leases; batches select received time, including failed/undated receipts |
| `notification_outbox` | Durable deduplicated reactions/failure replies with leases; reprocessing produces no notifications |

All persisted timestamps are UTC Unix microseconds; document date is a separate
nullable YYYY-MM-DD value. Reprocess boundaries are half-open local dates in
Europe/Berlin, converted to UTC per boundary to respect DST. Original currencies
are retained (EUR/TRY/USD, no conversion); amounts and fractional quantities are
validated decimal **text**, never floats. Unknown values remain SQL NULL.

Use `storage.CommitAttempt` to commit a completed attempt, source snapshot, items
and successful active-pointer change atomically. Sealing prevents appending more
items or input links after commit. A failed/not-receipt attempt
preserves the prior good result. Foreign keys reject cross-document revisions,
active pointers, derivative/source mismatches and unmapped input pages. Source
uniqueness is `(chat_id, message_id, attachment_index)`; hashes, file unique IDs
and media-group IDs are deliberately not unique, so reuploads cannot overwrite
prior sources. New result writes must go through the typed method; direct SQL
adapters use the same schema and transactions, never parallel schemas.

Queue/inbox/capture contracts are interfaces only in this child. The schema does
not by itself guarantee fsync ordering, album completeness, polling exclusivity,
lease ownership checks or truthful notifications: later workers must enforce those
protocols. Original capture must fsync bytes/metadata before stored 👍; all required
results must commit before extracted ✅ replaces it. Persist one truthful capture
failure reply on save failure, recognition failure only after save, and retry
transient extraction failures quietly. Never modify originals during reprocessing.

Host-local backup/restore and Portainer packaging are pending their own delivery
step. Host-local storage does not protect against host loss; off-host storage is
deferred. Real-month accuracy qualification remains separate from synthetic tests.
