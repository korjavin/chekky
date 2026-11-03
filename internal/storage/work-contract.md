# Launch ledger integration contract (.17 → .7)

Storage owns the following DTOs and methods. There are no imports from archive
or notifications. Runtime maps both adapters' DTOs, formats payloads, rechecks the
current allowlist before every provider/archive/output call, and owns scheduling,
bounded backoff, retry budgets, two-second album debounce and late-member ordering.
No network operation belongs inside a storage transaction.
Storage/.17 owns the schema/lease/job/notification ledger. .7 composes it and has
one parent-approved extension: the next_at-only DeferNotification method, focused
tests and this contract. .7 creates no migration006 or duplicate work schema.

All methods below have receiver `*Store`. `ctx` is `context.Context`; all time
arguments are `time.Time` from the caller's current UTC clock. Times persist at
microsecond resolution. Use positive times and lease/retry intervals of at least
one microsecond. A zero stored due time is returned as Unix epoch, meaning due.

```go
EnsureSourceWork(ctx context.Context, sourceID int64, extractionVersion string) error
ReconcileSavedSources(ctx context.Context, extractionVersion string) error
ClaimDue(ctx context.Context, now, leaseUntil time.Time, kinds []JobKind) (*Claim, error)
Job(ctx context.Context, id int64) (Job, error)
JobReceiptResult(ctx context.Context, jobID int64) (*ReceiptRecord, error)
CompleteExtraction(ctx context.Context, c Claim, attemptID int64, now time.Time) error
PrepareArchive(ctx context.Context, c Claim, key string, now time.Time) error
CompleteArchive(ctx context.Context, c Claim, v VerifiedArchive, now time.Time) error
RetryJob(ctx context.Context, c Claim, r Retry, now time.Time) error
ParkJob(ctx context.Context, c Claim, reason Reason, now time.Time) error
RecoverJob(ctx context.Context, id int64, now time.Time) error
ReclaimExpired(ctx context.Context, now time.Time) (int64, error)
```

`JobKind`: `ExtractionJob`, `ArchiveJob`. `JobState`: `JobPending`, `JobRunning`,
`JobRetry`, `JobParked`, `JobDone`. `Job` fields: `ID, SourceID int64`,
`SourceSHA256 string`, `Kind JobKind`, `Version string`, `State JobState`,
`Attempts int`, `NextAt time.Time`, `Reason Reason`, `ResultAttemptID *int64`,
`ArchiveKey *string`, `ArchiveSize *int64`, `VerifiedAt *time.Time`.
`Claim` fields: `Job Job`, `Token string`, `ClaimedAt, LeaseUntil time.Time`.
`Retry` fields: `Reason Reason`, `NextAt time.Time`.

Ensure is transactional and repeatable only for STORED sources. Reconcile ensures
both jobs for every saved source, including historical metadata-unknown sources;
run after original recovery on startup and ensure after capture. Extraction
versions are opaque orchestration identities (`[A-Za-z0-9._:-]{1,128}`): .7 chooses
a stable pipeline version and is responsible for using its matching extractor.
Archive uses `ArchiveVersion = "original-v1"` independently of extraction version.
No existing source, sender metadata, journal, raw result or active useful result
is modified. A provider/archive failure cannot alter the other job.

ClaimDue atomically claims ONE due pending/retry job of the requested kind(s),
returning `(nil, nil)` when none is due. Each claim increments Attempts and has a
new random token. All claim mutations use the database identity/token and require
`claimed_at <= now < lease_until`; caller-edited DTO evidence is never trusted.
ReclaimExpired atomically moves expired running jobs to retry, clearing tokens.
It returns the affected count. No renewal or scheduler loop is supplied: choose
a bounded operation timeout shorter than the lease. Failed stale completion
does not discard an already persisted .6 result: the next worker calls
JobReceiptResult(jobID), which returns the latest result for exactly that job,
or nil if none exists. Inspect its status before completing, retrying or parking.
Legacy unbound results cannot silently complete new versioned jobs.

