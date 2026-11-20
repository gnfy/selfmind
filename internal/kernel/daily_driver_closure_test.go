package kernel

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"selfmind/internal/kernel/llm"
	"selfmind/internal/kernel/memory"
)

type mediumResultBackend struct{ budgetBackend }

// mediumResult is 16000 bytes of ordinary tool output. The test measures bytes,
// not content; one unbroken run of a single letter is the tokenizer's slowest
// input and made this the package's slowest test by far.
var mediumResult = func() string {
	line := "stage completed: 42 files checked, 0 warnings, see build.log\n"
	return strings.Repeat(line, 16000/len(line)+1)[:16000]
}()

func (*mediumResultBackend) Dispatch(_ string, args map[string]interface{}) (string, error) {
	return fmt.Sprint(args["path"]) + mediumResult, nil
}

type mediumResultProvider struct {
	multiToolProvider
	maxBytes int
	// seen records each tool result the FIRST time a request carried it, keyed
	// by tool-call id, so a later request that changed one is detectable.
	seen     map[string]string
	rewrites []string
}

func (p *mediumResultProvider) StreamChat(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	if n := liveToolResultBytes(req.Messages); n > p.maxBytes {
		p.maxBytes = n
	}
	if p.seen == nil {
		p.seen = map[string]string{}
	}
	for _, msg := range req.Messages {
		if msg.Role != "tool" {
			continue
		}
		if before, ok := p.seen[msg.ToolCallID]; ok {
			if before != msg.Content {
				p.rewrites = append(p.rewrites, msg.ToolCallID)
			}
			continue
		}
		p.seen[msg.ToolCallID] = msg.Content
	}
	return p.multiToolProvider.StreamChat(ctx, req)
}

// TestRunNeverRewritesASentToolResult is the prompt-cache contract. A tool
// result's bytes are decided when it is packaged; changing them afterwards
// moves the request prefix, and the provider's cache breaks from the first
// changed message onward. Five results that each fit the per-result cap but
// together exceed the old 32 KiB rolling window must therefore reach the
// provider whole and stay byte-identical for the rest of the turn.
//
// Measured on 2026-09-18, live tool results averaged 71 KiB per run against
// that 32 KiB window, so it fired on nearly every turn: 166 of 192 cold
// provider calls immediately followed one of its rewrites, and cold calls
// carried 7.7M of the day's 9.2M uncached input tokens. The window bought back
// tens of kilobytes of cached tokens by making hundreds of kilobytes uncached.
//
// The spool_failure branch keeps the original incident's guard: evidence that
// could not be made addressable is never shortened.
func TestRunNeverRewritesASentToolResult(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("spool_failure=", fail), func(t *testing.T) {
			provider := &mediumResultProvider{multiToolProvider: multiToolProvider{toolTurns: 5}}
			sink := &fakeArtifactSink{fail: fail}
			agent := NewAgent(memory.NewMemoryManager(&mockStorage{}), &mediumResultBackend{}, provider, "helpful", 10, 1, nil)
			ctx := WithToolArtifactSink(context.Background(), sink)
			if _, _, err := agent.RunConversation(ctx, "test", "cli", "inspect five files"); err != nil {
				t.Fatal(err)
			}
			if len(provider.rewrites) != 0 {
				t.Fatalf("results were rewritten after being sent, breaking the prefix: %v", provider.rewrites)
			}
			// Whole, not shrunk: five 16000-byte results are the ordinary
			// working size and must simply be carried.
			if provider.maxBytes < 5*16000 {
				t.Fatalf("a result was shortened before the reclaim ceiling: max=%d", provider.maxBytes)
			}
			if provider.maxBytes > toolResultReclaimCeilingBytes {
				t.Fatalf("the reclaim ceiling was not enforced: max=%d", provider.maxBytes)
			}
		})
	}
}

type closurePreconditionError struct{}

