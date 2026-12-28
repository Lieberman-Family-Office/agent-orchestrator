//go:build desktopboundary && !windows

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The renderer drives the skip, setup reminder and task creation. The Go harness
// owns the daemon, git repository and provider receipt independently of the UI.
func TestSkippedSetupFirstTask(t *testing.T) {
	buildDaemon(t) // Build with the runner's Go cache before isolating HOME.
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	signedIn := filepath.Join(home, "signed-in")
	t.Setenv("AO_FIRST_TASK_SIGN_IN", signedIn)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if _, err := os.Stat(signedIn); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"fixture-model"}]}`)
	}))
	t.Cleanup(provider.Close)
	settings, err := json.Marshal(map[string]any{"env": map[string]string{"ANTHROPIC_BASE_URL": provider.URL, "ANTHROPIC_API_KEY": "fixture-only"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	for name, script := range map[string]string{
		"claude": `#!/bin/sh
case "$1" in
 auth)
  if [ -f "$AO_FIRST_TASK_SIGN_IN" ]; then
   printf '%s\n' '{"loggedIn":true,"authMethod":"api_key","apiProvider":"firstParty"}'
  else
   printf '%s\n' '{"loggedIn":false,"apiProvider":"firstParty"}'
  fi ;;
 --version) printf '2.1.327 (Claude Code)\n' ;;
 *) exit 2 ;;
esac
`,
		"claude-acp": "#!/bin/sh\nexec \"$AO_E2E_TEST_BINARY\" -test.run='^TestFakeApprovalACP$'\n",
	} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(home, "provider-calls")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AO_E2E_TEST_BINARY", testBinary)
	t.Setenv("AO_E2E_FAKE_APPROVAL_ACP", "1")
	t.Setenv("AO_E2E_ACP_CALLS", calls)
	t.Setenv("AO_CLAUDE_ACP_COMMAND", filepath.Join(binDir, "claude-acp"))
	t.Setenv("CLAUDE_MODEL_CONFIG", `{"availableModels":["fixture-model"]}`)
	t.Setenv("AO_HARNESS_UPDATE_CHECKS", "off")
	rendererPort := strconv.Itoa(freePort(t))
	t.Setenv("AO_ALLOWED_ORIGINS", "http://127.0.0.1:"+rendererPort)
	d := startDaemon(t, t.TempDir())
	d.mustCall("PATCH", "/settings/session-interface", http.StatusOK, map[string]any{"defaultSessionMode": "chat"}, nil)
	brief := "Hand this disposable first task to the worker."
	cmd := exec.Command("./node_modules/.bin/playwright", "test", "skipped-setup-first-task.spec.ts", "--workers=1", "--retries=0")
	cmd.Dir = "../../frontend"
	cmd.Env = append(os.Environ(), "AO_E2E_PORT="+rendererPort, "AO_FIRST_TASK_DAEMON_PORT="+strconv.Itoa(d.port),
		"AO_FIRST_TASK_REPO="+newProjectRepo(t, "first-task"), "AO_FIRST_TASK_BRIEF="+brief)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("desktop flow: %v\n%s\n%s", err, output, d.tailLog())
	}
	var list struct {
		Sessions []struct{ ID, Kind, Harness, Mode string }
	}
	d.mustCall("GET", "/sessions", http.StatusOK, nil, &list)
	if len(list.Sessions) != 1 || list.Sessions[0].Kind != "worker" || list.Sessions[0].Harness != "claude-code" || list.Sessions[0].Mode != "chat" {
		t.Fatalf("want exactly one Claude chat worker, got %+v", list.Sessions)
	}
	id := list.Sessions[0].ID
	s := d.awaitConversation(id, 30*time.Second, "provider approval", func(s snapshot) bool { _, ok := s.pendingApproval(); return ok })
	approval, _ := s.pendingApproval()
	d.mustCall("POST", "/sessions/"+id+"/conversation/approvals/"+approval.RequestID+"/resolve", http.StatusNoContent, map[string]any{"decisionId": "allow"}, nil)
	d.awaitConversation(id, 30*time.Second, "one completed first turn", func(s snapshot) bool {
		return len(s.Turns) == 1 && s.Turns[0].State == "completed" && s.Controller == "ready"
	})
	receipt, err := os.ReadFile(calls)
	encoded, _ := json.Marshal(brief)
	if err != nil || strings.Count(string(receipt), "session/prompt\n") != 1 || strings.Count(string(receipt), "prompt-text:"+string(encoded)+"\n") != 1 {
		t.Fatalf("want one worker delivery of the exact brief: %v\n%s", err, receipt)
	}
}
