-- All *_at and *_until values are UTC Unix microseconds. Content bytes live on
-- disk; original hashes/paths are immutable. JSON/raw provider responses stay here.
CREATE TABLE sources (
    id INTEGER PRIMARY KEY,
    chat_id INTEGER NOT NULL CHECK(chat_id < 0),
    message_id INTEGER NOT NULL CHECK(message_id > 0),
    attachment_index INTEGER NOT NULL CHECK(attachment_index >= 0),
    update_id INTEGER NOT NULL,
    media_group_id TEXT,
    file_id TEXT NOT NULL CHECK(length(file_id) > 0),
    file_unique_id TEXT NOT NULL CHECK(length(file_unique_id) > 0),
    kind TEXT NOT NULL CHECK(kind IN ('photo', 'document')),
    mime_type TEXT,
    sha256 TEXT NOT NULL CHECK(length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    blob_path TEXT NOT NULL CHECK(length(blob_path) > 0 AND substr(blob_path, 1, 1) != '/' AND instr(blob_path, '..') = 0 AND instr(blob_path, ':') = 0),
    byte_size INTEGER NOT NULL CHECK(byte_size > 0),
    received_at INTEGER NOT NULL,
    UNIQUE(chat_id, message_id, attachment_index)
) STRICT;
CREATE INDEX sources_received ON sources(received_at);
CREATE INDEX sources_album ON sources(chat_id, media_group_id);
CREATE TRIGGER sources_no_update BEFORE UPDATE ON sources BEGIN SELECT RAISE(ABORT, 'immutable source'); END;
CREATE TRIGGER sources_no_delete BEFORE DELETE ON sources BEGIN SELECT RAISE(ABORT, 'immutable source'); END;

CREATE TABLE documents (
    id INTEGER PRIMARY KEY,
    received_at INTEGER NOT NULL
) STRICT;
CREATE INDEX documents_received ON documents(received_at);
CREATE TABLE document_sources (
    document_id INTEGER NOT NULL REFERENCES documents(id),
    source_id INTEGER NOT NULL REFERENCES sources(id),
    ordinal INTEGER NOT NULL CHECK(ordinal >= 0),
    page_start INTEGER NOT NULL CHECK(page_start > 0),
    page_end INTEGER NOT NULL CHECK(page_end >= page_start),
    PRIMARY KEY(document_id, source_id, page_start),
    UNIQUE(document_id, ordinal)
) STRICT;

CREATE TABLE derivatives (
    id INTEGER PRIMARY KEY,
    source_id INTEGER NOT NULL REFERENCES sources(id),
    kind TEXT NOT NULL CHECK(kind IN ('pdf_page', 'image')),
    version TEXT NOT NULL CHECK(length(version) > 0),
    page_number INTEGER NOT NULL CHECK(page_number > 0),
    sha256 TEXT NOT NULL CHECK(length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    blob_path TEXT NOT NULL CHECK(length(blob_path) > 0 AND substr(blob_path, 1, 1) != '/' AND instr(blob_path, '..') = 0 AND instr(blob_path, ':') = 0),
    created_at INTEGER NOT NULL,
    UNIQUE(id, source_id),
    UNIQUE(source_id, kind, version, page_number)
) STRICT;
CREATE TRIGGER derivatives_no_update BEFORE UPDATE ON derivatives BEGIN SELECT RAISE(ABORT, 'immutable derivative'); END;
CREATE TRIGGER derivatives_no_delete BEFORE DELETE ON derivatives BEGIN SELECT RAISE(ABORT, 'immutable derivative'); END;

CREATE TABLE extraction_attempts (
    id INTEGER PRIMARY KEY,
    document_id INTEGER NOT NULL REFERENCES documents(id),
    previous_attempt_id INTEGER,
    status TEXT NOT NULL CHECK(status IN ('success', 'failed', 'not_receipt')),
    provider TEXT NOT NULL CHECK(length(provider) > 0),
    model TEXT NOT NULL CHECK(length(model) > 0),
    prompt_version TEXT NOT NULL CHECK(length(prompt_version) > 0),
    schema_version TEXT NOT NULL CHECK(length(schema_version) > 0),
    taxonomy_version TEXT NOT NULL CHECK(length(taxonomy_version) > 0),
    created_at INTEGER NOT NULL,
    raw_response BLOB,
    structured_json TEXT CHECK(structured_json IS NULL OR json_valid(structured_json)),
    error_code TEXT,
    merchant TEXT,
    document_date TEXT CHECK(document_date IS NULL OR (length(document_date) = 10 AND document_date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]')),
    total TEXT,
    currency TEXT CHECK(currency IS NULL OR (length(currency) = 3 AND currency NOT GLOB '*[^A-Z]*')),
    UNIQUE(id, document_id),
    FOREIGN KEY(previous_attempt_id, document_id) REFERENCES extraction_attempts(id, document_id),
    CHECK(previous_attempt_id IS NULL OR previous_attempt_id < id),
    CHECK(status != 'success' OR structured_json IS NOT NULL),
    CHECK(status = 'success' OR (merchant IS NULL AND document_date IS NULL AND total IS NULL AND currency IS NULL AND structured_json IS NULL))
) STRICT;
CREATE INDEX attempts_document ON extraction_attempts(document_id, id);
CREATE TRIGGER attempts_no_update BEFORE UPDATE ON extraction_attempts BEGIN SELECT RAISE(ABORT, 'append-only attempt'); END;
CREATE TRIGGER attempts_no_delete BEFORE DELETE ON extraction_attempts BEGIN SELECT RAISE(ABORT, 'append-only attempt'); END;

-- Snapshot the exact original/derivative inputs used for this revision, so later
-- document mapping changes cannot rewrite historical provenance.
CREATE TABLE attempt_sources (
    attempt_id INTEGER NOT NULL REFERENCES extraction_attempts(id),
    ordinal INTEGER NOT NULL CHECK(ordinal >= 0),
    source_id INTEGER NOT NULL REFERENCES sources(id),
    derivative_id INTEGER,
    page_start INTEGER NOT NULL CHECK(page_start > 0),
    page_end INTEGER NOT NULL CHECK(page_end >= page_start),
    PRIMARY KEY(attempt_id, ordinal),
    FOREIGN KEY(derivative_id, source_id) REFERENCES derivatives(id, source_id)
) STRICT;
CREATE TRIGGER attempt_sources_mapped BEFORE INSERT ON attempt_sources
WHEN NOT EXISTS (
    SELECT 1 FROM document_sources ds JOIN extraction_attempts a ON a.document_id = ds.document_id
    WHERE a.id = NEW.attempt_id AND ds.source_id = NEW.source_id
      AND ds.page_start <= NEW.page_start AND ds.page_end >= NEW.page_end
)
BEGIN SELECT RAISE(ABORT, 'source is not mapped to attempt document/pages'); END;
CREATE TRIGGER attempt_sources_derivative_page BEFORE INSERT ON attempt_sources
WHEN NEW.derivative_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM derivatives WHERE id = NEW.derivative_id AND source_id = NEW.source_id
      AND page_number BETWEEN NEW.page_start AND NEW.page_end
)
BEGIN SELECT RAISE(ABORT, 'derivative does not match source/pages'); END;
CREATE TRIGGER attempt_sources_no_update BEFORE UPDATE ON attempt_sources BEGIN SELECT RAISE(ABORT, 'append-only provenance'); END;
CREATE TRIGGER attempt_sources_no_delete BEFORE DELETE ON attempt_sources BEGIN SELECT RAISE(ABORT, 'append-only provenance'); END;

CREATE TABLE line_items (
    attempt_id INTEGER NOT NULL REFERENCES extraction_attempts(id),
    ordinal INTEGER NOT NULL CHECK(ordinal >= 0),
    name TEXT,
    quantity TEXT,
    unit_price TEXT,
    total TEXT,
    category_id TEXT NOT NULL CHECK(category_id IN ('groceries', 'household', 'personal_care', 'health', 'dining', 'transport', 'car', 'housing_utilities', 'clothing', 'electronics', 'subscriptions', 'leisure', 'travel', 'education', 'other')),
    PRIMARY KEY(attempt_id, ordinal)
) STRICT;
CREATE TRIGGER items_success_only BEFORE INSERT ON line_items
WHEN (SELECT status FROM extraction_attempts WHERE id = NEW.attempt_id) != 'success'
BEGIN SELECT RAISE(ABORT, 'items require success'); END;
CREATE TRIGGER items_no_update BEFORE UPDATE ON line_items BEGIN SELECT RAISE(ABORT, 'append-only item'); END;
CREATE TRIGGER items_no_delete BEFORE DELETE ON line_items BEGIN SELECT RAISE(ABORT, 'append-only item'); END;

-- Sealing is the final insert in CommitAttempt, before activating a success.
-- Prevent later INSERTs from silently changing a completed result's items/input.
CREATE TABLE sealed_attempts (
    attempt_id INTEGER PRIMARY KEY REFERENCES extraction_attempts(id)
) STRICT;
CREATE TRIGGER seals_no_update BEFORE UPDATE ON sealed_attempts BEGIN SELECT RAISE(ABORT, 'immutable seal'); END;
CREATE TRIGGER seals_no_delete BEFORE DELETE ON sealed_attempts BEGIN SELECT RAISE(ABORT, 'immutable seal'); END;
CREATE TRIGGER items_no_append_after_seal BEFORE INSERT ON line_items
WHEN EXISTS(SELECT 1 FROM sealed_attempts WHERE attempt_id = NEW.attempt_id)
BEGIN SELECT RAISE(ABORT, 'sealed attempt'); END;
CREATE TRIGGER inputs_no_append_after_seal BEFORE INSERT ON attempt_sources
WHEN EXISTS(SELECT 1 FROM sealed_attempts WHERE attempt_id = NEW.attempt_id)
BEGIN SELECT RAISE(ABORT, 'sealed attempt'); END;

CREATE TABLE active_results (
    document_id INTEGER PRIMARY KEY REFERENCES documents(id),
    attempt_id INTEGER NOT NULL UNIQUE REFERENCES sealed_attempts(attempt_id),
    FOREIGN KEY(attempt_id, document_id) REFERENCES extraction_attempts(id, document_id)
) STRICT;
CREATE TRIGGER active_success_insert BEFORE INSERT ON active_results
WHEN (SELECT status FROM extraction_attempts WHERE id = NEW.attempt_id) != 'success'
BEGIN SELECT RAISE(ABORT, 'active result requires success'); END;
CREATE TRIGGER active_success_update BEFORE UPDATE ON active_results
WHEN (SELECT status FROM extraction_attempts WHERE id = NEW.attempt_id) != 'success'
BEGIN SELECT RAISE(ABORT, 'active result requires success'); END;

CREATE TABLE telegram_cursor (
    singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
    next_offset INTEGER NOT NULL CHECK(next_offset >= 0)
) STRICT;
INSERT INTO telegram_cursor VALUES(1, 0);
CREATE TABLE inbox (
    update_id INTEGER PRIMARY KEY,
    chat_id INTEGER NOT NULL CHECK(chat_id < 0),
    message_id INTEGER,
    payload_json TEXT NOT NULL CHECK(json_valid(payload_json)),
    received_at INTEGER NOT NULL,
    state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued', 'done'))
) STRICT;
CREATE INDEX inbox_pending ON inbox(state, update_id);

CREATE TABLE reprocess_batches (
    id INTEGER PRIMARY KEY,
    from_received_at INTEGER NOT NULL,
    until_received_at INTEGER NOT NULL CHECK(until_received_at > from_received_at),
    timezone TEXT NOT NULL CHECK(timezone = 'Europe/Berlin'),
    created_at INTEGER NOT NULL,
    state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued', 'running', 'done', 'failed'))
) STRICT;
CREATE TABLE reprocess_members (
    batch_id INTEGER NOT NULL REFERENCES reprocess_batches(id),
    document_id INTEGER NOT NULL REFERENCES documents(id),
    attempt_id INTEGER,
    state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued', 'done', 'failed')),
    PRIMARY KEY(batch_id, document_id),
    FOREIGN KEY(attempt_id, document_id) REFERENCES extraction_attempts(id, document_id)
) STRICT;
CREATE TABLE jobs (
    id INTEGER PRIMARY KEY,
    kind TEXT NOT NULL CHECK(kind IN ('capture', 'preprocess', 'extract', 'reprocess')),
    dedupe_key TEXT NOT NULL UNIQUE,
    inbox_update_id INTEGER REFERENCES inbox(update_id),
    source_id INTEGER REFERENCES sources(id),
    document_id INTEGER REFERENCES documents(id),
    batch_id INTEGER REFERENCES reprocess_batches(id),
    state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued', 'running', 'done', 'dead')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    available_at INTEGER NOT NULL,
    lease_owner TEXT,
    lease_until INTEGER,
    error_code TEXT,
    created_at INTEGER NOT NULL,
    CHECK((state = 'running' AND lease_owner IS NOT NULL AND length(lease_owner) > 0 AND lease_until IS NOT NULL) OR (state != 'running' AND lease_owner IS NULL AND lease_until IS NULL)),
    CHECK(batch_id IS NULL OR (kind = 'reprocess' AND document_id IS NOT NULL)),
    FOREIGN KEY(batch_id, document_id) REFERENCES reprocess_members(batch_id, document_id)
) STRICT;
CREATE INDEX jobs_ready ON jobs(state, available_at, lease_until);

CREATE TABLE notification_outbox (
    id INTEGER PRIMARY KEY,
    dedupe_key TEXT NOT NULL UNIQUE,
    chat_id INTEGER NOT NULL CHECK(chat_id < 0),
    message_id INTEGER NOT NULL CHECK(message_id > 0),
    source_id INTEGER REFERENCES sources(id),
    document_id INTEGER REFERENCES documents(id),
    attempt_id INTEGER,
    kind TEXT NOT NULL CHECK(kind IN ('stored', 'extracted', 'save_failed', 'recognition_failed')),
    state TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued', 'running', 'sent', 'dead')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    available_at INTEGER NOT NULL,
    lease_owner TEXT,
    lease_until INTEGER,
    created_at INTEGER NOT NULL,
    CHECK((state = 'running' AND lease_owner IS NOT NULL AND length(lease_owner) > 0 AND lease_until IS NOT NULL) OR (state != 'running' AND lease_owner IS NULL AND lease_until IS NULL)),
    CHECK(kind != 'stored' OR source_id IS NOT NULL),
    CHECK(kind != 'extracted' OR (attempt_id IS NOT NULL AND document_id IS NOT NULL)),
    FOREIGN KEY(attempt_id, document_id) REFERENCES extraction_attempts(id, document_id)
) STRICT;
CREATE INDEX notifications_ready ON notification_outbox(state, available_at, lease_until);
