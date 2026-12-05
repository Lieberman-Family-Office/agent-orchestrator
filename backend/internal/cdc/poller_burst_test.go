package cdc_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Only the poller reads through this counter; SSE replay reads the store directly.
type burstReads struct {
	cdc.Source
	polls atomic.Int64
}

func (b *burstReads) EventsAfter(ctx context.Context, seq int64, limit int) ([]cdc.Event, error) {
	b.polls.Add(1)
	return b.Source.EventsAfter(ctx, seq, limit)
}

type burstLive struct {
	*cdc.Broadcaster
	duplicate int64
	injected  atomic.Int64
}

func (b *burstLive) Subscribe(fn func(cdc.Event)) func() {
	return b.Broadcaster.Subscribe(func(e cdc.Event) {
		fn(e)
		if e.Seq == b.duplicate {
			b.injected.Add(1)
			fn(e)
		}
	})
}

// Terminate the first live HTTP response immediately before a known frame. The
// native EventSource must reconnect with the preceding id, not a guessed cursor.
type cutStream struct {
	http.ResponseWriter
	cut []byte
}

func (s cutStream) Write(p []byte) (int, error) {
	if strings.HasPrefix(string(p), string(s.cut)) {
		return 0, fmt.Errorf("fixture disconnect")
	}
	return s.ResponseWriter.Write(p)
}
func (s cutStream) Flush() { s.ResponseWriter.(http.Flusher).Flush() }

// TestBoardBurstFixture is driven through stdin by e2e/board-burst.spec.ts.
// No controls for committing fixture writes are exposed over HTTP.
func TestBoardBurstFixture(t *testing.T) {
	if os.Getenv("AO_R4_CHILD") != "1" {
		t.Skip("requires the Playwright board burst driver")
	}
	const count = 5120
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	store := sqlitetest.MustOpenAt(t, dir)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "burst", Path: dir, RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	ids := make([]domain.SessionID, 101)
	for i := range ids {
		r, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "burst", Kind: domain.KindWorker, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}, FirstSignalAt: now, CreatedAt: now, UpdatedAt: now})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = r.ID
	}
	base, err := store.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reads := &burstReads{Source: store}
	live := &burstLive{Broadcaster: cdc.NewBroadcaster(), duplicate: base + 17}
	// The single SQL transaction below bypasses the store lock. Signal its
	// successful commit once, as WriteReleased does in daemon wiring.
	wake := make(chan struct{}, 1)
	poller := cdc.NewPoller(reads, live.Broadcaster, cdc.PollerConfig{StartSeq: base, Wake: wake})
	done := poller.Start(ctx)
	defer func() { cancel(); <-done }()
	router := chi.NewRouter()
	router.Route("/api/v1", func(r chi.Router) {
		(&httpd.EventsController{Source: store, Live: live}).Register(r)
		(&controllers.SessionsController{Svc: sessionsvc.NewWithDeps(sessionsvc.Deps{Store: store})}).Register(r)
	})
	start := time.Now()
	clock := func() float64 { return float64(time.Since(start)) / float64(time.Millisecond) }
	var connections, cursor atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/clock":
			fmt.Fprint(w, clock())
		case "/api/v1/projects":
			fmt.Fprint(w, `{"projects":[{"id":"burst","name":"Burst","kind":"single_repo","path":"/fixture"}]}`)
		case "/api/v1/sessions":
			router.ServeHTTP(w, r)
		case "/api/v1/events":
			if connections.Add(1) == 1 {
				router.ServeHTTP(cutStream{w, []byte(fmt.Sprintf("id: %d\n", base+2561))}, r)
				return
			}
			v, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
			cursor.Store(v)
			router.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() { server.CloseClientConnections(); server.Close() }()
	out := func(data any) {
		p, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("R4 %s\n", p)
	}
	out(map[string]any{"url": server.URL, "base": base, "ids": ids[:100]})
	in := bufio.NewScanner(os.Stdin)
	command := func(want string) {
		t.Helper()
		if !in.Scan() || in.Text() != want {
			t.Fatalf("expected driver command %q", want)
		}
	}
	command("idle")
	out(reads.polls.Load())
	command("commit")
	idleEnd := reads.polls.Load()
	db, err := sql.Open("sqlite", filepath.Join(dir, "ao.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `UPDATE sessions SET activity_state=?, updated_at=? WHERE id=?`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i, tag, filler := 1, 0, 0; i <= count; i++ {
		id, state := ids[100], "idle"
		if tag < 100 && i == (tag+1)*count/100 {
			id, state = ids[tag], "waiting_input"
			tag++
		} else {
			if filler%2 == 1 {
				state = "active"
			}
			filler++
		}
		if _, err = stmt.ExecContext(ctx, state, now.Add(time.Duration(i)*time.Second), id); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	committed := clock()
	wake <- struct{}{}
	head, err := store.LatestSeq(ctx)
	if err != nil || head != base+count {
		t.Fatalf("head=%d base=%d err=%v", head, base, err)
	}
	out(map[string]any{"commitMs": committed, "idleEnd": idleEnd})
	command("finish")
	out(map[string]any{"connections": connections.Load(), "resume": cursor.Load(), "injected": live.injected.Load()})
}