CompleteExtraction references an EXISTING .6 receipt_results attempt bound to the
same source, hash and immutable job/version identity. The exported function
`ReceiptAttemptKey(c Claim) (string, error)` returns `work:<jobID>:<claimToken>`;
pass that key to existing .6 BeginReceiptAttempt BEFORE inference. It is stable
within a claim and changes across claims, preserving distinct provider retries.
CompleteExtraction requires that exact job-ID prefix and a 64-digit lowercase
hex token suffix in the persisted attempt key. Results from an earlier claim of
the SAME job can recover after lease expiry, while another version's job ID
cannot complete this job. A caller still selects the matching extractor for the
opaque version; storage does not infer provider configuration from results.
Useful, terminal empty and unsupported complete the job;
empty/unsupported never fabricate an active useful result. Error and non-useful
partial return `ErrWorkNonTerminal`: runtime must retry or park, never blame the
photo for a provider failure. Existing .6 exact money/provenance remains intact.
No new attempt/result is created by this ledger.

Archive integration bridge: the current .14 adapter has NO exported pre-upload
key method. .7 is authorized and required to add a thin exported prefix-aware
R2 key helper (for example `(*R2).Key(source)`), factoring Archive's EXISTING key
formula through that helper without changing .14 key format or behavior. The
integrator must not copy the private formula into runtime or persist the key
only after upload. Call the new adapter helper, then PrepareArchive with that
key BEFORE calling Archive. PrepareArchive refuses a different key on retries.
This is a required .7 API bridge, not adapter implementation owned by .17.
After the adapter verifies remote content, map its explicit successful verification
to `VerifiedArchive{Verified bool, SourceID int64, SHA256 string, Size int64,
Key string, VerifiedAt time.Time}`. CompleteArchive requires Verified=true,
source ID/hash/size equal to the immutable stored source, key equal to the prepared
key, and verification time within the CURRENT claim and no later than now.
Unverified PUT responses, ETags, pending/timeouts and failed hash checks are not
verification receipts. Storage validates the caller assertion and binding; it
does not prove remote contents or mint remote proof. Do not construct Verified=true
until the adapter actually confirms remote content. A reclaimed upload must be
verified again under its new claim. Keys must be relative, nonempty, <=1024 bytes,
without `..`, NUL, CR, LF, backslash, colon or question mark. Local files stay put.

Retry accepts future NextAt and ReasonTimeout/Unavailable/RateLimited/
ProviderFailure/VerificationFailed. Park also accepts ReasonAuth/Config/
ScopeRevoked. Auth/config cannot be scheduled as retry. RecoverJob is explicit
operator-controlled parked → retry, retaining archive key and attempts, with
ReasonOperatorRecovery. Reclaim normally uses ReasonLeaseExpired. An explicit
extraction recovery retains ReasonOperatorRecovery across an expired orphan claim
until that exact claim has a persisted receipt result; a fresh result consumes
the override and normal result/retry/park policy governs, without resetting attempts.
Codes are closed local
constants; arbitrary strings are rejected. Runtime enforces its retry budget and
maps adapter failures to these codes, with no raw error text.
To enumerate pending/retry/parked failures and their recovery IDs, call existing
Sources(ctx), then SourceWork(ctx, source.ID) for each source and inspect Jobs
(State, Reason, NextAt, ID). No raw SQL is required; this includes archive failures.

```go
EnsureNotification(ctx context.Context, in NotificationIntent) (Notification, error)
EnsureCaptureFailureNotification(ctx context.Context, notice CaptureFailureNotice) (Notification, error)
Notification(ctx context.Context, id int64) (Notification, error)
DueNotifications(ctx context.Context, now time.Time, limit int) ([]Notification, error)
DeferNotification(ctx context.Context, expected Notification, now, nextAt time.Time) error
MarkAttempted(ctx context.Context, id int64, now, retryAfter time.Time) (DeliveryAttempt, error)
RecordOutcome(ctx context.Context, a DeliveryAttempt, o DeliveryOutcome, now time.Time) error
SourceWork(ctx context.Context, id int64) (SourceWorkSnapshot, error)
KnownAlbum(ctx context.Context, chatID int64, mediaGroupID string) (AlbumSnapshot, error)
```