func (closurePreconditionError) Error() string             { return "unresolved plan" }
func (closurePreconditionError) ToolErrorCode() string     { return "completion_precondition" }
func (closurePreconditionError) ToolErrorCategory() string { return "stale_precondition" }
func (closurePreconditionError) ModelSafeMessage() string {
	return "Resolve the plan before finishing."
}
func (closurePreconditionError) ToolRecoveryHint() string   { return "Update the plan." }
func (closurePreconditionError) ToolFailurePhase() string   { return "preparation" }
func (closurePreconditionError) ToolRetryability() string   { return "after_state_change" }
func (closurePreconditionError) ToolEffectState() string    { return "not_dispatched" }
func (closurePreconditionError) ToolStateChanged() bool     { return false }
func (closurePreconditionError) ToolAlternatives() []string { return nil }

type repairClosureBackend struct {
	budgetClosureBackend
	attempts int
}

func (b *repairClosureBackend) Dispatch(name string, args map[string]interface{}) (string, error) {
	if name == "finish_run" {
		b.attempts++
		if b.attempts == 1 {
			return "", closurePreconditionError{}
		}
	}
	return b.budgetClosureBackend.Dispatch(name, args)
}

type repairClosureProvider struct {
	mockLLMProvider
	requests     int
	changed      bool
	retryVisible bool
}

func (p *repairClosureProvider) StreamChat(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.requests++
	ch := make(chan llm.StreamEvent, 1)
	switch p.requests {
	case 1, 3:
		if p.requests == 3 {
			p.retryVisible = requestHasTool(req, "finish_run")
		}
		ch <- llm.StreamEvent{ToolCalls: []llm.ToolCall{{ID: fmt.Sprint("finish-", p.requests), Function: "finish_run", Args: `{"status":"done","summary":"done"}`}}}
	case 2:
		if p.changed {
			ch <- llm.StreamEvent{ToolCalls: []llm.ToolCall{{ID: "correct-plan", Function: "update_plan", Args: `{"plan":[{"step":"inspect","status":"completed"}]}`}}}
		} else {
			ch <- llm.StreamEvent{ToolCalls: []llm.ToolCall{{ID: "unchanged-finish", Function: "finish_run", Args: `{"status":"done","summary":"done"}`}}}
		}
	default:
		ch <- llm.StreamEvent{Content: "Finished from the recorded evidence."}
	}
	close(ch)
	return ch, nil
}

func TestFailedFinishCanRetryOnlyAfterPlanCorrection(t *testing.T) {
	for _, changed := range []bool{true, false} {
		t.Run(fmt.Sprint("changed=", changed), func(t *testing.T) {
			backend := &repairClosureBackend{}
			provider := &repairClosureProvider{changed: changed}
			agent := NewAgent(memory.NewMemoryManager(&mockStorage{}), backend, provider, "helpful", 8, 1, nil)
			if _, _, err := agent.RunConversation(context.Background(), "test", "cli", "complete the work"); err != nil {
				t.Fatal(err)
			}
			want := 1
			if changed {
				want = 2
			}
			if backend.attempts != want || provider.retryVisible != changed {
				t.Fatalf("finish attempts=%d want=%d retry visible=%v", backend.attempts, want, provider.retryVisible)
			}
		})
	}
}

type postFinishProvider struct {
	mockLLMProvider
	requests         int
	toolsAfterFinish int
}

func (p *postFinishProvider) StreamChat(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.requests++
	ch := make(chan llm.StreamEvent, 1)
	if p.requests == 1 {
		ch <- llm.StreamEvent{ToolCalls: []llm.ToolCall{{ID: "finish", Function: "finish_run", Args: `{"status":"done","summary":"verified"}`}}}
	} else {
		p.toolsAfterFinish = len(req.Tools)
		ch <- llm.StreamEvent{Content: "Verified result."}
	}
	close(ch)
	return ch, nil
}

