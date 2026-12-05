-- +goose Up
ALTER TABLE pr ADD COLUMN evidence_stale BOOLEAN NOT NULL DEFAULT FALSE;

-- Only transitions invalidate the cached session PR summary, not every retry.
-- +goose StatementBegin
CREATE TRIGGER pr_evidence_refresh_cdc AFTER UPDATE OF evidence_stale ON pr
WHEN OLD.evidence_stale <> NEW.evidence_stale
BEGIN
    INSERT INTO change_log (project_id, session_id, event_type, payload, created_at)
    VALUES ((SELECT project_id FROM sessions WHERE id = NEW.session_id), NEW.session_id, 'pr_updated',
        json_object('url', NEW.url, 'session', NEW.session_id, 'state', NEW.pr_state,
                    'ci', NEW.ci_state, 'review', NEW.review_decision, 'mergeability', NEW.mergeability,
                    'autoInjectCI', json(CASE WHEN NEW.auto_inject_ci THEN 'true' ELSE 'false' END)), CURRENT_TIMESTAMP);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER pr_evidence_refresh_cdc;
ALTER TABLE pr DROP COLUMN evidence_stale;
