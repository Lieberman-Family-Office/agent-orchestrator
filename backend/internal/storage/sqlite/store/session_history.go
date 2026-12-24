package store

import (
	"context"
	"database/sql"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// SQLite's default trim only removes spaces; history uses strings.TrimSpace.
const historyWhitespace = "\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"

// LoadSessionHistoryPage reads the page and its provider markers from the same active lineage.
func (s *Store) LoadSessionHistoryPage(ctx context.Context, id domain.SessionID, offset, limit int) (domain.SessionHistoryPage, error) {
	var page domain.SessionHistoryPage
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.txQueries(tx)
	conv, err := q.SelectConversationBySession(ctx, &id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return page, errors.Errorf("select conversation for %s: %w", id, err)
	}
	rows, err := q.SelectSessionHistoryPage(ctx, gen.SelectSessionHistoryPageParams{
		SessionID: string(id), ConversationID: conv.ID, Whitespace: historyWhitespace,
		PageOffset: int64(offset), PageLimit: int64(max(limit, 0)),
	})
	if err != nil {
		return page, errors.Errorf("select history for %s: %w", id, err)
	}
	for _, row := range rows {
		page.Total = int(row.Total)
		if row.RequestedAt.Valid {
			page.Terminal = append(page.Terminal, domain.HandoffTurn{
				UserRequest: row.UserRequest.String, AgentResponse: row.AgentResponse.String,
				At: row.RequestedAt.Time, Harness: domain.AgentHarness(row.Harness.String),
			})
		} else if row.ID.Valid {
			turn := domain.ConversationTurn{
				ID: row.ID.String, State: domain.TurnState(row.State),
				ProviderTurnID: row.ProviderTurnID.String, ErrorMessage: row.ErrorMessage.String,
			}
			if row.StartedAt.Valid {
				turn.StartedAt = &row.StartedAt.Time
			}
			page.Turns = append(page.Turns, turn)
			page.Messages = append(page.Messages, domain.ConversationMessage{
				TurnID: turn.ID, Sequence: row.Sequence.Int64, Role: domain.MessageRoleUser,
				Origin: domain.MessageOrigin(row.Origin), Text: row.Prompt.String, CreatedAt: row.CreatedAt.Time,
			})
			if row.Reply.Valid {
				page.Messages = append(page.Messages, domain.ConversationMessage{TurnID: turn.ID, Role: domain.MessageRoleAssistant, Text: row.Reply.String})
			}
		}
	}
	if len(page.Turns) == 0 {
		return page, nil
	}
	markers, err := q.SelectSessionHistoryMarkers(ctx, conv.ID)
	if err != nil {
		return domain.SessionHistoryPage{}, errors.Errorf("select history markers for %s: %w", id, err)
	}
	page.Markers = make([]domain.ConversationActivity, 0, len(markers))
	for _, marker := range markers {
		page.Markers = append(page.Markers, domain.ConversationActivity{
			Sequence: marker.Sequence, Kind: domain.ActivityKindSystem, Detail: []byte(marker.DetailJson),
		})
	}
	return page, nil
}