`NotificationIntent` fields: `StableKey string`, `SourceID int64`,
`ResultAttemptID *int64`, `ChatID, MessageID int64`, `Kind NotificationKind`,
`Payload []byte`, `CaptureFailure CaptureFailure`. Kind is TextNotification or ReactionNotification; payload is an
opaque private serialized action (1..16384 bytes), with no formatter dependency.
StableKey uses the version syntax above and must identify one immutable intent.
Ensure repeats the same full intent or returns ErrNotificationConflict. Source
must be stored for EnsureNotification, target must equal that source's chat/message, optional result must
belong to that source. For an album, use the target member as SourceID; aggregate
evidence may be carried in the immutable payload with ResultAttemptID omitted.
Do not include raw provider errors or credentials. Runtime owns payload mapping
and stable-key policy; late-member replacement/clear actions need new keys.

The only unstored-source exception is EnsureCaptureFailureNotification. Its
`CaptureFailureNotice` fields are `StableKey string`, `SourceID int64`,
`ChatID, MessageID int64`, `Failure CaptureFailure`, `Payload []byte`.
Failure must be CaptureFailureOversize (`"oversize"`) or
CaptureFailureFetchFailed (`"fetch_failed"`); no saved/success signal, reaction
kind or result reference can be supplied. Payload must be the corresponding .18
not-saved TEXT action, mapped by .7; storage never interprets formatter payloads.
Source must already exist, be pending/save_failed with no stored bytes/hash,
and match the exact target chat/message. Its persisted telegram_inbox outcome
must match Failure; fetch_failed additionally requires FetchAttempts >=
MaxFetchAttempts (currently 3). BeginTelegramFetch's conservative fetch_failed
with attempts 1 or 2 is NOT final failure, even after FinishTelegramCapture.
Use existing TelegramInbox and Source queries after the bounded capture/recovery
pass has settled; do not call the helper concurrently with an in-flight final
fetch or before recovering a staged original. No new capture loop is provided.

Migration005 records an immutable capture_failure discriminator (empty for
ordinary notifications) and constrains failure notices to text without a result.
EnsureNotification rejects a nonempty CaptureFailure; it cannot bypass its stored
source guard. Both helpers share stable-key identity/conflict checks, including
the discriminator, payload and exact target. Repeats do not reset inbox outcomes,
fetch attempts, source state or delivery suppression. Failure eligibility is
checked within ensure's transaction AND atomically in MarkAttempted; a newly
stored source or changed inbox outcome suppresses a stale not-saved notice with
ErrNotificationSuppressed at the send gate (ensure returns ErrWorkEvidence).
DueNotifications excludes failure notices whose evidence no longer qualifies,
so stale failure intents cannot crowd out valid bounded candidates. It remains
candidate enumeration; a candidate never authorizes a
send without successful MarkAttempted and the caller's current allowlist check.
The exception cannot create extraction/archive jobs or results for unstored
sources, manufacture original bytes/hash or signal a successful save. Its text
uses the same attempted/ambiguous restart suppression and outcome API below.

`Notification` fields: `ID int64`, `Intent NotificationIntent`, `State DeliveryState`,
`Attempts int`, `Token string`, `AttemptedAt *time.Time`, `NextAt time.Time`,
`Reason DeliveryReason`. `DeliveryAttempt` fields: `Notification Notification`,
`Token string`. `DeliveryOutcome` fields: `State DeliveryState`,
`Reason DeliveryReason`, `NextAt time.Time`.

DeferNotification is the narrowly authorized .7 scheduler extension. It changes
ONLY next_at in one atomic UPDATE, with a full mutable snapshot CAS: ID, state,
attempts, token (NULL-safe), attempted_at (NULL-safe), next_at and reason. Intent,
payload, all attempts/tokens/timestamps/outcomes and identity remain unchanged.
Current DATABASE eligibility requires due pending unattempted TEXT (attempts=0,
NULL token/attempted_at) or due pending/expired-attempted/failed/ambiguous REACTION.
Sent notifications and already-attempted TEXT are never eligible. A reaction's
exclusive attempt window must expire first. The current capture-failure-evidence
predicate is shared with DueNotifications/MarkAttempted, so recovered failures
cannot be revived. Caller-edited DTO kinds do not grant database eligibility.

