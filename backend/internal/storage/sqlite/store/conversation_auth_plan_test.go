package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestSelectVerifiedAuthenticationTurnUsesTurnCompletedIndex(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s, err := sqlite.Open(dataDir) // production open + migrate
	mustNoError(t, err)
	mustNoError(t, s.Close())
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })

	// Run the generated method once so the plan covers the exact SQL and args
	// production sends, not a hand copy of the query.
	capture := &queryCapture{DBTX: raw}
	_, err = gen.New(capture).SelectVerifiedAuthenticationTurn(ctx, gen.SelectVerifiedAuthenticationTurnParams{
		ConversationID: "conv", BranchID: "branch", Generation: "generation", ProviderTurnID: "",
		FirstEventID: 100, LastEventID: 163,
		AfterAt: sql.NullTime{Time: time.Unix(1700000000, 0).UTC(), Valid: true},
	})
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("run generated query on empty database: %v", err)
	}

	rows, err := raw.QueryContext(ctx, "EXPLAIN QUERY PLAN "+capture.query, capture.args...)
	mustNoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	parents := map[int]int{}
	details := map[int]string{}
	archiveID := 0
	const want = "SEARCH e USING INDEX idx_conversation_provider_events_turn_completed (branch_id=? AND id>? AND id<?)"
	for rows.Next() {
		var id, parent, unused int
		var detail string
		mustNoError(t, rows.Scan(&id, &parent, &unused, &detail))
		detail = strings.ReplaceAll(detail, "rowid", "id")
		plan = append(plan, detail)
		parents[id], details[id] = parent, detail
		if detail == want {
			archiveID = id
		}
	}
	mustNoError(t, rows.Err())
	if !slices.Contains(plan, want) {
		t.Fatalf("alias e does not search the turn.completed index; want %q in plan:\n%s", want, strings.Join(plan, "\n"))
	}
	if !strings.Contains(strings.Join(plan, "\n"), "idx_conversation_turns_provider (conversation_id=? AND provider_turn_id=?)") {
		t.Fatalf("authentication does not seek the archived provider turn:\n%s", strings.Join(plan, "\n"))
	}
	for id := archiveID; id != 0; id = parents[id] {
		if strings.Contains(details[id], "CORRELATED") {
			t.Fatalf("authentication archive scan is correlated with candidate turns:\n%s", strings.Join(plan, "\n"))
		}
	}
}

func TestSelectConversationTurnsUsesLineageIndexes(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s, err := sqlite.Open(dataDir)
	mustNoError(t, err)
	mustNoError(t, s.Close())
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	capture := &queryCapture{DBTX: raw}
	_, err = gen.New(capture).SelectConversationTurns(ctx, "conv")
	mustNoError(t, err)
	rows, err := raw.QueryContext(ctx, "EXPLAIN QUERY PLAN "+capture.query, capture.args...)
	mustNoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		mustNoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	mustNoError(t, rows.Err())
	text := strings.Join(plan, "\n")
	for _, table := range []string{"messages", "activities"} {
		covering := "USING COVERING INDEX idx_conversation_" + table + "_turn_lineage (turn_id=? AND conversation_id=? AND sequence<?)"
		sequence := "USING INDEX idx_conversation_" + table + "_turn_sequence (turn_id=? AND sequence<?)"
		if !strings.Contains(text, covering) && !strings.Contains(text, sequence) {
			t.Errorf("lineage query does not seek %s by turn and sequence:\n%s", table, text)
		}
	}
}