func TestSuccessfulFinishLeavesOnlyFinalAnswer(t *testing.T) {
	provider := &postFinishProvider{}
	agent := NewAgent(memory.NewMemoryManager(&mockStorage{}), &budgetClosureBackend{}, provider, "helpful", 4, 1, nil)
	answer, _, err := agent.RunConversation(context.Background(), "test", "cli", "report verified result")
	if err != nil {
		t.Fatal(err)
	}
	if provider.requests != 2 || provider.toolsAfterFinish != 0 || answer != "Verified result." {
		t.Fatalf("post-finish requests=%d tools=%d answer=%q", provider.requests, provider.toolsAfterFinish, answer)
	}
}

func TestActionBatchPreservesCompletionReserve(t *testing.T) {
	strategy := DefaultTaskStrategy()
	strategy.MaxActionTools, strategy.ActionToolBudgetLimit, strategy.CompletionReserve = 12, 12, 2
	calls := []llm.ToolCall{{Function: "write_file"}, {Function: "write_file"}, {Function: "verify"}, {Function: "verify"}, {Function: "verify"}, {Function: "finish_run"}}
	got, dropped := filterToolCallsByStrategyAndBudget(calls, strategy, 9)
	if dropped != 2 || len(got) != 4 || got[0].Function != "write_file" || got[1].Function != "verify" || got[2].Function != "verify" || got[3].Function != "finish_run" {
		t.Fatalf("batch consumed verification reserve: kept=%v dropped=%d", got, dropped)
	}
}

func TestActionToolsDisabledDropsReserveWithoutMutatingOriginal(t *testing.T) {
	strategy := DefaultTaskStrategy()
	strategy.AllowedTools = map[string]bool{"verify": true, "read_file": true}
	closed := strategy.WithActionToolsDisabled()
	if closed.AllowsTool("verify") || closed.AllowsTool("read_file") || !closed.AllowsTool("finish_run") {
		t.Fatalf("closed strategy retains action tools: %+v", closed)
	}
	if len(strategy.AllowedTools) != 2 || !strategy.AllowsTool("verify") {
		t.Fatal("closing the iteration mutated its parent strategy")
	}
}

func TestFinishCorrectionRequiresProgressAndRejectsOtherFailures(t *testing.T) {
	for _, code := range []string{"completion_precondition", "condition_assessment_invalid", "approval_rejected", "unknown"} {
		counts := map[string]int{"finish_run": 1}
		var correction finishCorrection
		correction.observe([]toolExecutionResult{{toolName: "finish_run", errorCode: code, effectState: "not_dispatched"}}, counts)
		correction.observe([]toolExecutionResult{{toolName: "update_plan", success: true, rawResult: `{"changed":false}`}}, counts)
		if counts["finish_run"] != 1 {
			t.Fatal("no-op plan unlocked finish")
		}
		correction.observe([]toolExecutionResult{{toolName: "verify", success: true}}, counts)
		want := 1
		if code == "completion_precondition" || code == "condition_assessment_invalid" {
			want = 0
		}
		if counts["finish_run"] != want {
			t.Fatalf("%s unlocked incorrectly: %v", code, counts)
		}
		counts["finish_run"] = 1
		correction.observe([]toolExecutionResult{{toolName: "finish_run", errorCode: code, effectState: "not_dispatched"}, {toolName: "update_plan", success: true, rawResult: `{"changed":true}`}}, counts)
		if counts["finish_run"] != want {
			t.Fatal("a second state correction must follow the same progress and failure rules")
		}
	}
}

func TestCappedHiddenLifecycleToolReportsAttemptLimit(t *testing.T) {
	strategy := DefaultTaskStrategy().WithHiddenTools("finish_run")
	_, refused, _, _ := admitToolCalls(
		[]llm.ToolCall{{ID: "finish-2", Function: "finish_run", Args: `{}`}},
		strategy,
		0,
		map[string]int{"finish_run": 1},
	)
	if len(refused) != 1 || refused[0].err.code != "tool_attempt_limit" {
		t.Fatalf("expected tool_attempt_limit for capped finish_run, got %+v", refused)
	}
}

