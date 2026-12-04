-- +goose Up
ALTER TABLE reports ADD COLUMN original_due_at TIMESTAMP;

-- An attempted legacy row may already have moved. Only backfill known deadlines.
UPDATE reports SET original_due_at = CASE WHEN state = 'done' THEN settlement_deadline ELSE available_at END
WHERE state = 'done' OR delivery_attempts = 0;

-- +goose Down
ALTER TABLE reports DROP COLUMN original_due_at;