// Provider identifiers are optional, so their indexes exclude empty values.
// Parameterized replay lookups must explicitly qualify for those indexes.
func TestNativeReplayLookupsUseProviderIndexes(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s, err := sqlite.Open(dataDir)
	mustNoError(t, err)
	mustNoError(t, s.Close())
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	capture := &lineageProbe{db: raw}
	q := gen.New(capture)
	for _, test := range []struct {
		name, index, key string
		run              func() error
	}{
		{"turn", "idx_conversation_turns_provider", "provider_turn_id", func() error {
			_, err := q.SelectConversationTurnByProviderID(ctx, gen.SelectConversationTurnByProviderIDParams{ConversationID: "conv", ProviderTurnID: "turn"})
			return err
		}},
		{"user_message", "idx_conversation_turns_provider", "provider_turn_id", func() error {
			_, err := q.SelectConversationUserMessageByTurn(ctx, gen.SelectConversationUserMessageByTurnParams{ConversationID: "conv", ProviderTurnID: "turn"})
			return err
		}},
		{"authentication", "idx_conversation_turns_provider", "provider_turn_id", func() error {
			_, err := q.SelectVerifiedAuthenticationTurn(ctx, gen.SelectVerifiedAuthenticationTurnParams{ConversationID: "conv", Generation: "generation", ProviderTurnID: "turn", AfterAt: sql.NullTime{Time: time.Now(), Valid: true}})
			return err
		}},
		{"message", "idx_conversation_messages_provider_item", "provider_item_id", func() error {
			_, err := q.SelectConversationMessageByProviderItem(ctx, gen.SelectConversationMessageByProviderItemParams{ConversationID: "conv", ProviderItemID: "message"})
			return err
		}},
		{"activity", "idx_conversation_activities_provider_item", "provider_item_id", func() error {
			_, err := q.SelectConversationActivityByProviderItem(ctx, gen.SelectConversationActivityByProviderItemParams{ConversationID: "conv", ProviderItemID: "activity"})
			return err
		}},
		{"output", "idx_conversation_activities_provider_item", "provider_item_id", func() error {
			_, err := q.AppendConversationActivityOutput(ctx, gen.AppendConversationActivityOutputParams{ConversationID: "conv", ProviderItemID: "activity", Delta: "output", UpdatedAt: time.Now()})
			return err
		}},
		{"streamed_text", "idx_conversation_activities_provider_item", "provider_item_id", func() error {
			_, err := q.AppendConversationActivityStreamedText(ctx, gen.AppendConversationActivityStreamedTextParams{ConversationID: "conv", ProviderItemID: "activity", Delta: "text", UpdatedAt: time.Now()})
			return err
		}},
		{"activity_exists", "idx_conversation_activities_provider_item", "provider_item_id", func() error {
			_, err := q.ConversationActivityExistsForProviderItem(ctx, gen.ConversationActivityExistsForProviderItemParams{ConversationID: "conv", ProviderItemID: "activity"})
			return err
		}},
		{"turn_artifacts", "idx_conversation_turns_provider", "provider_turn_id", func() error {
			_, err := q.UpdateConversationTurnArtifacts(ctx, gen.UpdateConversationTurnArtifactsParams{ConversationID: "conv", ProviderTurnID: "turn"})
			return err
		}},
		{"activity_request", "idx_conversation_activities_request", "request_id", func() error {
			_, err := q.SelectConversationActivityByRequest(ctx, gen.SelectConversationActivityByRequestParams{ConversationID: "conv", RequestID: "request"})
			return err
		}},
		{"settle_request", "idx_conversation_activities_request", "request_id", func() error {
			return q.SettleConversationActivityByRequest(ctx, gen.SettleConversationActivityByRequestParams{ConversationID: "conv", RequestID: "request", UpdatedAt: time.Now()})
		}},
		{"message_delta", "idx_conversation_messages_provider_item", "provider_item_id", func() error {
			return q.AppendConversationMessageDelta(ctx, gen.AppendConversationMessageDeltaParams{ConversationID: "conv", ProviderItemID: "message", Text: "delta", UpdatedAt: time.Now()})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.run(); err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("lookup on empty database: %v", err)
			}
			plan := capture.plan(t)
			if test.name == "authentication" && strings.Contains(plan, "SEARCH t USING INDEX idx_conversation_turns_branch") {
				t.Errorf("targeted authentication scans every turn on the branch:\n%s", plan)
			}
			want := "USING INDEX " + test.index + " (conversation_id=? AND " + test.key + "=?)"
			if !strings.Contains(plan, want) {
				t.Fatalf("provider lookup does not seek both identity keys; want %q in:\n%s", want, plan)
			}
		})
	}
}

