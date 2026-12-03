package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
)

// aiTestMessage builds an anthropic.Message by unmarshaling JSON, which is
// the only way the SDK's raw-JSON accessors (toolUse.JSON.Input.Raw) get
// populated — hand-built structs leave them empty.
func aiTestMessage(t *testing.T, body string) anthropic.Message {
	t.Helper()
	var message anthropic.Message
	if err := json.Unmarshal([]byte(body), &message); err != nil {
		t.Fatalf("test message does not parse: %v", err)
	}
	return message
}

const aiTestTextTurn = `{"role":"assistant","content":[{"type":"text","text":"All good."}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":50}}`

func aiTestToolTurn(argv ...string) string {
	return aiTestToolUseTurn(aiTestRunBlock("call-1", argv...))
}

// aiTestToolUseTurn assembles an assistant message from tool_use block JSON —
// the shape the model produces when it batches several calls in one turn.
func aiTestToolUseTurn(blocks ...string) string {
	return `{"role":"assistant","content":[` + strings.Join(blocks, ",") +
		`],"stop_reason":"tool_use","usage":{"input_tokens":20,"output_tokens":5}}`
}

func aiTestRunBlock(id string, argv ...string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = `"` + arg + `"`
	}
	return `{"type":"tool_use","id":"` + id + `","name":"run_dci_command","input":{"argv":[` + strings.Join(quoted, ",") + `]}}`
}

func aiTestSwitchBlock(id, customer string) string {
	return `{"type":"tool_use","id":"` + id + `","name":"set_customer_context","input":{"customer":"` + customer + `"}}`
}

// newTestSession wires a localAISession with a scripted streamer and runner.
func newTestSession(t *testing.T, turns []string, runner *scriptedRunner) *localAISession {
	t.Helper()
	dir := t.TempDir()
	turnIndex := 0
	session := &localAISession{
		configDir:    dir,
		model:        aiDefaultModel,
		stablePrompt: "test prompt",
		executor:     &aiToolExecutor{configDir: dir, runner: runner.run},
		events:       make(chan aiEvent, 64),
		approvals:    make(chan aiUserInput, 1),
		done:         make(chan struct{}),
	}
	session.streamer = func(ctx context.Context, params anthropic.MessageNewParams, onDelta, onThinking func(string)) (anthropic.Message, error) {
		if turnIndex >= len(turns) {
			t.Errorf("streamer called %d times, scripted %d", turnIndex+1, len(turns))
			return aiTestMessage(t, aiTestTextTurn), nil
		}
		message := aiTestMessage(t, turns[turnIndex])
		turnIndex++
		for _, block := range message.Content {
			if text, ok := block.AsAny().(anthropic.TextBlock); ok {
				onDelta(text.Text)
			}
		}
		return message, nil
	}
	return session
}

// collectTurnEvents drains events until TurnDone (or times out).
func collectTurnEvents(t *testing.T, session *localAISession) []aiEvent {
	t.Helper()
	var events []aiEvent
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event := <-session.Events():
			events = append(events, event)
			if event.TurnDone != nil {
				return events
			}
		case <-timeout:
			t.Fatalf("timed out waiting for TurnDone; got %d events", len(events))
		}
	}
}

func eventKinds(events []aiEvent) string {
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		switch {
		case event.TurnStarted != nil:
			kinds = append(kinds, "start")
		case event.TextDelta != nil:
			kinds = append(kinds, "delta")
		case event.ThinkingDelta != nil:
			kinds = append(kinds, "thinking")
		case event.ToolCallStarted != nil:
			kinds = append(kinds, "tool")
		case event.ToolResult != nil:
			kinds = append(kinds, "result")
		case event.ApprovalRequest != nil:
			kinds = append(kinds, "approval")
		case event.ContextSwitched != nil:
			kinds = append(kinds, "switch")
		case event.LimitReached != nil:
			kinds = append(kinds, "limit")
		case event.Error != nil:
			kinds = append(kinds, "error")
		case event.TurnDone != nil:
			kinds = append(kinds, "done")
		}
	}
	return strings.Join(kinds, " ")
}

