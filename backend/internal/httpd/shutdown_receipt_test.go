package httpd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/shutdownreceipt"
)

func TestShutdownAcceptancePersistsInterruptedAttempt(t *testing.T) {
	t.Setenv("AO_OWNER", "app")
	dir := t.TempDir()
	srv, err := NewWithDeps(config.Config{Host: "127.0.0.1", AppRunID: "fixture"}, discardLogger(), nil, APIDeps{})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.listen.Close()
	if srv.listen6 != nil {
		defer srv.listen6.Close()
	}
	var attempt *shutdownreceipt.Attempt
	srv.SetShutdownRecorder(func(full bool) error {
		if !full {
			t.Fatal("wrong mode")
		}
		attempt, err = shutdownreceipt.Begin(dir, "full_quit", []shutdownreceipt.Resource{{Kind: "agent", ID: "fixture-worker"}}, true)
		return err
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/shutdown", strings.NewReader(`{"stopAgents":true,"appRunId":"fixture"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("acceptance=%d", w.Code)
	}
	read := func() shutdownreceipt.Receipt {
		var r shutdownreceipt.Receipt
		b, e := os.ReadFile(filepath.Join(dir, "last-shutdown.json"))
		if e != nil {
			t.Fatal(e)
		}
		if e = json.Unmarshal(b, &r); e != nil {
			t.Fatal(e)
		}
		return r
	}
	pending := read()
	if pending.Finished != nil || pending.AttemptID == "" || pending.Resources[0].Status != shutdownreceipt.Unverified {
		t.Fatalf("false completion: %+v", pending)
	}
	attempt.Record("agent", "fixture-worker", shutdownreceipt.Outcome(context.DeadlineExceeded))
	if read().Finished != nil {
		t.Fatal("partial result finalized attempt")
	}
	if err := attempt.Finish(); err != nil {
		t.Fatal(err)
	}
	// A provider close that ignored the first pass's deadline can return after Finish.
	attempt.Record("agent", "fixture-worker", shutdownreceipt.Stopped)
	final := read()
	if final.AttemptID != pending.AttemptID || final.Finished == nil || final.Resources[0].Status != shutdownreceipt.Unverified {
		t.Fatalf("unexpected finalized attempt: %+v", final)
	}
}
