-- Private correction intent and user overlays; no machine evidence is changed.
CREATE TABLE correction_slot_sources (
 source_id INTEGER PRIMARY KEY REFERENCES sources(id),
 author_id INTEGER NOT NULL CHECK(author_id > 0)
) STRICT;
CREATE TABLE correction_slots (
 chat_id INTEGER NOT NULL CHECK(chat_id < 0),
 author_id INTEGER NOT NULL CHECK(author_id > 0),
 source_id INTEGER NOT NULL REFERENCES sources(id),
 ambiguous INTEGER NOT NULL CHECK(ambiguous IN (0,1)),
 PRIMARY KEY(chat_id,author_id)
) STRICT;

-- Dedup also covers non-text authored messages that consume without an event.
CREATE TABLE correction_consumed_messages (
 chat_id INTEGER NOT NULL,
 message_id INTEGER NOT NULL,
 update_id INTEGER NOT NULL UNIQUE,
 author_id INTEGER NOT NULL,
 message_date INTEGER NOT NULL,
 PRIMARY KEY(chat_id,message_id)
) STRICT;

CREATE TABLE bot_message_references (
 chat_id INTEGER NOT NULL CHECK(chat_id < 0),
 message_id INTEGER NOT NULL CHECK(message_id > 0),
 source_id INTEGER NOT NULL REFERENCES sources(id),
 kind TEXT NOT NULL CHECK(kind IN ('summary','correction_summary','clarification')),
 PRIMARY KEY(chat_id,message_id)
) STRICT;
CREATE TRIGGER bot_reference_binding BEFORE INSERT ON bot_message_references
WHEN NOT EXISTS(SELECT 1 FROM sources WHERE id=NEW.source_id AND chat_id=NEW.chat_id)
BEGIN SELECT RAISE(ABORT,'reference source/chat mismatch'); END;
CREATE TRIGGER bot_reference_no_update BEFORE UPDATE ON bot_message_references
BEGIN SELECT RAISE(ABORT,'immutable bot reference'); END;
CREATE TRIGGER bot_reference_no_delete BEFORE DELETE ON bot_message_references
BEGIN SELECT RAISE(ABORT,'preserve bot reference'); END;

CREATE TABLE correction_events (
 id INTEGER PRIMARY KEY,
 chat_id INTEGER NOT NULL CHECK(chat_id < 0),
 message_id INTEGER NOT NULL CHECK(message_id > 0),
 update_id INTEGER NOT NULL,
 author_id INTEGER NOT NULL CHECK(author_id > 0),
 message_date INTEGER NOT NULL,
 text TEXT NOT NULL CHECK(length(CAST(text AS BLOB)) BETWEEN 1 AND 16384),
 reply_chat_id INTEGER,
 reply_message_id INTEGER,
 source_id INTEGER REFERENCES sources(id),
 resolution TEXT NOT NULL CHECK(resolution IN ('reply','next','unresolved','ambiguous','expired','invalid_reply')),
 state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','running','done')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 3),
 token TEXT UNIQUE,
 lease_until INTEGER,
 next_at INTEGER NOT NULL DEFAULT 0,
 reason TEXT NOT NULL DEFAULT '' CHECK(reason IN ('','timeout','unavailable','rate_limited','provider_failure','auth','config','lease_expired')),
 UNIQUE(chat_id,message_id),
 UNIQUE(update_id),
 CHECK((reply_chat_id IS NULL AND reply_message_id IS NULL) OR (reply_chat_id IS NOT NULL AND reply_message_id IS NOT NULL AND reply_chat_id < 0 AND reply_message_id > 0)),
 CHECK((state='running' AND token IS NOT NULL AND lease_until IS NOT NULL) OR (state!='running' AND token IS NULL AND lease_until IS NULL)),
 CHECK((source_id IS NOT NULL AND resolution IN ('reply','next')) OR (source_id IS NULL AND resolution NOT IN ('reply','next')))
) STRICT;
CREATE INDEX correction_pending ON correction_events(state,next_at,id);
CREATE TRIGGER correction_event_binding BEFORE INSERT ON correction_events
WHEN NEW.source_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM sources WHERE id=NEW.source_id AND chat_id=NEW.chat_id)
BEGIN SELECT RAISE(ABORT,'correction source/chat mismatch'); END;
CREATE TRIGGER correction_event_identity BEFORE UPDATE OF id,chat_id,message_id,update_id,author_id,message_date,text,reply_chat_id,reply_message_id,source_id,resolution ON correction_events
BEGIN SELECT RAISE(ABORT,'immutable correction intent'); END;
CREATE TRIGGER correction_event_no_delete BEFORE DELETE ON correction_events
BEGIN SELECT RAISE(ABORT,'preserve correction intent'); END;

