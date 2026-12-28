package daemon

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestLiveCDCDoesNotPruneBeforeSessionRecovery(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	now := time.Now().UTC()
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "proj", Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * cdc.DefaultRetention)
	row, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "proj", Kind: domain.KindWorker,
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: old}, CreatedAt: old, UpdatedAt: old})
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := startCDC(ctx, st, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = pipe.Stop() }()
	changed := pipe.sessionChanges()
	row.UpdatedAt, row.Activity.State = now, domain.ActivityActive
	if err := st.UpdateSession(ctx, row); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery blocked live CDC")
	}
	if pipe.retentionDone != nil {
		t.Fatal("retention started before session recovery")
	}
	if events, err := st.EventsAfter(ctx, 0, 10); err != nil || len(events) != 2 {
		t.Fatalf("before recovery: got %d events, want both the old and live row: %v", len(events), err)
	}
	pipe.startRetention(ctx, st, slog.New(slog.DiscardHandler))
	for {
		events, err := st.EventsAfter(ctx, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) == 1 && events[0].Type == cdc.EventSessionUpdated {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("retention did not remove only the expired row after recovery")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// sessionChanges wakes a resting loop for each session created or updated,
// coalesced, and ignores every other event.
func TestSessionChangesSignalsSessionEventsCoalesced(t *testing.T) {
	bcast := cdc.NewBroadcaster()
	signal := (&cdcPipeline{Broadcaster: bcast}).sessionChanges()

	bcast.Publish(cdc.Event{Type: cdc.EventPRUpdated})
	select {
	case <-signal:
		t.Fatal("a PR event signalled a session change")
	default:
	}

	bcast.Publish(cdc.Event{Type: cdc.EventSessionCreated})
	bcast.Publish(cdc.Event{Type: cdc.EventSessionUpdated})
	select {
	case <-signal:
	default:
		t.Fatal("session events did not signal")
	}
	select {
	case <-signal:
		t.Fatal("two session events signalled twice; want one coalesced signal")
	default:
	}

	bcast.Publish(cdc.Event{Type: cdc.EventSessionUpdated})
	select {
	case <-signal:
	default:
		t.Fatal("a session update after the signal was read did not signal again")
	}
}
