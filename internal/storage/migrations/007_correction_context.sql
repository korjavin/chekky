-- Additive conversation context; released events/outcomes/evidence stay intact.
ALTER TABLE correction_slots ADD COLUMN question_event_id INTEGER REFERENCES correction_outcomes(event_id);
ALTER TABLE correction_slots ADD COLUMN anchor_at INTEGER;
CREATE TABLE correction_conversations (
 chat_id INTEGER NOT NULL, author_id INTEGER NOT NULL, message_id INTEGER NOT NULL,
 PRIMARY KEY(chat_id,author_id)
) STRICT;
CREATE TABLE correction_proposals (
 event_id INTEGER PRIMARY KEY REFERENCES correction_outcomes(event_id),
 proposal_json BLOB NOT NULL CHECK(length(proposal_json) <= 262144)
) STRICT;
CREATE TABLE correction_questions (
 event_id INTEGER PRIMARY KEY REFERENCES correction_outcomes(event_id),
 chat_id INTEGER NOT NULL, message_id INTEGER NOT NULL,
 sent_at INTEGER NOT NULL CHECK(sent_at > 0),
 consumed INTEGER NOT NULL DEFAULT 0 CHECK(consumed IN (0,1)),
 UNIQUE(chat_id,message_id),
 FOREIGN KEY(chat_id,message_id) REFERENCES bot_message_references(chat_id,message_id)
) STRICT;
CREATE TABLE correction_answers (
 event_id INTEGER PRIMARY KEY REFERENCES correction_events(id),
 question_event_id INTEGER NOT NULL UNIQUE REFERENCES correction_questions(event_id)
) STRICT;
CREATE TRIGGER correction_proposal_no_update BEFORE UPDATE ON correction_proposals
BEGIN SELECT RAISE(ABORT,'immutable correction proposal'); END;
CREATE TRIGGER correction_proposal_no_delete BEFORE DELETE ON correction_proposals
BEGIN SELECT RAISE(ABORT,'preserve correction proposal'); END;
CREATE TRIGGER correction_answer_no_update BEFORE UPDATE ON correction_answers
BEGIN SELECT RAISE(ABORT,'immutable correction answer'); END;
CREATE TRIGGER correction_answer_no_delete BEFORE DELETE ON correction_answers
BEGIN SELECT RAISE(ABORT,'preserve correction answer'); END;
CREATE TRIGGER correction_proposal_binding BEFORE INSERT ON correction_proposals
WHEN NOT EXISTS(SELECT 1 FROM correction_outcomes WHERE event_id=NEW.event_id AND kind='clarification')
BEGIN SELECT RAISE(ABORT,'proposal requires clarification'); END;
CREATE TRIGGER correction_question_binding BEFORE INSERT ON correction_questions
WHEN NOT EXISTS(SELECT 1 FROM correction_outcomes o JOIN correction_events e ON e.id=o.event_id JOIN bot_message_references r ON r.chat_id=e.chat_id AND r.source_id=e.source_id WHERE o.event_id=NEW.event_id AND o.kind='clarification' AND r.kind='clarification' AND r.chat_id=NEW.chat_id AND r.message_id=NEW.message_id)
BEGIN SELECT RAISE(ABORT,'question requires confirmed reference'); END;
CREATE TRIGGER correction_question_identity BEFORE UPDATE OF event_id,chat_id,message_id,sent_at ON correction_questions
BEGIN SELECT RAISE(ABORT,'immutable question identity'); END;
CREATE TRIGGER correction_question_consume BEFORE UPDATE OF consumed ON correction_questions
WHEN OLD.consumed!=0 OR NEW.consumed!=1
BEGIN SELECT RAISE(ABORT,'question consumed once'); END;
CREATE TRIGGER correction_question_no_delete BEFORE DELETE ON correction_questions
BEGIN SELECT RAISE(ABORT,'preserve correction question'); END;
CREATE TRIGGER correction_answer_binding BEFORE INSERT ON correction_answers
WHEN NOT EXISTS(SELECT 1 FROM correction_questions q JOIN correction_events original ON original.id=q.event_id JOIN correction_events answer ON answer.id=NEW.event_id WHERE q.event_id=NEW.question_event_id AND q.consumed=1 AND original.source_id=answer.source_id AND original.chat_id=answer.chat_id)
BEGIN SELECT RAISE(ABORT,'answer requires bound question'); END;
CREATE TRIGGER correction_proposal_no_replace BEFORE INSERT ON correction_proposals
WHEN EXISTS(SELECT 1 FROM correction_proposals WHERE event_id=NEW.event_id)
BEGIN SELECT RAISE(ABORT,'preserve correction proposal identity'); END;
CREATE TRIGGER correction_answer_no_replace BEFORE INSERT ON correction_answers
WHEN EXISTS(SELECT 1 FROM correction_answers WHERE event_id=NEW.event_id OR question_event_id=NEW.question_event_id)
BEGIN SELECT RAISE(ABORT,'preserve correction answer identity'); END;
CREATE TRIGGER correction_question_no_replace BEFORE INSERT ON correction_questions
WHEN EXISTS(SELECT 1 FROM correction_questions WHERE event_id=NEW.event_id OR (chat_id=NEW.chat_id AND message_id=NEW.message_id))
BEGIN SELECT RAISE(ABORT,'preserve correction question identity'); END;
