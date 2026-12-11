package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type daemonCall struct{ method, path, query, body, bearer, caller string }

type fakeDaemon struct {
	mu     sync.Mutex
	calls  []daemonCall
	routes map[string]func() (int, string)
}

func (d *fakeDaemon) seen() []daemonCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]daemonCall(nil), d.calls...)
}

func (d *fakeDaemon) reads(path string) int {
	n := 0
	for _, call := range d.seen() {
		if call.method == http.MethodGet && call.path == path {
			n++
		}
	}
	return n
}

func fastWait(t *testing.T, poll time.Duration) {
	saved := [3]time.Duration{waitPollInterval, quietAfterWork, quietNeverWorked}
	waitPollInterval, quietAfterWork, quietNeverWorked = poll, poll, 4*poll
	t.Cleanup(func() { waitPollInterval, quietAfterWork, quietNeverWorked = saved[0], saved[1], saved[2] })
}

func (d *fakeDaemon) last(t *testing.T, method, path string) daemonCall {
	t.Helper()
	calls := d.seen()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].method == method && calls[i].path == path {
			return calls[i]
		}
	}
	t.Fatalf("no %s %s among %+v", method, path, calls)
	return daemonCall{}
}

const mcpInitialize = `{"jsonrpc":"2.0","id":"init","method":"initialize"}`

