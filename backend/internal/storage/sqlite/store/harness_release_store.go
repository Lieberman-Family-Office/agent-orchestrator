package store

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// SetManagedHarnessRelease records the AO-managed release new launches of
// harness start from. Every later launch records it as the release it runs.
func (s *Store) SetManagedHarnessRelease(ctx context.Context, harness domain.AgentHarness, release string, at time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.SetManagedHarnessRelease(ctx, gen.SetManagedHarnessReleaseParams{
		Harness: string(harness), Release: release, UpdatedAt: at,
	}); err != nil {
		return errors.Errorf("record managed release of %s: %w", harness, err)
	}
	return nil
}

// ListHarnessReleasesInUse lists the managed releases of harness that a live
// session's current launch still runs.
func (s *Store) ListHarnessReleasesInUse(ctx context.Context, harness domain.AgentHarness) ([]string, error) {
	releases, err := s.qr.ListHarnessReleasesInUse(ctx, string(harness))
	if err != nil {
		return nil, errors.Errorf("list releases of %s in use: %w", harness, err)
	}
	return releases, nil
}

// PruneSessionHarnessReleases forgets launches that are no longer current.
func (s *Store) PruneSessionHarnessReleases(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.PruneSessionHarnessReleases(ctx); err != nil {
		return errors.Errorf("prune session harness releases: %w", err)
	}
	return nil
}

// ClaimLiveChatControllerGeneration claims generation for a Chat that
// reconnected to its still-running provider. In the same transaction it
// carries the release the replaced generation ran, its stale-release mark
// and its orchestrator prompt to the new one: the provider process is the same, and no cleanup can
// prune the old generation's row between the claim and the carry.
func (s *Store) ClaimLiveChatControllerGeneration(ctx context.Context, id domain.SessionID, generation string) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.inTx(ctx, fmt.Sprintf("claim live chat controller generation for %s", id), func(q *gen.Queries) error {
		return claimLiveGeneration(ctx, q, id, generation)
	})
}

