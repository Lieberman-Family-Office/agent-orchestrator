package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPlainSendReceipt(t *testing.T) {
	clearCallerEnv(t)
	t.Setenv("AO_SESSION_ID", "")
	const prompt = "synthetic-canary-content"
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"accepted", `{"ok":true,"sessionId":"s1","state":"accepted"}`, "accepted", 200},
		{"old daemon", `{"ok":true,"sessionId":"s1","message":"[via ao send] synthetic-canary-content"}`, "accepted", 200},
		{"legacy conflicting echo", `{"ok":true,"sessionId":"s1","message":"previous request"}`, "unknown", 200},
		{"legacy empty echo", `{"ok":true,"sessionId":"s1","message":""}`, "unknown", 200},
		{"legacy null echo", `{"ok":true,"sessionId":"s1","message":null}`, "unknown", 200},
		{"legacy absent echo", `{"ok":true,"sessionId":"s1"}`, "accepted", 200},
		{"receipt only empty echo", `{"ok":true,"sessionId":"s1","state":"accepted","message":""}`, "accepted", 200},
		{"modern conflicting echo", `{"ok":true,"sessionId":"s1","state":"accepted","message":"other prompt"}`, "unknown", 200},
		{"reflected diagnostic code", `{"code":"synthetic-canary","requestId":"content","message":"synthetic-canary-content"}`, "unknown", 409},
		{"reflected request ID", `{"code":"SESSION_COMPOSER_BUSY","requestId":"synthetic-canary"}`, "refused", 409},
		{"operation in progress", `{"code":"SESSION_OPERATION_IN_PROGRESS"}`, "refused", 409},
		{"controller not ready", `{"code":"CHAT_CONTROLLER_NOT_READY"}`, "refused", 409},
		{"controller server error", `{"code":"CHAT_CONTROLLER_NOT_READY"}`, "unknown", 500},
		{"wrong session", `{"ok":true,"sessionId":"s2","state":"accepted"}`, "unknown", 200},
		{"missing session", `{"ok":true,"state":"accepted"}`, "unknown", 200},
		{"missing ok", `{"sessionId":"s1","state":"accepted"}`, "unknown", 200},
		{"negative ok", `{"ok":false,"sessionId":"s1","state":"accepted"}`, "unknown", 200},
		{"future state", `{"ok":true,"sessionId":"s1","state":"acted"}`, "unknown", 200},
		{"null state", `{"ok":true,"sessionId":"s1","state":null}`, "unknown", 200},
		{"empty", ``, "unknown", 204},
		{"truncated", `{"ok":true,`, "unknown", 200},
		{"lost after write", ``, "unknown", 0},
		{"redirect", ``, "unknown", 307},
		{"server failure", `{"message":"synthetic-canary-content"}`, "unknown", 500},
		{"pane write unconfirmed", `{"code":"SESSION_DELIVERY_UNCONFIRMED"}`, "unknown", 409},
		{"handoff refusal", `{"code":"CHAT_INTERFACE_TRANSITION"}`, "refused", 409},
		{"trailing garbage", `{"ok":true,"sessionId":"s1","state":"accepted"}x`, "unknown", 200},
		{"timeout", `{"message":"synthetic-canary-content"}`, "unknown", 408},
		{"refusal", `{"code":"SESSION_COMPOSER_BUSY","message":"synthetic-canary-content"}`, "refused", 409},
	} {
		for _, format := range []string{"human", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				cfg := setConfigEnv(t)
				var writes atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/send") {
						http.NotFound(w, r)
						return
					}
					var req sendAPIRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Message != "[via ao send] "+prompt || !req.ReceiptOnly {
						t.Errorf("fixture did not receive the receipt-only submission: %v", err)
					}
					writes.Add(1)
					if r.URL.Path != "/api/v1/sessions/s1/send" {
						t.Error("redirect replayed the submission")
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if tc.status == 0 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
						return
					}
					if tc.status == 307 {
						w.Header().Set("Location", "/api/v1/sessions/s2/send")
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				t.Cleanup(srv.Close)
				writeRunFileFor(t, cfg, srv)
				args := []string{"send", "--session", "s1", "--message", prompt}
				if format == "json" {
					args = append(args, "--json")
				}
				out, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...)
				if writes.Load() != 1 {
					t.Errorf("submission POSTs=%d, want one", writes.Load())
				}
				if (tc.want == "accepted" && err != nil) || (tc.want != "accepted" && ExitCode(err) != 1) {
					t.Errorf("exit=%d, want state %s", ExitCode(err), tc.want)
				}
				diagnostic := stderr
				if err != nil {
					diagnostic += err.Error()
				}
				if tc.name == "operation in progress" && !strings.Contains(diagnostic, "SESSION_OPERATION_IN_PROGRESS") || tc.name == "reflected request ID" && !strings.Contains(diagnostic, "SESSION_COMPOSER_BUSY") {
					t.Error("known refusal code missing")
				}
				if strings.Contains(out+diagnostic, "synthetic-canary") || strings.Contains(out+diagnostic, "content") {
					t.Error("submitted content in CLI output")
				}
				if format == "json" {
					var receipt map[string]string
					if json.Unmarshal([]byte(out), &receipt) != nil || len(receipt) != 2 || receipt["sessionId"] != "s1" || receipt["state"] != tc.want {
						t.Errorf("unexpected machine receipt: %q", out)
					}
				} else if !strings.Contains(out+diagnostic, "s1") || !strings.Contains(out+diagnostic, tc.want) {
					t.Errorf("missing human receipt %s: %q", tc.want, out+diagnostic)
				}
			})
		}
	}
}