func TestAISessionForwardsThinkingDeltas(t *testing.T) {
	// Models with adaptive thinking reason before answering — often the
	// longest stretch of a turn. The session must forward those deltas so
	// renderers can show live progress instead of a silent gap.
	session := newTestSession(t, nil, &scriptedRunner{})
	session.streamer = func(ctx context.Context, params anthropic.MessageNewParams, onDelta, onThinking func(string)) (anthropic.Message, error) {
		onThinking("normalizing model-name variants")
		message := aiTestMessage(t, aiTestTextTurn)
		for _, block := range message.Content {
			if text, ok := block.AsAny().(anthropic.TextBlock); ok {
				onDelta(text.Text)
			}
		}
		return message, nil
	}
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "token spend per model?"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	if got := eventKinds(events); got != "start thinking delta done" {
		t.Fatalf("events = %s", got)
	}
	for _, event := range events {
		if event.ThinkingDelta != nil && event.ThinkingDelta.Text != "normalizing model-name variants" {
			t.Fatalf("thinking delta text = %q", event.ThinkingDelta.Text)
		}
	}
}

func TestAISessionPlainTextTurn(t *testing.T) {
	session := newTestSession(t, []string{aiTestTextTurn}, &scriptedRunner{})
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	if got := eventKinds(events); got != "start delta done" {
		t.Fatalf("events = %s", got)
	}
	done := events[len(events)-1].TurnDone
	if done.InputTokens != 100 || done.OutputTokens != 10 || done.CacheRead != 50 {
		t.Fatalf("usage = %+v", done)
	}
	if done.Rounds != 1 || done.ToolCalls != 0 {
		t.Fatalf("rounds/tools = %d/%d, want 1/0", done.Rounds, done.ToolCalls)
	}
	if done.Wall <= 0 {
		t.Fatalf("wall = %v, want > 0", done.Wall)
	}
	if done.FirstText <= 0 || done.FirstText > done.Wall {
		t.Fatalf("first text = %v (wall %v), want within (0, wall]", done.FirstText, done.Wall)
	}
	if len(session.history) != 2 {
		t.Fatalf("history = %d messages, want user+assistant", len(session.history))
	}
}

func TestAISessionToolRoundTrip(t *testing.T) {
	runner := &scriptedRunner{outputs: []string{"NAME spend\nprod 42"}, exits: []int{0}}
	session := newTestSession(t, []string{aiTestToolTurn("list-budgets"), aiTestTextTurn}, runner)
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "budgets?"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	if got := eventKinds(events); got != "start tool result delta done" {
		t.Fatalf("events = %s", got)
	}
	if len(runner.calls) != 1 || strings.Join(runner.calls[0], " ") != "list-budgets" {
		t.Fatalf("runner calls = %v", runner.calls)
	}
	done := events[len(events)-1].TurnDone
	if done.Rounds != 2 || done.ToolCalls != 1 {
		t.Fatalf("rounds/tools = %d/%d, want 2/1", done.Rounds, done.ToolCalls)
	}
	// user, assistant(tool_use), user(tool_result), assistant(text)
	if len(session.history) != 4 {
		t.Fatalf("history = %d messages", len(session.history))
	}
}

// aiTestCutTurn is a message the output-token limit cut mid-generation: text
// followed by a (possibly half-generated) tool_use.
const aiTestCutTurn = `{"role":"assistant","content":[{"type":"text","text":"Partial answer"},{"type":"tool_use","id":"call-9","name":"run_dci_command","input":{"argv":["list-budgets"]}}],"stop_reason":"max_tokens","usage":{"input_tokens":5,"output_tokens":5}}`