func startFakeDaemon(t *testing.T, routes map[string]func() (int, string)) *fakeDaemon {
	t.Helper()
	daemon := &fakeDaemon{routes: routes}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		daemon.mu.Lock()
		daemon.calls = append(daemon.calls, daemonCall{r.Method, r.URL.Path, r.URL.RawQuery, string(body), r.Header.Get("Authorization"), r.Header.Get("X-AO-Caller-Session")})
		daemon.mu.Unlock()
		respond, ok := daemon.routes[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"no route","code":"NOT_FOUND"}`)
			return
		}
		status, payload := respond()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(srv.Close)
	cfg := setConfigEnv(t)
	writeRunFileFor(t, cfg, srv)
	t.Setenv("AO_SESSION_ID", "ao-1")
	t.Setenv("AO_TOKEN", "")
	t.Setenv("AO_SHELL_TERMINAL", "")
	return daemon
}

func fixed(status int, payload string) func() (int, string) {
	return func() (int, string) { return status, payload }
}

func runMCPOpen(t *testing.T, want int, lines ...string) []mcpReply {
	t.Helper()
	return runMCPOpenThen(t, want, nil, lines...)
}

func runMCPOpenThen(t *testing.T, want int, beforeClose func(), lines ...string) []mcpReply {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	served := make(chan error, 1)
	go func() {
		served <- Serve(context.Background(), inR, outW, NewDaemonClient(), "test")
		_ = outW.Close()
	}()
	go func() {
		for _, line := range append([]string{mcpInitialize, `{"jsonrpc":"2.0","method":"notifications/initialized"}`}, lines...) {
			_, _ = io.WriteString(inW, line+"\n")
		}
	}()
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 1<<20), 1<<26)
	var replies []mcpReply
	for len(replies) < want && scanner.Scan() {
		var reply mcpReply
		if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
			t.Fatalf("reply %q: %v", scanner.Text(), err)
		}
		// Skip the initialize reply and server notifications.
		if reply.ID == nil || string(reply.ID) == `"init"` {
			continue
		}
		replies = append(replies, reply)
	}
	if beforeClose != nil {
		beforeClose()
	}
	_ = inW.Close()
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	if err := <-served; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return replies
}

func callTool(t *testing.T, tool string, args map[string]any) (string, bool) {
	t.Helper()
	replies := runMCPOpen(t, 1, mcpCall(tool, args))
	if len(replies) != 1 || replies[0].Error != nil || len(replies[0].Result.Content) != 1 {
		t.Fatalf("reply = %+v", replies)
	}
	result := replies[0].Result
	if !result.IsError && string(result.StructuredContent) != result.Content[0].Text {
		t.Fatalf("structured result %s differs from text %s", result.StructuredContent, result.Content[0].Text)
	}
	return result.Content[0].Text, result.IsError
}

func TestSessionWaitRequiresSessionScope(t *testing.T) {
	for id, shell := range map[string]string{"": "", "ao-1": "1"} {
		t.Setenv("AO_SESSION_ID", id)
		t.Setenv("AO_SHELL_TERMINAL", shell)
		replies := runMCP(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, mcpCall("session_wait", map[string]any{"sessionIds": []string{"ao-2"}}))
		for _, tool := range replies[0].Result.Tools {
			if tool.Name == "session_wait" {
				t.Fatal("offered an unscoped wait")
			}
		}
		if replies[1].Error == nil || replies[1].Error.Code != -32602 {
			t.Fatalf("unscoped call: %+v", replies[1])
		}
	}
}

func TestSessionWaitRejectsOutOfRangeTimeout(t *testing.T) {
	daemon := startFakeDaemon(t, nil)
	for _, timeout := range []any{0, 111, 2.5, "50"} {
		text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}, "timeoutSec": timeout})
		if !isError || !strings.Contains(text, "timeoutSec") || len(daemon.seen()) != 0 {
			t.Fatalf("invalid timeout %v: %s, calls: %v", timeout, text, daemon.seen())
		}
	}
}

func TestSessionWaitReturnsWhenEverySessionStops(t *testing.T) {
	fastWait(t, time.Millisecond)
	reads := 0
	startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": func() (int, string) {
			reads++
			if reads < 3 {
				return 200, `{"session":{"id":"ao-2","provisionState":"ready","activity":{"state":"active"}}}`
			}
			return 200, `{"session":{"id":"ao-2","provisionState":"ready","status":"needs_input","activity":{"state":"waiting_input"}}}`
		},
	})
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}})
	if isError || !strings.Contains(text, `"timedOut":false`) || !strings.Contains(text, `"status":"needs_input"`) {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	if reads != 4 {
		t.Errorf("reads = %d, want 4: two while it works, then two settled reads in a row", reads)
	}
}

func TestSessionWaitTimesOutWithoutStoppingTheSession(t *testing.T) {
	fastWait(t, 400*time.Millisecond)
	daemon := startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": fixed(200, `{"session":{"id":"ao-2","provisionState":"provisioning"}}`),
	})
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}, "timeoutSec": 1})
	if isError || !strings.Contains(text, `"timedOut":true`) {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	for _, call := range daemon.seen() {
		if call.method != "GET" {
			t.Errorf("a timeout changed something: %+v", call)
		}
	}
}

func TestSessionWaitHoldsForASessionThatHasNotStartedWorking(t *testing.T) {
	fastWait(t, 50*time.Millisecond)
	startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": fixed(200, `{"session":{"id":"ao-2","provisionState":"ready","activity":{"state":"idle"}}}`),
	})
	started := time.Now()
	if text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}}); isError || !strings.Contains(text, `"timedOut":false`) {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	if waited := time.Since(started); waited < quietNeverWorked {
		t.Errorf("returned after %s, want at least %s quiet for a session never seen working", waited, quietNeverWorked)
	}
}

func TestSessionWaitReportsAnUnreadableSessionAndKeepsTheOthers(t *testing.T) {
	fastWait(t, time.Millisecond)
	startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": fixed(200, `{"session":{"id":"ao-2","isTerminated":true}}`),
		"GET /api/v1/sessions/gone": fixed(404, `{"message":"session not found","code":"SESSION_NOT_FOUND"}`),
	})
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2", "gone"}})
	if isError || !strings.Contains(text, `"id":"ao-2"`) || !strings.Contains(text, `"id":"gone"`) || !strings.Contains(text, "session not found") {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
}

func TestSessionWaitHoldsWhileAChatTurnIsQueuedOrRunning(t *testing.T) {
	fastWait(t, time.Millisecond)
	turns := 0
	daemon := startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": fixed(200, `{"session":{"id":"ao-2","mode":"chat","provisionState":"ready","activity":{"state":"idle"}}}`),
		"GET /api/v1/sessions/ao-2/conversation": func() (int, string) {
			turns++
			switch {
			case turns <= 2:
				return 200, `{"turns":[{"state":"queued"}]}`
			case turns <= 4:
				return 200, `{"turns":[{"state":"completed"},{"state":"running"}]}`
			}
			return 200, `{"turns":[{"state":"completed"},{"state":"completed"}]}`
		},
	})
	if text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2", "ao-2"}}); isError || !strings.Contains(text, `"timedOut":false`) {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	if turns != 6 {
		t.Errorf("conversation reads = %d, want 6: four with a turn in flight, then two quiet", turns)
	}
	if got := daemon.last(t, "GET", "/api/v1/sessions/ao-2/conversation").query; got != "limit=1" {
		t.Errorf("conversation query = %q", got)
	}
}

func TestSessionWaitKeepsWaitingThroughADaemonError(t *testing.T) {
	fastWait(t, time.Millisecond)
	reads := 0
	startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": func() (int, string) {
			reads++
			if reads <= 3 {
				return 500, `{"message":"database is busy","code":"INTERNAL"}`
			}
			return 200, `{"session":{"id":"ao-2","isTerminated":true}}`
		},
	})
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}})
	if isError || !strings.Contains(text, `"timedOut":false`) || !strings.Contains(text, `"isTerminated":true`) || strings.Contains(text, "database is busy") {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	if reads != 5 {
		t.Errorf("reads = %d, want 5", reads)
	}
}

func TestSessionWaitDoesNotBlockOtherRequestsAndCanBeCancelled(t *testing.T) {
	fastWait(t, 5*time.Millisecond)
	daemon := startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": fixed(200, `{"session":{"id":"ao-2","provisionState":"provisioning"}}`),
	})
	polledWhileOpen := func() bool {
		before := len(daemon.seen())
		time.Sleep(200 * time.Millisecond)
		return len(daemon.seen()) > before
	}
	replies := runMCPOpenThen(t, 1, func() {
		if !polledWhileOpen() {
			t.Error("the wait is not polling while the ping was answered")
		}
	},
		mcpCall("session_wait", map[string]any{"sessionIds": []string{"ao-2"}, "timeoutSec": 110}),
		`{"jsonrpc":"2.0","id":8,"method":"ping"}`,
	)
	if len(replies) != 1 || string(replies[0].ID) != "8" {
		t.Fatalf("replies = %+v; a running wait must not hold a ping back", replies)
	}

	// The SDK still answers a cancelled call (with the wait's last result, or
	// an error if it never started); the client ignores that answer (MCP spec,
	// cancellation). The point is that the wait stops.
	replies = runMCPOpenThen(t, 3, func() {
		if polledWhileOpen() {
			t.Error("the wait still polls the daemon after notifications/cancelled, with stdin open")
		}
	},
		mcpCall("session_wait", map[string]any{"sessionIds": []string{"ao-2"}, "timeoutSec": 110}),
		`{"jsonrpc":"2.0","id":8,"method":"ping"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`,
		`{"jsonrpc":"2.0","id":9,"method":"ping"}`,
	)
	byID := map[string]mcpReply{}
	for _, reply := range replies {
		byID[string(reply.ID)] = reply
	}
	if len(byID) != 3 || byID["8"].Error != nil || byID["9"].Error != nil {
		t.Fatalf("replies = %+v; want both pings answered and the cancelled wait to end", replies)
	}
}

func TestSessionWaitReturnsForAChatSessionThatNeedsInput(t *testing.T) {
	fastWait(t, time.Millisecond)
	daemon := startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2":              fixed(200, `{"session":{"id":"ao-2","mode":"chat","status":"needs_input","provisionState":"ready","activity":{"state":"waiting_input"}}}`),
		"GET /api/v1/sessions/ao-2/conversation": fixed(200, `{"turns":[{"state":"running"}]}`),
	})
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}})
	if isError || !strings.Contains(text, `"timedOut":false`) || !strings.Contains(text, `"status":"needs_input"`) {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	if got := daemon.reads("/api/v1/sessions/ao-2"); got != 2 {
		t.Errorf("reads = %d, want 2", got)
	}
}

func TestSessionWaitDoesNotTrustAFailedTurnRead(t *testing.T) {
	fastWait(t, time.Millisecond)
	reads := 0
	startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": fixed(200, `{"session":{"id":"ao-2","mode":"chat","provisionState":"ready","activity":{"state":"idle"}}}`),
		"GET /api/v1/sessions/ao-2/conversation": func() (int, string) {
			reads++
			if reads <= 6 {
				return 500, `{"message":"database is busy","code":"INTERNAL"}`
			}
			return 200, `{"turns":[{"state":"completed"}]}`
		},
	})
	if text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}}); isError || !strings.Contains(text, `"timedOut":false`) {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	if reads != 8 {
		t.Errorf("turn reads = %d, want 8: six failed reads must not count as quiet", reads)
	}
}

func TestSessionWaitRefusesToWaitForItself(t *testing.T) {
	daemon := startFakeDaemon(t, nil)
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2", "ao-1"}})
	if !isError || !strings.Contains(text, "this session") || len(daemon.seen()) != 0 {
		t.Fatalf("isError = %v, calls = %+v, text = %s", isError, daemon.seen(), text)
	}
}

func TestSessionWaitReturnsForAChatSessionThatCannotWork(t *testing.T) {
	fastWait(t, time.Millisecond)
	for name, session := range map[string]string{
		"failed to start": `{"id":"ao-2","mode":"chat","provisionState":"failed","activity":{"state":"idle"}}`,
		"agent exited":    `{"id":"ao-2","mode":"chat","provisionState":"ready","activity":{"state":"exited"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			startFakeDaemon(t, map[string]func() (int, string){
				"GET /api/v1/sessions/ao-2":              fixed(200, `{"session":`+session+`}`),
				"GET /api/v1/sessions/ao-2/conversation": fixed(200, `{"turns":[{"state":"queued"}]}`),
			})
			if text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}, "timeoutSec": 5}); isError || !strings.Contains(text, `"timedOut":false`) {
				t.Fatalf("isError = %v, text = %s", isError, text)
			}
		})
	}
}

