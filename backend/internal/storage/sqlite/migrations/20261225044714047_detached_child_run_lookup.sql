-- +goose Up
-- A completed run is still evidence for a running child step. Older rows
-- can contain empty or invalid JSON and must not prevent migration.
CREATE INDEX idx_conversation_activities_child_run
ON conversation_activities (conversation_id, json_extract(detail_json, '$.parentProviderItemId'))
WHERE CASE WHEN json_valid(detail_json) THEN json_extract(detail_json, '$.providerToolName') END = 'SubagentRun';

-- +goose Down
DROP INDEX IF EXISTS idx_conversation_activities_child_run;