func TestAISessionOutputTokenCeiling(t *testing.T) {
	runner := &scriptedRunner{}
	session := newTestSession(t, []string{aiTestCutTurn}, runner)
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "big question"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	if got := eventKinds(events); got != "start delta limit done" {
		t.Fatalf("events = %s", got)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("truncated tool call executed: %v", runner.calls)
	}
	// user + assistant (text only): the half-generated tool_use must not be
	// replayed, or the next question 400s with a dangling tool_use.
	if len(session.history) != 2 {
		t.Fatalf("history = %d messages", len(session.history))
	}
	for _, block := range session.history[1].Content {
		if block.OfToolUse != nil {
			t.Fatal("truncated tool_use survived into history")
		}
	}
}

func TestAIHistoryParam(t *testing.T) {
	cut := aiTestMessage(t, aiTestCutTurn)
	param, keep := aiHistoryParam(cut)
	if !keep {
		t.Fatal("cut message with text must be kept")
	}
	for _, block := range param.Content {
		if block.OfToolUse != nil {
			t.Fatal("cut tool_use kept")
		}
	}
	toolOnly := aiTestMessage(t, `{"role":"assistant","content":[{"type":"tool_use","id":"call-9","name":"run_dci_command","input":{}}],"stop_reason":"max_tokens","usage":{"input_tokens":1,"output_tokens":1}}`)
	if _, keep := aiHistoryParam(toolOnly); keep {
		t.Fatal("text-less cut message must be dropped")
	}
	full := aiTestMessage(t, aiTestToolTurn("list-budgets"))
	param, keep = aiHistoryParam(full)
	if !keep || len(param.Content) != 1 || param.Content[0].OfToolUse == nil {
		t.Fatalf("tool_use stop must round-trip unchanged: %+v", param.Content)
	}
}

func TestAISessionCancelKeepsHistoryValid(t *testing.T) {
	session := newTestSession(t, []string{aiTestToolTurn("list-budgets")}, &scriptedRunner{})
	session.executor.runner = func(ctx context.Context, argv, _ []string) ([]byte, int, error) {
		session.Cancel() // the user pressed esc while the command ran
		return []byte("partial"), 0, nil
	}
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "budgets?"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	if got := eventKinds(events); got != "start tool error done" {
		t.Fatalf("events = %s", got)
	}
	// user, assistant(tool_use), user(canceled tool_result): the backfilled
	// result keeps the history valid for the next question.
	if len(session.history) != 3 {
		t.Fatalf("history = %d messages", len(session.history))
	}
	last := session.history[2]
	if len(last.Content) != 1 || last.Content[0].OfToolResult == nil {
		t.Fatalf("canceled turn did not backfill the tool_result: %+v", last.Content)
	}
}

// aiHistoryToolResultIDs lists the tool_use ids answered by one history
// message, in reply order.
func aiHistoryToolResultIDs(message anthropic.MessageParam) []string {
	var ids []string
	for _, block := range message.Content {
		if block.OfToolResult != nil {
			ids = append(ids, block.OfToolResult.ToolUseID)
		}
	}
	return ids
}

func TestAISessionRunsBatchedCallsConcurrently(t *testing.T) {
	// Two independent calls in one assistant message must overlap: each
	// scripted command blocks until the other has started, so serial
	// execution would trip the timeout arm instead.
	turn := aiTestToolUseTurn(aiTestRunBlock("call-1", "list-aws-savings-plans"), aiTestRunBlock("call-2", "list-aws-recommendations"))
	session := newTestSession(t, []string{turn, aiTestTextTurn}, &scriptedRunner{})
	bothStarted := make(chan struct{})
	var arrivals int32
	session.executor.runner = func(ctx context.Context, argv, _ []string) ([]byte, int, error) {
		if atomic.AddInt32(&arrivals, 1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
			return []byte("ok"), 0, nil
		case <-time.After(2 * time.Second):
			return []byte("the sibling call never started"), 1, nil
		}
	}
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "rate optimization?"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	for _, event := range events {
		if event.ToolResult != nil && !event.ToolResult.OK {
			t.Fatalf("call %s ran serially: %s", event.ToolResult.CallID, event.ToolResult.Data)
		}
	}
	// The reply message answers both tool_use ids, in block order.
	if got := aiHistoryToolResultIDs(session.history[2]); strings.Join(got, " ") != "call-1 call-2" {
		t.Fatalf("tool_result ids = %v", got)
	}
}

