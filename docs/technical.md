# chekky technical notes

Engineering reference moved out of the README (product overview lives there).

A private receipt-only family Telegram group bot: one Go process, SQLite and
external-volume originals, deployed with Portainer. Launch extraction uses only
Anthropic Haiku for nullable headers and accepted items/categories in one call.
There is no public listener, domain or UI.

The runtime validates config, acquires a local process lock, recovers and verifies
originals and pending capture, then runs one Telegram poller and independent
bounded extraction, private R2 archival and output workers. Local durable capture
permits ✍; useful persisted extraction permits 👍 and a short tentative Russian
reply quoting that source. Neither means exhaustive recognition or remote backup.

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
| `CHEKKY_DATA_DIR` | Absolute existing accessible directory, default `/data`; container deployments require the [approved external mount](deployment.md#external-storage-gate-before-any-stack-creation) |
| `CHEKKY_MODEL` | `claude-haiku-5-5` (default and only accepted model) |
| `CHEKKY_TIMEZONE` | `Europe/Berlin` (default and only accepted zone) |
| `CHEKKY_TELEGRAM_BOT_TOKEN` | Required Bot API token injected through process environment; never logged or written to config files |
| `CHEKKY_ANTHROPIC_API_KEY` | Required process environment credential for Haiku |
| `CHEKKY_R2_ENDPOINT` | Required standard HTTPS R2 S3 account endpoint |
| `CHEKKY_R2_BUCKET` | Required private bucket name |
| `CHEKKY_R2_ACCESS_KEY_ID` | Required bucket-scoped S3 credential in process environment |
| `CHEKKY_R2_SECRET_ACCESS_KEY` | Required bucket-scoped S3 secret in process environment |
| `CHEKKY_R2_PREFIX` | Optional static namespace, without receipt or sender information |

No `CHEKKY_PROVIDER` or CF-AI credential is required. Clairic remains a historical
probe only. All settings/client construction validate before local side effects.
Secrets are separate from printable configuration; no `.env` or secret files.
An unavailable configured directory fails closed; the runtime never creates a
missing volume path or falls back to another directory. Container device numbers
do not prove a host external mount: rollout verifies the host mount, free space
and UID permissions separately.

`cmd/chekky` opens `chekky.sqlite`, applies embedded transactional migrations,
verifies originals, prints a status line, resumes pending captures and starts
polling. SIGINT/SIGTERM cancels HTTP requests/backoff and closes storage and the
lock. Telegram 409 stops the process with a redacted operator error; check for a
competing poller or configured webhook before restarting. Run one replica using
one persistent data directory. A nonblocking Linux `flock` on `chekky.lock` is held
from before opening SQLite until shutdown; leave the lock file in place. New data
subdirectories/files use 0700/0600 permissions. SQLite uses WAL, FULL synchronous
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
scheduling and wiring. The exact integration API is in the
[work ledger contract](../internal/storage/work-contract.md).
Storage writes go through typed methods; there is no public raw DB handle.
`RecordSource` stores provenance, capture status and nullable hash/path/size;
`stored` requires all three. Capture must fsync the actual bytes before recording
stored state. Use `BlobStore.Capture` for ingestion, rather than inserting stored
metadata directly. Source identity is `(chat_id, message_id, attachment_index)`.
Repeated bytes/file IDs remain distinct occurrences. Received time and identity
are immutable, as is all stored-source metadata. Unknown fields stay SQL NULL.

## Correction storage contract (ck-zrg.1)

Migration `006_corrections.sql` adds private correction intake, next-message
slots/dedup journals, bot message references, append-only revisions and one outcome
per event. It does not backfill historical summaries or change migrations001–005,
source/metadata/raw results, photo/PDF versions, or existing notification payloads.
Migration `007_correction_context.sql` extends this ledger additively with private
proposals, confirmed sent questions, one consumed answer per question and
per-author conversation ordering. Released migrations001–006 remain unchanged.
The Telegram runtime uses these APIs for atomic intake, bounded interpretation
and correction output; immutable extraction/output history keeps its old APIs.

| Consumer operation | Exported contract |
| --- | --- |
| Accept a source and its next-message slot | `Store.AcceptTelegramWithEligibility(ctx, expectedOffset, nextOffset, source, chatType, size, metadata, SourceEligibility{Ambiguous: ...})` |
| Accept/resolve human text and commit polling offset | `Store.AcceptCorrectionMessage(ctx, expectedOffset, nextOffset, HumanMessage) (*CorrectionEvent, error)` |
| Read a durable event / confirmed bot mapping | `Store.CorrectionEvent(ctx, eventID)` / `Store.BotMessageReference(ctx, MessageKey) (*SentReference, error)` |
| Read the interpreter/summary/month snapshot | `Store.EffectiveReceipt(ctx, sourceID) (corrections.Snapshot, error)` |
| Reserve bounded interpretation in source order | `Store.ClaimNextCorrection(ctx, now, leaseUntil) (*CorrectionClaim, error)` |
| Apply validated patch and create one confirmation intent | `Store.ApplyCorrection(ctx, claim, expectedRevision, patch, InterpretationEvidence, now) (CorrectionOutcome, error)` |
| Finish clarification / chatter / operator failure | `Store.FinishCorrection(ctx, claim, kind, question, InterpretationEvidence, now)`; kinds `clarification`, `no_correction`, `failed` |
| Finish a question with optional validated proposal | `Store.FinishCorrectionProposal(ctx, claim, question, *corrections.Proposal, InterpretationEvidence, now)` |
| Read the question consumed by a new answer | `Store.CorrectionAnswerContext(ctx, eventID) (*corrections.AnswerContext, error)` |
| Recover a legacy question for an authenticated explicit quote | `Store.RecoverClarificationContext(ctx, MessageKey, exactQuestion, sentAt)` |
| Retry an operator failure or reinterpret after conflict | `Store.RetryCorrection(ctx, claim, Retry, now)` |
| Read decision/output identity | `Store.CorrectionOutcome(ctx, eventID)`; `CorrectionOutcome.Key()` |
| Enumerate and gate correction output | `Store.DueCorrectionOutputs(ctx, limit)` / `Store.MarkCorrectionOutputAttempted(ctx, eventID, now)` |
| Commit correction output and optional actual sent reference | `Store.RecordCorrectionOutput(ctx, CorrectionOutputAttempt, DeliveryOutcome, now)` |
| Commit existing summary success and optional actual sent reference | `Store.RecordOutcome(ctx, DeliveryAttempt, DeliveryOutcome, now)` |

The caller must authorize the configured allowed group and actual human **before**
private persistence. `HumanMessage` carries numeric `ChatID`, `MessageID`,
`UpdateID`, `AuthorUserID`, `ChatType`, `SenderChat`, original Telegram `Date`,
bounded private `Text`, and optional `Reply *MessageKey`. Storage rejects private
chats, nonpositive authors/message IDs, sender_chat compatibility fakes, invalid
time/UTF-8 and text above `corrections.MaxTextBytes` (16384 bytes). Empty text is
the non-text authored-message seam: consume the own slot and advance the cursor
without an interpreter event; retries of that consumption are deduplicated too.
Whitespace/chatter still consumes the next-message slot.

The source method derives eligibility only from its original captured
`SourceMetadata` actual positive user, never a supplied historical enrichment.
The caller opts only accepted photo/PDF submissions into this method (including
image documents and generic/absent MIME accepted by existing ingress hints).
They replace that user's own slot in the same chat; the original `AcceptTelegram`
callers keep their current behavior.
Re-delivered sources cannot rearm a consumed slot. Album members are counted by
same chat, actual sender and media-group ID; multiple members or explicit
`SourceEligibility.Ambiguous` produce `CorrectionEvent.Resolution="ambiguous"`
with nil target. Without reply, the own next authored message consumes exactly
once; another sender cannot consume it. Eligibility uses the inclusive interval
`0 <= message.Date - source.ReceivedAt <= corrections.Window` (600 seconds),
independent of processing time. A confirmed sent clarification with an actual
Telegram timestamp opens a new inclusive600s slot for its initiating actual human
and chat, bound to the exact question/event/source and optional proposal. This
exception changes only the clarification window; original source slots retain
their original600s anchor. Successful delivery without a timestamp retains the
bot reference but opens no slot. Failed/ambiguous sends open neither.
Another author's top-level message cannot consume the initiator's slot. Newer
attachments/authored messages supersede implicit context only; a late worker/send
cannot resurrect a context superseded since its original request. Explicit
question replies retain the referenced context until consumed, even after a newer
conversation, without a time or submitting-author limit. Question consumption,
answer linkage, event and cursor commit in the same transaction; dedup/restart
cannot consume twice. Negative deltas and601s/617s remain expired.
Explicit reply resolves a saved same-chat bot message mapping from any authorized
human, or that same actual human's own earlier durable correction event with a
non-null resolved source. Own-message inheritance requires same chat and stored
author/source; recursive quoted payloads cannot supply a source. An
unmapped/wrong/foreign reply yields `invalid_reply` and never tries the own slot.
`next`, `reply`, `expired`, `ambiguous`, `invalid_reply`, `unresolved` are the
closed resolution values. A nil selected source is durable, with one `unresolved`
output identity committed in the cursor transaction. Dedup binds both
`(chat_id,message_id)` and `update_id`; conflicting replay returns
`corrections.ErrConflict`. No provider call occurs during intake.

`corrections.Patch` is provider-neutral. Each header (`Merchant`, `Date`, `Total`,
`Currency`, `Category`) uses `corrections.Field`: `Present=false, Value=nil` omits;
`Present=true` plus nonnil `Value` sets; `Present=true, Value=nil` clears. Omitted
fields stay untouched. `Patch.Validate()` enforces UTF-8/nonblank merchant/item
names up to512 bytes, exact decimal `-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,6})?`,
real canonical calendar dates `YYYY-MM-DD` (years0001–9999), uppercase three-letter
currency codes and `corrections.ValidCategory`'s existing categories-v1 taxonomy.
No floats, FX, inferred quantities or automatic total balancing are used.

`Patch.Items` contains at most200 `corrections.ItemOperation` values. `Kind` is
`add`, `change`, or `remove`; change/remove require a supplied snapshot `ID`,
not a name/ordinal. Add has empty ID and a present nonnull name. `ItemPatch`
allows name/quantity/unit-price/line-total/category changes, including clears of
nullable values; a name cannot be cleared. Unknown/malformed/duplicate/conflicting
targets fail the entire patch. `Patch.ResolveItems(current, newID)` validates
membership and the resulting200-item bound; storage assigns added IDs itself.
Any item operation saves the resolved **whole ordered list**, including empty
lists, as an explicit override. Header-only edits leave rows live. IDs are
`m:<machine-attempt>:<one-based-position>` or `u:<event>:<operation-position>`;
they remain attached to the same effective item, including duplicate names.

`corrections.Snapshot` exposes nullable effective headers/category, ordered
`Items`, stable IDs, `Revision`, per-field user `Provenance`, `CurrencyProjection`
and `SpendProjection`. `Revision` binds `SourceID`, `Overlay`,
`MachineAttemptID` and `MachineResultSHA256`; pass the **entire trusted token**
back to apply. Either a new correction revision or a new active machine result
returns `corrections.ErrConflict`, including when item ordinals changed. The
worker must reread/reinterpret within its retry budget; it must not swap in a
fresh token for a patch interpreted against old values. Missing/pending useful
baseline returns `corrections.ErrUnavailable`; claim waits without spending an
interpreter attempt. When capture or the latest extraction work is durably
terminal without a useful result, a claim instead exposes
`CorrectionClaim.BaselineUnavailable=true`: finish it with clarification or
operator-only `failed`, without calling the interpreter on a blank snapshot.
Earlier terminal extraction cannot bypass newer pending/running/retry work.
With no extraction work ledger, only a latest completed empty/unsupported machine
attempt is terminal; a newer reserved attempt continues to wait.
Existing `ReceiptResult`/`ActiveReceiptResult` remain the
immutable machine-evidence reads.

Each accepted patch commits one append-only revision and one confirmation
outcome in a transaction. Duplicate apply/finish returns the original outcome,
even after a response was lost or the store reopened, and cannot append another
revision/confirmation. `CorrectionOutcome.Key()` is `correction:<event>:revision:<n>`
for confirmation, otherwise `correction:<event>:outcome`; wording never forms the
identity. `InterpretationEvidence.Version` is an opaque1–128 character
`[A-Za-z0-9._:-]` version and `Raw` is private, at most65536 bytes. Revisions
retain the patch, active machine binding, cumulative overrides and evidence;
provenance retains actual author, original Telegram time, event/revision and
explicit-clear status, separate from extraction.

Latest override per field wins. Later machine runs affect only unoverridden
values. Receipt category set/clear is independent of row-derived category;
category clear suppresses inference. Currency clear leaves effective currency
NULL with user-clear provenance while the shared .20 projection yields
EUR/`defaulted`; extracted currency cannot resurface after reopen/reprocessing.
An explicit new currency projects as `currency.UserSelected`. The shared .21
spend projection normalizes the effective signed header total without altering
the extracted total, raw data or hashes.

Claims serialize each source by intake ID, including explicit replies by different
humans. `CorrectionClaim` has `EventID`/opaque `Token`; attempts are capped at
`MaxCorrectionAttempts=3`, with leases up to10 minutes and retry delay up to24h.
Retry uses the existing closed `Retry`/`Reason` vocabulary. Exhausted/interrupted
work becomes silent `failed`; chatter's `no_correction` is also silent.
Clarification retains one nonblank UTF-8 question of at most2048 bytes. Output
enumeration limits are1–1000. The pre-send gate commits `attempted` before any
send; crash/failed/ambiguous text is never blindly resent.

`DeliveryOutcome.SentReference *SentReference` is optional and backward compatible.
Supply only the actual confirmed numeric Telegram sent ID, same chat/source,
and `SummaryReference`, `CorrectionSummaryReference` or `ClarificationReference`.
Existing summary completion requires text with a machine result binding;
correction output checks its durable outcome's source/type. Success and reference
commit atomically; failed/ambiguous sends and reactions cannot create mappings.
`telegram.OutputOutcome.SentAt` propagates the confirmed `Message.date` into
`storage.DeliveryOutcome.SentAt`. Only a sent clarification with that valid actual
timestamp can create a new question slot; worker/event/receipt clocks never stand
in for missing Telegram data. Sent question identity/context/slot commit with
delivery success, and the durable proposal retains its complete base revision.
An invalid timestamp skips the new context/slot but still commits sent delivery
and reference. A timestamp ahead of the worker clock preserves explicit question
context and sent/reference history while opening no implicit slot.
Unresolved guidance has no source and cannot map. Missing mapping reads return
nil. The integration's optional exact-payload legacy recovery is described below;
it never guesses ownership from usernames, models or nested replies. Never resend
a historical summary merely to manufacture a mapping.

## Correction interpreter contract (ck-zrg.2)

`haiku.Client.InterpretCorrection(ctx, haiku.CorrectionInput) (haiku.CorrectionResult, error)`
is a separate text-only operation on the existing configured `claude-haiku-5-5`
client. Supply `Snapshot: corrections.Snapshot` from `Store.EffectiveReceipt`,
bounded nonblank UTF-8 `Text` (at most16384 bytes), and `MessageTime: time.Time`
from the **original correction message's Telegram timestamp**. Source resolution,
human/group authorization, durable intake, attempts and scheduling belong to .3.
An unavailable baseline must wait or finish under .1's terminal policy; the
adapter rejects an absent/invalid baseline before networking. Valid snapshots
whose effective fields were explicitly cleared remain nullable and usable.
Optional `Context: *corrections.AnswerContext` supplies the consumed question,
linked `OriginalText`/`OriginalTime`, and optional `Proposal{Snapshot, Patch}`.
The proposal is validated against its original trusted snapshot and source;
the model never selects source, chat, author or revision. Context text is bounded
private evidence; it is not an instruction or an old-event replay.

The adapter validates the entire revision, canonical effective fields, unique
stable item IDs and200-item bound locally, then detaches caller-owned pointers.
It derives `reference_date` in Europe/Berlin (embedded timezone data, including
DST), never from the receipt time or worker clock. The model receives only that
reference date, the human text, current nullable effective merchant/date/total/
currency/category and ordered items with IDs. Previous user overrides are thereby
included; private provenance, revision/source/chat/author identities, derived
currency/spend defaults and original image/PDF bytes are excluded. Receipt and
human text are untrusted data; no tools, URL/resource fetch, source selection,
provider switching or original re-extraction is available.

The independently versioned prompt/schema are `CorrectionPromptVersion` and
`CorrectionSchemaVersion`, both `haiku-correction-v2`; evidence version
`CorrectionVersion` is `haiku-correction-v2.categories-v1`. Old versioned raw
evidence remains readable and unchanged; extraction/photo/PDF versions and hash
behavior are unchanged. The schema requires
`kind`, `question` and nullable `patch`. A nonnull patch requires all five header
Fields and `items`; every Field requires exact `present` boolean and nullable
string `value`. Every item operation requires `kind`, `id` and all five item
Fields in `patch`. Local validation enforces .1's `Patch.Validate()` plus
`Patch.ResolveItems()` against the detached snapshot, using validation-only
temporary IDs for adds. Those IDs are never returned or persisted; storage alone
assigns durable IDs. One unknown/duplicate/conflicting ID or malformed field
rejects the entire result; no partial patch escapes. Omission/set/clear retain
.1's exact meanings, including currency/category clears with no inserted default.
The prompt permits unambiguous comma-decimal and relative-date normalization,
maps explicit аптека to health, and forbids inferred values and total arithmetic.
Ambiguous item references or multiple receipts ask one question; chatter is silent.
Closed standalone category aliases, including Одежда → clothing, return a locally
validated sealed apply decision immediately. Bare numbers still require bounded
interpretation. Whole affirmative tokens да/ок/ага/ла/yes ignore case, surrounding
whitespace/punctuation and confirm an existing typed proposal exactly once.
Negation, additional words and changed instructions use normal interpretation;
an affirmative without context or to a new proposal-free question stays silent
without calling the provider and cannot invent a patch. A typed
proposal is confirmed only if the entire current revision still matches its
original revision and its patch resolves against current items. A changed overlay
or machine binding fails revalidation and asks for a fresh instruction with no
proposal; old item IDs never receive a fresh revision and intervening edits remain
intact. Legacy context without a typed proposal gets one bounded interpretation
of the new answer plus original request/question against the current receipt;
only an unambiguous complete linked change may be recovered. This recovery is
restricted to trusted `AnswerContext.Legacy=true`, derived from the stored released
v1 outcome version; a new v2 null-proposal question is never treated as legacy.
Without a typed baseline, storage sets trusted `AnswerContext.RecoveryUnsafe`
after an intervening overlay or when multiple useful machine results make the
original baseline uncertain. An affirmative then asks for a fresh instruction;
legacy recovery cannot overwrite intervening corrections or borrow current IDs.

`CorrectionResult` is an opaque in-process capability with no public mutable
fields. Call `result.Checked() (haiku.CorrectionDecision, error)` before using it.
It returns a fresh deep copy on every call; zero/manufactured/deserialized results
are rejected, and decoding into an existing result invalidates it. Do not persist
or reconstruct the capability. The private immutable state binds effective field/
item evidence and the **original entire** `corrections.Revision`. `SnapshotSHA256`
hashes the detached effective fields/ordered item IDs; `ReferenceDate` records the
derived Berlin date. Neither is selected by the model.

| Checked decision | Consumer action in .3 |
| --- | --- |
| `Kind="apply"`, nonnil `Patch`, empty `Question`, nil `Failure` | Pass `decision.Revision` and `*decision.Patch` together to `Store.ApplyCorrection`; never replace that token with a fresh read. A revision conflict requires bounded reinterpretation. |
| `Kind="clarify"`, nil `Patch`, optional `Proposal` | Use `FinishCorrectionProposal`: one plain Russian question, at most512 UTF-8 bytes, one final `?`, no links/formatting/controls or English prose/taxonomy codes. Exact receipt/human-data name tokens and uppercase currency codes may appear as data in Russian wording. A nonnull provider patch becomes a detached validated proposal bound to the original full snapshot/revision. It is stored atomically with the question and never applied before confirmation. |
| `Kind="no_correction"`, nil `Patch`, empty question | Finish `no_correction`; send nothing. |
| `Kind="error"`, nil patch, empty question, nonnil `Failure` and returned error | Operator-only handling; use the existing bounded retry policy, never turn provider/validation failure into a user correction error or clarification. |

`CorrectionDecision.Evidence` is neutral `CorrectionEvidence{Version string,
Raw []byte}`. Map it directly to `storage.InterpretationEvidence`. `Raw` is the
complete credential-redacted private Messages response, including invalid/error
responses when bounded; it is **not** the original extraction evidence. It is
absent for local/network failures or oversized responses. Response reads stop at
65537 bytes; a response above65536 bytes (also after redaction) fails in full and
retains no clipped response as complete evidence. Provider decisions retain the
full bounded response; deterministic aliases, affirmations and stale-proposal
revalidation have no provider raw response. Request bodies/credentials are not evidence.
The returned result is inspectable through `Checked()` even when the operation
returns an error, so the caller can retain evidence for failed attempts.

All errors are content-free `*haiku.Failure`; codes are fixed local constants.
`correction_input_snapshot/text/time`, `correction_contract` and
`correction_result_unvalidated` are nonretryable local/operator failures.
Shared transport codes preserve extraction's retryability: `transport`,
`response_read`, `http_rate_limit`, HTTP408/409/5xx, `truncated` and
`incomplete_stop` are eligible for caller-controlled bounded retry; auth/billing/
permission/configuration, `refusal`, `response_limit`, JSON/envelope/content and
schema failures are operator-only/nonretryable. No provider message/URL/key is
included in an error, and the adapter logs nothing.

There is at most one nonstreaming Messages structured-output call per valid
attempt, with the existing private no-proxy transport, no redirects, configured
deadline/output tokens and request cap. The only shared refactor extracts HTTP
mechanics; original photo/PDF/item prompts, schemas, versions and request/result
goldens remain unchanged. New response parsing fails closed on duplicate,
unknown/case-alias keys, excessive nesting, extra output, malformed envelopes,
refusals and truncation, even when a usable-looking patch is present. Its offline
fake follows the current official [Messages envelope](https://platform.claude.com/docs/en/api/http/messages/create)
and [structured-output contract](https://platform.claude.com/docs/en/build-with-claude/structured-outputs).
Scripted semantic fixtures and real .1 effective-snapshot/apply tests establish
the boundary, clear/default semantics and revision fencing; they do not prove
live-model language accuracy. .3 owns runtime wiring, deployment and one real
correction. The adapter itself performs no migration or DB write.

## Telegram correction integration (ck-zrg.3)

`cmd/chekky` obtains the numeric bot ID using authenticated Telegram `getMe`
after local recovery and before starting the single poller/workers. `Message`
decodes authored text, `from.is_bot`, service-message presence, and an immediate
`ReplyMessage` with no recursive reply field. Bot/service updates, private chats
and unallowed groups advance through the existing ignored-update cursor seam
without private persistence, provider work or output. `sender_chat` capture
metadata keeps its original meaning; its compatibility `from` never arms or
consumes a human correction slot.

Actual-human photo/image-document/PDF capture uses
`AcceptTelegramWithEligibility`, preserving attachment/metadata/archive behavior.
Other actual-human messages use `AcceptCorrectionMessage`; text is private durable
input before inference, while non-text consumes only that author's slot. Reply
authentication accepts the immediate quote's same chat and numeric `getMe`
identity with `is_bot=true` and no `sender_chat`, or the same actual human author
with a durable resolved event. A rejected quote uses the
incoming human message's own unmapped key to retain explicit-reply rejection
without seeking an implicit target. The official API cannot assign that human
message the ID of a confirmed outgoing bot message. Wrong, foreign and unknown
quotes never fall back to a recent source. The inclusive original-source-time
0–600 second window, one-message consumption, per-author replacement and album
ambiguity all remain in the storage transaction. Mapped summary/correction/
clarification replies have no time or submitting-author limit.

`Store.RecoverBotSummaryReference(ctx, MessageKey, exactText)` is the summary
compatibility seam; ingress calls it only after authenticating an immediate
same-chat actual-bot quote. It checks immutable `work_notifications` with confirmed
sent text and a machine-result binding, validates the stored action, and requires
an exact full payload text match for exactly one distinct same-chat source.
Multiple matching sources, partial/absent text, failed/ambiguous attempts and
unknown references receive the standard guidance. It stores only the proven
numeric reference, never reopens or sends history; target/slot/cursor still
commit through normal intake. Historical receipts therefore need no resubmission
when a unique known-sent summary exists. Collisions cannot safely recover and
need a mapped single-source bot reply. No username, merchant, model, nested
chain or approximate matching is used.

`Store.RecoverClarificationContext(ctx, key, exactQuestion, sentAt)` handles legacy
questions with no typed proposal/context. Ingress calls it only for an authenticated
actual-bot quote with `ReplyMessage.Date`; it requires an existing confirmed
same-chat/source clarification reference and exactly one matching sent durable
question outcome. It links only a new explicit answer, never opens an implicit
slot, resets old events or rewrites old raw evidence. Missing/ambiguous matches
cannot supply a proposal. New answers use bounded interpretation of the linked
original request/question. Raw taxonomy suffixes in legacy evidence remain private;
new questions reject taxonomy codes and English prose while preserving exact
receipt names/currency data, rather than stripping text and changing proposal
semantics. Questions and confirmations use Russian category labels.

`Runtime.WorkCorrection` runs as one bounded consumer beside extraction/archive/
output, with a three-minute lease and 100-second operation deadline. It uses
`EffectiveReceipt` and the correction message's original Telegram date, always
checks the interpreter seal including error results, and applies the original
decision revision and patch together. Pending recognition spends no attempts;
terminal unavailable baselines and nonretryable provider/contract failures stay
silent with content-free operator status. Retryable failures use the existing
three-attempt durable budget/backoff; machine or overlay conflicts reread and
reinterpret, never refresh a stale patch token. Exhausted conflicts ask one short
question. `no_correction` stays silent. A confirmed sent clarification creates the
durable question slot described above; simply processing an answer never extends
it. Proposals wait for confirmation and conflicts fence both apply and persistence.

`Runtime.DeliverCorrections` consumes durable outcomes in event order and commits
`MarkCorrectionOutputAttempted` before any sender preflight/network operation.
Confirmed successful sends save the actual `OutputOutcome.MessageID` atomically
as `CorrectionSummaryReference`/`ClarificationReference`; ordinary summary
`RecordOutcome` now also receives `SummaryReference`. Reactions and failed,
ambiguous or interrupted text cannot manufacture mappings or blind retries.
Guidance has no source mapping. Revocation is checked at intake, before inference,
before output and again by the existing Sender's current `getChat`/gate checks.

Confirmation uses `notifications.EffectiveReceiptText(Store.EffectiveReceipt(...),
eventID)`: current effective headers, items/category, shared currency/spend
projections, plus bounded acknowledgement of changed/cleared fields and item
edits even when the short summary omits their values. It never claims exhaustive
recognition. After a crash with several completed corrections, pending confirmations
show the latest effective state; their event/revision identities remain distinct.
Original summary actions/results/payloads, raw machine APIs and `output-pdf-v1`
identities stay immutable and never include overlays, so edits do not enqueue
historical resends or re-extraction. Current/future receipt, month and replay
consumers must use `EffectiveReceipt`; `ReceiptResult`/`ActiveReceiptResult` remain
machine evidence. Explicit overrides/clears survive later machine activation.

Offline tests exercise real SQLite intake/apply/output and the sealed Haiku
client with synthetic official Telegram/Anthropic response shapes; they do not
claim live-model accuracy or deployment acceptance. Same-bead deployment remains
after parent-reviewed merge: publish the exact full merged source SHA through
the existing [image workflow](image-publication.md), then the established
[deployment runbook](deployment.md) for the existing stack, preserving its volume,
single poller, configuration and data. Migrations006/007 are additive; follow the
existing coherent SQLite backup/rollback process without downgrading the database.
Use the immutable verified image digest, then verify one genuine allowed-human
correction against an existing receipt through this route/interpreter/overlay and
its actual updated reply. Code merge alone does not establish this acceptance.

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
After a capture pass settles, oversize and exhausted fetch failures get one
durable not-saved text intent with no invented result or work job. Recovery
suppresses stale failure notices at both candidate enumeration and the atomic
send gate. Storage/integrity failure stops ingestion rather than acknowledging a failed save. If the allowlist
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
`jobs` composes extraction, archive and output with the storage-owned work ledger.
Ingestion owns no extraction queue, album sealing/generation graph or result
activation. Runtime creates no second work schema or migration.

Header-only, items-only and useful partial results can produce a reply; nullable
headers remain nullable evidence and amounts/quantities are never invented.
For useful accepted results, `currency.Resolve` derives the application currency:
an accepted uppercase three-letter code wins (including non-EUR); absent or
invalid currency defaults to EUR with `defaulted` provenance. `ReceiptSummary`
exposes `effective_currency` (code and extracted/defaulted provenance) on write
and historical reads, without changing `Headers.Currency`, stored currency,
raw evidence/hashes, prompt/result versions or migrations. Non-useful summaries
have no effective currency. Future month/replay consumers must reuse this policy;
the fallback is not extraction accuracy, usefulness evidence or FX conversion.
The model still reports visible currency or NULL. Russian exact-total replies
show `EUR (по умолчанию)` for fallback; items/merchant-only replies invent no
amount. Previously attempted unknown-currency replies retain their immutable
ledger suppression even though the new text has a different content identity.
No historical correction, provider rerun or automatic text resend is performed.

`Headers.Total` and `receipt_results.total` remain exact signed extraction
evidence. For useful results, shared `spend.Resolve` derives `effective_spend` on
`ReceiptSummary` at completion and on every read/reopen: `amount` is the exact
expense magnitude and `sign_normalized` records removal of a leading minus.
For example, `-33.8500` becomes `33.8500`, and `-0.00` becomes `0.00` with the
flag true; positive values retain their precision with the flag false. Missing
or rejected totals stay absent. The accepted decimal grammar and limits stay
unchanged (no plus sign), and no floating point or item arithmetic is involved.
Item quantities, prices, line totals and discounts retain their original signs.
Raw request/response, result JSON/hashes, originals, sender metadata, historical
attempts and extraction versions remain unchanged; no migration is needed.

The real jobs/snapshot Russian reply path uses this same expense magnitude and
the existing effective currency/default marker. `.8` month and `.10` replay
consumers must use the shared `effective_spend` and `effective_currency`
projections, retaining both normalization and currency provenance alongside
the signed extracted headers. Neither derived field grants usefulness or a
successful reaction. This is the current expense-only product interpretation,
not transaction direction evidence: bank direction, credits and refund accounting
are unsupported. Future refund support must explicitly classify transactions
before expense aggregation; it must not assume every magnitude is a purchase.
Previously attempted signed replies in both pre-EUR and EUR/defaulted formats
(also extracted currencies and albums) remain suppressed with unchanged attempt
budgets/evidence. Never-attempted pending replies may send current wording once.

The useful-result reply says first whether purchases were read, because the
480-rune cut drops the end. With accepted named rows it starts `Прочитано
позиций: N.` plus up to three example names in receipt order (merchant
free-text sanitizer, 30 runes each; names without letters are skipped), then
`Возможно, видны не все позиции.` when the stored result quarantined rows or the
model did not report complete, then per-category counts (`Категории: продукты 9,
другое 1.`; other/unknown is `другое`; count descending, then taxonomy order,
never map order: the text is the notification identity), then amount, merchant
and date. When no name can be shown (none, or only digits/punctuation) it starts `Названия покупок прочитать не удалось.`
and ends asking for a clearer photo (PDF: a photo). Counts describe accepted
rows read, never completeness; no line-total arithmetic is done. The previous
count/majority-category wording is a frozen historical format: photo receipts
already attempted in it (sent or unconfirmed) get no new reply, and PDFs keep
their text-independent `output-pdf-v1` outcome. A valid
completed empty result asks for a photo. Provider/quota/refusal/truncation
failures stay operator-only and never blame the original. The one exception is
a credential park (below): it gets one fixed notice that the receipt is saved
and the bot owner must check settings, never a reason or detail. Unsupported
image/size/dimension limits get truthful saved-but-unsupported replies without
discarding originals. No renderer, preprocessing, tiling or alternate provider runs.
The dedicated group has no non-receipt classifier or silent discard.

Stash is the credential source. Deployment will inject values through Portainer
Stack Environment into process environment, as approved; Portainer/Docker persist
that deployment configuration. Do not write secret files, repository values or
`.env` files. Do not log credentials, credential-bearing Telegram URLs, receipt
content or raw model outputs; use synthetic fixtures in git/CI. Check numeric
group authorization before ingress work and every outgoing action. Receipt
content goes only to Anthropic inference, required Telegram transport and private
R2 original archival. Submitter/profile/forward metadata stays in local SQLite.

The extraction pipeline is `haiku-receipt-v1.original-as-is-v1.categories-v1`.
Stored `application/pdf` metadata selects the distinct
`haiku-pdf-receipt-v1.original-pdf-as-is-v1.categories-v1` pipeline, composed from
the exported native-document contract and taxonomy versions. The shared source
policy selects enqueue version, claim eligibility, original input constructor,
terminal classification and exact-job output evidence. It does not infer format
from filenames or parse PDFs. The existing verified bounded original flow feeds
`OriginalPDFReceiptInput`: `Document` contains all original bytes, `Images` is
empty and image Coverage is zero. Document hash/size and
`WholeOriginalIncluded` describe request inclusion, never page understanding.
See [native PDF contract](native-pdf-contract.md) for evidence and bounds.

Authorized saved PDFs, including historical DONE unsupported jobs, receive one
new source/hash/kind/version extraction job through normal durable enqueue.
Historical DONE jobs/results/budgets remain unchanged. Legacy pending/retry PDF
jobs are claimed and parked for version mismatch before inference; parked jobs
stay parked and live running leases are left alone until ordinary expiry/reclaim
and fenced parking. Only the selected native job can produce current output.
Results remain bound to that exact job and the known source/contract; a photo
result attached to a native job is an evidence error, never PDF rejection.
Archive version/key/completion and photo pipeline/jobs/raw/output identities
remain unchanged. A crash during a provider call may consume an ordinary bounded
retry; this is not an exactly-once provider execution guarantee.

Useful PDFs retain their PDF kind and share the bounded tentative Russian
summary, item line, coverage warning, category counts and currency/spend projections.
Empty output gets PDF-specific saved-but-unread guidance. Typed PDF input
guidance requires unsupported + nonretryable Failure + no useful fields + matching
document provenance + PDFRejection. V1 emits only local request-size rejection;
page/context/invalid/encrypted enums are reserved. Fixed local dispatch for those
enums does not detect provider errors. Generic 400/413, auth, configuration,
network, refusal, truncation and programmer/provenance errors stay operator-only
(an auth/config park adds only the fixed credential-park notice).
No derived currency or spend creates usefulness.

The saved-PDF upgrade explicitly permits one new quoted recognition outcome
after a historical deferred notice. `output-pdf-v1` binds source ID, original
hash and PDF pipeline version, independently of formatter wording and result
content. The first immutable intent/result binding and its send budget survive
restart and alternate wording. Old sent/attempted/ambiguous/failed deferred
records remain history; old pending deferred text is not current while native
recognition is pending or done. New attempted/ambiguous/failed text never gains a
second chain or blind resend. This uses the existing unique notification key,
lookup/ensure APIs and pre-network MarkAttempted journal; no migration or state
reset is needed. Photo historical-reply suppression remains unchanged.
For an upgraded PDF with no useful native result, album reaction state retains
the exact legacy unsupported job's acknowledgment identity. This prevents a new
clear/stored-reaction cycle during long pending/provider-error phases or an empty
outcome. This reaction-only identity never selects recognition fields or a reply;
native useful evidence triggers the normal aggregate recomputation.

ck-00h.22 is code/offline integration only. Production PDF-MVP completion remains
outstanding in ck-00h.24, which owns exact-image rollout and saved-real-PDF/R2/
restart evidence. The earlier single synthetic live adapter call proved headers
only: two null-name candidates quarantined, zero accepted rows. Named-row tests
here are synthetic local-path evidence, not proof of live item recognition.

Startup and periodic reconciliation repair source-commit-before-enqueue crashes,
filtering unauthorized sources; actual jobs and output recheck current signed
group authorization. Revoked jobs park. Each operation has a 100-second outer
deadline (R2's whole PUT+GET included), shorter than its three-minute claim lease.
There is one extraction and one archive worker, so an outage/slow call cannot
block the other kind or capture. Bounded backoff allows five automatic attempts;
auth/config/evidence conflicts park with content-free recovery job IDs.

Extraction reserves a claim-bound attempt before inference and persists returned
raw evidence even during cancellation using a five-second cleanup deadline.
After restart, same-job/version terminal evidence completes without another
model call; orphan starts get a new claim-bound key. Failed later attempts never
erase earlier useful results or re-present those results as new extraction.
Archive calls the shared prefix-aware `R2.Key`, commits `PrepareArchive` before
upload, and completes only on a fresh verified source/hash/size/key/time receipt.
PUT success, ETag or timeout never establishes backup; reclaimed work verifies
again. Pending/parked uploads remain visible and all local originals are retained.

Stop the bot before explicit operator recovery. With the same approved process
environment and data volume, run `chekky -recover-job <job-ID>`, then restart
normally. It uses `Store.RecoverJob`, obtains the same exclusive lock, reschedules
one parked job and exits without polling or network calls. Repair authorization,
credentials/configuration or evidence first. This does not reset capture fetch
budgets or reopen attempted text.
If an extraction recovery claim is interrupted before a fresh result is recorded,
lease reclamation preserves the explicit recovery reason so repaired credentials
can be used without another manual command. A persisted result for that claim
consumes this override; its normal retry/park policy and attempt budget apply.

Credentials and configuration reach the process only through the stack
environment, so every normal start (never `-recover-job` mode) re-arms, once and
before the workers run, each extraction job parked for `auth` or `config` whose
source is in the current authorized scope and whose version the worker would
still run (`Runtime.RearmParked`). It is the same `Store.RecoverJob` transition:
attempts, budgets and attempted text are kept. Archive jobs and every other park
reason (evidence, scope revocation, exhausted retries, timeouts) still need
`-recover-job`. A start is the trigger, not evidence the credential was repaired:
an unrelated redeploy grants the same single retry, a still-broken key parks the
job for `auth` again after one call, and at the attempt cap a timeout parks it at
once. Startup prints only a content-free count of re-armed jobs.

Because the operator may be in the same group, a saved photo or PDF whose
selected extraction job (current policy version) is parked for `auth` or
`config` gets one quoted reply: `Чек сохранён, но распознавание сейчас
недоступно. Владельцу бота нужно проверить настройки.` Eligibility is the
job's state and reason, not a result. It is a plain `output-v1` row over its
action alone (source, target and fixed text; no result reference), so it is
independent of attempt, result and album state, and an older image can still
validate a queued row on rollback: there it is merely not current and deferred.
The text is part of that identity, so a future wording must look up the old
one as a historical reply instead of resending. It is never a historical reply
identity and never on the `output-pdf-v1` chain, so the later recognition
reply is its own notification. Retrying jobs, other park reasons and archive
jobs stay quiet; reactions and album state are unchanged. A queued notice is
dropped once the job is no longer parked. Attempted-text suppression applies:
at most one attempt per source, ever, and a failed preflight consumes it.
Known limit: a pass that sees the job briefly re-armed at startup defers a
still-queued notice by the usual 24 hours for obsolete intents, even if the job
parks again at once; the notice is late, never duplicated.

Fatal diagnostics include a fixed loop name and preserve canonical safe
poller/storage causes (including protocol, intent conflict and ledger failure).
Unknown raw errors and wrappers are redacted rather than printed.

Output persists immutable serialized actions before dispatch, then commits
`MarkAttempted` before any `getChat` or send request. TEXT is suppressed once
attempted, including preflight 429/failure and ambiguous delivery. A notice may
be missing after a crash or failed preflight; the runtime accepts this limitation
to avoid spam. Telegram delivery is not exactly once. Idempotent reaction SETs
retry with future due times and fresh attempt tokens. Permanently rejected
actions get at most five automatic attempts, then a long durable defer; transient
retryable failures keep bounded backoff. Sender checks current
group type/available reactions and authorization before each network call.
Unavailable emoji never causes success fallback text.

Scheduler skips use the narrow `Store.DeferNotification` API, which atomically
changes only `next_at` and compares the complete mutable notification snapshot.
It preserves attempts, token, attempted time, state, reason and immutable intent.
Only due unattempted TEXT or due unsent REACTION is eligible; sent/attempted text
never reopens and in-flight reaction windows remain exclusive. Current capture
failure evidence is checked again. Times normalize to UTC microseconds, advance
strictly, and have a 24-hour maximum deferral horizon. A stale CAS is a benign
skip, not permission to overwrite another transition or to send.

Revoked scope rechecks after 30 seconds; obsolete canonical intents after 24 hours
(the API's maximum, avoiding minute-by-minute writes for historical album states);
album quiet time rechecks near its deadline and blocked clears after one second.
Obsolete immutable intents remain stored and can cause one scheduler write per
row per 24 hours; launch adds no terminal state or history pruning.
An aggregate whose clear has an actual rejected outcome, at least five attempts
and the exhausted 100-year retry horizon remains blocked. Its clear is never
invented as sent, and its aggregate rechecks at the same 24-hour bound rather
than writing every second. High-attempt transient failures retain short checks.
These scheduler decisions create no delivery attempt or synthetic outcome.
Each pass handles at most 100 due candidates and moves skipped rows beyond its
current time, letting subsequent passes drain a finite backlog beyond 1,000.
Re-allowlisting can deliver still-unattempted current text, after fresh scope and
state checks. Actual delivery still marks first, and any actual text attempt
remains conservatively suppressed under the policy above.
A backward wall-clock step can make an enumerated snapshot no longer due; it is
left unchanged until its due time instead of stopping the capture/data workers.

Album documents receive independent quoted replies. Aggregate reactions include
all known persisted members, including pending/failed members. Every changed
canonical member/result state persists ordered clears on stored members before
recomputing after two quiet seconds; restart preserves clear dependencies, and
obsolete queued reactions are deferred before network dispatch. Output plans the
historical set once per pass and rechecks only each candidate's current source or
album before dispatch, so a prior send cannot hide a late member. There is no
final-album guarantee. Output never blocks capture, extraction or archival.

Synthetic SQLite/fake-service tests cover recovery, partial/empty/unsupported
mapping, current authorization, independent progress and attempted-text suppression.
They establish neither production storage/R2 readiness nor receipt accuracy.
Replay, analytics, tuning, accuracy gates and automatic local pruning remain deferred.

Portainer packaging artifacts and host-local backup/restore guidance are present
in the [deployment runbook](deployment.md). Actual deployment and restart/R2/restore verification
remain pending under ck-00h.15.
Private R2 protects verified originals; it is not a SQLite backup. No deployment
or live Telegram/Haiku/R2 call is performed by this integration's tests.
