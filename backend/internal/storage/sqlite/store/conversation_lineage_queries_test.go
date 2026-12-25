package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Four statements keep a turn only when the active lineage holds one of its
// messages or activities at or before the fork point. The fork's indexes let
// that EXISTS seek by globally unique turn_id and sequence. Upstream's indexes
// also constrain conversation_id. Even without the fork indexes, the query
// must seek the turn's own rows, not the conversation's history. Retain
// both conversation_id bounds regardless of the index chosen.
const (
	lineageMessageBound  = "lineage_message.conversation_id = conversation_turns.conversation_id"
	lineageActivityBound = "lineage_activity.conversation_id = conversation_turns.conversation_id"
)

// lineageProbe is a gen.DBTX that runs on its own read-only connection to the
// store's file and remembers the last statement the generated code issued, so
// the test can explain and re-run exactly that text.
type lineageProbe struct {
	db    *sql.DB
	query string
	args  []any
}

func (p *lineageProbe) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	p.query, p.args = q, args
	return p.db.ExecContext(ctx, q, args...)
}

func (p *lineageProbe) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	return p.db.PrepareContext(ctx, q)
}

func (p *lineageProbe) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	p.query, p.args = q, args
	return p.db.QueryContext(ctx, q, args...)
}

func (p *lineageProbe) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	p.query, p.args = q, args
	return p.db.QueryRowContext(ctx, q, args...)
}

