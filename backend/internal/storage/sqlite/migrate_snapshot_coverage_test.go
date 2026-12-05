package sqlite

import "testing"

func TestSnapshotCoverageLegacyTurnMigration(t *testing.T) {
	db := openMigratedDatabaseCopyNoForeignKeys(t, 20261204185837880)
	mustExec(t, db, `INSERT INTO conversation_turns (id,conversation_id,handled_by_session_id,branch_id,state,requested_at) VALUES ('old','conv','session','branch','completed',CURRENT_TIMESTAMP)`)
	upTo(t, db, 20261205050558923)
	var state, reason string
	if err := db.QueryRow(`SELECT snapshot_coverage,snapshot_reason FROM conversation_turns WHERE id='old'`).Scan(&state, &reason); err != nil || state != "unknown" || reason != "" {
		t.Fatalf("migrated observation = %q/%q, err=%v", state, reason, err)
	}
}
