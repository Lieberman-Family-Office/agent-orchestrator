package sqlite

import (
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestAnthropicNativeMigrationPreservesForkSessions(t *testing.T) {
	const prior = 20261205063023334
	const native = 20261209222417869
	db := openMigratedDatabaseCopy(t, prior)
	mustExec(t, db, `INSERT INTO projects (id, path, registered_at) VALUES ('p', '/p', CURRENT_TIMESTAMP)`)
	const insert = `INSERT INTO sessions (id, project_id, num, harness, branch, created_at, updated_at, activity_last_at) VALUES (?, 'p', ?, ?, 'work', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`
	mustExec(t, db, insert, "existing", 1, "claude-code")
	reject := func(harness string) {
		t.Helper()
		if _, err := db.Exec(insert, "invalid", 3, harness); err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Fatalf("insert %s: got %v, want CHECK failure", harness, err)
		}
	}
	reject("anthropic-native")
	upTo(t, db, native)
	mustExec(t, db, insert, "native", 2, "anthropic-native")
	reject("unknown-agent")
	gooseMu.Lock()
	err := goose.DownTo(db, "migrations", prior)
	gooseMu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("downgrade with native session: got %v, want CHECK failure", err)
	}
	var preserved int
	if err := db.QueryRow(`SELECT count(*) FROM sessions WHERE project_id = 'p' AND branch = 'work' AND ((id = 'existing' AND harness = 'claude-code') OR (id = 'native' AND harness = 'anthropic-native'))`).Scan(&preserved); err != nil || preserved != 2 {
		t.Fatalf("preserved sessions = %d, err = %v; want 2", preserved, err)
	}
	mustExec(t, db, `UPDATE sessions SET harness = 'codex' WHERE id = 'native'`)
	downTo(t, db, prior)
	reject("anthropic-native")
	var integrity string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity = %q, err = %v", integrity, err)
	}
}
