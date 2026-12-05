-- +goose Up
ALTER TABLE conversation_turns ADD COLUMN snapshot_coverage TEXT NOT NULL DEFAULT 'unknown' CHECK (snapshot_coverage IN ('unknown','not_applicable','unavailable','captured'));
ALTER TABLE conversation_turns ADD COLUMN snapshot_reason TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE conversation_turns DROP COLUMN snapshot_reason;
ALTER TABLE conversation_turns DROP COLUMN snapshot_coverage;
