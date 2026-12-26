-- +goose Up
-- Each turn keeps a copy of a list that spans turns, and all but the newest are
-- marked superseded. Index only the unmarked ones, so a list update does not
-- read every old copy. Older rows can hold empty or invalid JSON.
CREATE INDEX idx_conversation_activities_current_plan
ON conversation_activities (conversation_id, branch_id, sequence)
WHERE kind = 'plan' AND CASE WHEN json_valid(detail_json) THEN json_extract(detail_json, '$.spansTurns') = 1 AND json_extract(detail_json, '$.superseded') IS NULL END;

-- +goose Down
DROP INDEX IF EXISTS idx_conversation_activities_current_plan;
