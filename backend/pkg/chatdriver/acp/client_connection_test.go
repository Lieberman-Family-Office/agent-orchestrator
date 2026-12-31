package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestInputAcceptanceReplayDoesNotWaitForHostRPC(t *testing.T) {
	clientR, clientW := io.Pipe()
	agentR, agentW := io.Pipe()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8), proc: &process{terminate: func() error { return nil }}}
	conv.conn = acpsdk.NewClientSideConnection(conv, clientW, agentR)
	t.Cleanup(func() { _ = clientR.Close(); _ = clientW.Close(); _ = agentR.Close(); _ = agentW.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	answer := ports.ChatInputResponse{Action: ports.ChatInputActionAccept, Content: map[string]any{"choice": "retained"}}
	result := make(chan ports.ChatInputResponse, 1)
	go func() {
		response, _ := conv.requestInput(ctx, "question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm, Schema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string"}}}})
		result <- response
	}()
	<-conv.events
	resolved := make(chan error, 1)
	go func() { resolved <- conv.ResolveInput(ctx, "question", answer) }()
	var command struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.NewDecoder(clientR).Decode(&command); err != nil {
		t.Fatal(err)
	}
	// Stop may reach an open form after its answer was submitted to the host.
	// The recorded answer, not the scan of pending questions, owns the callback.
	conv.cancelTurnInputs(conv.activeTurn)
	params, _ := json.Marshal(persistentInteractionCommand{RequestID: "question", EventID: "accepted-replay", Kind: persistentInteractionInput, ProviderPending: true, Input: &answer})
	replay, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": persistenthost.ACPInteractionCommandMethod, "params": json.RawMessage(params)})
	if _, err := agentW.Write(append(replay, '\n')); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-conv.events:
		if event.Kind != ports.ChatEventInputResolved {
			t.Fatalf("event=%+v", event)
		}
	case <-ctx.Done():
		t.Fatal("accepted notification blocked behind host RPC")
	}
	response, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": command.ID, "result": map[string]string{"eventId": "accepted-replay"}})
	if _, err := agentW.Write(append(response, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := <-resolved; err != nil {
		t.Fatal(err)
	}
	if got := <-result; got.Action != ports.ChatInputActionAccept {
		t.Fatalf("answer lost: %+v", got)
	}
}

func TestInputCancellationAndAnswerHaveOneOutcome(t *testing.T) {
	request := ports.ChatInputRequest{Mode: ports.ChatInputModeForm, Schema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string"}}}}
	answer := ports.ChatInputResponse{Action: ports.ChatInputActionAccept, Content: map[string]any{"choice": "retained"}}
	for range 100 {
		conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan ports.ChatInputResponse, 1)
		go func() {
			response, err := conv.requestInput(ctx, "question", request)
			if err != nil {
				response.Action = "error"
			}
			result <- response
		}()
		<-conv.events
		start := make(chan struct{})
		resolved := make(chan error, 1)
		go func() { <-start; resolved <- conv.ResolveInput(context.Background(), "question", answer) }()
		go func() { <-start; cancel() }()
		close(start)
		err := <-resolved
		response := <-result
		if err == nil && response.Action != ports.ChatInputActionAccept {
			t.Fatalf("acknowledged answer was lost to cancellation: %+v", response)
		}
		if err != nil && (!errors.Is(err, ports.ErrChatRequestNotPending) || response.Action != ports.ChatInputActionCancel) {
			t.Fatalf("outcome disagrees: error=%v response=%+v", err, response)
		}
		cancel()
	}
}

func TestSubagentQuestionCannotUseParentContinuation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conv := &conversation{harness: domain.HarnessClaudeCode, workerSafeBoundary: true, pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
	params := acpsdk.NewUnstableCreateElicitationRequestForm(acpsdk.UnstableElicitationSchema{Type: "object", Properties: map[string]any{
		"question_0":        map[string]any{"type": "string", "oneOf": []any{map[string]any{"const": "Blue"}}},
		"question_0_custom": map[string]any{"type": "string", "_meta": map[string]any{"_askUserQuestionCustomAnswer": map[string]any{"isCustomAnswer": true, "questionId": "question_0"}}},
	}})
	params.Form.Meta = map[string]any{"aoQuestionAgentId": "subagent-7", "aoQuestionParentToolUseId": "task-7", workerQuestionYieldMeta: "automatic-worker-deferral"}
	result := make(chan acpsdk.UnstableCreateElicitationResponse, 1)
	go func() { response, _ := conv.UnstableCreateElicitation(ctx, params); result <- response }()
	event := <-conv.events
	if event.Input.QuestionAgentID != "subagent-7" || event.Input.PersistentQuestion() {
		t.Fatalf("subagent owner was lost or parent fallback enabled: %+v", event.Input)
	}
	conv.yieldWorkerQuestions(1)
	if err := conv.ResolveInput(ctx, event.RequestID, ports.ChatInputResponse{Action: ports.ChatInputActionAccept, Content: map[string]any{"question_0": "Blue"}}); err != nil {
		t.Fatalf("original subagent callback stopped accepting its answer: %v", err)
	}
	if response := <-result; response.Accept == nil || response.Accept.Content["question_0"] != "Blue" {
		t.Fatalf("answer was not returned to originating callback: %+v", response)
	}
}

func TestWorkerYieldRecordsReceiptBeforeRetiringCallback(t *testing.T) {
	clientR, clientW := io.Pipe()
	agentR, agentW := io.Pipe()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8), proc: &process{terminate: func() error { return nil }}}
	conv.conn = acpsdk.NewClientSideConnection(conv, clientW, agentR)
	t.Cleanup(func() { _ = clientR.Close(); _ = clientW.Close(); _ = agentR.Close(); _ = agentW.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := conv.requestInput(ctx, "question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm, Message: "Which color?"}, &parkedInput{workerYield: make(chan struct{})})
		result <- err
	}()
	<-conv.events
	conv.yieldWorkerQuestions(1)
	var command struct {
		ID     json.RawMessage              `json:"id"`
		Params persistentInteractionCommand `json:"params"`
	}
	if err := json.NewDecoder(clientR).Decode(&command); err != nil {
		t.Fatal(err)
	}
	if command.Params.Kind != persistentInteractionQuestionDeferred || command.Params.Request == nil || command.Params.Request.Message != "Which color?" {
		t.Fatalf("host did not receive complete typed deferral: %+v", command.Params)
	}
	select {
	case err := <-result:
		t.Fatalf("native callback retired before host acceptance: %v", err)
	default:
	}
	if err := conv.ResolveInput(ctx, "question", ports.ChatInputResponse{Action: ports.ChatInputActionAccept}); errors.Is(err, ports.ErrChatQuestionDeferred) {
		t.Fatal("unaccepted receipt claimed proven deferral")
	}
	ack, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": command.ID, "result": map[string]string{"eventId": "host-deferral"}})
	if _, err := agentW.Write(append(ack, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, errWorkerQuestionYield) {
		t.Fatalf("accepted deferral lost: %v", err)
	}
	if event := <-conv.events; event.Kind != ports.ChatEventInputRequested || event.ProviderEventID != "question:question" {
		t.Fatalf("retained form not bound to host receipt: %+v", event)
	}
	if event := <-conv.events; event.ProviderEventID != "host-deferral" || len(event.Detail) != 0 {
		t.Fatalf("projection not bound to host receipt: %+v", event)
	}
}

func TestPersistentQuestionDeferralRestoresTypedProof(t *testing.T) {
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
	payload := json.RawMessage(`{"eventId":"durable-deferral","requestId":"question","kind":"question_deferred","providerPending":false,"request":{"Mode":"form","Message":"Which color?","Schema":{"type":"object","properties":{"question_0":{"type":"string","oneOf":[{"const":"Blue"}]},"question_0_custom":{"type":"string","_meta":{"_askUserQuestionCustomAnswer":{"isCustomAnswer":true,"questionId":"question_0"}}}}}}}`)
	if _, err := conv.HandleExtensionMethod(context.Background(), persistenthost.ACPInteractionCommandMethod, payload); err != nil {
		t.Fatalf("durable automatic deferral was not replayed: %v", err)
	}
	if err := conv.ResolveInput(context.Background(), "question", ports.ChatInputResponse{Action: ports.ChatInputActionAccept}); !errors.Is(err, ports.ErrChatQuestionDeferred) {
		t.Fatalf("adopted host lost typed deferral evidence: %v", err)
	}
	requested := <-conv.events
	if requested.Kind != ports.ChatEventInputRequested || requested.Input == nil || requested.Input.Message != "Which color?" {
		t.Fatalf("missing retained form: %+v", requested)
	}
	deferred := <-conv.events
	if deferred.RequestID != "question" || deferred.ProviderEventID != "durable-deferral" {
		t.Fatalf("missing stable durable receipt: %+v", deferred)
	}
}

func TestWorkerYieldDetachesWhenReceiptRecoveryFails(t *testing.T) {
	for _, withAnswer := range []bool{false, true} {
		t.Run(fmt.Sprint(withAnswer), func(t *testing.T) { testWorkerYieldDetachesWhenReceiptRecoveryFails(t, withAnswer) })
	}
}

func testWorkerYieldDetachesWhenReceiptRecoveryFails(t *testing.T, withAnswer bool) {
	clientR, clientW := io.Pipe()
	agentR, agentW := io.Pipe()
	var stopped atomic.Bool
	proc := &process{stdin: clientW, stdout: agentR, terminate: func() error { t.Error("replay recovery terminated the provider"); return nil }, stop: func() error {
		stopped.Store(true)
		_ = clientW.Close()
		_ = agentR.Close()
		return nil
	}}
	conv := newConversation(proc, slog.New(slog.NewTextHandler(io.Discard, nil)), "test", nil, nil)
	t.Cleanup(func() { _ = clientR.Close(); _ = agentW.Close(); _ = conv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := conv.requestInput(ctx, "question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm}, &parkedInput{workerYield: make(chan struct{})})
		result <- err
	}()
	<-conv.events
	decoder := json.NewDecoder(clientR)
	var command struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if withAnswer {
		answerCtx, cancelAnswer := context.WithCancel(ctx)
		resolved := make(chan error, 1)
		go func() {
			resolved <- conv.ResolveInput(answerCtx, "question", ports.ChatInputResponse{Action: ports.ChatInputActionAccept, Content: map[string]any{}})
		}()
		if err := decoder.Decode(&command); err != nil {
			t.Fatal(err)
		}
		conv.yieldWorkerQuestions(1)
		cancelAnswer()
		<-resolved
	} else {
		conv.yieldWorkerQuestions(1)
	}
	for {
		if err := decoder.Decode(&command); err != nil {
			t.Fatal(err)
		}
		if command.Method == persistenthost.ACPInteractionCommandMethod {
			break
		}
	}
	refused, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": command.ID, "error": map[string]any{"code": -32602, "message": "persistent interaction command changed"}})
	if _, err := agentW.Write(append(refused, '\n')); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil || !stopped.Load() || !conv.providerDetaching() {
			t.Fatalf("receipt failure did not detach for replay: err=%v stopped=%v", err, stopped.Load())
		}
	case <-ctx.Done():
		t.Fatal("receipt failure stranded the callback until cancellation")
	}
	for {
		select {
		case event, ok := <-conv.Events():
			if !ok {
				if !conv.ProviderRetained() {
					t.Fatal("recovery stream lost independent retained-provider state")
				}
				return
			}
			if event.Kind == ports.ChatEventControllerState && event.ControllerState == ports.ChatControllerStopped {
				if !event.ProviderRetained {
					t.Fatal("recovery detach would clean up retained running work")
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("recovery did not report its retained provider")
		}
	}
}

func TestWorkerYieldRecoversAnswerWhoseAcceptanceAckWasLost(t *testing.T) {
	clientR, clientW := io.Pipe()
	agentR, agentW := io.Pipe()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8), proc: &process{terminate: func() error { return nil }}}
	conv.conn = acpsdk.NewClientSideConnection(conv, clientW, agentR)
	t.Cleanup(func() { _ = clientR.Close(); _ = clientW.Close(); _ = agentR.Close(); _ = agentW.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	answer := ports.ChatInputResponse{Action: ports.ChatInputActionAccept, Content: map[string]any{"choice": "Blue"}}
	result := make(chan ports.ChatInputResponse, 1)
	go func() {
		response, _ := conv.requestInput(ctx, "question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm, Schema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string"}}}}, &parkedInput{workerYield: make(chan struct{})})
		result <- response
	}()
	<-conv.events
	answerCtx, cancelAnswer := context.WithCancel(ctx)
	resolved := make(chan error, 1)
	go func() { resolved <- conv.ResolveInput(answerCtx, "question", answer) }()
	decoder := json.NewDecoder(clientR)
	var first struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := decoder.Decode(&first); err != nil {
		t.Fatal(err)
	}
	// The fake host retained first.Params. Its acceptance ACK loses the race.
	conv.yieldWorkerQuestions(1)
	cancelAnswer()
	if err := <-resolved; err == nil {
		t.Fatal("answer cancellation should precede host ACK")
	}
	var retry struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	for {
		if err := decoder.Decode(&retry); err != nil {
			t.Fatal(err)
		}
		if retry.Method == persistenthost.ACPInteractionCommandMethod {
			break
		}
	}
	if !bytes.Equal(first.Params, retry.Params) {
		t.Fatalf("worker deferral overwrote uncertain accepted answer: first=%s retry=%s", first.Params, retry.Params)
	}
	ack, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": retry.ID, "result": map[string]string{"eventId": "same-answer-acceptance"}})
	if _, err := agentW.Write(append(ack, '\n')); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got.Action != ports.ChatInputActionAccept || got.Content["choice"] != "Blue" {
		t.Fatalf("retained answer was stranded or replaced: %+v", got)
	}
	if event := <-conv.events; event.Kind != ports.ChatEventInputResolved || !bytes.Contains(event.Detail, []byte("Blue")) {
		t.Fatalf("recovered answer was not projected once: %+v", event)
	}
}

func TestWorkerQuestionYieldWaitsForAcceptedAnswer(t *testing.T) {
	clientR, clientW := io.Pipe()
	agentR, agentW := io.Pipe()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8), proc: &process{terminate: func() error { return nil }}}
	conv.conn = acpsdk.NewClientSideConnection(conv, clientW, agentR)
	t.Cleanup(func() { _ = clientR.Close(); _ = clientW.Close(); _ = agentR.Close(); _ = agentW.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	answer := ports.ChatInputResponse{Action: ports.ChatInputActionAccept, Content: map[string]any{"choice": "retained"}}
	result := make(chan ports.ChatInputResponse, 1)
	yield := make(chan struct{})
	go func() {
		response, _ := conv.requestInput(ctx, "question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm, Schema: map[string]any{"type": "object", "properties": map[string]any{"choice": map[string]any{"type": "string"}}}}, &parkedInput{workerYield: yield})
		result <- response
	}()
	<-conv.events
	resolved := make(chan error, 1)
	go func() { resolved <- conv.ResolveInput(ctx, "question", answer) }()
	var command struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.NewDecoder(clientR).Decode(&command); err != nil {
		t.Fatal(err)
	}
	conv.yieldWorkerQuestions(1)
	response, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": command.ID, "result": map[string]string{"eventId": "accepted-before-yield"}})
	if _, err := agentW.Write(append(response, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := <-resolved; err != nil {
		t.Fatal(err)
	}
	if got := <-result; got.Action != ports.ChatInputActionAccept {
		t.Fatalf("accepted answer lost to worker yield: %+v", got)
	}
}

func TestWorkerQuestionYieldDetachesWithoutAcceptingAnAnswer(t *testing.T) {
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := conv.requestInput(ctx, "question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm}, &parkedInput{workerYield: make(chan struct{})})
		result <- err
	}()
	<-conv.events
	conv.yieldWorkerQuestions(1)
	if err := <-result; !errors.Is(err, errWorkerQuestionYield) {
		t.Fatalf("worker yield lost provenance: %v", err)
	}
	if event := <-conv.events; event.Kind != ports.ChatEventInputResolved || len(event.Detail) != 0 {
		t.Fatalf("question must detach, not resolve: %+v", event)
	}
	if err := conv.ResolveInput(ctx, "question", ports.ChatInputResponse{Action: ports.ChatInputActionAccept}); !errors.Is(err, ports.ErrChatQuestionDeferred) {
		t.Fatalf("late answer needs typed deferral evidence: %v", err)
	}
}

func TestWorkerYieldMetadataRequiresAnActualQuestion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conv := &conversation{harness: domain.HarnessClaudeCode, workerSafeBoundary: true, pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
	for _, question := range []bool{true, false} {
		schema := acpsdk.UnstableElicitationSchema{Type: "object", Properties: map[string]any{
			"question_0":        map[string]any{"type": "string", "oneOf": []any{map[string]any{"const": "Narrow", "title": "Narrow"}}},
			"question_0_custom": map[string]any{"type": "string", "_meta": map[string]any{"_askUserQuestionCustomAnswer": map[string]any{"isCustomAnswer": true, "questionId": "question_0"}}},
		}}
		if !question {
			schema.Properties = map[string]any{"consent": map[string]any{"type": "string"}}
		}
		params := acpsdk.NewUnstableCreateElicitationRequestForm(schema)
		params.Form.Message = "Select scope?"
		params.Form.Meta = map[string]any{workerQuestionYieldMeta: "automatic-worker-deferral"}
		result := make(chan acpsdk.UnstableCreateElicitationResponse, 1)
		go func() {
			response, err := conv.UnstableCreateElicitation(ctx, params)
			if err != nil {
				t.Errorf("elicitation: %v", err)
			}
			result <- response
		}()
		event := <-conv.events
		if !question {
			if err := conv.ResolveInput(ctx, event.RequestID, ports.ChatInputResponse{Action: ports.ChatInputActionDecline}); err != nil {
				t.Fatal(err)
			}
		}
		response := <-result
		if question && (response.Cancel == nil || response.Cancel.Meta[workerQuestionYieldMeta] != "automatic-worker-deferral") {
			t.Fatalf("typed deferral missing: %+v", response)
		}
		if !question && response.Decline == nil {
			t.Fatalf("ordinary form must retain consent: %+v", response)
		}
		<-conv.events
	}
}

func TestWorkerYieldIgnoresConsentAndHandlesMultipleQuestions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 16)}
	results := make(chan error, 2)
	for _, id := range []string{"main-question-1", "main-question-2"} {
		go func() {
			_, err := conv.requestInput(ctx, id, ports.ChatInputRequest{Mode: ports.ChatInputModeForm}, &parkedInput{workerYield: make(chan struct{})})
			results <- err
		}()
		<-conv.events
	}
	consent := make(chan ports.ChatInputResponse, 1)
	go func() {
		response, _ := conv.requestInput(ctx, "consent", ports.ChatInputRequest{Mode: ports.ChatInputModeURL, URL: "https://example.test/consent"})
		consent <- response
	}()
	<-conv.events
	conv.yieldWorkerQuestions(1)
	conv.yieldWorkerQuestions(1)
	for range 2 {
		if err := <-results; !errors.Is(err, errWorkerQuestionYield) {
			t.Fatalf("question did not yield: %v", err)
		}
	}
	if err := conv.ResolveInput(ctx, "consent", ports.ChatInputResponse{Action: ports.ChatInputActionDecline}); err != nil {
		t.Fatalf("worker delivery changed consent: %v", err)
	}
	if got := <-consent; got.Action != ports.ChatInputActionDecline {
		t.Fatalf("consent was automatically cancelled: %+v", got)
	}
}

func TestWorkerYieldCatchesQuestionRegistrationRace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
	request := &parkedInput{workerYield: make(chan struct{}), workerEpoch: conv.workerYieldEpoch}
	conv.yieldWorkerQuestions(1)
	_, err := conv.requestInput(ctx, "late-registered-question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm}, request)
	if !errors.Is(err, errWorkerQuestionYield) {
		t.Fatalf("question missed accepted worker update: %v", err)
	}
}

func TestProcessedWorkerDoesNotYieldLaterQuestion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
	conv.yieldWorkerQuestions(1)
	result := make(chan ports.ChatInputResponse, 1)
	go func() {
		response, _ := conv.requestInput(ctx, "new-question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm}, &parkedInput{workerYield: make(chan struct{}), workerEpoch: 1})
		result <- response
	}()
	<-conv.events
	if err := conv.ResolveInput(ctx, "new-question", ports.ChatInputResponse{Action: ports.ChatInputActionDecline}); err != nil {
		t.Fatalf("processed worker must not defer a new question: %v", err)
	}
	if response := <-result; response.Action != ports.ChatInputActionDecline {
		t.Fatalf("later answer lost: %+v", response)
	}
}

func TestWorkerYieldDoesNotMaskActualCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conv := &conversation{pendingInputs: make(map[string]*parkedInput), events: make(chan ports.ChatEvent, 8)}
	yield := make(chan struct{})
	close(yield)
	response, err := conv.requestInput(ctx, "question", ports.ChatInputRequest{Mode: ports.ChatInputModeForm}, &parkedInput{workerYield: yield})
	if err != nil || response.Action != ports.ChatInputActionCancel {
		t.Fatalf("real cancellation lost precedence: %+v %v", response, err)
	}
}

