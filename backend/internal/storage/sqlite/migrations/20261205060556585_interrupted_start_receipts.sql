-- +goose Up
-- Older queues have no opening-task provenance. Guarded resume must not infer it.
CREATE TABLE session_opening_turns (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL REFERENCES conversation_turns(id) ON DELETE CASCADE,
    resumed_revision INTEGER NOT NULL DEFAULT 0,
    resumed_generation TEXT NOT NULL DEFAULT ''
);

-- +goose Down
DROP TABLE session_opening_turns;
