package sqlite

import (
	"database/sql"
	"testing"
	"time"
)

func TestReportOriginalDueMigration(t *testing.T) {
	db := openMigratedDatabaseCopyNoForeignKeys(t, 20261126154409684)
	due := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	retry := due.Add(time.Minute)
	for _, row := range []struct {
		id, state  string
		attempts   int
		available  time.Time
		settlement any
	}{
		{"never-attempted", "checkpoint", 0, due, nil},
		{"legacy-retry", "checkpoint", 1, retry, nil},
		{"legacy-done", "done", 1, retry, due},
	} {
		if _, err := db.Exec(`INSERT INTO reports (id, session_id, project_id, state, note, created_at, available_at, settlement_deadline, delivery_attempts) VALUES (?, 's', 'p', ?, 'fixture', ?, ?, ?, ?)`, row.id, row.state, due.Add(-time.Hour), row.available, row.settlement, row.attempts); err != nil {
			t.Fatal(err)
		}
	}
	upTo(t, db, 20261204185837880)
	for _, id := range []string{"never-attempted", "legacy-retry", "legacy-done"} {
		var original sql.NullTime
		var available time.Time
		if err := db.QueryRow(`SELECT original_due_at, available_at FROM reports WHERE id = ?`, id).Scan(&original, &available); err != nil {
			t.Fatal(err)
		}
		wantAvailable := retry
		if id == "never-attempted" {
			wantAvailable = due
		}
		if !available.Equal(wantAvailable) || original.Valid != (id != "legacy-retry") || (original.Valid && !original.Time.Equal(due)) {
			t.Fatalf("%s original=%v available=%v", id, original, available)
		}
	}
}
