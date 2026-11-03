-- Capture-only private provenance; Source and journal fingerprints stay intact.
-- Deliberately no backfill: historical sources have unknown sender metadata.
CREATE TABLE source_metadata (
    source_id INTEGER PRIMARY KEY REFERENCES sources(id),
    sender_kind TEXT NOT NULL CHECK(sender_kind IN ('user', 'chat', 'unknown')),
    sender_user_id INTEGER,
    sender_name TEXT,
    raw_from TEXT CHECK(raw_from IS NULL OR json_valid(raw_from)),
    sender_chat TEXT CHECK(sender_chat IS NULL OR json_valid(sender_chat)),
    forward_origin TEXT CHECK(forward_origin IS NULL OR json_valid(forward_origin)),
    CHECK((sender_kind = 'user' AND sender_user_id IS NOT NULL AND sender_user_id > 0)
       OR (sender_kind != 'user' AND sender_user_id IS NULL)),
    CHECK((sender_kind = 'chat' AND sender_chat IS NOT NULL)
       OR (sender_kind != 'chat' AND sender_chat IS NULL))
) STRICT;
CREATE TRIGGER source_metadata_no_update BEFORE UPDATE ON source_metadata
BEGIN SELECT RAISE(ABORT, 'immutable source metadata'); END;
CREATE TRIGGER source_metadata_no_delete BEFORE DELETE ON source_metadata
BEGIN SELECT RAISE(ABORT, 'immutable source metadata'); END;
-- Also reject INSERT OR REPLACE, whose implicit deletion can bypass delete
-- triggers when recursive_triggers is off (the SQLite default).
CREATE TRIGGER source_metadata_no_replace BEFORE INSERT ON source_metadata
WHEN EXISTS(SELECT 1 FROM source_metadata WHERE source_id = NEW.source_id)
BEGIN SELECT RAISE(ABORT, 'immutable source metadata'); END;
