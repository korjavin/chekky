-- Transport state is separate from immutable source provenance/journal hashes.
CREATE TABLE telegram_cursor (
    singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
    next_offset INTEGER NOT NULL CHECK(next_offset >= 0)
) STRICT;
INSERT INTO telegram_cursor VALUES (1, 0);

-- Only allowlisted, supported attachment intent is retained; never raw updates.
CREATE TABLE telegram_inbox (
    source_id INTEGER PRIMARY KEY REFERENCES sources(id),
    chat_type TEXT NOT NULL CHECK(chat_type IN ('group', 'supergroup')),
    declared_size INTEGER CHECK(declared_size IS NULL OR declared_size >= 0),
    outcome TEXT NOT NULL DEFAULT 'pending'
        CHECK(outcome IN ('pending', 'captured', 'oversize', 'fetch_failed')),
    fetch_attempts INTEGER NOT NULL DEFAULT 0 CHECK(fetch_attempts BETWEEN 0 AND 3)
) STRICT;
CREATE TRIGGER telegram_inbox_identity_immutable
BEFORE UPDATE OF source_id, chat_type, declared_size ON telegram_inbox
BEGIN SELECT RAISE(ABORT, 'immutable inbox intent'); END;
CREATE TRIGGER telegram_inbox_no_delete BEFORE DELETE ON telegram_inbox
BEGIN SELECT RAISE(ABORT, 'durable inbox intent'); END;