func TestFinishCorrectionSeparatesInputRepairFromCommittedAttempts(t *testing.T) {
	counts := map[string]int{"finish_run": 1}
	var correction finishCorrection
	invalid := toolExecutionResult{
		toolName: "finish_run", errorCode: "tool_arguments_invalid",
		failurePhase: "preparation", retryability: "corrected_input", effectState: "not_dispatched",
	}
	correction.observe([]toolExecutionResult{invalid}, counts)
	if counts["finish_run"] != 0 {
		t.Fatalf("not-dispatched argument correction stayed capped: %v", counts)
	}
	counts["finish_run"] = 1
	correction.observe([]toolExecutionResult{invalid}, counts)
	if counts["finish_run"] != 0 {
		t.Fatalf("uncommitted input repair consumed a completion: %v", counts)
	}
}

type argumentCorrectionProvider struct {
	mockLLMProvider
	requests     int
	retryVisible bool
	requestTools [][]string
}

func (p *argumentCorrectionProvider) StreamChat(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.requests++
	tools := make([]string, 0, len(req.Tools))
	for _, tool := range req.Tools {
		tools = append(tools, tool.Name)
	}
	p.requestTools = append(p.requestTools, tools)
	ch := make(chan llm.StreamEvent, 1)
	switch p.requests {
	case 1:
		ch <- llm.StreamEvent{ToolCalls: []llm.ToolCall{{
			ID: "completed-plan", Function: "update_plan",
			Args: `{"plan":[{"step":"complete work","status":"completed"}]}`,
		}}}
	case 2:
		ch <- llm.StreamEvent{ToolCalls: []llm.ToolCall{{
			ID: "malformed-finish", Function: "finish_run", Args: `{"status":`,
		}}}
	case 3:
		p.retryVisible = requestHasTool(req, "finish_run")
		ch <- llm.StreamEvent{ToolCalls: []llm.ToolCall{{
			ID: "corrected-finish", Function: "finish_run", Args: `{"status":"done","summary":"done"}`,
		}}}
	default:
		ch <- llm.StreamEvent{Content: "done"}
	}
	close(ch)
	return ch, nil
}

type finishCountingBackend struct {
	budgetClosureBackend
	attempts int
}

func (b *finishCountingBackend) Dispatch(name string, args map[string]interface{}) (string, error) {
	if name == "finish_run" {
		b.attempts++
	}
	return b.budgetClosureBackend.Dispatch(name, args)
}

func TestMalformedFinishArgumentsCanBeCorrectedBeforeDispatch(t *testing.T) {
	provider := &argumentCorrectionProvider{}
	backend := &finishCountingBackend{}
	agent := NewAgent(memory.NewMemoryManager(&mockStorage{}), backend, provider, "helpful", 4, 1, nil)
	answer, _, err := agent.RunConversation(context.Background(), "test", "cli", "finish the completed work")
	if err != nil {
		t.Fatal(err)
	}
	if !provider.retryVisible || backend.attempts != 1 {
		t.Fatalf("corrected retry visible=%v dispatched attempts=%d tools=%v", provider.retryVisible, backend.attempts, provider.requestTools)
	}
	if !strings.Contains(answer, "done") {
		t.Fatalf("finish result = %q", answer)
	}
}

