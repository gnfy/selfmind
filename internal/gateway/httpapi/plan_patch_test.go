package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"selfmind/internal/control"
	"selfmind/internal/gateway/api"
	"selfmind/internal/kernel"
	"selfmind/internal/kernel/llm"
	"selfmind/internal/tools"
)

func TestPlanPatchPublishesCompleteAcceptedState(t *testing.T) {
	ctx := kernel.WithRunExecutionState(context.Background(), kernel.NewRunExecutionState())
	daemon, store, identity := newTaskViewServer(t)
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Inspect, change and report", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, task, "cli", "Inspect, change and report")
	if err != nil {
		t.Fatal(err)
	}
	ctx = tools.WithRunPlanProjection(ctx, daemon.coordinator().newRunPlanProjection(identity, run, kernel.ToolInvocationScope{}))
	registry := tools.NewRegistry()
	registry.Register(tools.NewUpdatePlanTool())
	first, err := registry.DispatchResult("update_plan", map[string]interface{}{"_context": ctx, "plan": []interface{}{
		map[string]interface{}{"step": "Inspect the source", "status": "in_progress"},
		map[string]interface{}{"step": "Apply the change", "status": "pending", "success_criteria": "the requested change is present"},
		map[string]interface{}{"step": "Report the result", "status": "pending"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var initial struct {
		Plan    []tools.PlanStep `json:"plan"`
		Version int              `json:"plan_version"`
	}
	if err = json.Unmarshal([]byte(first.Output), &initial); err != nil || len(initial.Plan) != 3 {
		t.Fatalf("initial plan: %s %v", first.Output, err)
	}
	updated, err := registry.DispatchResult("update_plan", map[string]interface{}{"_context": ctx, "mode": "patch", "plan": []interface{}{
		map[string]interface{}{"step_id": initial.Plan[0].StepID, "status": "completed"},
		map[string]interface{}{"step_id": initial.Plan[1].StepID, "status": "in_progress"},
	}})
	if err != nil {
		t.Fatalf("cannot submit changed steps without restating the full Plan: %v", err)
	}
	var accepted struct {
		Plan    []tools.PlanStep `json:"plan"`
		Version int              `json:"plan_version"`
	}
	if err = json.Unmarshal([]byte(updated.Output), &accepted); err != nil || len(accepted.Plan) != 3 {
		t.Fatalf("incomplete accepted receipt: %s %v", updated.Output, err)
	}
	durable, err := store.LatestRunPlan(ctx, identity.TenantID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Version != initial.Version+1 || durable.Version != accepted.Version || len(durable.Steps) != 3 {
		t.Fatalf("version/state diverged: %+v %+v", accepted, durable)
	}
	for i, status := range []string{"completed", "in_progress", "pending"} {
		if accepted.Plan[i].Status != status || durable.Steps[i].Status != status || accepted.Plan[i].StepID != initial.Plan[i].StepID {
			t.Fatalf("step %d drifted: %+v", i, accepted)
		}
	}
	if accepted.Plan[1].SuccessCriteria != initial.Plan[1].SuccessCriteria || accepted.Plan[2].Step != initial.Plan[2].Step {
		t.Fatal("patch erased unchanged obligations")
	}
	// A patch entry with step_id may omit status to update success_criteria/verification_required while preserving the step's status.
	criteriaPatch, err := registry.DispatchResult("update_plan", map[string]interface{}{"_context": ctx, "mode": "patch", "plan": []interface{}{
		map[string]interface{}{"step_id": initial.Plan[2].StepID, "success_criteria": "report file exists", "verification_required": true},
	}})
	if err != nil {
		t.Fatalf("patch without status failed: %v", err)
	}
	if err = json.Unmarshal([]byte(criteriaPatch.Output), &accepted); err != nil || accepted.Plan[2].Status != "pending" || accepted.Plan[2].SuccessCriteria != "report file exists" || !accepted.Plan[2].VerificationRequired {
		t.Fatalf("patch without status did not preserve status or update criteria: %s %v", criteriaPatch.Output, err)
	}
	// A concurrent accepted snapshot does not silently become this response's base.
	newer, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "other accepted change", []control.RunPlanStepInput{
		{StepID: initial.Plan[0].StepID, Status: "completed"},
		{StepID: initial.Plan[1].StepID, Status: "in_progress"},
		{StepID: initial.Plan[2].StepID, Status: "completed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = registry.DispatchResult("update_plan", map[string]interface{}{"_context": ctx, "mode": "patch", "plan": []interface{}{map[string]interface{}{"step_id": initial.Plan[1].StepID, "status": "completed"}}})
	var coded interface{ ToolErrorCode() string }
	if !errors.As(err, &coded) || coded.ToolErrorCode() != "plan_version_changed" {
		t.Fatalf("stale runtime version was not refused: %v", err)
	}
	retained, err := store.LatestRunPlan(ctx, identity.TenantID, run.ID)
	if err != nil || retained.Version != newer.Plan.Version || retained.Steps[1].Status != "in_progress" {
		t.Fatal("stale patch changed current state")
	}

}

func TestPlanPatchAndSnapshotConvergeAcrossTheProductionMessagePath(t *testing.T) {
	for _, patch := range []bool{false, true} {
		name := "snapshot"
		if patch {
			name = "patch"
		}
		t.Run(name, func(t *testing.T) {
			provider := &receiptScriptedProvider{}
			provider.script = func(n int32, receipt []map[string]interface{}) []llm.ToolCall {
				switch n {
				case 1:
					return []llm.ToolCall{planCall(n,
						map[string]interface{}{"step": "Inspect sources", "status": "in_progress", "success_criteria": "Source was read"},
						map[string]interface{}{"step": "Review the scope", "status": "pending", "success_criteria": "Scope is understood"},
						map[string]interface{}{"step": "Report scope", "status": "pending"})}
				case 2:
					return []llm.ToolCall{{ID: "read-input", Function: "read_file", Args: `{"path":"input.txt"}`}}
				case 3:
					entries := []map[string]interface{}{{"step_id": receipt[0]["step_id"], "status": "completed"}, {"step_id": receipt[1]["step_id"], "status": "in_progress"}}
					if !patch {
						entries = append(entries, map[string]interface{}{"step_id": receipt[2]["step_id"], "status": "pending"})
					}
					return []llm.ToolCall{patchFlowCall(n, patch, entries), {ID: "review-input", Function: "read_file", Args: `{"path":"notes.txt"}`}}
				default:
					entries := []map[string]interface{}{{"step_id": receipt[1]["step_id"], "status": "completed"}, {"step_id": receipt[2]["step_id"], "status": "completed"}}
					if !patch {
						entries = append([]map[string]interface{}{{"step_id": receipt[0]["step_id"], "status": "completed"}}, entries...)
					}
					return []llm.ToolCall{patchFlowCall(n, patch, entries), finishCall()}
				}
			}
			flow := newPlanFlowDaemon(t, provider)
			if err := os.WriteFile(filepath.Join(flow.ws.LocalPath, "notes.txt"), []byte("Review scope note"), 0600); err != nil {
				t.Fatal(err)
			}
			response := flow.run(t)
			if provider.calls.Load() != 4 {
				t.Fatalf("extra reconciliation or final generation: %d model calls", provider.calls.Load())
			}
			if n := flow.count(t, response.Task.ID, "tool.started", `"tool":"read_file"`); n != 2 {
				t.Fatalf("progress held or repeated an independent read: %d", n)
			}
			events, err := flow.store.ListTaskEvents(context.Background(), response.Task.ID, 300)
			if err != nil {
				t.Fatal(err)
			}
			sort.Slice(events, func(i, j int) bool { return events[i].Cursor < events[j].Cursor })
			versions := 0
			for _, e := range events {
				if e.Type != "plan.updated" {
					continue
				}
				var p struct {
					Plan    []tools.PlanStep `json:"plan"`
					Version int              `json:"plan_version"`
				}
				if err = json.Unmarshal(e.Payload, &p); err != nil || len(p.Plan) != 3 {
					t.Fatalf("UI would receive a partial Plan: %s %v", e.Payload, err)
				}
				versions++
				if p.Version != versions {
					t.Fatalf("accepted versions diverged: %d after %d", p.Version, versions-1)
				}
			}
			if versions != 3 {
				t.Fatalf("visible progress missing: %d", versions)
			}
			p, err := flow.store.LatestRunPlan(context.Background(), flow.owner.TenantID, response.Run.ID)
			if err != nil || len(p.Steps) != 3 || p.Version != 3 {
				t.Fatalf("durable Plan differs: %+v %v", p, err)
			}
			for _, s := range p.Steps {
				if s.Status != "completed" {
					t.Fatal("finish ignored an untouched open step")
				}
			}
		})
	}
}

func patchFlowCall(n int32, patch bool, entries []map[string]interface{}) llm.ToolCall {
	args := map[string]interface{}{"plan": entries}
	if patch {
		args["mode"] = "patch"
	}
	raw, _ := json.Marshal(args)
	return llm.ToolCall{ID: fmt.Sprintf("plan-%d", n), Function: "update_plan", Args: string(raw)}
}

type finalTextOnNilCallsProvider struct {
	receiptScriptedProvider
}

func (p *finalTextOnNilCallsProvider) StreamChat(ctx context.Context, request llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	ch, err := p.receiptScriptedProvider.StreamChat(ctx, request)
	if err != nil {
		return nil, err
	}
	ev := <-ch
	if len(ev.ToolCalls) == 0 && ev.Content == "" {
		ev.Content = submittedFinalBody
	}
	out := make(chan llm.StreamEvent, 1)
	out <- ev
	close(out)
	return out, nil
}

func TestTailInProgressStepAutoClosesAndPersistsToDurablePlanStore(t *testing.T) {
	provider := &finalTextOnNilCallsProvider{}
	provider.script = func(n int32, _ []map[string]interface{}) []llm.ToolCall {
		switch n {
		case 1:
			return []llm.ToolCall{planCall(n,
				map[string]interface{}{"step": "Inspect sources", "status": "completed"},
				map[string]interface{}{"step": "Verify final note", "status": "in_progress"})}
		case 2:
			return []llm.ToolCall{{ID: "read-input", Function: "read_file", Args: `{"path":"input.txt"}`}}
		default:
			return nil
		}
	}
	flow := newPlanFlowDaemon(t, provider)
	response := flow.run(t)
	runAfter, err := flow.store.GetRun(context.Background(), flow.owner.TenantID, response.Run.ID)
	if err != nil || runAfter == nil || runAfter.Status != "done" {
		t.Fatalf("run after = %+v err=%v, want done", runAfter, err)
	}
	p, err := flow.store.LatestRunPlan(context.Background(), flow.owner.TenantID, response.Run.ID)
	if err != nil || len(p.Steps) != 2 || p.Version != 2 {
		t.Fatalf("durable Plan was not patched on auto-close: %+v %v", p, err)
	}
	for i, s := range p.Steps {
		if s.Status != "completed" {
			t.Fatalf("step %d status = %q, want completed in durable SQLite store", i, s.Status)
		}
	}
	units, err := flow.store.ListRunWorkUnits(context.Background(), flow.owner.TenantID, response.Run.ID)
	if err != nil || len(units) == 0 || units[0].PlanStatus != "completed" {
		t.Fatalf("durable work unit plan_status was not updated to completed: %+v %v", units, err)
	}
}

func TestTailInProgressStepRejectsAutoCloseAndRollsBackSQLiteWhenCriteriaRestated(t *testing.T) {
	provider := &finalTextOnNilCallsProvider{}
	provider.script = func(n int32, steps []map[string]interface{}) []llm.ToolCall {
		switch n {
		case 1:
			return []llm.ToolCall{planCall(n,
				map[string]interface{}{"step": "Inspect sources", "status": "completed"},
				map[string]interface{}{"step": "Verify final note", "status": "in_progress", "success_criteria": "original acceptance bar"})}
		case 2:
			return []llm.ToolCall{patchFlowCall(n, true, []map[string]interface{}{
				{"step_id": steps[1]["step_id"], "status": "in_progress", "success_criteria": "weakened acceptance bar"},
			})}
		case 3:
			return []llm.ToolCall{{ID: "read-input", Function: "read_file", Args: `{"path":"input.txt"}`}}
		default:
			return nil
		}
	}
	flow := newPlanFlowDaemon(t, provider)
	response, code := flow.daemon.ProcessMessage(context.Background(), api.MessageRequest{
		Platform: "cli", PlatformUserID: "local", Channel: "plan-flow", WorkspaceID: flow.ws.ID,
		Content: "Inspect input.txt and report the scope", ApprovalMode: "full-auto",
	})
	if code != 200 || response.Run == nil {
		t.Fatalf("unexpected response code=%d response=%+v", code, response)
	}
	runAfter, err := flow.store.GetRun(context.Background(), flow.owner.TenantID, response.Run.ID)
	if err != nil || runAfter == nil || runAfter.Status == "done" {
		t.Fatalf("run after = %+v err=%v, want incomplete/interrupted when tail criteria restated", runAfter, err)
	}
	p, err := flow.store.LatestRunPlan(context.Background(), flow.owner.TenantID, response.Run.ID)
	if err != nil || len(p.Steps) != 2 || p.Version != 2 {
		t.Fatalf("durable Plan version should stay at 2 (rolled back auto-close): %+v %v", p, err)
	}
	if p.Steps[1].Status != "in_progress" {
		t.Fatalf("tail step status in SQLite = %q, want in_progress (no split-brain commit)", p.Steps[1].Status)
	}
}

func TestUpdatePlanOmittedModeWithExistingStepIDsPreservesCompletedAndPendingSteps(t *testing.T) {
	ctx := kernel.WithRunExecutionState(context.Background(), kernel.NewRunExecutionState())
	daemon, store, identity := newTaskViewServer(t)
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Multi-step release", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, task, "cli", "Multi-step release")
	if err != nil {
		t.Fatal(err)
	}
	ctx = tools.WithRunPlanProjection(ctx, daemon.coordinator().newRunPlanProjection(identity, run, kernel.ToolInvocationScope{}))
	registry := tools.NewRegistry()
	registry.Register(tools.NewUpdatePlanTool())
	first, err := registry.DispatchResult("update_plan", map[string]interface{}{"_context": ctx, "plan": []interface{}{
		map[string]interface{}{"step": "Step 1 preflight", "status": "completed"},
		map[string]interface{}{"step": "Step 2 build", "status": "in_progress"},
		map[string]interface{}{"step": "Step 3 merge", "status": "pending"},
		map[string]interface{}{"step": "Step 4 record", "status": "pending"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var initial struct {
		Plan    []tools.PlanStep `json:"plan"`
		Version int              `json:"plan_version"`
	}
	if err = json.Unmarshal([]byte(first.Output), &initial); err != nil || len(initial.Plan) != 4 {
		t.Fatalf("initial plan: %s %v", first.Output, err)
	}
	// Submit only step 2 and step 3 without mode="patch": step 1 (completed) and step 4 (pending) must remain intact.
	second, err := registry.DispatchResult("update_plan", map[string]interface{}{"_context": ctx, "plan": []interface{}{
		map[string]interface{}{"step_id": initial.Plan[1].StepID, "status": "completed"},
		map[string]interface{}{"step_id": initial.Plan[2].StepID, "status": "in_progress"},
	}})
	if err != nil {
		t.Fatalf("implicit patch update_plan failed: %v", err)
	}
	var accepted struct {
		Plan             []tools.PlanStep `json:"plan"`
		Version          int              `json:"plan_version"`
		AcceptanceReview []string         `json:"acceptance_review"`
	}
	if err = json.Unmarshal([]byte(second.Output), &accepted); err != nil || len(accepted.Plan) != 4 {
		t.Fatalf("expected all 4 steps preserved, got: %s %v", second.Output, err)
	}
	if len(accepted.AcceptanceReview) != 0 {
		t.Fatalf("unexpected cancellation deferral review on implicit patch: %+v", accepted.AcceptanceReview)
	}
	wantStatuses := []string{"completed", "completed", "in_progress", "pending"}
	for i, want := range wantStatuses {
		if accepted.Plan[i].StepID != initial.Plan[i].StepID || accepted.Plan[i].Status != want {
			t.Fatalf("step %d = %+v, want id=%s status=%s", i, accepted.Plan[i], initial.Plan[i].StepID, want)
		}
	}
}

func TestCompleteRunRefusesWaitingUserNumberedMenuWithoutClarifyOnOpenPlan(t *testing.T) {
	ctx := kernel.WithRunExecutionState(context.Background(), kernel.NewRunExecutionState())
	daemon, store, identity := newTaskViewServer(t)
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Release RUQX-1727", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, task, "cli", "Release RUQX-1727")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "release plan", []control.RunPlanStepInput{
		{Step: "Preflight check", Status: "completed"},
		{Step: "Confirm and execute build", Status: "in_progress"},
		{Step: "Merge GitOps PR", Status: "pending"},
	}); err != nil {
		t.Fatal(err)
	}
	ctx = kernel.WithToolInvocationScope(ctx, kernel.ToolInvocationScope{RunID: run.ID, PersonID: identity.PersonID, ControlTenantID: identity.TenantID})
	session := &runCompletionSession{
		coordinator: daemon.coordinator(),
		identity:    identity,
		task:        task,
		run:         run,
		req:         api.MessageRequest{Channel: "cli"},
		waiters:     make(map[string]chan error),
	}
	ch := make(chan string, 16)
	go func() {
		for raw := range ch {
			if ev, ok := kernel.DecodeAgentEvent(raw); ok && ev.Type == "run.flush" {
				if id, _ := ev.Payload["barrier_id"].(string); id != "" {
					session.acknowledge(id, nil)
				}
			}
		}
	}()
	defer close(ch)
	ctx = kernel.WithEventChannel(ctx, ch)

	_, err = session.CompleteRun(ctx, map[string]interface{}{
		"status":         "waiting_user",
		"final_response": "预检已通过，请确认下一步方式：\n1. 构建 + 成功后自动合并部署 PR\n2. 仅构建生产镜像，不自动合并 PR\n3. 取消本次发布",
	}, nil)
	if err == nil {
		t.Fatal("expected finish_run(waiting_user) with prose numbered menu on open plan without clarify to be refused")
	}
	var retryable interface{ ToolRetryability() string }
	if !errors.As(err, &retryable) || retryable.ToolRetryability() != "corrected_input" {
		t.Fatalf("expected corrected_input retryability so finish_run cap is refunded, got %v", err)
	}
}
