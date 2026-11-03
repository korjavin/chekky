-- Additive launch ledger. Originals, sender metadata and result evidence stay intact.
-- All times are UTC Unix microseconds; no migration-time enqueue or backfill.
CREATE TABLE work_jobs (
 id INTEGER PRIMARY KEY,
 source_id INTEGER NOT NULL REFERENCES sources(id),
 source_sha256 TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('extraction','archive')),
 version TEXT NOT NULL CHECK(length(version) BETWEEN 1 AND 128),
 state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','running','retry','parked','done')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
 next_at INTEGER NOT NULL DEFAULT 0,
 reason TEXT NOT NULL DEFAULT '' CHECK(reason IN ('','timeout','unavailable','rate_limited','provider_failure','verification_failed','auth','config','scope_revoked','lease_expired','operator_recovery')),
 token TEXT UNIQUE,
 claimed_at INTEGER,
 lease_until INTEGER,
 result_attempt_id INTEGER,
 archive_key TEXT,
 archive_size INTEGER,
 verified_at INTEGER,
 UNIQUE(source_id,source_sha256,kind,version),
 FOREIGN KEY(result_attempt_id,source_id) REFERENCES receipt_results(attempt_id,source_id),
 CHECK((state = 'running' AND token IS NOT NULL AND claimed_at IS NOT NULL AND lease_until > claimed_at) OR
       (state != 'running' AND token IS NULL AND claimed_at IS NULL AND lease_until IS NULL)),
 CHECK((kind = 'archive' AND version = 'original-v1' AND result_attempt_id IS NULL) OR
       (kind = 'extraction' AND archive_key IS NULL AND archive_size IS NULL AND verified_at IS NULL)),
 CHECK(state != 'done' OR (kind = 'extraction' AND result_attempt_id IS NOT NULL) OR
       (kind = 'archive' AND length(archive_key) > 0 AND archive_size > 0 AND verified_at IS NOT NULL))
) STRICT;
CREATE INDEX work_due ON work_jobs(state,next_at,id);
CREATE TRIGGER work_source BEFORE INSERT ON work_jobs
WHEN NOT EXISTS(SELECT 1 FROM sources WHERE id=NEW.source_id AND status='stored' AND sha256=NEW.source_sha256)
BEGIN SELECT RAISE(ABORT,'work requires stored source'); END;
CREATE TRIGGER work_identity BEFORE UPDATE ON work_jobs
WHEN NEW.id != OLD.id OR NEW.source_id != OLD.source_id OR NEW.source_sha256 != OLD.source_sha256
 OR NEW.kind != OLD.kind OR NEW.version != OLD.version OR OLD.state='done'
 OR (OLD.archive_key IS NOT NULL AND NEW.archive_key IS NOT OLD.archive_key)
BEGIN SELECT RAISE(ABORT,'immutable work identity or completion'); END;
CREATE TRIGGER work_no_delete BEFORE DELETE ON work_jobs
BEGIN SELECT RAISE(ABORT,'preserve work'); END;
CREATE TRIGGER work_no_replace BEFORE INSERT ON work_jobs
WHEN EXISTS(SELECT 1 FROM work_jobs WHERE id=NEW.id OR
 (source_id=NEW.source_id AND source_sha256=NEW.source_sha256 AND kind=NEW.kind AND version=NEW.version))
BEGIN SELECT RAISE(ABORT,'preserve work identity'); END;

CREATE TABLE work_notifications (
 id INTEGER PRIMARY KEY,
 stable_key TEXT NOT NULL UNIQUE CHECK(length(stable_key) BETWEEN 1 AND 128),
 source_id INTEGER NOT NULL REFERENCES sources(id),
 result_attempt_id INTEGER,
 chat_id INTEGER NOT NULL CHECK(chat_id < 0),
 message_id INTEGER NOT NULL CHECK(message_id > 0),
 kind TEXT NOT NULL CHECK(kind IN ('text','reaction')),
 payload BLOB NOT NULL CHECK(length(payload) BETWEEN 1 AND 16384),
 capture_failure TEXT NOT NULL DEFAULT '' CHECK(capture_failure IN ('','oversize','fetch_failed')),
 state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','attempted','sent','failed','ambiguous')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
 token TEXT UNIQUE,
 attempted_at INTEGER,
 next_at INTEGER NOT NULL DEFAULT 0,
 reason TEXT NOT NULL DEFAULT '' CHECK(reason IN ('','sent','timeout','unavailable','rate_limited','denied','rejected','unknown')),
 FOREIGN KEY(result_attempt_id,source_id) REFERENCES receipt_results(attempt_id,source_id),
 CHECK(capture_failure='' OR (kind='text' AND result_attempt_id IS NULL)),
 CHECK((state='pending' AND token IS NULL AND attempted_at IS NULL) OR
       (state!='pending' AND token IS NOT NULL AND attempted_at IS NOT NULL))
) STRICT;
CREATE INDEX work_notifications_due ON work_notifications(state,next_at,id);
CREATE TRIGGER notification_identity BEFORE UPDATE OF id,stable_key,source_id,result_attempt_id,chat_id,message_id,kind,payload,capture_failure ON work_notifications
BEGIN SELECT RAISE(ABORT,'immutable notification intent'); END;
CREATE TRIGGER notification_no_delete BEFORE DELETE ON work_notifications
BEGIN SELECT RAISE(ABORT,'preserve notification intent'); END;
CREATE TRIGGER notification_no_replace BEFORE INSERT ON work_notifications
WHEN EXISTS(SELECT 1 FROM work_notifications WHERE id=NEW.id OR stable_key=NEW.stable_key)
BEGIN SELECT RAISE(ABORT,'preserve notification identity'); END;