func TestSessionWaitTreatsABare404AsAMissingSession(t *testing.T) {
	fastWait(t, time.Millisecond)
	startFakeDaemon(t, map[string]func() (int, string){"GET /api/v1/sessions/gone": fixed(404, ``)})
	if text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"gone"}, "timeoutSec": 5}); isError || !strings.Contains(text, `"timedOut":false`) || !strings.Contains(text, "HTTP 404") {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
}

func TestSessionWaitHoldsWhileTheDaemonStillChecksASession(t *testing.T) {
	fastWait(t, 50*time.Millisecond)
	reads := 0
	var ready time.Time
	startFakeDaemon(t, map[string]func() (int, string){
		"GET /api/v1/sessions/ao-2": func() (int, string) {
			reads++
			if reads <= 4 {
				return 200, `{"session":{"id":"ao-2","provisionState":"ready","statusReadiness":"checking","activity":{"state":"idle"}}}`
			}
			if reads == 5 {
				ready = time.Now()
			}
			return 200, `{"session":{"id":"ao-2","provisionState":"ready","statusReadiness":"ready","activity":{"state":"idle"}}}`
		},
	})
	if text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}}); isError || !strings.Contains(text, `"timedOut":false`) || strings.Contains(text, "checking") {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	if quiet := time.Since(ready); ready.IsZero() || quiet < quietNeverWorked {
		t.Errorf("returned %s after the first ready read, want at least %s: reads while the daemon checks must not count as quiet", quiet, quietNeverWorked)
	}
}