func TestAISessionContextSwitchIsABarrier(t *testing.T) {
	// [run, switch, run]: the switch applies in message order — the first
	// command runs against the old context, the second against the new one,
	// never concurrently with either.
	turn := aiTestToolUseTurn(
		aiTestRunBlock("call-1", "list-budgets"),
		aiTestSwitchBlock("call-2", "acme.com"),
		aiTestRunBlock("call-3", "list-budgets"),
	)
	runner := &scriptedRunner{outputs: []string{"before", "after"}, exits: []int{0, 0}}
	session := newTestSession(t, []string{turn, aiTestTextTurn}, runner)
	session.tenantAware = true
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "budgets for acme?"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	sawSwitch := false
	for _, event := range events {
		if event.ContextSwitched != nil {
			sawSwitch = true
		}
	}
	if !sawSwitch {
		t.Fatal("no ContextSwitched event")
	}
	if len(runner.calls) != 2 {
		t.Fatalf("runner calls = %v", runner.calls)
	}
	if len(runner.envs[0]) != 0 {
		t.Fatalf("pre-switch call carried an override: %v", runner.envs[0])
	}
	if len(runner.envs[1]) != 1 || runner.envs[1][0] != "DCI_CUSTOMER_CONTEXT=acme.com" {
		t.Fatalf("post-switch call env = %v", runner.envs[1])
	}
	if got := aiHistoryToolResultIDs(session.history[2]); strings.Join(got, " ") != "call-1 call-2 call-3" {
		t.Fatalf("tool_result ids = %v", got)
	}
}

func TestAISessionSerializesApprovals(t *testing.T) {
	// Two destructive calls in one message: the renderers can only show one
	// approval at a time, so the second request must not arrive until the
	// first is answered and its result emitted.
	envelope := `{"error":{"code":"DESTRUCTIVE_REQUIRES_CONFIRMATION","message":"requires confirmation","retryable":false}}`
	turn := aiTestToolUseTurn(aiTestRunBlock("call-1", "delete-budget", "prod"), aiTestRunBlock("call-2", "delete-budget", "dev"))
	session := newTestSession(t, []string{turn, aiTestTextTurn}, &scriptedRunner{})
	session.executor.runner = func(ctx context.Context, argv, _ []string) ([]byte, int, error) {
		if argv[len(argv)-1] == "--yes" {
			return []byte("deleted"), 0, nil
		}
		return []byte(envelope), aiDestructiveExitCode, nil
	}
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "delete both"}); err != nil {
		t.Fatal(err)
	}

	timeout := time.After(5 * time.Second)
	outstanding := ""
	approvals := 0
	for {
		select {
		case event := <-session.Events():
			if event.ApprovalRequest != nil {
				if outstanding != "" {
					t.Fatalf("approval for %s requested while %s is outstanding", event.ApprovalRequest.CallID, outstanding)
				}
				outstanding = event.ApprovalRequest.CallID
				approvals++
				_ = session.Send(aiUserInput{Kind: aiInputApproval, CallID: event.ApprovalRequest.CallID, Approved: true})
			}
			if event.ToolResult != nil && event.ToolResult.CallID == outstanding {
				outstanding = ""
			}
			if event.TurnDone != nil {
				if approvals != 2 {
					t.Fatalf("approvals = %d, want 2", approvals)
				}
				if got := aiHistoryToolResultIDs(session.history[2]); strings.Join(got, " ") != "call-1 call-2" {
					t.Fatalf("tool_result ids = %v", got)
				}
				return
			}
		case <-timeout:
			t.Fatal("timed out")
		}
	}
}

