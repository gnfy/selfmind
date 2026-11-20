package kernel

import (
	"strings"

	"selfmind/internal/kernel/llm"
)

type refusedToolCall struct {
	call llm.ToolCall
	err  toolAdmissionError
}

// Batch admission reserves calls before dispatch, including nested-tool room.
// A loop-owned boundary hold cancels that reservation; an attempted failure or
// uncertain effect does not. Lifecycle correction keeps its separate limits.
func releaseHeldToolReservations(calls []llm.ToolCall, results []toolExecutionResult, counts map[string]int) int {
	actions := 0
	for i, result := range results {
		if !result.heldBeforeDispatch || i >= len(calls) {
			continue
		}
		name := strings.TrimSpace(calls[i].Function)
		counts[name] = max(0, counts[name]-1)
		if countsAgainstActionBudget(name) {
			actions++
		}
	}
	return actions
}

// Admission changes dispatch, never the fact that the model requested a call.
// Keep rejected calls paired with typed results, including calls excluded by
// the reduced completion schema. Neither a dispatch claim nor budget is spent.
func admitToolCalls(requested []llm.ToolCall, strategy TaskStrategy, used int, counts map[string]int) ([]llm.ToolCall, []refusedToolCall, int, int) {
	allowed, budget := filterToolCallsByStrategyAndBudget(requested, strategy, used)
	allowed, caps := filterToolCallsByLifecycleCaps(allowed, counts)
	admitted := make(map[string]bool, len(allowed))
	for _, call := range allowed {
		admitted[call.ID] = true
	}
	var refused []refusedToolCall
	for _, call := range requested {
		if admitted[call.ID] {
			continue
		}
		code := "tool_budget_exhausted"
		finalAnswerOnly := strategy.AllowedTools != nil && len(strategy.AllowedTools) == 0
		if !strategy.AllowsTool(call.Function) {
			atBudgetBoundary := used >= strategy.MaxActionTools ||
				(strategy.CompletionReserve > 0 && used >= strategy.ActionToolBudgetLimit-strategy.CompletionReserve)
			if !atBudgetBoundary || finalAnswerOnly {
				code = "tool_not_available"
				budget--
			}
		}
		if !finalAnswerOnly {
			if cap := lifecycleToolCap(call.Function); cap > 0 && counts[call.Function] >= cap {
				code = "tool_attempt_limit"
			}
		}
		refused = append(refused, refusedToolCall{call: call, err: toolAdmissionError{code: code}})
	}
	return allowed, refused, budget + caps, caps
}

func requestedCallsWithRefusals(allowed []llm.ToolCall, refused []refusedToolCall) []llm.ToolCall {
	out := append([]llm.ToolCall(nil), allowed...)
	for _, rejected := range refused {
		out = append(out, rejected.call)
	}
	return out
}

func allowedAfterTransferProposal(name string) bool {
	switch strings.TrimSpace(name) {
	case "work_select", "finish_run", "queue_user_input",
		"read_file", "list_files", "ls_r", "search_files", "batch_read", "tool_output_view",
		"work_inspect", "work_search", "session_search",
		"get_current_time", "tool_search":
		return true
	default:
		return false
	}
}

func filterToolCallsForProposedTransfer(allowed []llm.ToolCall, refused []refusedToolCall) ([]llm.ToolCall, []refusedToolCall) {
	kept := make([]llm.ToolCall, 0, len(allowed))
	for _, call := range allowed {
		if allowedAfterTransferProposal(call.Function) {
			kept = append(kept, call)
			continue
		}
		refused = append(refused, refusedToolCall{
			call: call,
			err:  toolAdmissionError{code: "transfer_proposal_pending"},
		})
	}
	return kept, refused
}

func hasRefusalCode(refused []refusedToolCall, code string) bool {
	for _, item := range refused {
		if item.err.code == code {
			return true
		}
	}
	return false
}

type toolAdmissionError struct{ code string }

func (e toolAdmissionError) Error() string {
	switch e.code {
	case "tool_not_available":
		return "Tool call was not executed: this tool is unavailable in the current turn phase or strategy."
	case "tool_attempt_limit":
		return "Tool call was not executed: this lifecycle tool reached its bounded attempt limit."
	case "transfer_proposal_pending":
		return "Tool call was not executed: a work_select resume transfer is proposed for gateway commit after this turn, and executing tool side effects now would cancel that transfer."
	default:
		return "Tool call was not executed: the action budget is exhausted or reserved for verification."
	}
}
func (e toolAdmissionError) ModelSafeMessage() string { return e.Error() }
func (e toolAdmissionError) ToolErrorCode() string    { return e.code }
func (toolAdmissionError) ToolErrorCategory() string  { return "policy" }
func (e toolAdmissionError) ToolRecoveryHint() string {
	if e.code == "transfer_proposal_pending" {
		return "Respond to the user now (or call finish_run) without executing effectful tools so the gateway can commit and start the proposed continuation run immediately after this turn."
	}
	return "Use the currently exposed tools to record an honest outcome from existing evidence. Do not claim the refused action happened. If necessary work remains, preserve it as unfinished."
}
func (toolAdmissionError) ToolFailurePhase() string   { return "admission" }
func (toolAdmissionError) ToolRetryability() string   { return "after_policy_change" }
func (toolAdmissionError) ToolEffectState() string    { return "not_dispatched" }
func (toolAdmissionError) ToolStateChanged() bool     { return false }
func (toolAdmissionError) ToolAlternatives() []string { return nil }
