-- name: SelectSessionHistoryPage :many
WITH RECURSIVE active_path(branch_id, parent_id, replaced_id, scope_id, fork_at, max_sequence) AS (
    SELECT b.id AS branch_id, b.parent_branch_id AS parent_id, b.replaced_turn_id AS replaced_id,
           b.provider_scope_id AS scope_id, b.fork_after_sequence AS fork_at, CAST(NULL AS INTEGER) AS max_sequence
    FROM conversations c JOIN conversation_branches b ON b.id = c.active_branch_id
    WHERE c.id = sqlc.arg(conversation_id)
    UNION ALL
    SELECT b.id, b.parent_branch_id, b.replaced_turn_id, b.provider_scope_id, b.fork_after_sequence,
           CASE WHEN p.max_sequence IS NULL THEN p.fork_at ELSE min(p.max_sequence, p.fork_at) END
    FROM active_path p JOIN conversation_branches b ON b.id = p.parent_id
), scopes(branch_id, scope_id, max_sequence) AS (
    SELECT p.branch_id, p.scope_id, p.max_sequence FROM active_path p WHERE p.parent_id IS NULL
    UNION ALL
    SELECT p.branch_id, CASE WHEN p.scope_id = '' AND p.replaced_id IS NOT NULL THEN s.scope_id ELSE p.scope_id END,
           p.max_sequence
    FROM scopes s JOIN active_path p ON p.parent_id = s.branch_id
), pairs AS (
    SELECT m.turn_id,
           min(CASE WHEN m.role = 'user' AND m.origin IN ('human', 'automation') THEN m.sequence END) AS asked,
           max(CASE WHEN m.role = 'assistant' THEN m.sequence END) AS answered
    FROM active_path p
    CROSS JOIN conversation_messages m INDEXED BY idx_conversation_messages_branch ON m.branch_id = p.branch_id
    WHERE m.conversation_id = sqlc.arg(conversation_id) AND m.streaming = 0 AND m.turn_id IS NOT NULL
      AND m.sequence <= coalesce(p.max_sequence, 9223372036854775807)
    GROUP BY m.turn_id
), eligible AS (
    SELECT u.created_at AS at, 0 AS terminal, u.sequence AS position, pairs.answered AS answered
    FROM pairs
    CROSS JOIN conversation_turns t ON t.id = pairs.turn_id
    JOIN scopes s ON s.branch_id = t.branch_id
    JOIN conversation_messages u ON u.conversation_id = t.conversation_id AND u.sequence = pairs.asked
    WHERE t.conversation_id = sqlc.arg(conversation_id)
      AND t.rolled_back_at IS NULL AND t.promoted_to_turn_id IS NULL
      AND (t.state IN ('failed', 'recovered') OR (t.state = 'completed' AND pairs.answered IS NOT NULL)
           OR (t.state = 'interrupted' AND (t.started_at IS NOT NULL OR (t.provider_turn_id <> '' AND
               (SELECT scope_id FROM scopes WHERE max_sequence IS NULL) IN ('', s.scope_id)))))
      AND (s.max_sequence IS NULL OR pairs.asked <= s.max_sequence OR EXISTS (
          SELECT 1 FROM conversation_messages m
          WHERE m.turn_id = t.id AND m.conversation_id = t.conversation_id AND m.sequence <= s.max_sequence
          UNION ALL
          SELECT 1 FROM conversation_activities a
          WHERE a.turn_id = t.id AND a.conversation_id = t.conversation_id AND a.sequence <= s.max_sequence
      ))
      AND trim(u.text, sqlc.arg(whitespace)) <> ''
    UNION ALL
    SELECT term.requested_at, 1, term.id, NULL FROM session_terminal_turns term WHERE term.session_id = sqlc.arg(session_id)
), page AS (
    SELECT e.* FROM eligible e
    ORDER BY CASE WHEN e.at GLOB '* +0000 UTC' THEN e.at ELSE ao_history_time(e.at) END DESC,
             e.terminal DESC, e.position DESC
    LIMIT sqlc.arg(page_limit) OFFSET sqlc.arg(page_offset)
)
SELECT counts.total, t.id, CAST(coalesce(t.state, '') AS TEXT) AS state, t.started_at, t.provider_turn_id, t.error_message,
       u.sequence, CAST(coalesce(u.origin, '') AS TEXT) AS origin, u.created_at, u.text AS prompt, r.text AS reply,
       term.requested_at, term.harness, term.user_request, term.agent_response
FROM (SELECT count(*) AS total FROM eligible) counts
LEFT JOIN page ON true
LEFT JOIN conversation_messages u ON page.terminal = 0 AND u.conversation_id = sqlc.arg(conversation_id) AND u.sequence = page.position
LEFT JOIN conversation_turns t ON t.id = u.turn_id
LEFT JOIN conversation_messages r ON r.conversation_id = sqlc.arg(conversation_id) AND r.sequence = page.answered
LEFT JOIN session_terminal_turns term ON page.terminal = 1 AND term.id = page.position
ORDER BY page.terminal, page.position;

-- name: SelectSessionHistoryMarkers :many
WITH RECURSIVE active_path(branch_id, max_sequence) AS (
    SELECT active_branch_id, NULL FROM conversations WHERE id = sqlc.arg(conversation_id)
    UNION ALL
    SELECT b.parent_branch_id, CASE WHEN p.max_sequence IS NULL THEN b.fork_after_sequence ELSE min(p.max_sequence, b.fork_after_sequence) END
    FROM active_path p JOIN conversation_branches b ON b.id = p.branch_id
    WHERE b.parent_branch_id IS NOT NULL
)
SELECT a.sequence, a.detail_json
FROM conversation_activities a INDEXED BY idx_conversation_activities_pending
JOIN active_path p ON p.branch_id = a.branch_id
LEFT JOIN conversation_turns t ON t.id = a.turn_id AND t.conversation_id = a.conversation_id
WHERE a.conversation_id = sqlc.arg(conversation_id) AND a.kind = 'system'
  AND (p.max_sequence IS NULL OR a.sequence <= p.max_sequence)
  AND (t.id IS NULL OR (t.rolled_back_at IS NULL AND t.state <> 'cancelled'))
  AND json_extract(CASE WHEN json_valid(a.detail_json) THEN a.detail_json END, '$.event') IN ('provider_switch', 'context_reset')
ORDER BY a.sequence;