func TestTailInProgressStepAutoClosesAfterActionExecution(t *testing.T) {
	provider := &boundaryProvider{responses: []llm.ChatResponse{
		{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
			ID: "p1", Function: "update_plan",
			Args: `{"plan":[{"step":"Inspect current state","status":"completed"},{"step":"Verify final output","status":"in_progress"}]}`,
		}}},
		{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
			ID: "r1", Function: "read_file", Args: `{"path":"a.txt"}`,
		}}},
		{Content: "Verified final output.", FinishReason: "stop"},
	}}
	backend := &projectingPlanBackend{}
	agent := NewAgent(memory.NewMemoryManager(&mockStorage{}), backend, provider, "helpful", 6, 1, nil)
	events := make(chan string, 64)
	persistedCalls := 0
	ctx := WithTaskStrategy(WithEventChannel(context.Background(), events), DefaultTaskStrategy())
	ctx = WithTailPlanStepCompleter(ctx, func(_ context.Context, stepID string) (string, error) {
		persistedCalls++
		return fmt.Sprintf(`{"changed":true,"plan":[{"step_id":"step-1","step":"Inspect current state","status":"completed"},{"step_id":%q,"step":"Verify final output","status":"completed"}]}`, stepID), nil
	})
	answer, _, err := agent.RunConversation(ctx, "test", "cli", "inspect and verify")
	if err != nil {
		t.Fatal(err)
	}
	close(events)
	if answer != "Verified final output." || len(provider.requests) != 3 {
		t.Fatalf("answer=%q requests=%d, want 3 requests without extra plan_repair round", answer, len(provider.requests))
	}
	if persistedCalls != 1 {
		t.Fatalf("tail plan step completer calls = %d, want 1", persistedCalls)
	}
	reason := ""
	planUpdatedCount := 0
	for raw := range events {
		if event, ok := DecodeAgentEvent(raw); ok {
			if event.Type == "turn.completed" {
				reason, _ = event.Payload["completion_reason"].(string)
			}
			if event.Type == "plan.updated" {
				planUpdatedCount++
			}
		}
	}
	if reason != "completed" {
		t.Fatalf("completion_reason = %q, want completed", reason)
	}
	if planUpdatedCount < 2 {
		t.Fatalf("plan.updated events = %d, want >= 2 (initial update_plan + auto-closed tail step)", planUpdatedCount)
	}
}

func TestTailInProgressStepWithVerificationRequiredDoesNotAutoCloseWithoutRepair(t *testing.T) {
	provider := &boundaryProvider{responses: []llm.ChatResponse{
		{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
			ID: "p1", Function: "update_plan",
			Args: `{"plan":[{"step":"Inspect current state","status":"completed"},{"step":"Verify final output","status":"in_progress","verification_required":true,"success_criteria":"Output verified"}]}`,
		}}},
		{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
			ID: "r1", Function: "read_file", Args: `{"path":"a.txt"}`,
		}}},
		{Content: "Premature stop before closing verification_required step.", FinishReason: "stop"},
		{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
			ID: "p2", Function: "update_plan",
			Args: `{"plan":[{"step":"Inspect current state","status":"completed"},{"step":"Verify final output","status":"completed","verification_required":true,"success_criteria":"Output verified"}]}`,
		}}},
		{Content: "Verified and closed.", FinishReason: "stop"},
	}}
	backend := &projectingPlanBackend{}
	agent := NewAgent(memory.NewMemoryManager(&mockStorage{}), backend, provider, "helpful", 6, 1, nil)
	persistedCalls := 0
	ctx := WithTaskStrategy(context.Background(), DefaultTaskStrategy())
	ctx = WithTailPlanStepCompleter(ctx, func(_ context.Context, stepID string) (string, error) {
		persistedCalls++
		return "", nil
	})
	answer, _, err := agent.RunConversation(ctx, "test", "cli", "inspect and verify")
	if err != nil {
		t.Fatal(err)
	}
	if persistedCalls != 0 {
		t.Fatalf("verification_required step must not auto-close, completer calls = %d", persistedCalls)
	}
	if len(provider.requests) != 5 || answer != "Verified and closed." {
		t.Fatalf("expected plan_repair round to close verification_required step: requests=%d answer=%q", len(provider.requests), answer)
	}
}