func TestAISessionCancelMidBatchAnswersEveryCall(t *testing.T) {
	// Esc while a batch runs: every tool_use in the message must still gain a
	// tool_result, or the dangling id 400s every later question.
	turn := aiTestToolUseTurn(
		aiTestRunBlock("call-1", "list-a"),
		aiTestRunBlock("call-2", "list-b"),
		aiTestRunBlock("call-3", "list-c"),
	)
	session := newTestSession(t, []string{turn}, &scriptedRunner{})
	session.executor.runner = func(ctx context.Context, argv, _ []string) ([]byte, int, error) {
		session.Cancel() // the user pressed esc while the batch ran
		return []byte("partial"), 0, nil
	}
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "everything?"}); err != nil {
		t.Fatal(err)
	}
	events := collectTurnEvents(t, session)
	if events[len(events)-2].Error == nil {
		t.Fatalf("expected a canceled error before TurnDone, got %s", eventKinds(events))
	}
	ids := aiHistoryToolResultIDs(session.history[2])
	if strings.Join(ids, " ") != "call-1 call-2 call-3" {
		t.Fatalf("tool_result ids = %v", ids)
	}
}

func TestAISessionEmitAfterCloseDoesNotBlock(t *testing.T) {
	session := newTestSession(t, nil, &scriptedRunner{})
	for i := 0; i < cap(session.events); i++ {
		session.events <- aiEvent{}
	}
	_ = session.Close()
	finished := make(chan struct{})
	go func() {
		session.emit(aiEvent{TurnDone: &aiTurnDone{}})
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("emit blocked after Close on a full events buffer")
	}
}

func TestAISessionApprovalApproved(t *testing.T) {
	envelope := `{"error":{"code":"DESTRUCTIVE_REQUIRES_CONFIRMATION","message":"delete-budget requires confirmation","retryable":false}}`
	runner := &scriptedRunner{outputs: []string{envelope, "deleted"}, exits: []int{aiDestructiveExitCode, 0}}
	session := newTestSession(t, []string{aiTestToolTurn("delete-budget", "prod"), aiTestTextTurn}, runner)
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "delete prod"}); err != nil {
		t.Fatal(err)
	}

	timeout := time.After(5 * time.Second)
	var sawApproval bool
	var events []aiEvent
	for {
		select {
		case event := <-session.Events():
			events = append(events, event)
			if event.ApprovalRequest != nil {
				sawApproval = true
				_ = session.Send(aiUserInput{Kind: aiInputApproval, CallID: event.ApprovalRequest.CallID, Approved: true})
			}
			if event.TurnDone != nil {
				if !sawApproval {
					t.Fatal("turn finished without an approval request")
				}
				if got := eventKinds(events); got != "start tool approval result delta done" {
					t.Fatalf("events = %s", got)
				}
				if len(runner.calls) != 2 {
					t.Fatalf("runner calls = %v", runner.calls)
				}
				retry := runner.calls[1]
				if retry[len(retry)-1] != "--yes" {
					t.Fatalf("approved retry = %v", retry)
				}
				return
			}
		case <-timeout:
			t.Fatal("timed out")
		}
	}
}

func TestAISessionApprovalDeclined(t *testing.T) {
	envelope := `{"error":{"code":"DESTRUCTIVE_REQUIRES_CONFIRMATION","message":"delete-budget requires confirmation","retryable":false}}`
	runner := &scriptedRunner{outputs: []string{envelope}, exits: []int{aiDestructiveExitCode}}
	session := newTestSession(t, []string{aiTestToolTurn("delete-budget", "prod"), aiTestTextTurn}, runner)
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "delete prod"}); err != nil {
		t.Fatal(err)
	}

	timeout := time.After(5 * time.Second)
	for {
		select {
		case event := <-session.Events():
			if event.ApprovalRequest != nil {
				_ = session.Send(aiUserInput{Kind: aiInputApproval, CallID: event.ApprovalRequest.CallID, Approved: false})
			}
			if event.ToolResult != nil {
				if event.ToolResult.OK || !strings.Contains(event.ToolResult.Data, "DESTRUCTIVE_DECLINED") {
					t.Fatalf("declined tool result = %+v", event.ToolResult)
				}
			}
			if event.TurnDone != nil {
				if len(runner.calls) != 1 {
					t.Fatalf("declined command re-ran: %v", runner.calls)
				}
				return
			}
		case <-timeout:
			t.Fatal("timed out")
		}
	}
}