// Delivering a batch writes to turns it already has the ids of. Finding them by
// chat instead read every turn in it, which held the only writer for seconds.
func TestBatchWritesSeekTurnsByID(t *testing.T) {
	_, session, conversation, path := guardedConversationFixture(t)
	db, err := sql.Open("sqlite", "file:"+path)
	mustNoError(t, err)
	defer db.Close()
	// Enough turns that reading them all is the wrong plan once ANALYZE has counted them.
	seedSettledTurns(t, db, conversation, session, 2000)
	probe := &lineageProbe{db: db}
	q := gen.New(probe)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err = db.Exec("ANALYZE")
			mustNoError(t, err)
		}
		for _, ids := range [][]string{{"past-1"}, {"past-1", "past-2", "past-3", "past-4"}} {
			n, err := q.RecordSnapshotCoverage(t.Context(), gen.RecordSnapshotCoverageParams{ConversationID: conversation, TurnIds: ids, SnapshotCoverage: "captured"})
			mustNoError(t, err)
			if n != int64(len(ids)) {
				t.Fatalf("recorded coverage on %d turns, want %d", n, len(ids))
			}
			probe.requireSeek(t, "conversation_turns", "(id=?)")
			if n, err = q.RecordSnapshotCoverage(t.Context(), gen.RecordSnapshotCoverageParams{ConversationID: "other", TurnIds: ids}); err != nil || n != 0 {
				t.Fatalf("coverage reached another chat's turns: rows=%d err=%v", n, err)
			}
		}
		mustNoError(t, q.MarkQueuedConversationBatchStarted(t.Context(), gen.MarkQueuedConversationBatchStartedParams{
			StartedAt: sql.NullTime{Time: testNow, Valid: true}, ConversationID: conversation, TurnIds: `["past-1","past-2"]`,
		}))
		probe.requireSeek(t, "conversation_turns", "(id=?)")
		var started int
		mustNoError(t, db.QueryRow(`SELECT count(*) FROM conversation_turns WHERE started_at IS NOT NULL`).Scan(&started))
		if started != 2 {
			t.Fatalf("started %d turns, want 2", started)
		}
	}
}

// queryCapture records the SQL text and args a generated query sends.
type queryCapture struct {
	gen.DBTX
	query string
	args  []any
}

func (c *queryCapture) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.query, c.args = query, args
	return c.DBTX.QueryRowContext(ctx, query, args...)
}

func (c *queryCapture) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.query, c.args = query, args
	return c.DBTX.QueryContext(ctx, query, args...)
}

// planRecorder explains every single-row query before running it. A test can
// then assert on the plan of the statement sqlc compiled in, instead of on a
// hand-copied duplicate of its text that keeps passing after the real query
// drifts.
type planRecorder struct {
	gen.DBTX
	t     *testing.T
	plans []string
}

func (r *planRecorder) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.t.Helper()
	r.plans = append(r.plans, r.explain(ctx, query, args)...)
	return r.DBTX.QueryRowContext(ctx, query, args...)
}

func (r *planRecorder) explain(ctx context.Context, query string, args []any) []string {
	r.t.Helper()
	rows, err := r.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		r.t.Fatalf("explain query plan: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			r.t.Fatalf("scan query plan row: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatalf("read query plan: %v", err)
	}
	return details
}