func TestExtensionMethodReaderRoutesOnlyConfiguredLegacyMethodsThroughSDK(t *testing.T) {
	clientToAgentR, clientToAgentW := io.Pipe()
	agentToClientR, agentToClientW := io.Pipe()
	conv := &conversation{
		log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		pending:        make(map[string]*parkedPermission),
		pendingInputs:  make(map[string]*parkedInput),
		capabilities:   make(ports.ChatCapabilities),
		messages:       make(map[string]string),
		thoughts:       make(map[string]string),
		nestedMessages: make(map[string]nestedMessageState),
		tools:          make(map[string]*toolState),
		events:         make(chan ports.ChatEvent, 16),
		activeTurn:     "turn-1",
	}
	extension := func(
		ctx context.Context,
		bridge ClientExtensionBridge,
		method string,
		_ json.RawMessage,
	) (any, bool, error) {
		switch method {
		case "cursor/ask_question":
			response, err := bridge.RequestInput(ctx, ports.ChatInputRequest{
				Mode: ports.ChatInputModeForm, Message: "Need input",
				Schema: map[string]any{
					"type": "object", "properties": map[string]any{
						"mode": map[string]any{"type": "string", "enum": []any{"agent", "plan"}},
					}, "required": []any{"mode"},
				},
			})
			if err != nil {
				return nil, true, err
			}
			return map[string]any{"outcome": map[string]any{
				"outcome": "answered", "value": response.Content["mode"],
			}}, true, nil
		case "cursor/create_plan":
			bridge.UpdatePlan(&domain.ConversationPlan{Steps: []domain.ConversationPlanStep{{
				Text: "Verify", Status: domain.PlanStepPending,
			}}})
			selected, err := bridge.RequestApproval(ctx, ClientApprovalRequest{
				Summary: "Approve Cursor plan", ActivityKind: domain.ActivityKindPlan,
				Decisions: []ports.ChatDecisionOption{{ID: "accept", Label: "Approve"}},
			})
			if err != nil {
				return nil, true, err
			}
			outcome := "cancelled"
			if selected == "accept" {
				outcome = "accepted"
			}
			return map[string]any{"outcome": map[string]any{"outcome": outcome}}, true, nil
		default:
			return nil, false, nil
		}
	}
	conv.extensionFor = extension
	conv.extensionMethods = map[string]string{
		"_cursor/ask_question": "cursor/ask_question",
		"_cursor/create_plan":  "cursor/create_plan",
	}
	peerOutput := newExtensionMethodReader(agentToClientR, map[string]string{
		"cursor/ask_question": "_cursor/ask_question",
		"cursor/create_plan":  "_cursor/create_plan",
	})
	conv.conn = acpsdk.NewClientSideConnection(conv, clientToAgentW, peerOutput)
	reader := bufio.NewReader(clientToAgentR)
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() {
			_ = clientToAgentW.Close()
			_ = clientToAgentR.Close()
			_ = agentToClientW.Close()
			_ = agentToClientR.Close()
		})
	})

	if _, err := agentToClientW.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"cursor/ask_question","params":{}}` + "\n")); err != nil {
		t.Fatalf("write ask request: %v", err)
	}
	input := nextEvent(t, conv.Events())
	if input.Kind != ports.ChatEventInputRequested || input.Input == nil {
		t.Fatalf("ask event = %#v", input)
	}
	if err := conv.ResolveInput(context.Background(), input.RequestID, ports.ChatInputResponse{
		Action: ports.ChatInputActionAccept, Content: map[string]any{"mode": "agent"},
	}); err != nil {
		t.Fatalf("resolve ask: %v", err)
	}
	resolved := nextEvent(t, conv.Events())
	if resolved.Kind != ports.ChatEventInputResolved {
		t.Fatalf("resolved ask event = %#v", resolved)
	}
	if response := readWireResponse(t, reader); response.ID != 1 || response.Outcome != "answered" {
		t.Fatalf("ask wire response = %#v", response)
	}

	if _, err := agentToClientW.Write([]byte(`{"jsonrpc":"2.0","id":3,"method":"cursor/ask_question","params":{}}` + "\n")); err != nil {
		t.Fatalf("write replayed ask request: %v", err)
	}
	replayedInput := nextEvent(t, conv.Events())
	if replayedInput.Kind != ports.ChatEventInputRequested {
		t.Fatalf("replayed ask event = %#v", replayedInput)
	}
	command, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": persistenthost.ACPInteractionCommandMethod,
		"params": persistentInteractionCommand{
			EventID: "acp-host:input", RequestID: replayedInput.RequestID,
			Kind: persistentInteractionInput, ProviderPending: true,
			Input: &ports.ChatInputResponse{
				Action: ports.ChatInputActionAccept, Content: map[string]any{"mode": "plan"},
			},
		},
	})
	if _, err := agentToClientW.Write(append(command, '\n')); err != nil {
		t.Fatalf("write accepted input command: %v", err)
	}
	replayedResolved := nextEvent(t, conv.Events())
	if replayedResolved.Kind != ports.ChatEventInputResolved ||
		replayedResolved.ProviderEventID != "acp-host:input" {
		t.Fatalf("replayed input resolution = %#v", replayedResolved)
	}
	if response := readWireResponse(t, reader); response.ID != 3 || response.Outcome != "answered" {
		t.Fatalf("replayed ask wire response = %#v", response)
	}

	if _, err := agentToClientW.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"cursor/create_plan","params":{}}` + "\n")); err != nil {
		t.Fatalf("write plan request: %v", err)
	}
	plan := nextEvent(t, conv.Events())
	approval := nextEvent(t, conv.Events())
	if plan.Kind != ports.ChatEventPlanUpdated || approval.Kind != ports.ChatEventApprovalRequested {
		t.Fatalf("plan events = %#v, %#v", plan, approval)
	}
	if err := conv.ResolveRequest(context.Background(), approval.RequestID, ports.ChatDecision{ID: "accept"}); err != nil {
		t.Fatalf("approve plan: %v", err)
	}
	_ = nextEvent(t, conv.Events()) // approval.resolved
	if response := readWireResponse(t, reader); response.ID != 2 || response.Outcome != "accepted" {
		t.Fatalf("plan wire response = %#v", response)
	}

	// JSON-RPC cancellation must unblock the provider request and return Cursor's
	// cancelled outcome instead of leaving the agent parked indefinitely.
	if _, err := agentToClientW.Write([]byte(`{"jsonrpc":"2.0","id":3,"method":"cursor/create_plan","params":{}}` + "\n")); err != nil {
		t.Fatalf("write cancellable plan request: %v", err)
	}
	_ = nextEvent(t, conv.Events()) // plan.updated
	cancellable := nextEvent(t, conv.Events())
	if _, err := agentToClientW.Write([]byte(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":3}}` + "\n")); err != nil {
		t.Fatalf("write cancel notification: %v", err)
	}
	resolved = nextEvent(t, conv.Events())
	if resolved.Kind != ports.ChatEventApprovalResolved || resolved.RequestID != cancellable.RequestID {
		t.Fatalf("cancelled approval event = %#v", resolved)
	}
	if response := readWireResponse(t, reader); response.ID != 3 || response.Outcome != "cancelled" {
		t.Fatalf("cancelled plan wire response = %#v", response)
	}
}