Times and snapshot comparisons normalize to UTC microseconds. now and nextAt
must be positive representable instants; expected next_at may be Unix epoch.
nextAt must advance strictly beyond both now and the expected/current next_at,
with a maximum horizon of 24 hours from now. Submicrosecond non-advancement,
overflow and invalid arguments return ErrWorkInvalid. A missing, ineligible or
stale snapshot returns ErrNotificationSuppressed (benign refetch); concurrent
MarkAttempted, RecordOutcome or another deferral must not be overwritten. Driver
errors use ErrLedger; cancellation/deadline errors are preserved as usual.

Runtime defers every scheduler skip (scope/readiness/dependencies/obsolete intent)
beyond that transition's current time, finishes the bounded dispatch window, and
rechecks on later passes. This drains finite backlogs without historical notice
scans, cursor/filter changes or exclusion caches. Deferral neither attempts nor
authorizes delivery, resets budgets nor permanently suppresses pending text.
On later eligibility the current scope/state is checked again before MarkAttempted.

DueNotifications (limit 1..1000) enumerates candidates, granting NO send permission.
MarkAttempted atomically commits before any network send and returns its token.
Send only after success. Text can transition from pending ONCE: attempted, failed,
ambiguous and sent text all remain suppressed across restart and repeated ensure.
This chooses possible missed text over duplicate text after uncertain send/crash;
there is no true exactly-once Telegram promise or text replay/recovery endpoint.
Reactions are idempotent SET operations; attempted/failed/ambiguous reactions can
be attempted again at NextAt. retryAfter is the future attempt window deadline.
A fresh token fences old outcomes after a new attempt. No reaction clear/recompute
policy lives here; .7 must serialize ordered late-album actions.

RecordOutcome accepts DeliverySent + DeliveryReasonSent, DeliveryAmbiguous +
DeliveryReasonTimeout/Unknown, or DeliveryFailed + DeliveryReasonUnavailable/
RateLimited/Denied/Rejected. Failed/ambiguous require future NextAt even for text
(which remains suppressed). Only the current attempted token can record an outcome.
Map send timeouts to ambiguous. Sent is terminal. Error semantics are stable:
ErrWorkInvalid means invalid input, an absent/unstored source requested for work,
or recovering an existing job that is not parked. ErrWorkEvidence means missing
required evidence or an actual source/hash/key/result/target mismatch, never a
driver failure. Job, Notification, SourceWork and RecoverJob return
ErrWorkNotFound for an unknown ID (JobReceiptResult inherits it for unknown jobs,
but returns nil,nil for an existing extraction job with no result). Claim/token
mutations retain ErrStaleClaim for absent, expired, superseded or completed claims;
MarkAttempted retains ErrNotificationSuppressed for an ineligible send attempt.
ErrWorkNonTerminal and ErrNotificationConflict keep the meanings above.
Other database/driver failures return only ErrLedger. All ledger APIs preserve
context.Canceled / context.DeadlineExceeded (including driver interrupts when the
context has ended), so .7 stops shutdown work rather than parking it as bad
evidence/configuration. Cancellation is not an instruction to reset retry state.
Errors expose no raw SQL, driver messages or private values; use errors.Is with
these sentinels and the standard context errors.
Never log returned private source/intent/payload/key data.

`SourceWorkSnapshot` fields: `Source contracts.Source`, `Jobs []Job`,
`LatestResultAttemptID *int64`, `LatestResultStatus string`,
`UsefulResultAttemptID *int64`. `AlbumSnapshot` fields: `ChatID int64`,
`MediaGroupID string`, `Members []SourceWorkSnapshot`. Each query reads one
consistent transaction. KnownAlbum is scoped by chat AND album ID, ordered by
message/attachment, includes pending sources, and makes no completeness claim.
Use existing ReceiptResult/ActiveReceiptResult to load the private evidence by ID;
map it to .18 snapshots without exposing sender metadata to inference/output.

Migration005 adds only work_jobs and work_notifications, constraints, indexes and
identity-preservation triggers. Existing embed discovers it; no registry change.
005 remains unreleased: upgrade tests start from001–004, not an earlier005 checksum.
It upgrades contiguous checksummed001–004 on the existing Store/database path;
no second DB, automatic enqueue, source backfill or pruning. Runtime initiates
reconcile and explicit recovery after checking scope and configuration.
