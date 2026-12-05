-- +goose Up
CREATE INDEX idx_session_opening_turns_turn_id ON session_opening_turns(turn_id);

-- +goose Down
DROP INDEX idx_session_opening_turns_turn_id;