CREATE TABLE correction_revisions (
 source_id INTEGER NOT NULL REFERENCES sources(id),
 revision INTEGER NOT NULL CHECK(revision > 0),
 event_id INTEGER NOT NULL UNIQUE REFERENCES correction_events(id),
 machine_attempt_id INTEGER NOT NULL,
 machine_result_sha256 TEXT NOT NULL,
 patch_json BLOB NOT NULL,
 overlay_json BLOB NOT NULL,
 version TEXT NOT NULL CHECK(length(version) BETWEEN 1 AND 128),
 raw_interpretation BLOB CHECK(raw_interpretation IS NULL OR length(raw_interpretation)<=65536),
 PRIMARY KEY(source_id,revision),
 FOREIGN KEY(machine_attempt_id,source_id) REFERENCES receipt_results(attempt_id,source_id)
) STRICT;
CREATE TRIGGER correction_revision_binding BEFORE INSERT ON correction_revisions
WHEN NOT EXISTS(SELECT 1 FROM correction_events WHERE id=NEW.event_id AND source_id=NEW.source_id)
 OR NOT EXISTS(SELECT 1 FROM receipt_results WHERE attempt_id=NEW.machine_attempt_id AND result_sha256=NEW.machine_result_sha256)
BEGIN SELECT RAISE(ABORT,'correction revision binding'); END;
CREATE TRIGGER correction_revision_no_update BEFORE UPDATE ON correction_revisions
BEGIN SELECT RAISE(ABORT,'append-only correction revision'); END;
CREATE TRIGGER correction_revision_no_delete BEFORE DELETE ON correction_revisions
BEGIN SELECT RAISE(ABORT,'preserve correction revision'); END;

-- Event/revision identity owns one output intent, independent of its wording.
-- The output gate has the same conservative attempted-text semantics as work_notifications.
CREATE TABLE correction_outcomes (
 event_id INTEGER PRIMARY KEY REFERENCES correction_events(id),
 revision INTEGER,
 kind TEXT NOT NULL CHECK(kind IN ('confirmation','clarification','no_correction','unresolved','failed')),
 question TEXT CHECK(question IS NULL OR length(CAST(question AS BLOB)) BETWEEN 1 AND 2048),
 version TEXT NOT NULL CHECK(length(version) BETWEEN 1 AND 128),
 raw_interpretation BLOB CHECK(raw_interpretation IS NULL OR length(raw_interpretation)<=65536),
 delivery_state TEXT NOT NULL DEFAULT 'pending' CHECK(delivery_state IN ('pending','attempted','sent','failed','ambiguous')),
 delivery_token TEXT UNIQUE,
 attempted_at INTEGER,
 delivery_reason TEXT NOT NULL DEFAULT '' CHECK(delivery_reason IN ('','sent','timeout','unavailable','rate_limited','denied','rejected','unknown')),
 CHECK((kind='confirmation' AND revision > 0) OR (kind!='confirmation' AND revision IS NULL)),
 CHECK((kind='clarification' AND question IS NOT NULL) OR (kind!='clarification' AND question IS NULL)),
 CHECK((delivery_state='pending' AND delivery_token IS NULL AND attempted_at IS NULL) OR (delivery_state!='pending' AND delivery_token IS NOT NULL AND attempted_at IS NOT NULL))
) STRICT;
CREATE TRIGGER correction_outcome_identity BEFORE UPDATE OF event_id,revision,kind,question,version,raw_interpretation ON correction_outcomes
BEGIN SELECT RAISE(ABORT,'immutable correction outcome'); END;
CREATE TRIGGER correction_outcome_no_delete BEFORE DELETE ON correction_outcomes
BEGIN SELECT RAISE(ABORT,'preserve correction outcome'); END;

-- SQLite REPLACE can bypass ordinary update/delete triggers.
CREATE TRIGGER bot_reference_no_replace BEFORE INSERT ON bot_message_references
WHEN EXISTS(SELECT 1 FROM bot_message_references WHERE chat_id=NEW.chat_id AND message_id=NEW.message_id)
BEGIN SELECT RAISE(ABORT,'preserve bot reference identity'); END;
CREATE TRIGGER correction_event_no_replace BEFORE INSERT ON correction_events
WHEN EXISTS(SELECT 1 FROM correction_events WHERE id=NEW.id OR (chat_id=NEW.chat_id AND message_id=NEW.message_id) OR update_id=NEW.update_id)
BEGIN SELECT RAISE(ABORT,'preserve correction event identity'); END;
CREATE TRIGGER correction_revision_no_replace BEFORE INSERT ON correction_revisions
WHEN EXISTS(SELECT 1 FROM correction_revisions WHERE (source_id=NEW.source_id AND revision=NEW.revision) OR event_id=NEW.event_id)
BEGIN SELECT RAISE(ABORT,'preserve correction revision identity'); END;
CREATE TRIGGER correction_outcome_no_replace BEFORE INSERT ON correction_outcomes
WHEN EXISTS(SELECT 1 FROM correction_outcomes WHERE event_id=NEW.event_id)
BEGIN SELECT RAISE(ABORT,'preserve correction outcome identity'); END;
CREATE TRIGGER correction_confirmation_binding BEFORE INSERT ON correction_outcomes
WHEN NEW.kind='confirmation' AND NOT EXISTS(SELECT 1 FROM correction_revisions WHERE event_id=NEW.event_id AND revision=NEW.revision)
BEGIN SELECT RAISE(ABORT,'confirmation requires applied revision'); END;