func TestAISessionRejectsConcurrentTurns(t *testing.T) {
	release := make(chan struct{})
	session := newTestSession(t, nil, &scriptedRunner{})
	session.streamer = func(ctx context.Context, params anthropic.MessageNewParams, onDelta, onThinking func(string)) (anthropic.Message, error) {
		<-release
		return aiTestMessage(t, aiTestTextTurn), nil
	}
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "two"}); err != errAITurnRunning {
		t.Fatalf("second Send = %v, want errAITurnRunning", err)
	}
	close(release)
	collectTurnEvents(t, session)
}

func TestAISessionInjectsCommandResults(t *testing.T) {
	var captured anthropic.MessageNewParams
	session := newTestSession(t, nil, &scriptedRunner{})
	session.streamer = func(ctx context.Context, params anthropic.MessageNewParams, onDelta, onThinking func(string)) (anthropic.Message, error) {
		captured = params
		return aiTestMessage(t, aiTestTextTurn), nil
	}
	_ = session.Send(aiUserInput{Kind: aiInputCommandResult, Argv: []string{"list-budgets"}, Output: "prod 42", Customer: "acme.com"})
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "why is prod high?"}); err != nil {
		t.Fatal(err)
	}
	collectTurnEvents(t, session)

	if len(captured.Messages) != 1 {
		t.Fatalf("captured %d messages", len(captured.Messages))
	}
	encoded, err := json.Marshal(captured.Messages[0])
	if err != nil {
		t.Fatal(err)
	}
	body := string(encoded)
	for _, want := range []string{"list-budgets", "prod 42", "acme.com", "why is prod high?"} {
		if !strings.Contains(body, want) {
			t.Fatalf("user message missing %q: %s", want, body)
		}
	}
	// Injections are consumed: a second question must not repeat them.
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "and dev?"}); err != nil {
		t.Fatal(err)
	}
	collectTurnEvents(t, session)
	encoded, _ = json.Marshal(captured.Messages[len(captured.Messages)-1])
	if strings.Contains(string(encoded), "prod 42") {
		t.Fatal("injected result repeated on the next question")
	}
}

func TestAISessionParamsLayout(t *testing.T) {
	session := newTestSession(t, nil, &scriptedRunner{})
	session.tenantAware = true
	params := session.params()
	if len(params.System) != 2 {
		t.Fatalf("system blocks = %d, want stable+volatile", len(params.System))
	}
	if params.System[0].CacheControl.Type == "" {
		t.Fatal("stable system block carries no cache breakpoint")
	}
	if len(params.Tools) != 2 {
		t.Fatalf("tenant-aware tools = %d, want run+switch", len(params.Tools))
	}
	session.tenantAware = false
	if params := session.params(); len(params.Tools) != 1 {
		t.Fatalf("customer-mode tools = %d, want run only", len(params.Tools))
	}
}

