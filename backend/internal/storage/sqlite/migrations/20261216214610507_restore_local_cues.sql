-- +goose Up
CREATE TABLE cues (
    id          TEXT PRIMARY KEY,
    project_id  TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    type        TEXT NOT NULL CHECK (type IN ('command', 'agent')),
    command     TEXT NOT NULL DEFAULT '',
    prompt      TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMP NOT NULL,
    updated_at  TIMESTAMP NOT NULL,
    UNIQUE (project_id, name)
);

-- +goose Down
CREATE TEMP TABLE cue_rollback_guard (saved INTEGER CHECK (saved = 0));
INSERT INTO cue_rollback_guard SELECT COUNT(*) FROM cues;
DROP TABLE cue_rollback_guard;
DROP TABLE cues;
