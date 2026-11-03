# chekky technical notes

Engineering reference moved out of the README (product overview lives there).

A private receipt-only family Telegram group bot: one Go process, SQLite and
host-disk originals, deployed with Portainer. Planned extraction uses Cloudflare
Workers AI Clairic for headers and Anthropic Haiku for items/categories.
There is no public listener, domain or UI.

The runtime validates config, acquires a local process lock, recovers and verifies
originals, then long-polls Telegram and captures accepted attachments. Model calls,
workers and Telegram replies/reactions are later delivery steps. This version
sends no saved acknowledgment; `captured` in the inbox is a local handoff only.

Build and check with Go 1.22 or later:

```sh
go build ./...
go test -race ./...
go vet ./...
```

Runtime settings are environment variables, validated before storage is opened:

| Setting | Requirement |
| --- | --- |
| `CHEKKY_ALLOWED_GROUP_IDS` | Required comma-separated negative int64 Telegram group IDs; empty/invalid input fails closed |
| `CHEKKY_DATA_DIR` | Required absolute directory on a persistent local host volume; container deployments require the [approved external mount](deployment.md#external-storage-gate-before-any-stack-creation) |
| `CHEKKY_PROVIDER` | Required: `cloudflare-workers-ai` |
| `CHEKKY_MODEL` | Required: `@cf/cloudflare/clairic` |
| `CHEKKY_TIMEZONE` | `Europe/Berlin` (default and only accepted zone) |
| `CHEKKY_TELEGRAM_BOT_TOKEN` | Required Bot API token injected through process environment; never logged or written to config files |

`cmd/chekky` opens `chekky.sqlite`, applies embedded transactional migrations,
verifies originals, prints a status line, resumes pending captures and starts
polling. SIGINT/SIGTERM cancels HTTP requests/backoff and closes storage and the
lock. Telegram 409 stops the process with a redacted operator error; check for a
competing poller or configured webhook before restarting. Run one replica using
one persistent data directory. A nonblocking Linux `flock` on `chekky.lock` is held
from before opening SQLite until shutdown; leave the lock file in place. New data
directories/files use 0700/0600 permissions. SQLite uses WAL, FULL synchronous
writes, foreign keys on every connection, a five-second busy timeout and immediate
write transactions. Migrations are checksummed and verified on reopen; changed or
newer schemas are refused. Keep released migrations append-only.

Tables through migration 005 are `sources`, `attempts`, `telegram_inbox`,
`telegram_cursor`, `receipt_attempts`, `receipt_results`, `active_receipt_results`,
`source_metadata`, `work_jobs`, `work_notifications` and the migration ledger,
`schema_migrations`. Migration005 adds independent extraction/archive jobs,
token-fenced leases and durable notification attempts without changing or
backfilling source metadata, originals or result evidence. Keep this ledger with
the existing database. Storage/.17 owns the schema and ledger; .7 owns runtime
scheduling and wiring, with no migration006. The exact integration API is in the
[work ledger contract](../internal/storage/work-contract.md).
Storage writes go through typed methods; there is no public raw DB handle.
`RecordSource` stores provenance, capture status and nullable hash/path/size;
`stored` requires all three. Capture must fsync the actual bytes before recording
stored state. Use `BlobStore.Capture` for ingestion, rather than inserting stored
metadata directly. Source identity is `(chat_id, message_id, attachment_index)`.
Repeated bytes/file IDs remain distinct occurrences. Received time and identity
are immutable, as is all stored-source metadata. Unknown fields stay SQL NULL.

Original capture requires a persistent local Linux filesystem supporting atomic
`RENAME_NOREPLACE` and file/directory fsync; unsupported operations fail closed.
Use one `BlobStore` instance in the single process. Capture streams into an
exclusive 0600 temporary file under `originals/staging/` on the same filesystem,
checks the required expected byte length and optional SHA-256, fsyncs the file,
then persists a private recovery journal. It publishes under
`originals/blobs/<sha256>` with atomic no-overwrite rename, syncs both directories,
and only then commits SQLite `stored` metadata. Sender filenames never form paths.
An existing blob is reused only after its hash and length verify. Equal bytes may
share a blob while each message retains a separate immutable source occurrence.
Redelivery looks up the source key and verifies the existing original; it cannot
replace provenance or bytes. Failed captures remain pending/save_failed and can
be retried. Retry recovery reads only that source's staging directory; the full
archive scan runs at startup. No stored acknowledgment is allowed on capture failure.

At startup, `BlobStore.Recover` hash-checks stored originals and all published
blobs, and finishes complete journals interrupted before or after rename. A
journal includes a fingerprint of immutable source provenance so an older DB
restore with reused row IDs cannot attach bytes to an unrelated source. Orphan
blobs survive independently of source rows; recovery counts them and retains
them. Unfinished payloads/journals stay in staging and are never treated as
originals. Completed journals are retained too; there is no automatic deletion or
garbage collection. Back up SQLite and the entire `originals/` tree together.
Keep the data directory private; new original directories/files use 0700/0600,
and existing original directories/files with broad permissions or symlinks are
refused. Disk failure, missing bytes, length/hash mismatch or conflicting journals
block startup before readiness. Stored metadata remains immutable for diagnosis;
later ingestion must use `VerifiedSource` (or successful `Capture`) before a
stored acknowledgment, rather than trusting the DB status alone. Operator
recovery must preserve suspect bytes and restore known-good data before restart.

Each image attachment, including each album image, is one independent document;
one PDF may contain pages of one document. No cross-photo merging, splitting or
document graph exists. The largest Telegram photo variant is the source of truth,
not necessarily the camera original. Separate album receipts never share totals.
Two photographs of one partial receipt remain two documents; no continuation is
inferred. Each member retains its own message ID and `media_group_id`.

Ingress checks both configured numeric chat ID and `group`/`supergroup` type
before persisting any content or requesting files. DMs, other chats, text/links,
unsupported documents, service messages and edits are ignored without content
persistence or response; only the cursor advances. A migrated/new group ID must
be configured explicitly. Only new photo, `image/*` document and `application/pdf`
attachments are accepted. Because Telegram document MIME is optional, absent or
generic MIME can also use an image/PDF filename extension as a format hint; the
filename is not persisted, and later preprocessing validates actual content.
Photo resolution is selected by largest pixel area,
with byte size as tie breaker; a photo's alternate sizes are not separate sources.
Sender filenames and external invoice URLs are never used for fetching or paths.

Migration 002 adds inbox/cursor state without changing migration 001, source
fields or capture journal fingerprints. One transaction writes pending source
and inbox intent together with the next Telegram offset. The next `getUpdates`
can confirm that offset only after the transaction succeeds. Download failure
cannot skip the committed source: startup resumes its inbox entry using the
original file ID. Redelivery reuses the occurrence and cannot edit provenance.
Recovery runs before polling, and captures use `BlobStore.Capture`; a recovered
stored source must pass `VerifiedSource` before its inbox outcome becomes captured.

Migration 004 adds private, immutable `source_metadata` snapshots of supplied
`from` IDs/profile fields, `sender_chat` and typed `forward_origin`. Each NEW
supported source, its metadata and inbox intent commit with the cursor in one
transaction. `sender_chat` identifies the actual sender and takes precedence over
compatibility `from`; missing sender identities remain explicitly unknown.
Pre-004 sources remain historical unknown, with no backfill. Sender metadata is
kept out of `Source`, capture journals and their fingerprints, model inputs,
Telegram output, logs and R2 object keys.

The hosted Bot API download ceiling is conservatively 20,000,000 bytes. Declared
size and `getFile` size are checked before fetching; the body is bounded to that
limit plus one detection byte, then its actual length must match any supplied
sizes. Missing optional Telegram sizes are supported. Accepted bytes are kept
unchanged. HTTP redirects and external/escaping file paths are refused.
`getFile` may return another valid `file_id` for the same `file_unique_id`;
the returned ID must be nonempty and the stable unique ID must match. Download
uses the validated returned path while source provenance keeps its original ID.
An `oversize` inbox outcome is distinct from `fetch_failed`; neither claims the
original was saved. `BeginTelegramFetch` writes `fetch_failed` **before** the
request: it conservatively covers in-flight/interrupted fetches and local capture
failures too. It is retryable while `fetch_attempts < 3`; at three attempts the
automatic fetch budget is exhausted. A crash can also leave a stored original
with this unfinished inbox outcome: recovery verifies the bytes before marking
it `captured`, without refetching or consuming another attempt. Consumers must
read the attempt count and verified source state together, rather than treating
`fetch_failed` alone as a terminal result or evidence that bytes are absent.
Each original gets at most three persisted fetch attempts, including attempts
interrupted by shutdown; restart preserves the budget.
Retries use bounded backoff and Telegram `retry_after` (capped at five minutes).
Exhausted entries remain durable for operator recovery and later worker policy;
each exhausted unsaved source emits a fixed operator recovery warning once per
process, including when found at startup. Further polls suppress that warning;
the next restart surfaces it again if unresolved. This also covers an interrupted
last attempt or a last attempt stopped by auth/409 or local capture failure.
This bead adds no retry CLI or notification implementation. Storage/integrity
failure stops ingestion rather than acknowledging a failed save. If the allowlist
changes, pending captures are re-gated before any new download/capture work.

Synthetic HTTP fixtures follow the official [Telegram Bot API](https://core.telegram.org/bots/api)
contracts for `getUpdates`, `Message`, `PhotoSize`, `Document`, `getFile` and `File`.
Tests never use a real bot token, poll live Telegram, or contact a model provider.

`RecordAttempt` appends raw provider execution history against one stored source.
Its reference date is the original received date in Europe/Berlin, persisted once
and reused on later attempts and replay. Timestamps are UTC Unix microseconds.
`completed` requires nonempty raw output; `provider_error` may have absent output
when no response arrived, or raw malformed output for later diagnosis. Neither
status claims that a receipt header was extracted successfully. Attempts cannot
be updated/deleted. They have unique IDs; multiple calls may append attempts for
one source. Version-keyed replay idempotence is added in its owning child.

Package boundaries remain narrow: `config` owns non-secret settings and group
authorization, `contracts` source/attempt types, `storage` migrations/records,
`telegram` the client, ingress gate and capture poller, `extraction` the attempt-writer interface, and
`jobs` reserves the later worker boundary. Later children add only their used
schemas: .6 result/items and active result, .17 work/lease/notification state,
.8 replay keys. No extraction queue, outbox, album sealing/generation graph,
result activation or notification state is implemented by ingestion. .7 composes
the storage-owned ledger at runtime; it does not add a second work schema.

Header success in .6 requires valid document date, exact total and supported
original currency; merchant is optional. Item status is separate and partial
items never downgrade a good header. Exact money/quantities, original currency
and result activation belong to .6. Failed attempts must preserve its prior good
header result. Only a valid completed provider response with unusable header
fields triggers a saved-but-unreadable reply. Provider/auth/quota/payload errors
stay pending and operator-only; local limits have distinct truthful guidance.
The dedicated group has no non-receipt classifier or silent discard.

Stash is the credential source. Deployment will inject values through Portainer
Stack Environment into process environment, as approved; Portainer/Docker persist
that deployment configuration. Do not write secret files, repository values or
`.env` files. Do not log credentials, credential-bearing Telegram URLs, receipt
content or raw model outputs; use synthetic fixtures in git/CI. Check numeric
group authorization before ingress work and every outgoing action. Receipt
content goes only to owner-approved Workers AI and Anthropic extraction adapters,
apart from required Telegram transport. Neither adapter is called by ingestion.

Extraction, valid ✍ stored → 👍 extracted reactions and replay are later delivery
steps. Real-month accuracy remains a measured gate, not a synthetic-test claim.

Portainer packaging artifacts and host-local backup/restore guidance are present
in the [deployment runbook](deployment.md). Launch runtime alignment remains
pending under ck-00h.7; actual deployment and restart/R2/restore verification
remain pending under ck-00h.15.
Host-local storage does not protect against host loss; off-host storage is deferred.
