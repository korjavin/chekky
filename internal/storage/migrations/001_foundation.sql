-- UTC Unix microseconds for timestamps; blobs stay on host disk.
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
    received_at INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('pending', 'stored', 'save_failed')),
    sha256 TEXT CHECK(sha256 IS NULL OR (length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*')),
    blob_path TEXT CHECK(blob_path IS NULL OR (length(blob_path) > 0 AND substr(blob_path, 1, 1) != '/' AND instr(blob_path, '..') = 0 AND instr(blob_path, ':') = 0)),
    byte_size INTEGER CHECK(byte_size IS NULL OR byte_size > 0),
    CHECK((status = 'stored' AND sha256 IS NOT NULL AND blob_path IS NOT NULL AND byte_size IS NOT NULL)
       OR (status != 'stored' AND sha256 IS NULL AND blob_path IS NULL AND byte_size IS NULL)),
    UNIQUE(chat_id, message_id, attachment_index)
) STRICT;
CREATE INDEX sources_received ON sources(received_at);
CREATE TRIGGER source_identity_immutable
BEFORE UPDATE OF id, chat_id, message_id, attachment_index, update_id, media_group_id, file_id, file_unique_id, kind, mime_type, received_at ON sources
BEGIN SELECT RAISE(ABORT, 'immutable source provenance'); END;
CREATE TRIGGER stored_source_immutable BEFORE UPDATE ON sources WHEN OLD.status = 'stored'
BEGIN SELECT RAISE(ABORT, 'immutable stored source'); END;
CREATE TRIGGER sources_no_delete BEFORE DELETE ON sources
BEGIN SELECT RAISE(ABORT, 'immutable source'); END;

-- One attachment is one document in MVP, including each image in an album.
-- .6 adds header/item fields and activation; .8 adds replay dedup keys.
CREATE TABLE attempts (
    id INTEGER PRIMARY KEY,
    source_id INTEGER NOT NULL REFERENCES sources(id),
    model TEXT NOT NULL CHECK(length(model) > 0),
    prompt_version TEXT NOT NULL CHECK(length(prompt_version) > 0),
    reference_date TEXT NOT NULL CHECK(length(reference_date) = 10 AND reference_date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    created_at INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('completed', 'provider_error')),
    raw_response BLOB,
    CHECK(status != 'completed' OR (raw_response IS NOT NULL AND length(raw_response) > 0))
) STRICT;
CREATE INDEX attempts_source ON attempts(source_id, id);
CREATE TRIGGER attempts_require_stored_source BEFORE INSERT ON attempts
WHEN (SELECT status FROM sources WHERE id = NEW.source_id) != 'stored'
BEGIN SELECT RAISE(ABORT, 'attempt requires stored source'); END;
CREATE TRIGGER attempts_reference_date_fixed BEFORE INSERT ON attempts
WHEN EXISTS(SELECT 1 FROM attempts WHERE source_id = NEW.source_id AND reference_date != NEW.reference_date)
BEGIN SELECT RAISE(ABORT, 'reference date must be reused'); END;
CREATE TRIGGER attempts_no_update BEFORE UPDATE ON attempts
BEGIN SELECT RAISE(ABORT, 'append-only attempt'); END;
CREATE TRIGGER attempts_no_delete BEFORE DELETE ON attempts
BEGIN SELECT RAISE(ABORT, 'append-only attempt'); END;
