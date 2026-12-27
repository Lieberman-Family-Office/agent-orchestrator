package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/sessionsearch"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// Search is optional: with an index that cannot be opened the daemon still
// gets a working store, and search answers "unavailable" instead of failing.
func TestSessionSearchIsOffWhenItsIndexCannotOpen(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "search.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(dir)
	if err != nil {
		t.Fatalf("daemon store over an unopenable search.db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	service := startSessionSearch(ctx, store, t.TempDir(), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	coverage, err := service.Coverage(ctx)
	if err != nil || coverage.State != "unavailable" {
		t.Fatalf("coverage = %+v, %v; want state unavailable", coverage, err)
	}
	_, err = service.Search(ctx, domain.ParseSessionSearchQuery("flaky"), domain.SessionSearchParams{})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "SESSION_SEARCH_UNAVAILABLE" {
		t.Fatalf("search error = %v; want SESSION_SEARCH_UNAVAILABLE", err)
	}
}

// The first backfill reads every changed chat, so it must not run while agents
// are still reconnecting.
func TestSessionSearchWaitsForTheReconnectPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		reconnected := make(chan struct{})
		// Without a store the backfill fails at once, which shows when it ran.
		go runSessionSearch(t.Context(), sessionsearch.New(sessionsearch.Options{}), reconnected, slog.New(slog.NewTextHandler(&logs, nil)))
		time.Sleep(time.Minute)
		synctest.Wait()
		if logs.Len() != 0 {
			t.Fatalf("search started before the reconnect pass ended: %s", logs.String())
		}
		close(reconnected)
		time.Sleep(sessionSearchStartupDelay + time.Second)
		synctest.Wait()
		if !strings.Contains(logs.String(), "session search backfill failed") {
			t.Fatalf("search did not start after the reconnect pass: %q", logs.String())
		}
	})
}
