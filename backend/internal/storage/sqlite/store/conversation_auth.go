package store

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

type authenticationEventKey struct{}
type authenticationPreparationKey struct{}

type authenticationSearch struct {
	barrier gen.SelectAuthenticationBarrierRow
	latest  int64
	before  int64
	turn    gen.SelectVerifiedAuthenticationTurnRow
}

// Pin the insert before the projection can perform another insert or nest a projection.
func authenticationProjection(ctx context.Context, q *gen.Queries, conversationID, method string) (context.Context, error) {
	if method != "turn.completed" {
		if ctx.Value(authenticationEventKey{}) != nil {
			ctx = context.WithValue(ctx, authenticationEventKey{}, int64(0))
		}
		return ctx, nil
	}
	id, err := q.SelectProjectedAuthenticationEvent(ctx, conversationID)
	if err != nil {
		return nil, errors.Errorf("identify authentication completion: %w", err)
	}
	return context.WithValue(ctx, authenticationEventKey{}, id), nil
}

func (s *Store) prepareConversationAuthentication(ctx context.Context, conversationID string) (context.Context, error) {
	search, _, err := s.authenticationEvidence(ctx, conversationID, "", "")
	if err != nil {
		return nil, errors.Errorf("prepare conversation authentication: %w", err)
	}
	return context.WithValue(ctx, authenticationPreparationKey{}, search), nil
}

func authenticationAccount(ctx context.Context, q *gen.Queries, conversationID string) (gen.SelectAuthenticationBarrierRow, *domain.ConversationAccount, error) {
	barrier, err := q.SelectAuthenticationBarrier(ctx, conversationID)
	if err != nil {
		return barrier, nil, err
	}
	account := conversationToDomain(gen.Conversation{AccountJson: barrier.AccountJson}).Account
	if account == nil && barrier.AccountJson.Valid && barrier.AccountJson.String != "" {
		return barrier, nil, errors.New("cannot decode conversation authentication state")
	}
	return barrier, account, nil
}

func authenticationQuery(barrier gen.SelectAuthenticationBarrierRow, account *domain.ConversationAccount, generation, providerTurnID string) gen.SelectVerifiedAuthenticationTurnParams {
	cutoff := barrier.CreatedAt
	if account != nil {
		if account.ReauthRequiredAt != nil {
			cutoff = *account.ReauthRequiredAt
		}
		if account.AuthChangedAt != nil && account.AuthChangedAt.After(cutoff) {
			cutoff = *account.AuthChangedAt
		}
	}
	return gen.SelectVerifiedAuthenticationTurnParams{
		ConversationID: barrier.ID, BranchID: barrier.ActiveBranchID, Generation: generation, ProviderTurnID: providerTurnID,
		AfterAt: sql.NullTime{Time: cutoff, Valid: true},
	}
}

func (s *Store) authenticationEvidence(ctx context.Context, conversationID, generation, providerTurnID string) (authenticationSearch, *domain.ConversationAccount, error) {
	barrier, account, err := authenticationAccount(ctx, s.qr, conversationID)
	search := authenticationSearch{barrier: barrier}
	if err != nil || (providerTurnID == "" && (account == nil || account.ReauthRequiredAt == nil)) {
		return search, account, err
	}
	params := authenticationQuery(barrier, account, generation, providerTurnID)
	const pageSize = 128
	page := gen.SelectAuthenticationCompletionIDsParams{BranchID: barrier.ActiveBranchID, LastEventID: math.MaxInt64, PageLimit: pageSize}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var resume authenticationSearch
	if providerTurnID == "" && generation == "" {
		if prior, ok := s.authenticationSearches.LoadAndDelete(conversationID); ok {
			resume, _ = prior.(authenticationSearch)
		}
		defer func() {
			if ctx.Err() != nil && search.before != 0 {
				s.authenticationSearches.Store(conversationID, search)
			}
		}()
	}
	for {
		ids, err := s.qr.SelectAuthenticationCompletionIDs(ctx, page)
		if err != nil {
			return search, nil, errors.Errorf("read authentication completion page: %w", err)
		}
		if len(ids) == 0 {
			return search, account, nil
		}
		if search.latest == 0 {
			search.latest = ids[0]
			if resume.barrier == barrier && resume.latest == search.latest {
				search.before = resume.before
				page.LastEventID = search.before
				continue
			}
		}
		params.FirstEventID, params.LastEventID = ids[len(ids)-1], ids[0]
		search.turn, err = s.qr.SelectVerifiedAuthenticationTurn(ctx, params)
		if err == nil {
			return search, account, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return search, nil, errors.Errorf("verify authentication completion page: %w", err)
		}
		if len(ids) < pageSize {
			return search, account, nil
		}
		search.before = ids[len(ids)-1] - 1
		page.LastEventID = search.before
	}
}