func TestSessionWaitRefusesAnIdThatIsNotAString(t *testing.T) {
	daemon := startFakeDaemon(t, nil)
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []any{"ao-2", 7}})
	if !isError || !strings.Contains(text, "sessionIds") || len(daemon.seen()) != 0 {
		t.Fatalf("isError = %v, calls = %+v, text = %s", isError, daemon.seen(), text)
	}
}

func TestSessionWaitWakesOnASessionChangeBeforeTheFallback(t *testing.T) {
	fastWait(t, time.Hour)
	quietAfterWork = time.Millisecond
	saved := waitStreamFallback
	waitStreamFallback = time.Hour
	t.Cleanup(func() { waitStreamFallback = saved })
	var mu sync.Mutex
	reads, query := 0, ""
	changed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/events":
			mu.Lock()
			query = r.URL.RawQuery
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-changed:
				_, _ = io.WriteString(w, "id: 9\nevent: session_updated\ndata: {\"seq\":9,\"sessionId\":\"ao-2\",\"type\":\"session_updated\",\"payload\":{\"activity\":\"waiting_input\",\"provisionState\":\"ready\"}}\n\n")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
			}
			<-r.Context().Done()
		case "/api/v1/sessions/ao-2":
			mu.Lock()
			reads++
			first := reads == 1
			mu.Unlock()
			state := "waiting_input"
			if first {
				state = "active"
				time.AfterFunc(50*time.Millisecond, func() { close(changed) })
			}
			_, _ = io.WriteString(w, `{"session":{"id":"ao-2","provisionState":"ready","activity":{"state":"`+state+`"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, setConfigEnv(t), srv)
	t.Setenv("AO_SESSION_ID", "ao-1")
	t.Setenv("AO_TOKEN", "")
	t.Setenv("AO_SHELL_TERMINAL", "")

	started := time.Now()
	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}})
	if isError || !strings.Contains(text, `"timedOut":false`) || !strings.Contains(text, `"activity":"waiting_input"`) {
		t.Fatalf("isError = %v, text = %s", isError, text)
	}
	mu.Lock()
	defer mu.Unlock()
	if elapsed := time.Since(started); elapsed > 10*time.Second || reads != 3 || query != "after=latest" {
		t.Errorf("returned after %s with %d reads (stream query %q); want it woken by the change, not the hour-long fallback", elapsed, reads, query)
	}
}

func TestSessionWaitDoesNotLetAStalledStreamUseTheQuietWindow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/events":
			<-r.Context().Done()
		case "/api/v1/sessions/ao-2":
			_, _ = io.WriteString(w, `{"session":{"id":"ao-2","provisionState":"ready","activity":{"state":"blocked"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, setConfigEnv(t), srv)
	t.Setenv("AO_SESSION_ID", "ao-1")
	t.Setenv("AO_TOKEN", "")
	t.Setenv("AO_SHELL_TERMINAL", "")

	text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}, "timeoutSec": 3})
	if isError || !strings.Contains(text, `"timedOut":false`) {
		t.Fatalf("isError = %v, text = %s: a stream that never answers must leave the 2 s quiet window inside a 3 s wait", isError, text)
	}
}

