package kernel

import (
	"context"
	"sync"
)

// RunExecutionState is the small mutable cursor shared by the plan tool and
// subsequent tool dispatches in one Run. The durable plan remains authoritative;
// this cursor only correlates a dispatch with the plan version/step that was
// current when the call began.
type RunExecutionState struct {
	mu          sync.RWMutex
	planVersion int
	planStepID  string
}

type runExecutionStateKey struct{}
type tailPlanStepCompleterKey struct{}

// TailPlanStepCompleter patches the final in-progress plan step to completed in
// durable storage and returns the raw update_plan receipt JSON.
type TailPlanStepCompleter func(ctx context.Context, stepID string) (string, error)

func NewRunExecutionState() *RunExecutionState { return &RunExecutionState{} }

func WithRunExecutionState(ctx context.Context, state *RunExecutionState) context.Context {
	if ctx == nil || state == nil {
		return ctx
	}
	return context.WithValue(ctx, runExecutionStateKey{}, state)
}

func ensureRunExecutionState(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if state, _ := ctx.Value(runExecutionStateKey{}).(*RunExecutionState); state != nil {
		return ctx
	}
	return WithRunExecutionState(ctx, NewRunExecutionState())
}

func WithTailPlanStepCompleter(ctx context.Context, completer TailPlanStepCompleter) context.Context {
	if ctx == nil || completer == nil {
		return ctx
	}
	return context.WithValue(ctx, tailPlanStepCompleterKey{}, completer)
}

func tailPlanStepCompleterFromContext(ctx context.Context) TailPlanStepCompleter {
	if ctx == nil {
		return nil
	}
	completer, _ := ctx.Value(tailPlanStepCompleterKey{}).(TailPlanStepCompleter)
	return completer
}

func UpdateRunExecutionPlan(ctx context.Context, version int, stepID string) {
	if ctx == nil {
		return
	}
	state, _ := ctx.Value(runExecutionStateKey{}).(*RunExecutionState)
	if state == nil {
		return
	}
	state.mu.Lock()
	state.planVersion = version
	state.planStepID = stepID
	state.mu.Unlock()
}

func CurrentRunExecutionPlan(ctx context.Context) (version int, stepID string) {
	if ctx == nil {
		return 0, ""
	}
	state, _ := ctx.Value(runExecutionStateKey{}).(*RunExecutionState)
	if state == nil {
		return 0, ""
	}
	state.mu.RLock()
	defer state.mu.RUnlock()
	return state.planVersion, state.planStepID
}

// A selected current Run Plan is the initial accepted version. Historical
// context cannot seed another Run's cursor, and later receipts take precedence.
func seedSelectedPlanCursor(ctx context.Context) {
	if version, _ := CurrentRunExecutionPlan(ctx); version != 0 {
		return
	}
	runtime, ok := TaskRuntimeContextFromContext(ctx)
	scope, scoped := ToolInvocationScopeFromContext(ctx)
	if !ok || !scoped || scope.RunID == "" || runtime.RunID != scope.RunID || runtime.PlanVersion < 1 || len(runtime.Plan) == 0 {
		return
	}
	stepID := ""
	for _, step := range runtime.Plan {
		if step.Status == "in_progress" {
			stepID = step.StepID
			break
		}
	}
	UpdateRunExecutionPlan(ctx, runtime.PlanVersion, stepID)
}