// ReconcileConversationAuthentication never infers login from a reconnect without a demand.
func (s *Store) ReconcileConversationAuthentication(ctx context.Context, conversationID, generation, providerTurnID string, now time.Time) (*domain.ConversationAccount, error) {
	if q, ok := ctx.Value(conversationProjectionTxKey{}).(*gen.Queries); ok {
		defer s.writeMu.step("authentication")
		var prepared authenticationSearch
		if providerTurnID == "" {
			prepared, _ = ctx.Value(authenticationPreparationKey{}).(authenticationSearch)
		}
		return s.applyAuthentication(ctx, q, conversationID, generation, providerTurnID, now, prepared, true)
	}
	search, account, err := s.authenticationEvidence(ctx, conversationID, generation, providerTurnID)
	if err != nil || search.turn.EventID == 0 {
		return account, err
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.writeMu.Unlock()
	err = s.inTxDB(ctx, "reconcile conversation authentication", func(q *gen.Queries, db gen.DBTX) error {
		account, err = s.applyAuthentication(projectionContext(ctx, q, db), q, conversationID, generation, providerTurnID, now, search, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	return account, nil
}

func (s *Store) applyAuthentication(ctx context.Context, q *gen.Queries, conversationID, generation, providerTurnID string, now time.Time, search authenticationSearch, strict bool) (*domain.ConversationAccount, error) {
	barrier, account, err := authenticationAccount(ctx, q, conversationID)
	if err != nil {
		return nil, err
	}
	if search.barrier.ID != "" && search.barrier != barrier {
		if strict {
			return nil, errors.New("conversation authentication changed before claim")
		}
		return account, nil
	}
	if providerTurnID == "" && (account == nil || account.ReauthRequiredAt == nil) {
		return account, nil
	}
	eventID, _ := ctx.Value(authenticationEventKey{}).(int64)
	if search.barrier.ID != "" {
		if strict {
			ids, err := q.SelectAuthenticationCompletionIDs(ctx, gen.SelectAuthenticationCompletionIDsParams{
				BranchID: barrier.ActiveBranchID, LastEventID: math.MaxInt64, PageLimit: 1,
			})
			if err != nil {
				return nil, err
			}
			if len(ids) == 0 && search.latest != 0 || len(ids) != 0 && ids[0] != search.latest {
				return nil, errors.New("authentication archive changed before claim")
			}
		}
		eventID = search.turn.EventID
	} else if providerTurnID == "" {
		return nil, errors.New("conversation authentication was not prepared before claim")
	}
	if eventID == 0 {
		return account, nil
	}
	params := authenticationQuery(barrier, account, generation, providerTurnID)
	params.FirstEventID, params.LastEventID = eventID, eventID
	turn, err := q.SelectVerifiedAuthenticationTurn(ctx, params)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if search.turn.EventID != 0 && search.turn != turn {
		if strict {
			return nil, errors.New("authentication evidence changed before claim")
		}
		return account, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return account, nil
	}
	if account == nil {
		account = &domain.ConversationAccount{}
	}
	if account.AuthVerifiedAt != nil && !turn.CompletedAt.Time.After(*account.AuthVerifiedAt) && account.ReauthRequiredAt == nil {
		return account, nil
	}
	markAuthenticated(account, turn.CompletedAt.Time)
	if err := s.RecordAccount(ctx, conversationID, *account, now); err != nil {
		return nil, err
	}
	return account, nil
}