func (p *lineageProbe) plan(t *testing.T) string {
	t.Helper()
	rows, err := p.db.Query("EXPLAIN QUERY PLAN "+p.query, p.args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return strings.Join(lines, "\n")
}

func (p *lineageProbe) rows(t *testing.T, query string) [][]string {
	t.Helper()
	rows, err := p.db.Query(query, p.args...)
	if err != nil {
		t.Fatalf("run statement: %v", err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make([]string, len(cols))
		for i, v := range values {
			row[i] = fmt.Sprint(v)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// seedForkedConversation builds root -> child -> nested branches with enough
// prompts per branch that ANALYZE makes the branch index skip-scan eligible,
// and returns the ids of the turns the active (nested) lineage keeps.
func seedForkedConversation(t *testing.T, s *sqlite.Store) (conversationID string, visibleTurns []string) {
	t.Helper()
	ctx := context.Background()
	seedProject(t, s, "lineage")
	rec := sampleRecord("lineage")
	rec.Mode = domain.SessionModeChat
	rec.Metadata.ProviderConversationID = "thread-root"
	rec.Metadata.ControllerGeneration = "generation-root"
	session, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	conversation, err := s.CreateConversation(ctx, "conversation-lineage", domain.ConversationScopeSession, "lineage", session.ID, testNow)
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	prompt := func(generation, suffix string) {
		appendBranchPrompt(t, s, session, conversation, generation, suffix, "prompt "+suffix)
		turnID, providerTurnID := "turn-"+suffix, "provider-"+suffix
		if err := s.BindTurnToProvider(ctx, turnID, providerTurnID, testNow); err != nil {
			t.Fatalf("BindTurnToProvider %s: %v", suffix, err)
		}
		if err := s.UpsertActivity(ctx, conversation.ID, providerTurnID, domain.ConversationActivity{
			ID: "activity-" + suffix, Kind: domain.ActivityKindCommand, Status: domain.ActivityStatusCompleted,
			Summary: "run " + suffix, ProviderItemID: "item-" + suffix,
		}, testNow); err != nil {
			t.Fatalf("UpsertActivity %s: %v", suffix, err)
		}
	}
	sequenceOf := func(suffix string) int64 {
		snapshot, err := s.LoadConversationSnapshot(ctx, conversation.ID)
		if err != nil {
			t.Fatalf("LoadConversationSnapshot: %v", err)
		}
		for _, m := range snapshot.Messages {
			if m.ID == "message-"+suffix {
				return m.Sequence
			}
		}
		t.Fatalf("message %s not found", suffix)
		return 0
	}
	fork := func(id, parent, afterSuffix, replacedSuffix, generation string) {
		branch := domain.ConversationBranch{
			ID: id, ConversationID: conversation.ID, SessionID: session.ID,
			ProviderConversationID: "thread-" + id, ParentBranchID: parent,
			ForkAfterTurnID: "turn-" + afterSuffix, ReplacedTurnID: "turn-" + replacedSuffix,
			ForkAfterSequence: sequenceOf(afterSuffix),
		}
		if err := s.CreateConversationBranch(ctx, branch, testNow.Add(time.Minute)); err != nil {
			t.Fatalf("CreateConversationBranch %s: %v", id, err)
		}
		activateTestBranch(t, s, session, conversation, id, branch.ProviderConversationID, generation)
	}

	rootID := conversation.ActiveBranchID
	for i := 0; i < 25; i++ {
		prompt("generation-root", fmt.Sprintf("r%02d", i))
	}
	fork("branch-child", rootID, "r09", "r10", "generation-child")
	for i := 0; i < 25; i++ {
		prompt("generation-child", fmt.Sprintf("c%02d", i))
	}
	fork("branch-nested", "branch-child", "c04", "c05", "generation-nested")
	for i := 0; i < 5; i++ {
		prompt("generation-nested", fmt.Sprintf("n%02d", i))
	}

	for i := 0; i <= 9; i++ {
		visibleTurns = append(visibleTurns, fmt.Sprintf("turn-r%02d", i))
	}
	for i := 0; i <= 4; i++ {
		visibleTurns = append(visibleTurns, fmt.Sprintf("turn-c%02d", i))
	}
	for i := 0; i <= 4; i++ {
		visibleTurns = append(visibleTurns, fmt.Sprintf("turn-n%02d", i))
	}
	return conversation.ID, visibleTurns
}

func TestReconnectKeepsOnlyLiveIdentitiesOnTheVisibleLineage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	id, _ := seedForkedConversation(t, s)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ao.db"))
	mustNoError(t, err)
	defer db.Close()
	_, err = db.Exec(`UPDATE conversation_turns SET state='completed';
		UPDATE conversation_turns SET state='running', provider_input_text='never load this'
		WHERE id IN ('turn-r00','turn-r24','turn-c04','turn-c05','turn-n01','turn-n02','turn-n03');
		UPDATE conversation_turns SET rolled_back_at=requested_at WHERE id='turn-n02';
		UPDATE conversation_turns SET provider_turn_id='' WHERE id='turn-n03'`)
	mustNoError(t, err)
	turns, err := s.LiveConversationTurns(ctx, id)
	mustNoError(t, err)
	var got []string
	for _, turn := range turns {
		got = append(got, turn.ID)
		if turn.ProviderInputText != "" || turn.State != domain.TurnStateRunning {
			t.Fatalf("unexpected reconnect payload: %+v", turn)
		}
	}
	if !slices.Equal(got, []string{"turn-r00", "turn-c04", "turn-n01", "turn-n03"}) || turns[3].ProviderTurnID != "" {
		t.Fatalf("live turns: %+v", turns)
	}
}

func TestReplayActivitiesKeepLineageAndSeekCandidateIdentities(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	id, _ := seedForkedConversation(t, s)
	mustNoError(t, s.UpsertActivity(ctx, id, "provider-n00", domain.ConversationActivity{
		ID: "persistent-ao-action", Kind: domain.ActivityKindAOAction, Status: domain.ActivityStatusCompleted,
		ProviderItemID: "persistent-ao-item",
	}, testNow))
	mustNoError(t, s.SettleTurn(ctx, id, "provider-n00", domain.TurnStateCancelled, "", testNow))
	full, err := s.LoadConversationSnapshot(ctx, id)
	mustNoError(t, err)
	turnIDs := []string{"turn-r00", "turn-c00", "turn-n00", "turn-r24", "turn-c24"}
	itemIDs := []string{"item-n01", "item-r24", "item-c24"}
	got, err := s.ConversationReplayActivities(ctx, id, turnIDs, itemIDs)
	mustNoError(t, err)
	var want []domain.ConversationActivity
	for _, activity := range full.Activities {
		if slices.Contains(turnIDs, activity.TurnID) || slices.Contains(itemIDs, activity.ProviderItemID) {
			want = append(want, activity)
		}
	}
	if len(want) != 4 || !reflect.DeepEqual(got, want) {
		t.Fatalf("candidate activities=%+v, want four visible matches=%+v", got, want)
	}
	empty, err := s.ConversationReplayActivities(ctx, id, nil, nil)
	mustNoError(t, err)
	if len(empty) != 0 {
		t.Fatalf("empty replay loaded %d activities", len(empty))
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ao.db"))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	probe := &lineageProbe{db: raw}
	_, err = gen.New(probe).SelectConversationReplayActivities(ctx, gen.SelectConversationReplayActivitiesParams{
		ConversationID: id, TurnIds: `["turn-n00"]`, ProviderItemIds: `["item-n01"]`,
	})
	mustNoError(t, err)
	plan := probe.plan(t)
	if strings.Contains(plan, "SEARCH conversation_activities USING INDEX idx_conversation_activities_order") {
		t.Errorf("replay scans every activity in the conversation:\n%s", plan)
	}
	if !strings.Contains(plan, "SEARCH by_turn USING INDEX idx_conversation_activities_turn_lineage (turn_id=?)") &&
		!strings.Contains(plan, "SEARCH by_turn USING INDEX idx_conversation_activities_turn_sequence (turn_id=?)") &&
		!strings.Contains(plan, "SEARCH by_turn USING INDEX idx_conversation_activities_turn (turn_id=?)") {
		t.Errorf("replay does not seek candidate turns:\n%s", plan)
	}
	if !strings.Contains(plan, "SEARCH by_item USING INDEX idx_conversation_activities_provider_item (conversation_id=? AND provider_item_id=?)") {
		t.Errorf("replay does not seek candidate provider items:\n%s", plan)
	}
}

func TestPersistentConversationQuestionsSeekPendingInputsOnActivePath(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	id, _ := seedForkedConversation(t, s)
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "ao.db")))
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Exec(`UPDATE conversation_activities
		SET kind = 'user_input', status = 'pending', detail_json = '{"persistentQuestion":true}'
		WHERE id IN ('activity-r00', 'activity-r24', 'activity-c00', 'activity-c24', 'activity-n00')`)
	mustNoError(t, err)
	probe := &lineageProbe{db: raw}
	for _, stage := range []string{"no statistics", "after ANALYZE"} {
		if stage == "after ANALYZE" {
			_, err = raw.Exec("ANALYZE")
			mustNoError(t, err)
		}
		questions, err := gen.New(probe).ListPersistentConversationQuestions(ctx, id)
		mustNoError(t, err)
		var got []string
		for _, question := range questions {
			got = append(got, question.ID)
		}
		if !slices.Equal(got, []string{"activity-r00", "activity-c00", "activity-n00"}) {
			t.Errorf("%s: visible questions = %v", stage, got)
		}
		if plan := probe.plan(t); !strings.Contains(plan, "(conversation_id=? AND kind=? AND status=?)") {
			t.Errorf("%s: persistent questions did not seek pending inputs:\n%s", stage, plan)
		}
	}
}

func seedSettledTurns(t testing.TB, db *sql.DB, id string, session domain.SessionID, count int) {
	t.Helper()
	_, err := db.Exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<?)
		INSERT INTO conversation_turns(id, conversation_id, handled_by_session_id, provider_turn_id, state, requested_at)
		SELECT 'past-'||n, ?, ?, 'provider-'||n, 'completed', ? FROM seq`, count, id, session, testNow)
	mustNoError(t, err)
}

func BenchmarkQueueLookup(b *testing.B) {
	for _, count := range []int{53306, 106612} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			dir := b.TempDir()
			s := sqlitetest.MustOpenAt(b, dir)
			ctx := b.Context()
			mustNoError(b, s.UpsertProject(ctx, domain.ProjectRecord{ID: "queue", Path: dir, RegisteredAt: testNow}))
			session, err := s.CreateSession(ctx, sampleRecord("queue"))
			mustNoError(b, err)
			conv, err := s.CreateConversation(ctx, "queue", domain.ConversationScopeSession, "queue", session.ID, testNow)
			mustNoError(b, err)
			db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "ao.db")))
			mustNoError(b, err)
			b.Cleanup(func() { _ = db.Close() })
			seedSettledTurns(b, db, conv.ID, session.ID, count)
			for b.Loop() {
				if _, err := s.NextQueuedTurn(ctx, conv.ID); !errors.Is(err, domain.ErrNoQueuedTurn) {
					b.Fatalf("empty queue: %v", err)
				}
			}
		})
	}
}

func TestQueueReadsSeekActiveTurnsAndInterruptTargets(t *testing.T) {
	ctx := t.Context()
	s, session, id, path := guardedConversationFixture(t)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	mustNoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	seedSettledTurns(t, db, id, session, 2000)
	_, err = db.Exec(`INSERT INTO conversation_messages(id, conversation_id, turn_id, sequence, role, origin, text, created_at, updated_at)
		SELECT id, conversation_id, id, rowid, 'user', 'human', 'past', requested_at, requested_at FROM conversation_turns`)
	mustNoError(t, err)
	_, err = db.Exec(`UPDATE conversations SET latest_sequence = (SELECT max(sequence) FROM conversation_messages) WHERE id = ?`, id)
	mustNoError(t, err)
	probe := &lineageProbe{db: db}
	q := gen.New(probe)
	checkQueue := func() {
		t.Helper()
		probe.requireSeek(t, "conversation_turns", "(state=? AND conversation_id=?)")
		probe.requireSeek(t, "conversation_messages", "(turn_id=?")
		probe.requireSeek(t, "interrupt_target", "(conversation_id=? AND provider_turn_id=?)")
	}
	for _, stage := range []string{"fresh", "analyzed"} {
		if stage == "analyzed" {
			_, err := db.Exec("ANALYZE")
			mustNoError(t, err)
		}
		running, err := q.ListVisibleRunningTurnsForConversation(ctx, id)
		mustNoError(t, err)
		probe.requireSeek(t, "conversation_turns", "(state=? AND conversation_id=?)")
		if len(running) != 0 {
			t.Fatalf("%s returned settled turns as running: %v", stage, running)
		}
		_, err = q.ListPendingConversationInterruptTurns(ctx, id)
		mustNoError(t, err)
		probe.requireSeek(t, "conversation_turns", "(state=? AND conversation_id=?)")
		mustNoError(t, q.FailReservedQueuedConversationTurns(ctx, gen.FailReservedQueuedConversationTurnsParams{
			ConversationID: id, CompletedAt: sql.NullTime{Time: testNow, Valid: true},
		}))
		probe.requireSeek(t, "reserved", "(state=? AND conversation_id=?)")
		if _, err := q.SelectNextQueuedConversationTurn(ctx, gen.SelectNextQueuedConversationTurnParams{ConversationID: id}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s empty queue: %v", stage, err)
		}
		checkQueue()
		rows, err := q.SelectQueuedConversationBatch(ctx, gen.SelectQueuedConversationBatchParams{ConversationID: id, BatchLimit: 1})
		mustNoError(t, err)
		checkQueue()
		if len(rows) != 0 {
			t.Fatalf("%s returned settled messages: %+v", stage, rows)
		}
	}
	mustNoError(t, s.AdoptProviderTurn(ctx, id, session, "gen-1", "live", "provider-live", testNow))
	for _, key := range []string{"one", "two", "three"} {
		_, err := s.AppendUserMessage(ctx, id, session, "gen-1", domain.ConversationMessage{
			ID: "message-" + key, ClientMessageID: key, Text: key, Origin: domain.MessageOriginHuman,
		}, key, testNow)
		mustNoError(t, err)
	}
	running, err := q.ListVisibleRunningTurnsForConversation(ctx, id)
	mustNoError(t, err)
	probe.requireSeek(t, "conversation_turns", "(state=? AND conversation_id=?)")
	if len(running) != 1 || running[0].ID != "live" || running[0].ProviderTurnID != "provider-live" {
		t.Fatalf("running turns = %v", running)
	}
	next, err := q.SelectNextQueuedConversationTurn(ctx, gen.SelectNextQueuedConversationTurnParams{ConversationID: id})
	mustNoError(t, err)
	checkQueue()
	rows, err := q.SelectQueuedConversationBatch(ctx, gen.SelectQueuedConversationBatchParams{ConversationID: id, BatchLimit: 1})
	mustNoError(t, err)
	checkQueue()
	if next.ID != "one" || len(rows) != 1 || rows[0].ID != next.ID {
		t.Fatalf("next turn = %s, limited batch = %+v", next.ID, rows)
	}
	batch, err := s.ClaimQueuedBatch(ctx, id, false, 1, testNow)
	mustNoError(t, err)
	if len(batch) != 1 || batch[0].TurnID != "one" {
		t.Fatalf("limited claim = %+v", batch)
	}
	pending, err := s.ListQueuedBatch(ctx, id, 0)
	mustNoError(t, err)
	if len(pending) != 2 || pending[0].TurnID != "two" || pending[1].TurnID != "three" {
		t.Fatalf("remaining batch = %+v", pending)
	}
}

func (p *lineageProbe) requireSeek(t *testing.T, alias, seek string) {
	t.Helper()
	plan := p.plan(t)
	for _, line := range strings.Split(plan, "\n") {
		if strings.HasPrefix(line, "SEARCH "+alias+" ") && strings.Contains(line, seek) {
			return
		}
	}
	t.Errorf("expected %s lookup by %s:\n%s", alias, seek, plan)
}

func TestSessionHistoryQueryPlan(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	id, _ := seedForkedConversation(t, s)
	raw, err := sql.Open("ao-sqlite", "file:"+filepath.Join(dir, "ao.db"))
	mustNoError(t, err)
	defer raw.Close()
	_, err = raw.Exec(`UPDATE conversation_turns SET state = 'recovered'`)
	mustNoError(t, err)
	probe := &lineageProbe{db: raw}
	q := gen.New(probe)
	for _, analyze := range []bool{false, true} {
		if analyze {
			_, err = raw.Exec(`ANALYZE`)
			mustNoError(t, err)
		}
		rows, err := q.SelectSessionHistoryPage(ctx, gen.SelectSessionHistoryPageParams{ConversationID: id, Whitespace: " ", PageOffset: 5, PageLimit: 1})
		mustNoError(t, err)
		if len(rows) != 1 || rows[0].Total != 20 || rows[0].Prompt.String != "prompt c04" {
			t.Fatalf("nested history page: %+v", rows)
		}
		if plan := probe.plan(t); !strings.Contains(plan, "SEARCH m USING INDEX idx_conversation_messages_branch (branch_id=?") ||
			!strings.Contains(plan, "(conversation_id=? AND sequence=?) LEFT-JOIN") {
			t.Errorf("history did not seek the active branches and page payloads:\n%s", plan)
		}
		_, err = q.SelectSessionHistoryMarkers(ctx, id)
		mustNoError(t, err)
		if plan := probe.plan(t); !strings.Contains(plan, "(conversation_id=? AND kind=?)") {
			t.Errorf("history did not seek system activities:\n%s", plan)
		}
	}
}

func TestConversationPageSeeksTurnsByPageOrActiveState(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	id, _ := seedForkedConversation(t, s)
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "ao.db"))+"?mode=ro")
	mustNoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	probe := &lineageProbe{db: raw}
	q := gen.New(probe)
	_, err = q.SelectConversationMessagesPage(ctx, gen.SelectConversationMessagesPageParams{ConversationID: id, BeforeSequence: 111, PageLimit: 5, PageBytes: 4096})
	mustNoError(t, err)
	probe.requireSeek(t, "discarded", "(id=?)")
	_, err = q.SelectConversationActivitiesPage(ctx, gen.SelectConversationActivitiesPageParams{ConversationID: id, BeforeSequence: 111, PageLimit: 5, PageBytes: 4096})
	mustNoError(t, err)
	probe.requireSeek(t, "discarded", "(id=?)")
	_, err = q.SelectConversationTurnsPage(ctx, gen.SelectConversationTurnsPageParams{ConversationID: id, OldestSequence: 101, BeforeSequence: 111})
	mustNoError(t, err)
	probe.requireSeek(t, "conversation_turns", "(id=?)")
	probe.requireSeek(t, "active", "(state=? AND conversation_id=?)")
	_, err = q.ListConversationBatchedTurnsInRange(ctx, gen.ListConversationBatchedTurnsInRangeParams{ConversationID: id, FromSequence: 101, BeforeSequence: 111})
	mustNoError(t, err)
	probe.requireSeek(t, "member", "(promoted_to_turn_id=?)")
}

func TestLineageTurnQueriesAreBoundByConversation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	conversationID, visible := seedForkedConversation(t, s)
	path := "file:" + filepath.ToSlash(filepath.Join(dir, "ao.db"))

	openProbe := func() *lineageProbe {
		db, err := sql.Open("sqlite", path+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatalf("open probe connection: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return &lineageProbe{db: db}
	}

	// Exercise statistics and the fallback when the fork's turn indexes are absent.
	for _, stage := range []string{"no statistics", "after ANALYZE", "without turn indexes"} {
		if stage != "no statistics" {
			writer, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
			if err != nil {
				t.Fatalf("open analyze connection: %v", err)
			}
			t.Cleanup(func() { _ = writer.Close() })
			if stage == "without turn indexes" {
				for _, table := range []string{"messages", "activities"} {
					if _, err := writer.Exec("DROP INDEX idx_conversation_" + table + "_turn_sequence"); err != nil {
						t.Fatalf("drop test database turn index: %v", err)
					}
				}
			}
			if _, err := writer.Exec("ANALYZE"); err != nil {
				t.Fatalf("ANALYZE: %v", err)
			}
			_ = writer.Close()
		}
		probe := openProbe()
		q := gen.New(probe)
		statements := map[string]func() error{
			"SelectConversationTurns": func() error {
				_, err := q.SelectConversationTurns(ctx, conversationID)
				return err
			},
			"SelectConversationTurnsPage": func() error {
				_, err := q.SelectConversationTurnsPage(ctx, gen.SelectConversationTurnsPageParams{
					ConversationID: conversationID, OldestSequence: 0, BeforeSequence: 1 << 40,
				})
				return err
			},
			"SelectLatestConversationTurn": func() error {
				_, err := q.SelectLatestConversationTurn(ctx, conversationID)
				return err
			},
			"ListVisibleRunningTurnsForConversation": func() error {
				_, err := q.ListVisibleRunningTurnsForConversation(ctx, conversationID)
				return err
			},
		}
		for name, run := range statements {
			t.Run(stage+"/"+name, func(t *testing.T) {
				if err := run(); err != nil {
					t.Fatalf("%s: %v", name, err)
				}

				// Plan: seek this conversation or a globally unique turn, never scan.
				plan := probe.plan(t)
				for _, table := range []string{"lineage_message", "lineage_activity"} {
					found := false
					for _, line := range strings.Split(plan, "\n") {
						if !strings.Contains(line, table) {
							continue
						}
						found = true
						turnSeek := strings.Contains(line, "(turn_id=? AND sequence<?)") || strings.Contains(line, "(turn_id=? AND conversation_id=? AND sequence<?)")
						if !strings.HasPrefix(line, "SEARCH "+table+" ") || !turnSeek || strings.Contains(line, "AUTOMATIC") || strings.Contains(line, "ANY(") {
							t.Errorf("%s does not seek the turn's own rows: %q\nfull plan:\n%s", table, line, plan)
						}
					}
					if !found {
						t.Errorf("plan has no %s lookup:\n%s", table, plan)
					}
				}

				// Results: dropping the bound gives the statement as it was, and
				// both return the same rows on a forked conversation.
				if strings.Count(probe.query, lineageMessageBound) != 1 || strings.Count(probe.query, lineageActivityBound) != 1 {
					t.Fatalf("%s does not carry the conversation_id bound on both lineage lookups", name)
				}
				unbound := strings.ReplaceAll(strings.ReplaceAll(probe.query, "AND "+lineageMessageBound, ""), "AND "+lineageActivityBound, "")
				if unbound == probe.query {
					t.Fatalf("could not rebuild the unbound statement for %s", name)
				}
				got, want := probe.rows(t, probe.query), probe.rows(t, unbound)
				if len(got) == 0 && name != "ListVisibleRunningTurnsForConversation" {
					t.Fatalf("%s returned no rows on a conversation with turns", name)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s rows differ with the conversation_id bound:\n got  %v\n want %v", name, got, want)
				}
			})
		}
	}

	// And the visible lineage itself is the nested branch's: root up to the
	// first fork, child up to the second, then the nested turns.
	snapshot, err := s.LoadConversationSnapshot(ctx, conversationID)
	if err != nil {
		t.Fatalf("LoadConversationSnapshot: %v", err)
	}
	got := make([]string, 0, len(snapshot.Turns))
	for _, turn := range snapshot.Turns {
		got = append(got, turn.ID)
	}
	if !reflect.DeepEqual(got, visible) {
		t.Fatalf("visible turns = %v, want %v", got, visible)
	}
}

// The repair pass lists the sources that still own an open (unattributed or
// merely inferred) event. The partial index (usage_source_id, id) holds exactly
// those events. Written as a join against usage_sources, the planner left that
// index for a scan of the sources plus the full usage_source index once
// sqlite_stat1 existed, reading every event of every source (+23 ms on a
// 32k-event database). This data set is too small to make the planner flip, so
// the test passes on the join form too: it pins the result (the 20 of 60 seeded
// sources that own an open event) and the plan shape, not the flip.
func TestLegacyUsageSourceListingReadsOnlyTheOpenAttributionIndex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	session := seedUsageSession(t, s, domain.HarnessClaudeCode)
	binding := mustUpsertUsageBinding(t, s, session, now, domain.UsageBindingRecord{
		NativeRootID: "root", InitialModelID: "claude-x", State: domain.UsageBindingActive,
	})

	const sources, eventsPerSource, openSources, openPerSource = 60, 60, 20, 20
	var open []int64
	for i := 0; i < sources; i++ {
		source := mustInsertUsageSource(t, s, now, domain.UsageSourceRecord{
			BindingID: binding.ID, Kind: domain.UsageSourceClaudeMain,
			NativeSessionID: fmt.Sprintf("child-%d", i), ArtifactPath: fmt.Sprintf("/tmp/claude/%d.jsonl", i),
			FileIdentity: fmt.Sprintf("dev:%d", i), State: domain.UsageSourcePending,
		})
		events := make([]domain.ModelUsageEvent, 0, eventsPerSource)
		for j := 0; j < eventsPerSource; j++ {
			event := anthropicUsageEvent(fmt.Sprintf("s%d-e%d", i, j), 5, 10, 5, 4)
			if i >= openSources || j >= openPerSource {
				event.BillingProviderID = "anthropic"
				event.BillingProviderSource = domain.UsageBillingProviderObserved
			}
			events = append(events, event)
		}
		if i < openSources {
			open = append(open, source.ID)
		}
		mustNoError(t, s.ApplyUsageChunk(ctx, source.ID, 0, source.UpdatedAt, domain.SourceCursorState{
			ByteOffset: 10, State: domain.UsageSourceActive, UpdatedAt: now,
		}, events), "seed events")
	}
	path := "file:" + filepath.ToSlash(filepath.Join(dir, "ao.db"))

	for _, stage := range []string{"no statistics", "after ANALYZE"} {
		if stage == "after ANALYZE" {
			writer, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
			mustNoError(t, err)
			_, err = writer.Exec("ANALYZE")
			mustNoError(t, err, "ANALYZE")
			_ = writer.Close()
		}
		db, err := sql.Open("sqlite", path+"?mode=ro&_pragma=busy_timeout(5000)")
		mustNoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		probe := &lineageProbe{db: db}
		ids, err := gen.New(probe).ListLegacyUsageSourceIDs(ctx)
		mustNoError(t, err, "ListLegacyUsageSourceIDs")
		if !reflect.DeepEqual(ids, open) {
			t.Fatalf("%s: legacy sources = %v, want %v", stage, ids, open)
		}
		plan := probe.plan(t)
		if !strings.Contains(plan, "idx_model_usage_events_open_attribution") || strings.Contains(plan, "idx_model_usage_events_usage_source") {
			t.Errorf("%s: the listing does not use the open-attribution index alone:\n%s", stage, plan)
		}
	}
}