func TestSessionWaitRechecksWhatTheStreamDoesNotReportAtThePollInterval(t *testing.T) {
	fastWait(t, 200*time.Millisecond)
	saved := waitStreamFallback
	waitStreamFallback = time.Hour
	t.Cleanup(func() { waitStreamFallback = saved })
	const chat = `{"id":"ao-2","mode":"chat","provisionState":"ready","activity":{"state":"idle"}}`
	for name, c := range map[string]struct{ first, then, turn string }{
		"a failed read":      {"", `{"id":"ao-2","isTerminated":true,"activity":{"state":"exited"}}`, ""},
		"a status check":     {`{"id":"ao-2","provisionState":"ready","statusReadiness":"checking","activity":{"state":"idle"}}`, `{"id":"ao-2","provisionState":"ready","statusReadiness":"ready","activity":{"state":"waiting_input"}}`, ""},
		"a queued chat turn": {chat, chat, "queued"},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			reads, turns := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/events":
					w.Header().Set("Content-Type", "text/event-stream")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "/api/v1/sessions/ao-2":
					mu.Lock()
					reads++
					body := c.then
					if reads == 1 {
						body = c.first
					}
					mu.Unlock()
					if body == "" {
						http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
						return
					}
					_, _ = io.WriteString(w, `{"session":`+body+`}`)
				case "/api/v1/sessions/ao-2/conversation":
					mu.Lock()
					turns++
					state := "cancelled"
					if turns == 1 {
						state = c.turn
					}
					mu.Unlock()
					_, _ = io.WriteString(w, `{"turns":[{"state":"`+state+`"}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, setConfigEnv(t), srv)
			t.Setenv("AO_SESSION_ID", "ao-1")
			t.Setenv("AO_TOKEN", "")
			t.Setenv("AO_SHELL_TERMINAL", "")

			text, isError := callTool(t, "session_wait", map[string]any{"sessionIds": []string{"ao-2"}, "timeoutSec": 5})
			if isError || !strings.Contains(text, `"timedOut":false`) {
				t.Fatalf("isError = %v, text = %s: the stream does not report this, so the wait must re-check it at the poll interval", isError, text)
			}
		})
	}
}