func claimLiveGeneration(ctx context.Context, q *gen.Queries, id domain.SessionID, generation string) error {
	previous, err := q.GetChatControllerGeneration(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("chat session not found")
	}
	if err != nil {
		return err
	}
	rows, err := q.ClaimChatControllerGeneration(ctx, gen.ClaimChatControllerGenerationParams{
		ControllerGeneration: generation,
		ID:                   id,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return errors.New("chat session not found")
	}
	if previous == "" || previous == generation {
		return nil
	}
	if err := q.CarryHarnessReleaseToLaunch(ctx, gen.CarryHarnessReleaseToLaunchParams{
		NewLaunch: generation, SessionID: string(id), OldLaunch: previous,
	}); err != nil {
		return errors.Errorf("carry release: %w", err)
	}
	if _, err := q.CarryStaleBinaryToLaunch(ctx, gen.CarryStaleBinaryToLaunchParams{
		NewLaunch: generation, SessionID: id, OldLaunch: previous,
	}); err != nil {
		return errors.Errorf("carry stale release mark: %w", err)
	}
	if err := q.CarryOrchestratorPromptLaunch(ctx, gen.CarryOrchestratorPromptLaunchParams{
		NewGeneration: generation, SessionID: string(id), OldGeneration: previous,
	}); err != nil {
		return errors.Errorf("carry orchestrator prompt: %w", err)
	}
	return nil
}

// ClaimLiveChat validates the prepared attachment and settles only unresolved dispatches in the same transaction as the claim.
func (s *Store) ClaimLiveChat(ctx context.Context, claim ports.LiveChatClaim, now time.Time) error {
	ctx, err := s.prepareConversationAuthentication(ctx, claim.Branch.ConversationID)
	if err != nil {
		return err
	}
	started := time.Now()
	if err := s.writeMu.LockContext(ctx); err != nil {
		return errors.Errorf("wait for reconnect writer: %w", err)
	}
	acquired := time.Now()
	defer func() {
		s.writeMu.Unlock()
		if s.queueLog != nil && time.Since(started) >= time.Second {
			s.queueLog.Warn("slow reconnect claim", "session", claim.SessionID, "wait", acquired.Sub(started), "held", time.Since(acquired))
		}
	}()
	return s.inTxDB(ctx, "claim live chat", func(q *gen.Queries, db gen.DBTX) error {
		txCtx := projectionContext(ctx, q, db)
		if err := s.checkLiveClaim(txCtx, q, claim); err != nil {
			return err
		}
		if _, err := s.ReconcileConversationAuthentication(txCtx, claim.Branch.ConversationID, "", "", now); err != nil {
			return errors.Errorf("verify authentication before claim: %w", err)
		}
		for _, id := range claim.UnboundTurnIDs {
			if err := s.SettleUnboundRunningTurn(txCtx, claim.Branch.ConversationID, claim.SessionID, id, now); err != nil {
				return err
			}
		}
		if err := s.FailReservedQueuedBatch(txCtx, claim.Branch.ConversationID, now); err != nil {
			return errors.Errorf("settle uncertain queued batch: %w", err)
		}
		if claim.Owner.Kind == domain.ConversationOwnerReview {
			n, err := q.ClaimReviewChatController(ctx, gen.ClaimReviewChatControllerParams{
				ID: claim.Owner.ID, ControllerGeneration: claim.Generation, ProviderConversationID: claim.ProviderID, UpdatedAt: now,
			})
			if err != nil {
				return err
			}
			if n != 1 {
				return ports.ErrChatRecoveryInconclusive
			}
			return nil
		}
		return claimLiveGeneration(ctx, q, claim.SessionID, claim.Generation)
	})
}

func (s *Store) checkLiveClaim(ctx context.Context, q *gen.Queries, claim ports.LiveChatClaim) error {
	id := claim.Branch.ConversationID
	conv, err := q.SelectConversationByID(ctx, id)
	if err != nil {
		return err
	}
	if conv.ActiveBranchID != claim.Branch.ID || claim.Generation == "" || !reflect.DeepEqual(conversationToDomain(conv).Account, claim.Account) ||
		(claim.Expected.ProviderConversationID != "" && claim.Expected.ProviderConversationID != claim.ProviderID) {
		return errors.New("conversation branch, account or provider changed during reconnect")
	}
	branch, err := q.SelectConversationBranch(ctx, gen.SelectConversationBranchParams{ConversationID: id, BranchID: claim.Branch.ID})
	if err != nil {
		return err
	}
	if branch.EffectiveProviderScopeID != claim.Branch.ProviderScopeID || branch.ProviderConversationID != claim.Branch.ProviderConversationID {
		return errors.New("native conversation changed during reconnect")
	}
	if err := checkLiveOwner(ctx, q, conv, claim); err != nil {
		return err
	}
	turns, err := s.LiveConversationTurns(ctx, id)
	if err != nil {
		return err
	}
	if len(turns) != len(claim.Running) || len(turns) != 0 && !reflect.DeepEqual(turns, claim.Running) {
		return errors.New("running turns changed during reconnect")
	}
	if claim.PendingResult != "" {
		committed, err := s.HasCommittedPromptResult(ctx, id, claim.Branch.ID, claim.PendingResult)
		if err != nil {
			return err
		}
		if !committed {
			return errors.New("pending provider result has no committed receipt")
		}
	}
	return nil
}

// HasCommittedPromptResult checks a terminal receipt against the branch that would acknowledge it.
func (s *Store) HasCommittedPromptResult(ctx context.Context, conversationID, branchID, eventID string) (bool, error) {
	return s.conversationReader(ctx).HasCommittedPromptResult(ctx, gen.HasCommittedPromptResultParams{
		ConversationID: conversationID, BranchID: branchID, ProviderEventID: eventID,
	})
}

func checkLiveOwner(ctx context.Context, q *gen.Queries, conv gen.Conversation, claim ports.LiveChatClaim) error {
	if claim.Owner.Kind == domain.ConversationOwnerReview {
		review, err := q.GetReviewByID(ctx, claim.Owner.ID)
		if err != nil {
			return err
		}
		if conv.CurrentReviewID.String != review.ID || review.SessionID != claim.SessionID || review.IsArchived ||
			review.InterfaceMode != "chat" || review.ControllerGeneration != claim.Expected.ControllerGeneration ||
			review.ProviderConversationID != claim.Expected.ProviderConversationID {
			return errors.New("review ownership changed during reconnect")
		}
		return nil
	}
	row, err := q.GetSession(ctx, claim.SessionID)
	if err != nil {
		return err
	}
	if claim.Owner != domain.SessionConversationOwner(claim.SessionID) || conv.CurrentSessionID == nil || *conv.CurrentSessionID != claim.SessionID ||
		conv.CurrentReviewID.Valid || row.IsTerminated || getSessionRowToRecord(row).ControllerOwner() != claim.Expected {
		return errors.New("session ownership changed during reconnect")
	}
	return nil
}