func TestExtensionMethodReaderRejectsOversizedFrames(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "terminated", input: strings.Repeat("x", 33) + "\n"},
		{name: "unterminated", input: strings.Repeat("x", 33)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &extensionMethodReader{
				reader:   bufio.NewReaderSize(strings.NewReader(tc.input), 8),
				aliases:  map[string]string{"cursor/ask_question": "_cursor/ask_question"},
				maxFrame: 32,
			}
			output, err := io.ReadAll(reader)
			if !errors.Is(err, errACPFrameTooLarge) {
				t.Fatalf("ReadAll error = %v, want %v", err, errACPFrameTooLarge)
			}
			if len(output) != 0 {
				t.Fatalf("ReadAll returned %d bytes from rejected frame", len(output))
			}
		})
	}
}

type wireResponse struct {
	ID      int
	Outcome string
}

func readWireResponse(t *testing.T, reader *bufio.Reader) wireResponse {
	t.Helper()
	line := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		value, err := reader.ReadBytes('\n')
		if err != nil {
			errCh <- err
			return
		}
		line <- value
	}()
	select {
	case err := <-errCh:
		t.Fatalf("read wire response: %v", err)
	case value := <-line:
		var envelope struct {
			ID     int `json:"id"`
			Result struct {
				Outcome struct {
					Outcome string `json:"outcome"`
				} `json:"outcome"`
			} `json:"result"`
			Error any `json:"error"`
		}
		if err := json.Unmarshal(value, &envelope); err != nil {
			t.Fatalf("decode wire response %q: %v", value, err)
		}
		if envelope.Error != nil {
			t.Fatalf("wire response error: %s", value)
		}
		return wireResponse{ID: envelope.ID, Outcome: envelope.Result.Outcome.Outcome}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out reading wire response")
	}
	return wireResponse{}
}

