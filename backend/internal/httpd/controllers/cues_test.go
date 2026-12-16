package controllers_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	cuesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/cue"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/shellterm"
)

type fakeCueService struct {
	gotProject domain.ProjectID
	gotCueID   domain.CueID
	gotInvoke  cuesvc.InvokeInput
	err        error
}

func (f *fakeCueService) Create(_ context.Context, projectID domain.ProjectID, input cuesvc.Input) (domain.Cue, error) {
	f.gotProject = projectID
	return domain.Cue{ID: "cue-a", ProjectID: projectID, Name: input.Name, Type: input.Type, Command: input.Command}, f.err
}

func (f *fakeCueService) List(_ context.Context, projectID domain.ProjectID) ([]domain.Cue, error) {
	f.gotProject = projectID
	return nil, f.err
}

func (f *fakeCueService) Get(_ context.Context, cueID domain.CueID) (domain.Cue, error) {
	f.gotCueID = cueID
	return domain.Cue{ID: cueID, ProjectID: "api", Type: domain.CueTypeAgent, Prompt: "Review"}, f.err
}

func (f *fakeCueService) Update(_ context.Context, cueID domain.CueID, input cuesvc.Input) (domain.Cue, error) {
	f.gotCueID = cueID
	return domain.Cue{ID: cueID, Name: input.Name, Type: input.Type, Prompt: input.Prompt}, f.err
}

func (f *fakeCueService) Delete(_ context.Context, cueID domain.CueID) error {
	f.gotCueID = cueID
	return f.err
}

func (f *fakeCueService) Invoke(_ context.Context, cueID domain.CueID, input cuesvc.InvokeInput) (cuesvc.InvokeResult, error) {
	f.gotCueID, f.gotInvoke = cueID, input
	if input.Shell != "" {
		return cuesvc.InvokeResult{Kind: domain.CueTypeCommand, Terminal: &shellterm.ShellTerminal{HandleID: "shellterm-cue"}}, f.err
	}
	return cuesvc.InvokeResult{Kind: domain.CueTypeAgent, SessionID: "worker"}, f.err
}

func cueRouter(svc controllers.CueService) http.Handler {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{Cues: svc}, httpd.ControlDeps{})
}

func TestCuesAPILocalOnly(t *testing.T) {
	svc := &fakeCueService{}
	router := cueRouter(svc)
	for _, tc := range []struct {
		method, path, body string
		status             int
		response           string
	}{
		{"GET", "/api/v1/projects/%61pi/cues", "", 200, `"cues":[]`},
		{"POST", "/api/v1/projects/api/cues", `{"name":"Tests","type":"command","command":"pnpm test"}`, 201, `"command":"pnpm test"`},
		{"GET", "/api/v1/cues/cue-a", "", 200, `"prompt":"Review"`},
		{"PATCH", "/api/v1/cues/cue-a", `{"name":"Test","type":"agent","prompt":"Explain"}`, 200, `"prompt":"Explain"`},
		{"DELETE", "/api/v1/cues/cue-a", "", 204, ""},
		{"POST", "/api/v1/cues/cue-a/invoke", "", 200, `"sessionId":"worker"`},
		{"POST", "/api/v1/cues/cue-a/invoke", `{"sessionId":"api-1","shell":"pwsh"}`, 200, `"handleId":"shellterm-cue"`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			*svc = fakeCueService{}
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Host = "127.0.0.1"
			if !httpd.IsLANControlBlockedPathForTest(req.URL.Path) {
				t.Fatal("the LAN listener did not block this path")
			}
			remote := httptest.NewRecorder()
			router.ServeHTTP(remote, req.WithContext(requestscope.WithLAN(req.Context())))
			if remote.Code != http.StatusNotFound || svc.gotCueID != "" || svc.gotProject != "" {
				t.Fatalf("LAN: status=%d service=%+v", remote.Code, svc)
			}
			local := httptest.NewRecorder()
			router.ServeHTTP(local, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			if local.Code != tc.status || !strings.Contains(local.Body.String(), tc.response) {
				t.Fatalf("loopback: status=%d body=%s", local.Code, local.Body.String())
			}
			if strings.HasPrefix(tc.path, "/api/v1/projects/") {
				if svc.gotProject != "api" {
					t.Fatalf("project=%q", svc.gotProject)
				}
			} else if svc.gotCueID != "cue-a" {
				t.Fatalf("cue=%q", svc.gotCueID)
			}
			if strings.HasSuffix(tc.path, "/invoke") {
				want := cuesvc.InvokeInput{AllowDirectCommand: true}
				if tc.body != "" {
					want.SessionID, want.Shell = "api-1", "pwsh"
				}
				if svc.gotInvoke != want {
					t.Fatalf("invoke=%+v, want %+v", svc.gotInvoke, want)
				}
			}
		})
	}
}

func TestCuesAPIRejectsInvalidBodiesBeforeDispatch(t *testing.T) {
	svc := &fakeCueService{}
	router := cueRouter(svc)
	const invoke = "/api/v1/cues/cue-a/invoke"
	for _, tc := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"POST", invoke, `null`, 400, "INVALID_JSON"},
		{"POST", invoke, `{"sessionId":null}`, 400, "INVALID_SESSION_ID"},
		{"POST", invoke, `{"sessionId":"  "}`, 400, "INVALID_SESSION_ID"},
		{"POST", invoke, `{"sessionId":42}`, 400, "INVALID_SESSION_ID"},
		{"POST", invoke, `{} {}`, 400, "INVALID_JSON"},
		{"POST", invoke, `{}` + strings.Repeat(" ", (4<<10)-1), 413, "CUE_BODY_TOO_LARGE"},
		{"POST", "/api/v1/projects/api/cues", `{}` + strings.Repeat(" ", (128<<10)-1), 413, "CUE_BODY_TOO_LARGE"},
		{"PATCH", "/api/v1/cues/cue-a", `{} x`, 400, "INVALID_JSON"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) || svc.gotCueID != "" || svc.gotProject != "" {
			t.Fatalf("%s %s: status=%d body=%s service=%+v", tc.method, tc.path, w.Code, w.Body.String(), svc)
		}
	}
}

func TestCuesAPIPropagatesServiceConflict(t *testing.T) {
	svc := &fakeCueService{err: apierr.Conflict("CUE_TARGET_UNAVAILABLE", "Cannot send", nil)}
	w := httptest.NewRecorder()
	cueRouter(svc).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/cues/cue-a/invoke", strings.NewReader(`{"sessionId":"gone"}`)))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "CUE_TARGET_UNAVAILABLE") || svc.gotInvoke.SessionID != "gone" {
		t.Fatalf("status=%d body=%s target=%q", w.Code, w.Body.String(), svc.gotInvoke.SessionID)
	}
}