func TestAISettingsRoundTripAndResolution(t *testing.T) {
	dir := t.TempDir()
	if err := saveAISettings(dir, aiSettings{APIKey: "sk-test", Model: "claude-sonnet-5-5"}); err != nil {
		t.Fatal(err)
	}
	loaded := loadAISettings(dir)
	if loaded.APIKey != "sk-test" || loaded.Model != "claude-sonnet-5-5" {
		t.Fatalf("loaded = %+v", loaded)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-env")
	if got := resolveAIKey(loaded); got != "sk-env" {
		t.Fatalf("env must win, got %q", got)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	if got := resolveAIKey(loaded); got != "sk-test" {
		t.Fatalf("file fallback, got %q", got)
	}
	if got := resolveAIModel(aiSettings{}); got != aiDefaultModel {
		t.Fatalf("default model = %q", got)
	}
	if err := aiValidateModel("gpt-4"); err == nil {
		t.Fatal("non-claude model accepted")
	}
	if err := aiValidateModel("claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
}

func TestResolveAIEffortAndModelOverrides(t *testing.T) {
	t.Setenv("DCI_AI_EFFORT", "")
	t.Setenv("DCI_AI_MODEL", "")
	// Unconfigured sessions get the measured default cap (AI-FINOPS-SPEC §1).
	if got := resolveAIEffort(aiSettings{}); got != aiDefaultEffort {
		t.Fatalf("no effort configured, got %q, want %q", got, aiDefaultEffort)
	}
	if got := resolveAIEffort(aiSettings{Effort: " Medium "}); got != "medium" {
		t.Fatalf("settings effort = %q", got)
	}
	// A config typo must degrade to the default cap, not break the session.
	if got := resolveAIEffort(aiSettings{Effort: "max"}); got != aiDefaultEffort {
		t.Fatalf("invalid effort must resolve to the default, got %q", got)
	}
	// "default" is the explicit opt-out: no cap, the API's own default.
	if got := resolveAIEffort(aiSettings{Effort: "default"}); got != "" {
		t.Fatalf("effort=default must remove the cap, got %q", got)
	}
	t.Setenv("DCI_AI_EFFORT", "low")
	if got := resolveAIEffort(aiSettings{Effort: "high"}); got != "low" {
		t.Fatalf("env must win, got %q", got)
	}
	t.Setenv("DCI_AI_EFFORT", "default")
	if got := resolveAIEffort(aiSettings{Effort: "high"}); got != "" {
		t.Fatalf("env default must win over settings, got %q", got)
	}
	t.Setenv("DCI_AI_EFFORT", "")
	t.Setenv("DCI_AI_MODEL", "claude-sonnet-5-5")
	if got := resolveAIModel(aiSettings{Model: "claude-opus-5-5"}); got != "claude-sonnet-5-5" {
		t.Fatalf("model env must win, got %q", got)
	}
}

// TestAISessionSystemPromptStableAcrossCustomerSwitch is the regression for
// preserved thinking's prefix check: Opus 5.5 / Fable 5.x sign each thinking
// block against the top-level system prompt, so a system prompt that changes
// after set_customer_context (or /customer) makes the next request a 400. The
// system blocks must stay byte-identical for the whole conversation; the new
// tenant reaches the model through the tool result or an appended message.
func TestAISessionSystemPromptStableAcrossCustomerSwitch(t *testing.T) {
	var captured []anthropic.MessageNewParams
	turns := []string{
		aiTestToolUseTurn(aiTestSwitchBlock("call-1", "acme.com")),
		aiTestTextTurn,
		aiTestTextTurn,
	}
	session := newTestSession(t, turns, &scriptedRunner{})
	session.tenantAware = true
	scripted := session.streamer
	session.streamer = func(ctx context.Context, params anthropic.MessageNewParams, onDelta, onThinking func(string)) (anthropic.Message, error) {
		captured = append(captured, params)
		return scripted(ctx, params, onDelta, onThinking)
	}

	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "switch to acme"}); err != nil {
		t.Fatal(err)
	}
	collectTurnEvents(t, session)
	// The user then persists a different context with /customer.
	if err := os.WriteFile(customerContextPath(session.configDir), []byte("globex.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	session.ClearCustomerOverride()
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "and now?"}); err != nil {
		t.Fatal(err)
	}
	collectTurnEvents(t, session)

	if len(captured) != 3 {
		t.Fatalf("captured %d requests, want 3", len(captured))
	}
	first, _ := json.Marshal(captured[0].System)
	for i, params := range captured[1:] {
		if got, _ := json.Marshal(params.System); string(got) != string(first) {
			t.Fatalf("request %d changed the system prompt:\nfirst: %s\nlater: %s", i+2, first, got)
		}
	}
	if strings.Contains(string(first), "acme.com") || strings.Contains(string(first), "globex.com") {
		t.Fatalf("frozen system prompt names a later context: %s", first)
	}

	// The agent's switch is reported in its tool result.
	toolResult, _ := json.Marshal(captured[1].Messages[2])
	if !strings.Contains(string(toolResult), "acme.com") {
		t.Fatalf("tool result does not name the new customer: %s", toolResult)
	}
	// The /customer change is appended to the next user message.
	last := captured[2].Messages[len(captured[2].Messages)-1]
	encoded, _ := json.Marshal(last)
	if !strings.Contains(string(encoded), "Session context update") || !strings.Contains(string(encoded), "globex.com") {
		t.Fatalf("next user message does not announce the /customer change: %s", encoded)
	}
	// Earlier history is untouched (append-only).
	before, _ := json.Marshal(captured[1].Messages)
	after, _ := json.Marshal(captured[2].Messages[:len(captured[1].Messages)])
	if string(before) != string(after) {
		t.Fatal("history before the new question was rewritten")
	}
}

// TestAISessionAnnouncesMidTurnCustomerSwitch covers /customer run while a
// turn is in flight: the turn's later commands already hit the new tenant, so
// the model must learn about the switch in the same turn (with the results of
// the round it happened in), not only at the user's next question — and the
// system prompt still must not change.
func TestAISessionAnnouncesMidTurnCustomerSwitch(t *testing.T) {
	var captured []anthropic.MessageNewParams
	turns := []string{
		aiTestToolUseTurn(aiTestRunBlock("call-1", "list-budgets")),
		aiTestTextTurn,
		aiTestTextTurn,
	}
	session := newTestSession(t, turns, &scriptedRunner{})
	session.tenantAware = true
	// The user runs /customer while the round's command is running.
	session.executor.runner = func(_ context.Context, _, _ []string) ([]byte, int, error) {
		if err := os.WriteFile(customerContextPath(session.configDir), []byte("globex.com\n"), 0o600); err != nil {
			t.Error(err)
		}
		session.ClearCustomerOverride()
		return []byte(`{"budgets":[]}`), 0, nil
	}
	scripted := session.streamer
	session.streamer = func(ctx context.Context, params anthropic.MessageNewParams, onDelta, onThinking func(string)) (anthropic.Message, error) {
		captured = append(captured, params)
		return scripted(ctx, params, onDelta, onThinking)
	}

	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "how many budgets?"}); err != nil {
		t.Fatal(err)
	}
	collectTurnEvents(t, session)
	if len(captured) != 2 {
		t.Fatalf("captured %d requests, want 2", len(captured))
	}
	first, _ := json.Marshal(captured[0].System)
	if got, _ := json.Marshal(captured[1].System); string(got) != string(first) {
		t.Fatalf("the mid-turn switch changed the system prompt:\nfirst: %s\nlater: %s", first, got)
	}
	// The round's tool results carry the update, after the tool_result block.
	results := captured[1].Messages[len(captured[1].Messages)-1]
	if len(results.Content) != 2 || results.Content[0].OfToolResult == nil || results.Content[1].OfText == nil {
		encoded, _ := json.Marshal(results)
		t.Fatalf("want [tool_result, context update], got %s", encoded)
	}
	if text := results.Content[1].OfText.Text; !strings.Contains(text, "Session context update") || !strings.Contains(text, "globex.com") {
		t.Fatalf("update does not name the new customer: %q", text)
	}

	// Announced once: the next question does not repeat it.
	if err := session.Send(aiUserInput{Kind: aiInputChat, Text: "thanks"}); err != nil {
		t.Fatal(err)
	}
	collectTurnEvents(t, session)
	last, _ := json.Marshal(captured[2].Messages[len(captured[2].Messages)-1])
	if strings.Contains(string(last), "Session context update") {
		t.Fatalf("the switch was announced twice: %s", last)
	}
}
