package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	maxWaitSessions    = 20
	maxWaitSeconds     = 110
	defaultWaitSeconds = 50
)

var (
	waitPollInterval   = 2 * time.Second
	waitStreamFallback = 10 * time.Second
	quietAfterWork     = 2 * time.Second
	quietNeverWorked   = 8 * time.Second
)

func sessionPath(id, rest string) string { return "sessions/" + url.PathEscape(id) + rest }

var sessionWaitTool = map[string]any{
	"name": "session_wait", "title": "Wait for sessions", "description": "Waits until every listed session stops working. A timeout does not stop the sessions: timedOut is true and you can call it again. Chat sessions follow turn state; terminal sessions follow activity.",
	"inputSchema": map[string]any{"type": "object", "required": []string{"sessionIds"}, "properties": map[string]any{
		"sessionIds": map[string]any{"type": "array", "minItems": 1, "maxItems": maxWaitSessions, "items": map[string]any{"type": "string"}},
		"timeoutSec": map[string]any{"type": "integer", "minimum": 1, "maximum": maxWaitSeconds, "description": "Seconds to wait. Defaults to 50."},
	}},
	"annotations":  map[string]any{"title": "Wait for sessions", "readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
	"outputSchema": waitOutputSchema(),
}

func waitOutputSchema() map[string]any {
	fields := map[string]any{"isTerminated": map[string]string{"type": "boolean"}}
	for _, key := range strings.Fields("id displayName status statusReadiness activity kind harness mode model projectId branch provisionState provisionError lastTurnError lastEventAt error") {
		fields[key] = map[string]string{"type": "string"}
	}
	return map[string]any{"type": "object", "properties": map[string]any{"timedOut": map[string]string{"type": "boolean"}, "sessions": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": fields}}}}
}

func (s *server) waitResult(ctx context.Context, raw json.RawMessage) map[string]any {
	var args map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcpToolError(fmt.Errorf("invalid arguments: %w", err))
		}
	}
	value, err := callSessionWait(ctx, s, args)
	if err != nil {
		return mcpToolError(err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return mcpToolError(err)
	}
	encoded := bytes.TrimSpace(buf.Bytes())
	const limit = 48_000
	if len(encoded) > limit {
		return mcpToolError(fmt.Errorf("%s\n[cut: %d of %d bytes shown, so this is not complete JSON; narrow the request]", strings.ToValidUTF8(string(encoded[:limit]), ""), limit, len(encoded)))
	}
	return map[string]any{"content": []any{mcpText(string(encoded))}, "structuredContent": json.RawMessage(encoded)}
}

func sessionSettled(session map[string]any) bool {
	if terminated, _ := session["isTerminated"].(bool); terminated {
		return true
	}
	switch session["provisionState"] {
	case "failed":
		return true
	case "provisioning":
		return false
	}
	return session["activity"] != "active" && session["statusReadiness"] != "checking"
}

func (s *server) chatTurnInFlight(ctx context.Context, id string) (bool, error) {
	var conversation struct {
		Turns []struct {
			State string `json:"state"`
		} `json:"turns"`
	}
	if err := s.daemon.GetJSON(ctx, sessionPath(id, "/conversation?limit=1"), &conversation); err != nil {
		return false, err
	}
	for _, turn := range conversation.Turns {
		if turn.State == "queued" || turn.State == "running" {
			return true, nil
		}
	}
	return false, nil
}

func notFound(err error) bool {
	var status daemonStatusError
	return errors.As(err, &status) && status.status == http.StatusNotFound
}

func waitSessionIDs(args map[string]any) ([]string, error) {
	raw, _ := args["sessionIds"].([]any)
	ids := make([]string, 0, len(raw))
	for _, value := range raw {
		id, ok := value.(string)
		if id = strings.TrimSpace(id); !ok || id == "" {
			return nil, errors.New("sessionIds must contain only non-empty session ids")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 || len(ids) > maxWaitSessions {
		return nil, fmt.Errorf("sessionIds must list 1 to %d sessions", maxWaitSessions)
	}
	if caller := callerSession(); slices.Contains(ids, caller) {
		return nil, fmt.Errorf("sessionIds lists this session (%s), which works for as long as this call runs; list only other sessions", caller)
	}
	return ids, nil
}

func callSessionWait(ctx context.Context, s *server, args map[string]any) (any, error) {
	ids, err := waitSessionIDs(args)
	if err != nil {
		return nil, err
	}
	timeout := defaultWaitSeconds
	if value := args["timeoutSec"]; value != nil {
		n, ok := value.(float64)
		if !ok || math.Trunc(n) != n || n < 1 || n > maxWaitSeconds {
			return nil, fmt.Errorf("timeoutSec must be an integer from 1 to %d", maxWaitSeconds)
		}
		timeout = int(n)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	recheck := waitPollInterval
	wake := openSessionWakes(ctx, ids, func(ctx context.Context) (io.ReadCloser, error) {
		return s.daemon.Stream(ctx, "events?after=latest")
	})
	if wake != nil {
		recheck = waitStreamFallback
	}
	quietSince, worked := map[string]time.Time{}, map[string]bool{}
	var lastRound []map[string]any
	for {
		round := make([]map[string]any, 0, len(ids))
		done, next := true, recheck
		for _, id := range ids {
			var response struct {
				Session map[string]any `json:"session"`
			}
			if err := s.daemon.GetJSON(ctx, sessionPath(id, ""), &response); err != nil {
				if ctx.Err() != nil {
					break
				}
				round = append(round, map[string]any{"id": id, "error": err.Error()})
				if !notFound(err) {
					delete(quietSince, id)
					done, next = false, min(next, waitPollInterval)
				}
				continue
			}
			summary := sessionSummary(response.Session)
			round = append(round, summary)
			busy, exact := !sessionSettled(summary), false
			activity := summary["activity"]
			if activity == "active" {
				worked[id] = true
			}
			switch {
			case busy:
			case activity == "waiting_input" || activity == "blocked" || activity == "exited" || summary["provisionState"] == "failed":
				exact = true
			case summary["mode"] == "chat" && summary["isTerminated"] != true:
				inFlight, err := s.chatTurnInFlight(ctx, id)
				switch {
				case err == nil:
					busy, exact = inFlight, true
				case !notFound(err):
					busy = true
				}
				if inFlight {
					worked[id] = true
				}
			}
			if busy {
				if activity != "active" && summary["provisionState"] != "provisioning" {
					next = min(next, waitPollInterval)
				}
				delete(quietSince, id)
				done = false
				continue
			}
			now := time.Now()
			if quietSince[id].IsZero() {
				quietSince[id] = now
			}
			needed := quietNeverWorked
			if exact || worked[id] || summary["isTerminated"] == true || summary["provisionState"] == "failed" {
				needed = quietAfterWork
			}
			if left := quietSince[id].Add(needed).Sub(now); left > 0 {
				done, next = false, min(next, left)
			}
		}
		if len(round) == len(ids) {
			lastRound = round
		}
		if ctx.Err() != nil {
			if lastRound == nil {
				lastRound = round
			}
			return map[string]any{"timedOut": true, "sessions": lastRound}, nil
		}
		if done {
			return map[string]any{"timedOut": false, "sessions": lastRound}, nil
		}
		select {
		case <-ctx.Done():
			return map[string]any{"timedOut": true, "sessions": lastRound}, nil
		case _, open := <-wake:
			if !open {
				wake, recheck = nil, waitPollInterval
			}
		case <-time.After(next):
		}
	}
}

func keep(source map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		if value, ok := source[key]; ok && value != nil && value != "" {
			out[key] = value
		}
	}
	return out
}

func sessionSummary(session map[string]any) map[string]any {
	out := keep(session, "id", "url", "displayName", "status", "kind", "harness", "mode", "model", "projectId", "branch",
		"isTerminated", "provisionState", "provisionError", "lastTurnError", "lastEventAt")
	if readiness, _ := session["statusReadiness"].(string); readiness != "" && readiness != "ready" {
		out["statusReadiness"] = readiness
	}
	if activity, ok := session["activity"].(map[string]any); ok {
		if state, _ := activity["state"].(string); state != "" {
			out["activity"] = state
		}
	}
	return out
}

const streamHandshake = 500 * time.Millisecond

// openSessionWakes reads the stream open returns with SessionWakes. It returns
// nil when open fails or has not returned within 0.5 s, or within half the time
// left before ctx's deadline; an open stream lasts until ctx ends.
func openSessionWakes(ctx context.Context, ids []string, open func(context.Context) (io.ReadCloser, error)) <-chan struct{} {
	handshake := streamHandshake
	if deadline, ok := ctx.Deadline(); ok {
		handshake = min(handshake, time.Until(deadline)/2)
	}
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(handshake, cancel)
	stream, err := open(ctx)
	if !timer.Stop() || err != nil {
		cancel()
		if err == nil {
			_ = stream.Close()
		}
		return nil
	}
	return sessionWakes(closeWith{stream, cancel}, ids)
}

type closeWith struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c closeWith) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

// SessionWakes reads a GET /api/v1/events stream until it ends. The channel
// gets a signal when the activity, termination or provisioning state of one of
// ids changes, and is closed with the stream.
func sessionWakes(stream io.ReadCloser, ids []string) <-chan struct{} {
	wake := make(chan struct{}, 1)
	go func() {
		defer close(wake)
		defer func() { _ = stream.Close() }()
		type state struct {
			activity, provision string
			terminated          bool
		}
		last := map[string]state{}
		scanner := bufio.NewScanner(stream)
		scanner.Buffer(nil, 1<<20)
		for scanner.Scan() {
			data, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:"))
			var event struct {
				SessionID string `json:"sessionId"`
				Payload   struct {
					Activity       *string `json:"activity"`
					IsTerminated   bool    `json:"isTerminated"`
					ProvisionState *string `json:"provisionState"`
				} `json:"payload"`
			}
			if !ok || json.Unmarshal(data, &event) != nil || !slices.Contains(ids, event.SessionID) || event.Payload.Activity == nil {
				continue
			}
			before, seen := last[event.SessionID]
			now := state{*event.Payload.Activity, before.provision, event.Payload.IsTerminated}
			if event.Payload.ProvisionState != nil {
				now.provision = *event.Payload.ProvisionState
			}
			if seen && now == before {
				continue
			}
			last[event.SessionID] = now
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}()
	return wake
}
