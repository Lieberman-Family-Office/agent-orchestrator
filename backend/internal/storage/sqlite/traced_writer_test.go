package sqlite

import (
	"testing"

	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func TestTracedWriterNamesEveryStatement(t *testing.T) {
	trace := sqlitestore.NewWriteTrace()
	db, err := openTracedWriter("ao-sqlite", ":memory:", trace)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("\n  CREATE TABLE\n  sample(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("-- name: InsertSample :exec\nINSERT INTO sample VALUES (?)", 7); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var id int
	if err := db.QueryRow("-- name: SelectSample :one\nSELECT id FROM sample").Scan(&id); err != nil || id != 7 {
		t.Fatalf("id = %d, err = %v", id, err)
	}
	steps := trace.Steps()
	for _, name := range []string{"CREATE TABLE sample(id INTEGER)", "begin", "InsertSample", "commit", "SelectSample"} {
		if steps[name] <= 0 {
			t.Errorf("no time recorded for %q in %v", name, steps)
		}
	}
	if len(steps) != 5 {
		t.Errorf("steps = %v, want five", steps)
	}
}
