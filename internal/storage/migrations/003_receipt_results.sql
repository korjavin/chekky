-- One independently versioned provider operation. Legacy attempts and released
-- migrations remain immutable; no component/two-provider activation protocol.
-- Starts form an append-only pending journal. Results are atomic completions.
CREATE TABLE receipt_attempts (
    id INTEGER PRIMARY KEY,
    source_id INTEGER NOT NULL REFERENCES sources(id),
    attempt_key TEXT NOT NULL CHECK(length(attempt_key) BETWEEN 1 AND 128),
    source_sha256 TEXT NOT NULL CHECK(length(source_sha256) = 64 AND source_sha256 NOT GLOB '*[^0-9a-f]*'),
    reference_date TEXT NOT NULL CHECK(length(reference_date) = 10),
    created_at INTEGER NOT NULL,
    UNIQUE(source_id, attempt_key),
    UNIQUE(id, source_id)
) STRICT;
CREATE TRIGGER receipt_attempt_source BEFORE INSERT ON receipt_attempts
WHEN NOT EXISTS (SELECT 1 FROM sources WHERE id = NEW.source_id AND status = 'stored' AND sha256 = NEW.source_sha256)
BEGIN SELECT RAISE(ABORT, 'receipt requires stored source hash'); END;
CREATE TRIGGER receipt_attempt_reference BEFORE INSERT ON receipt_attempts
WHEN EXISTS (SELECT 1 FROM receipt_attempts WHERE source_id = NEW.source_id AND reference_date != NEW.reference_date)
  OR EXISTS (SELECT 1 FROM attempts WHERE source_id = NEW.source_id AND reference_date != NEW.reference_date)
BEGIN SELECT RAISE(ABORT, 'receipt reference date differs'); END;
CREATE TRIGGER receipt_attempt_no_update BEFORE UPDATE ON receipt_attempts
BEGIN SELECT RAISE(ABORT, 'append-only receipt attempt'); END;
CREATE TRIGGER receipt_attempt_no_delete BEFORE DELETE ON receipt_attempts
BEGIN SELECT RAISE(ABORT, 'append-only receipt attempt'); END;

CREATE TABLE receipt_results (
    attempt_id INTEGER PRIMARY KEY,
    source_id INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('useful', 'empty', 'partial', 'unsupported', 'error')),
    useful INTEGER NOT NULL CHECK(useful IN (0, 1)),
    merchant TEXT,
    receipt_date TEXT,
    total TEXT,
    currency TEXT,
    accepted_items INTEGER NOT NULL CHECK(accepted_items >= 0),
    quarantined_items INTEGER NOT NULL CHECK(quarantined_items >= 0),
    raw_response BLOB,
    raw_response_sha256 TEXT,
    raw_request_sha256 TEXT,
    provider_message_id TEXT UNIQUE,
    result_json BLOB NOT NULL CHECK(length(result_json) > 0),
    result_sha256 TEXT NOT NULL UNIQUE CHECK(length(result_sha256) = 64),
    CHECK((raw_response IS NULL AND raw_response_sha256 IS NULL) OR (raw_response IS NOT NULL AND length(raw_response_sha256) = 64)),
    CHECK((useful = 1 AND status = 'useful' AND (merchant IS NOT NULL OR receipt_date IS NOT NULL OR total IS NOT NULL OR accepted_items > 0)) OR (useful = 0 AND status != 'useful')),
    FOREIGN KEY(attempt_id, source_id) REFERENCES receipt_attempts(id, source_id),
    UNIQUE(attempt_id, source_id)
) STRICT;
CREATE INDEX receipt_results_source ON receipt_results(source_id, attempt_id);
CREATE TRIGGER receipt_result_no_update BEFORE UPDATE ON receipt_results
BEGIN SELECT RAISE(ABORT, 'append-only receipt result'); END;
CREATE TRIGGER receipt_result_no_delete BEFORE DELETE ON receipt_results
BEGIN SELECT RAISE(ABORT, 'append-only receipt result'); END;

CREATE TABLE active_receipt_results (
    source_id INTEGER PRIMARY KEY REFERENCES sources(id),
    attempt_id INTEGER NOT NULL UNIQUE,
    FOREIGN KEY(attempt_id, source_id) REFERENCES receipt_results(attempt_id, source_id)
) STRICT;
CREATE TRIGGER active_receipt_useful_insert BEFORE INSERT ON active_receipt_results
WHEN NOT EXISTS (SELECT 1 FROM receipt_results WHERE attempt_id = NEW.attempt_id AND source_id = NEW.source_id AND useful = 1)
BEGIN SELECT RAISE(ABORT, 'active receipt must be useful'); END;
CREATE TRIGGER active_receipt_useful_update BEFORE UPDATE ON active_receipt_results
WHEN NEW.source_id != OLD.source_id OR NEW.attempt_id <= OLD.attempt_id
  OR NOT EXISTS (SELECT 1 FROM receipt_results WHERE attempt_id = NEW.attempt_id AND source_id = NEW.source_id AND useful = 1)
BEGIN SELECT RAISE(ABORT, 'active receipt must be newer and useful'); END;
CREATE TRIGGER active_receipt_no_delete BEFORE DELETE ON active_receipt_results
BEGIN SELECT RAISE(ABORT, 'preserve last useful receipt'); END;
