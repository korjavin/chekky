# chekky

A private receipt-only family Telegram group bot: one Go process, SQLite and
host-disk originals, deployed with Portainer. Cloudflare Workers AI Clairic is
used only for extraction. There is no public listener, domain or UI.

This foundation validates config, initializes source/attempt storage and exits.
No Telegram polling, model calls, disk capture or workers run yet.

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
| `CHEKKY_DATA_DIR` | Required absolute directory on a persistent local host volume |
| `CHEKKY_PROVIDER` | Required: `cloudflare-workers-ai` |
| `CHEKKY_MODEL` | Required: `@cf/cloudflare/clairic` |
| `CHEKKY_TIMEZONE` | `Europe/Berlin` (default and only accepted zone) |

`cmd/chekky` opens `chekky.sqlite`, applies embedded transactional migrations,
prints a foundation-status line and exits. This needs no credentials. New data
directories/files use 0700/0600 permissions. SQLite uses WAL, FULL synchronous
writes, foreign keys on every connection, a five-second busy timeout and immediate
write transactions. Migrations are checksummed and verified on reopen; changed or
newer schemas are refused. Keep released migrations append-only.

Only `sources` and `attempts` domain tables exist here, plus the migration ledger.
Storage writes go through typed methods; there is no public raw DB handle.
`RecordSource` stores provenance, capture status and nullable hash/path/size;
`stored` requires all three. Capture must fsync the actual bytes before recording
stored state. Source identity is `(chat_id, message_id, attachment_index)`.
Repeated bytes/file IDs remain distinct occurrences. Received time and identity
are immutable, as is all stored-source metadata. Unknown fields stay SQL NULL.

Each image attachment, including each album image, is one independent document;
one PDF may contain pages of one document. No cross-photo merging, splitting or
document graph exists. The largest Telegram photo variant is the source of truth,
not necessarily the camera original. Separate album receipts never share totals.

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
`telegram` the ingress/egress gate, `extraction` the attempt-writer interface, and
`jobs` reserves the later worker boundary. Later children add only their used
schemas: .4 inbox/cursor, .6 result/items and active result, .7 simple work and
notification state, .8 replay keys. No queue, outbox, batch or poller coordination
is implemented upfront.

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
content goes only to Workers AI apart from required Telegram transport.

Disk capture/recovery, extraction, valid ✍ stored → 👍 extracted reactions,
replay, Portainer packaging and host-local backup/restore are later delivery
steps. Real-month accuracy remains a measured gate, not a synthetic-test claim.
Host-local storage does not protect against host loss; off-host storage is deferred.