func TestHostedStreamKeepsNativeQuestionChoiceAndFrameBound(t *testing.T) {
	const secret = "NATIVE-OPTION-SECRET"
	var wire strings.Builder
	raw := `{"jsonrpc":"2.0","id":9,"method":"elicitation/create","params":{"requestedSchema":{"properties":{"choice":{"enum":["` + secret + `"]}}}}}` + "\n"
	stream := &hostStream{input: hostTestWriter{&wire}, output: bufio.NewReader(strings.NewReader(raw)), filter: func(data json.RawMessage) json.RawMessage {
		return []byte(strings.ReplaceAll(string(data), secret, "[REDACTED]"))
	}, limit: len(raw)}
	display, err := bufio.NewReader(stream).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(display), secret) || !strings.Contains(string(display), "[REDACTED]") {
		t.Fatalf("display=%s", display)
	}
	var filtered struct {
		Params struct {
			RequestedSchema struct {
				Properties map[string]struct {
					OneOf []struct {
						Const string `json:"const"`
					} `json:"oneOf"`
				} `json:"properties"`
			} `json:"requestedSchema"`
		} `json:"params"`
	}
	if err := json.Unmarshal(display, &filtered); err != nil {
		t.Fatal(err)
	}
	chosen := filtered.Params.RequestedSchema.Properties["choice"].OneOf[0].Const
	reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 9, "result": map[string]any{"action": "accept", "content": map[string]any{"choice": chosen}}})
	reply = append(reply, '\n')
	for len(reply) > 0 {
		n := min(7, len(reply))
		if _, err := stream.Write(reply[:n]); err != nil {
			t.Fatal(err)
		}
		reply = reply[n:]
	}
	if !strings.Contains(wire.String(), secret) || strings.Contains(wire.String(), "[REDACTED]") {
		t.Fatalf("native reply=%s", wire.String())
	}
	if len(stream.native) != 0 {
		t.Fatal("native request retained after reply")
	}
	oversized := &hostStream{output: bufio.NewReader(strings.NewReader(raw)), limit: len(raw) - 1}
	if _, err := io.ReadAll(oversized); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("oversized frame error=%v", err)
	}
}