func TestVerifiedAuthenticationTurnLookupSearchesOnlyTurnCompletedArchiveRows(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dataDir)
	seedProject(t, s, "plan")
	record := sampleRecord("plan")
	record.Mode = domain.SessionModeChat
	session, err := s.CreateSession(ctx, record)
	if err != nil {
		t.Fatal(err)
	}
	conversation, err := s.CreateConversation(ctx, "plan-conv", domain.ConversationScopeSession, "plan", session.ID, histClock)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimChatControllerGeneration(ctx, session.ID, "gen-1"); err != nil {
		t.Fatal(err)
	}
	startAt := histClock.Add(time.Second)
	if err := s.AdoptProviderTurn(ctx, conversation.ID, session.ID, "gen-1", "turn", "provider-turn", startAt); err != nil {
		t.Fatal(err)
	}
	// A streamed delta sits in the archive next to the completion, as it does in
	// every real turn; the lookup has to find the completion among them.
	if _, err := s.ProjectProviderEvent(ctx, conversation.ID, session.ID, "gen-1", "delta", "reasoning.delta", `{"providerTurnId":"provider-turn"}`, startAt, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	completedAt := startAt.Add(time.Second)
	if _, err := s.ProjectProviderEvent(ctx, conversation.ID, session.ID, "gen-1", "completion", "turn.completed", `{"providerTurnId":"provider-turn","turnState":"completed"}`, completedAt, func(txCtx context.Context) error {
		return s.SettleTurn(txCtx, conversation.ID, "provider-turn", domain.TurnStateCompleted, "", completedAt)
	}); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "ao.db"))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	var eventID int64
	mustNoError(t, raw.QueryRowContext(ctx, "SELECT id FROM conversation_provider_events WHERE provider_event_id = 'completion'").Scan(&eventID))
	recorder := &planRecorder{DBTX: raw, t: t}
	turn, err := gen.New(recorder).SelectVerifiedAuthenticationTurn(ctx, gen.SelectVerifiedAuthenticationTurnParams{
		ConversationID: conversation.ID,
		BranchID:       conversation.ActiveBranchID,
		Generation:     "gen-1",
		ProviderTurnID: "provider-turn",
		FirstEventID:   eventID,
		LastEventID:    eventID,
		AfterAt:        sql.NullTime{Time: histClock, Valid: true},
	})
	if err != nil {
		t.Fatalf("select verified authentication turn: %v", err)
	}
	if turn.ProviderTurnID != "provider-turn" {
		t.Fatalf("verified turn = %+v, want provider-turn", turn)
	}

	plan := strings.ReplaceAll(strings.Join(recorder.plans, "\n"), "rowid", "id")
	if !strings.Contains(plan, "USING INDEX idx_conversation_provider_events_turn_completed (branch_id=? AND id>? AND id<?)") {
		t.Errorf("archive lookup is not bounded to the projecting completion:\n%s", plan)
	}
	if strings.Contains(plan, "idx_conversation_provider_events_branch") || strings.Contains(plan, "SCAN e") {
		t.Errorf("archive lookup walks the branch's whole provider-event archive:\n%s", plan)
	}
}

func TestAuthenticationRecoveryAfterRestartWithLongHistory(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	seedProject(t, s, "auth")
	record := sampleRecord("auth")
	record.Mode = domain.SessionModeChat
	session, err := s.CreateSession(ctx, record)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := s.CreateConversation(ctx, "long", domain.ConversationScopeSession, "auth", session.ID, histClock)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimChatControllerGeneration(ctx, session.ID, "gen-1"); err != nil {
		t.Fatal(err)
	}
	failure := histClock.Add(time.Second)
	if err := s.RecordAccount(ctx, conv.ID, domain.ConversationAccount{ReauthRequiredAt: &failure, ReauthReason: "expired"}, failure); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ao.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	start := failure.Add(time.Second)
	end := start.Add(time.Second)
	_, err = db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<3000)
		INSERT INTO conversation_turns (id,conversation_id,branch_id,handled_by_session_id,controller_generation,provider_turn_id,state,requested_at,started_at,completed_at)
		SELECT 'turn-'||i,id,active_branch_id,current_session_id,'gen-1','provider-'||i,'completed',?1,?1,?2 FROM conversations,n WHERE id=?3`, start, end, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO conversation_provider_events (conversation_id,branch_id,session_id,provider_event_id,method,payload_json,received_at)
		SELECT conversation_id,branch_id,handled_by_session_id,id,'turn.completed',json_object('providerTurnId',provider_turn_id,'turnState','completed','providerConversationId','child'),completed_at
		FROM conversation_turns WHERE conversation_id=?`, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, verified := range []bool{false, true} {
		if verified {
			if _, err := db.ExecContext(ctx, `UPDATE conversation_provider_events SET payload_json=json_remove(payload_json,'$.providerConversationId') WHERE provider_event_id='turn-3000'`); err != nil {
				t.Fatal(err)
			}
		}
		recovery, cancel := context.WithTimeout(ctx, 10*time.Second)
		snapshot, err := s.LoadConversationSnapshotPage(recovery, conv.ID, 0, 1)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		account := snapshot.Conversation.Account
		if account == nil || (account.ReauthRequiredAt == nil) != verified || (verified && (account.AuthVerifiedAt == nil || !account.AuthVerifiedAt.Equal(end))) {
			t.Fatalf("verified=%t account=%+v", verified, account)
		}
	}
}