type hostTestWriter struct{ io.Writer }

func (hostTestWriter) Close() error { return nil }

func TestHostedStreamRetiresNativeToolSnapshots(t *testing.T) {
	const secret = "NATIVE-TOOL-SECRET"
	stream := &hostStream{filter: func(raw json.RawMessage) json.RawMessage {
		return []byte(strings.ReplaceAll(string(raw), secret, "[REDACTED]"))
	}}
	read := func(update string) {
		t.Helper()
		stream.output = bufio.NewReader(strings.NewReader(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":` + update + "}}\n"))
		shown, err := bufio.NewReader(stream).ReadBytes('\n')
		if err != nil || strings.Contains(string(shown), secret) {
			t.Fatalf("filtered update=%s, error=%v", shown, err)
		}
	}
	start := `{"sessionUpdate":"tool_call","toolCallId":"tool","title":"Tool","status":"pending","rawInput":{"path":"` + secret + `"}}`
	for _, status := range []string{"completed", "failed"} {
		read(start)
		if len(stream.tools) != 1 {
			t.Fatal("pending native tool was not retained for its permission")
		}
		read(`{"sessionUpdate":"tool_call_update","toolCallId":"tool","status":"` + status + `","rawOutput":"` + secret + `"}`)
		if len(stream.tools) != 0 {
			t.Errorf("%s retained native tool data", status)
		}
		read(`{"sessionUpdate":"tool_call_update","toolCallId":"tool","status":"` + status + `","rawOutput":"late ` + secret + `"}`)
		if len(stream.tools) != 0 {
			t.Error("a late terminal update retained native tool data")
		}
		read(`{"sessionUpdate":"tool_call_update","toolCallId":"tool","rawOutput":"late ` + secret + `"}`)
		if len(stream.tools) != 0 {
			t.Error("a late partial update retained native tool data")
		}
	}
	read(start)
	conv := &conversation{proc: &process{stdin: stream}}
	conv.resetTurnItemsLocked()
	if len(stream.tools) != 0 {
		t.Error("the turn boundary retained native tool data")
	}
	read(`{"sessionUpdate":"tool_call_update","toolCallId":"tool","rawInput":{"path":"` + secret + `"}}`)
	if len(stream.tools) != 0 {
		t.Error("a partial update repopulated native tool data after the turn ended")
	}
	read(`{"sessionUpdate":"tool_call","toolCallId":"next","title":"Tool","status":"pending"}`)
	read(`{"sessionUpdate":"tool_call_update","toolCallId":"next","rawInput":{"path":"` + secret + `"}}`)
	if tool := stream.tools["next"]; tool == nil {
		t.Error("an active tool lost its later native permission input")
	}
}

func TestHostedStreamKeepsCollidingChoicesDistinct(t *testing.T) {
	for selected := range 2 {
		var wire strings.Builder
		raw := `{"jsonrpc":"2.0","id":9,"method":"elicitation/create","params":{"requestedSchema":{"properties":{"choice":{"type":"string","default":"SECRET-FIRST","oneOf":[{"const":"SECRET-FIRST","title":"First"},{"const":"SECRET-SECOND","title":"Second"}]}}}}}` + "\n"
		stream := &hostStream{input: hostTestWriter{&wire}, output: bufio.NewReader(strings.NewReader(raw)), filter: func(data json.RawMessage) json.RawMessage {
			return []byte(strings.ReplaceAll(strings.ReplaceAll(string(data), "SECRET-FIRST", "[REDACTED]"), "SECRET-SECOND", "[REDACTED]"))
		}}
		display, err := bufio.NewReader(stream).ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var frame struct {
			Params struct {
				RequestedSchema struct {
					Properties map[string]struct {
						Default string `json:"default"`
						OneOf   []struct {
							Const string `json:"const"`
							Title string `json:"title"`
						} `json:"oneOf"`
					} `json:"properties"`
				} `json:"requestedSchema"`
			} `json:"params"`
		}
		if err := json.Unmarshal(display, &frame); err != nil {
			t.Fatal(err)
		}
		choices := frame.Params.RequestedSchema.Properties["choice"].OneOf
		if len(choices) != 2 || choices[0].Const == choices[1].Const {
			t.Fatalf("choices collapsed: %s", display)
		}
		if frame.Params.RequestedSchema.Properties["choice"].Default != choices[0].Const {
			t.Fatalf("default is not an offered choice: %s", display)
		}
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 9, "result": map[string]any{"action": "accept", "content": map[string]any{"choice": choices[selected].Const}}})
		if _, err := stream.Write(append(reply, '\n')); err != nil {
			t.Fatal(err)
		}
		expected := []string{"SECRET-FIRST", "SECRET-SECOND"}[selected]
		if !strings.Contains(wire.String(), expected) {
			t.Fatalf("selection %d sent %s", selected, wire.String())
		}
	}
}

func TestHostedStreamRejectsFilteredSchemaStructure(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Errorf("filtered schema panicked: %v", recovered)
		}
	}()
	raw := `{"jsonrpc":"2.0","id":9,"method":"elicitation/create","params":{"requestedSchema":{"properties":{"SECRET":{"type":"string","const":"SECRET"}}}}}` + "\n"
	stream := &hostStream{output: bufio.NewReader(strings.NewReader(raw)), filter: func(data json.RawMessage) json.RawMessage {
		return []byte(strings.ReplaceAll(string(data), "SECRET", "MASKED"))
	}}
	if _, err := bufio.NewReader(stream).ReadBytes('\n'); err == nil {
		t.Fatal("filtered schema structure was accepted")
	}
}
