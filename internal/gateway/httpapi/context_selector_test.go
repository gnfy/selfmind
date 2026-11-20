package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"selfmind/internal/control"
	"selfmind/internal/control/controltest"
	"selfmind/internal/gateway/api"
	"selfmind/internal/gateway/delivery"
	"selfmind/internal/kernel"
	"selfmind/internal/kernel/llm"
)

func TestCurrentRuntimeFactsComeFromTheExecutingDaemonAndRun(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "facts-user", "User")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "current facts", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	root, err := store.StartRun(ctx, task, "cli", "inspect the current state")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Control: store, RuntimeStatusFunc: func() api.GatewayRuntimeInfo {
		return api.GatewayRuntimeInfo{BuildFingerprint: "executing-build", Commit: "daemon-commit"}
	}}
	if err := server.ConfigureWorkRunCapacity(2, 2); err != nil {
		t.Fatal(err)
	}
	c := server.coordinator()
	selected := c.selectedTaskRuntimeContextWithMode(ctx, task, root, nil, "cli", "cli", "inspect current state", attachContextNone, nil)
	if o := selected.RuntimeObservation; o == nil || o.BuildFingerprint != "executing-build" || o.MaxActiveWorkRuns != 2 || o.ResumesRunID != "" || !o.ObservedAt.Equal(root.StartedAt) {
		t.Fatalf("runtime facts were replaced by history or display labels: %+v", o)
	}
	if err := store.FinishRun(ctx, identity.TenantID, root.ID, "waiting_user"); err != nil {
		t.Fatal(err)
	}
	child, err := store.StartRunWithOptions(ctx, task, "cli", "continue", control.StartRunOptions{ResumesRunID: root.ID})
	if err != nil {
		t.Fatal(err)
	}
	selected = c.selectedTaskRuntimeContextWithMode(ctx, task, child, nil, "cli", "cli", "continue", attachContextFull, root)
	if selected.RuntimeObservation.ResumesRunID != root.ID {
		t.Fatalf("actual continuation was not represented: %+v", selected.RuntimeObservation)
	}
}

func TestWorkContinuityHintsSurfaceWaitingRunForShortReply(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "hint-user", "User")
	if err != nil {
		t.Fatal(err)
	}
	waitingTask, err := store.CreateTask(ctx, control.TaskCreate{
		TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Release RUQX-818", Channel: "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitingRun, err := store.StartRun(ctx, waitingTask, "cli", "Prepare two production builds and wait for confirmation")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, identity.TenantID, waitingRun.ID, "waiting_user"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveHandoff(ctx, control.Handoff{ID: "handoff_run_" + waitingRun.ID, TaskID: waitingTask.ID, Summary: "Preflight observed yesterday", ChangedFiles: []string{"repo/config.yaml"}, Risks: []string{"Last check failed: missing credentials"}}); err != nil {
		t.Fatal(err)
	}
	interactionTask, err := store.CreateTask(ctx, control.TaskCreate{
		TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "确认执行", Channel: "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	interactionRun, err := store.StartRun(ctx, interactionTask, "cli", "确认执行")
	if err != nil {
		t.Fatal(err)
	}

	server := &Server{Control: store}
	hints := server.coordinator().workContinuityHints(ctx, identity, interactionRun, "cli", 3)
	if len(hints) != 1 || hints[0].RunID != waitingRun.ID {
		t.Fatalf("short reply continuity hints=%+v, want waiting run %s", hints, waitingRun.ID)
	}
	selected := kernel.TaskRuntimeContext{TaskID: interactionTask.ID, RunID: interactionRun.ID, WorkContinuityHints: hints}
	prompt := selected.Prompt(10000)
	for _, want := range []string{"Work Continuity Hints", waitingRun.ID, "Release RUQX-818", "waiting_user", "work_select", "repo/config.yaml", "Last check failed: missing credentials"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("continuity hint prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestSelectedTaskRuntimeContextReadsControlSlices(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)

	identity, err := store.ResolveOrCreateAccount(ctx, "tenant-a", "cli", "local", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := store.RegisterWorkspace(ctx, control.Workspace{
		TenantID:      identity.TenantID,
		OwnerPersonID: identity.PersonID,
		Name:          "repo",
		LocalPath:     "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{
		TenantID:    identity.TenantID,
		PersonID:    identity.PersonID,
		WorkspaceID: ws.ID,
		Title:       "Context task",
		Channel:     "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The parent run this continuation resumes: its handoff, artifacts, and
	// events are the run-scoped slice the selector must load (P0). A second,
	// unrelated finished run proves other runs' slices stay out.
	parent, err := store.StartRun(ctx, task, "cli", "input")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveHandoff(ctx, control.Handoff{
		ID:        "handoff_run_" + parent.ID,
		TaskID:    task.ID,
		Summary:   "Latest handoff summary",
		NextSteps: []string{"finish selector"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveArtifact(ctx, control.Artifact{
		TaskID: task.ID,
		RunID:  parent.ID,
		Kind:   "file",
		Name:   "agent.go",
		URI:    "internal/kernel/agent.go",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendEvent(ctx, control.Event{
		TaskID:  task.ID,
		RunID:   parent.ID,
		Type:    "tool.completed",
		Channel: "cli",
		Payload: mustJSON(map[string]string{"result": "read agent.go"}),
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := json.Marshal([]llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "read", Function: "read_file", Args: `{"path":"selector.json"}`}}},
		{Role: "tool", ToolCallID: "read", Content: "selector state=ready"},
	})
	if err := store.SaveLoopCheckpoint(ctx, control.LoopCheckpointRecord{
		TenantID: identity.TenantID, PersonID: identity.PersonID, TaskID: task.ID, RunID: parent.ID,
		Outcome: "complete_turn", Snapshot: snapshot,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, identity.TenantID, parent.ID, "waiting_user"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendEvent(ctx, control.Event{
		TaskID:  task.ID,
		Type:    "tool.completed",
		Channel: "cli",
		Payload: mustJSON(map[string]string{"result": "unrelated task-wide event"}),
	}); err != nil {
		t.Fatal(err)
	}

	server := &Server{Control: store}
	selected := server.coordinator().selectedTaskRuntimeContext(ctx, task, nil, ws, "cli", "cli", "continue the context selector work", false)
	prompt := selected.Prompt(10000)
	for _, want := range []string{
		task.ID,
		"Latest handoff summary",
		"internal/kernel/agent.go",
		"tool.completed",
		"read agent.go",
		"selector state=ready",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("selected prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "unrelated task-wide event") {
		t.Fatalf("run-scoped selection leaked a task-wide event:\n%s", prompt)
	}
	if selected.PriorChannel != parent.Channel {
		t.Fatalf("prior channel must come from the parent run, got %q", selected.PriorChannel)
	}
}

// TestFullContextWithoutExactParentDowngrades pins the P0 gate: a full-mode
// attach on a task with no (or more than one) unclaimed resumable run must
// fall back to the bounded task card — no handoff, no artifacts, no events.
func TestFullContextWithoutExactParentDowngrades(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "downgrade", "User")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "mixed history", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Control: store}
	seedRun := func(summary, status string) *control.Run {
		run, err := store.StartRun(ctx, task, "cli", summary)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SaveHandoff(ctx, control.Handoff{
			ID: "handoff_run_" + run.ID, TaskID: task.ID, Summary: "handoff of " + summary,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AppendEvent(ctx, control.Event{
			TaskID: task.ID, RunID: run.ID, Type: "tool.completed",
			Payload: mustJSON(map[string]string{"result": "event of " + summary}),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.FinishRun(ctx, identity.TenantID, run.ID, status); err != nil {
			t.Fatal(err)
		}
		return run
	}
	seedRun("first waiting work", "waiting_user")
	seedRun("second waiting work", "interrupted")
	task, _ = store.GetTask(ctx, identity.TenantID, task.ID)

	selected := server.coordinator().selectedTaskRuntimeContext(ctx, task, nil, nil, "cli", "cli", "继续", false)
	if selected.Handoff != nil || len(selected.Events) != 0 || len(selected.Artifacts) != 0 || selected.PriorChannel != "" {
		t.Fatalf("ambiguous parent must downgrade to the task card, got %+v", selected)
	}
	prompt := selected.Prompt(10000)
	for _, banned := range []string{"handoff of first", "handoff of second", "event of first", "event of second"} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("downgraded prompt leaked run slice %q:\n%s", banned, prompt)
		}
	}
}

func TestBoundedTaskContextOmitsEventAndCompatibilityHistory(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "bounded-context", "User")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Referenced work", Channel: "old-channel"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTaskStatus(ctx, identity.TenantID, task.ID, "in_progress", "bounded summary", []string{"bounded next"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveHandoff(ctx, control.Handoff{
		TaskID: task.ID, Summary: "bounded handoff", NextSteps: []string{"bounded next"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendEvent(ctx, control.Event{TaskID: task.ID, Type: "tool.completed", Payload: mustJSON(map[string]string{"result": "must stay out"})}); err != nil {
		t.Fatal(err)
	}
	task, _ = store.GetTask(ctx, identity.TenantID, task.ID)
	server := &Server{Control: store}
	selected := server.coordinator().selectedTaskRuntimeContextWithMode(ctx, task, nil, nil, "cli", "cli", "mention referenced work", attachContextBounded, nil)
	prompt := selected.Prompt(10000)
	for _, want := range []string{"bounded summary", "bounded next"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("bounded prompt missing %q:\n%s", want, prompt)
		}
	}
	// The bounded task card carries summary/next steps/blockers only: a
	// task-wide handoff would be another run's slice (P0).
	if selected.Handoff != nil || strings.Contains(prompt, "bounded handoff") {
		t.Fatalf("bounded card must not carry a handoff: %+v\n%s", selected, prompt)
	}
	if selected.PriorChannel != "" || len(selected.Events) != 0 || strings.Contains(prompt, "must stay out") {
		t.Fatalf("bounded context leaked full history: %+v\n%s", selected, prompt)
	}
}

// TestPreLabelContextIsMinimal pins the Work Timeline boundary: a soft
// pre-label GUESS must not bias the prompt with the guessed task's rich
// context. Only id/title/status metadata may appear; summary, handoff,
// events, and artifacts are withheld (the spine tail + recall cover the real
// work). An explicit attach (preLabel=false) keeps the full context — covered
// by TestSelectedTaskRuntimeContext above.
func TestPreLabelContextIsMinimal(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "local", "Sel")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "guessed label", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTaskStatus(ctx, identity.TenantID, task.ID, "in_progress", "old summary that must not leak", []string{"stale next step"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveHandoff(ctx, control.Handoff{TaskID: task.ID, Summary: "handoff that must not leak", ChangedFiles: []string{"secret/file.go"}}); err != nil {
		t.Fatal(err)
	}
	task, err = store.GetTask(ctx, identity.TenantID, task.ID)
	if err != nil {
		t.Fatal(err)
	}

	server := &Server{Control: store}
	selected := server.coordinator().selectedTaskRuntimeContext(ctx, task, nil, nil, "cli", "cli", "an ordinary new message", true)

	if selected.TaskID != task.ID || selected.Title == "" || selected.Status == "" {
		t.Fatalf("minimal metadata must survive: %+v", selected)
	}
	if selected.Summary != "" || selected.Handoff != nil || len(selected.Events) > 0 || len(selected.Artifacts) > 0 || len(selected.NextSteps) > 0 {
		t.Fatalf("pre-label turn leaked rich task context: %+v", selected)
	}
	prompt := selected.Prompt(10000)
	for _, banned := range []string{"old summary that must not leak", "handoff that must not leak", "secret/file.go", "stale next step"} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("pre-label prompt contains banned content %q:\n%s", banned, prompt)
		}
	}
}

func TestExplicitCLIAttachIncludesPossiblyMissedIMFinalResult(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "local", "Sel")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "release", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, task, "weixin", "publish")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := store.EnqueueDelivery(ctx, control.Delivery{
		TenantID: identity.TenantID, PersonID: identity.PersonID, Platform: "weixin", Channel: "wx-chat",
		TaskID: task.ID, RunID: run.ID, Kind: delivery.KindFinalResult,
		Content: "Production release succeeded; build id abc-123.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeliverySentUnconfirmed(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	pending, err := store.EnqueueDelivery(ctx, control.Delivery{
		TenantID: identity.TenantID, PersonID: identity.PersonID, Platform: "weixin", Channel: "wx-chat",
		TaskID: task.ID, RunID: run.ID, Kind: delivery.KindFinalResult,
		Content: "Pending-session final result: deployment health is green.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeliveryPendingSession(ctx, pending.ID, "fresh session required"); err != nil {
		t.Fatal(err)
	}
	// Full context is run-scoped (P0): the prior run must be an unclaimed
	// resumable parent for the continuation to see its delivery warnings.
	if err := store.FinishRun(ctx, identity.TenantID, run.ID, "waiting_user"); err != nil {
		t.Fatal(err)
	}

	server := &Server{Control: store}
	selected := server.coordinator().selectedTaskRuntimeContext(ctx, task, nil, nil, "cli", "cli", "what was the result?", false)
	prompt := selected.Prompt(10000)
	if !strings.Contains(prompt, "Delivery Continuity") || !strings.Contains(prompt, "build id abc-123") ||
		!strings.Contains(prompt, "deployment health is green") {
		t.Fatalf("CLI continuation must see a possibly missed IM final result:\n%s", prompt)
	}

	weixin := server.coordinator().selectedTaskRuntimeContext(ctx, task, nil, nil, "weixin", "wx-chat", "continue", false)
	if strings.Contains(weixin.Prompt(10000), "Delivery Continuity") {
		t.Fatal("same-platform continuation must not inject a cross-endpoint warning")
	}
	preLabel := server.coordinator().selectedTaskRuntimeContext(ctx, task, nil, nil, "cli", "cli", "unrelated message", true)
	if strings.Contains(preLabel.Prompt(10000), "Delivery Continuity") {
		t.Fatal("soft pre-label must not inject delivery history from a guessed task")
	}
}

func TestWorkContinuityHintsBoundHistoricalFactsWithoutSelectingWork(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(map[bool]string{false: "same workspace", true: "different workspaces"}[separate], func(t *testing.T) {
			ctx := context.Background()
			store := controltest.NewStore(t)
			owner, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "owner", "Owner")
			if err != nil {
				t.Fatal(err)
			}
			stranger, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "stranger", "Stranger")
			if err != nil {
				t.Fatal(err)
			}
			ws, err := store.EnsureWorkspace(ctx, control.Workspace{TenantID: owner.TenantID, OwnerPersonID: owner.PersonID, Name: "shared", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			wanted := map[string]bool{}
			for i, person := range []*control.IdentityContext{owner, owner, stranger} {
				workspaceID := ws.ID
				if separate && i == 1 {
					other, err := store.EnsureWorkspace(ctx, control.Workspace{TenantID: owner.TenantID, OwnerPersonID: owner.PersonID, Name: "other", LocalPath: t.TempDir()})
					if err != nil {
						t.Fatal(err)
					}
					workspaceID = other.ID
				}
				if i == 2 {
					workspaceID = ""
				}
				task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: person.TenantID, PersonID: person.PersonID, WorkspaceID: workspaceID, Title: "unfinished", Channel: "other-cli"})
				if err != nil {
					t.Fatal(err)
				}
				run, err := store.StartRun(ctx, task, "other-cli", "continue separate work")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.SaveHandoff(ctx, control.Handoff{ID: "handoff_run_" + run.ID, TaskID: task.ID, Summary: "Historical finding", ChangedFiles: []string{"config/" + strings.Repeat("x", 200), "b", "c", "not-in-hint"}, Risks: []string{"failed check: " + strings.Repeat("x", 200), "second", "not-in-hint"}}); err != nil {
					t.Fatal(err)
				}
				if err := store.FinishRun(ctx, person.TenantID, run.ID, "waiting_user"); err != nil {
					t.Fatal(err)
				}
				if i < 2 {
					wanted[run.ID] = true
				}
			}
			task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: owner.TenantID, PersonID: owner.PersonID, WorkspaceID: ws.ID, Title: "new input", Channel: "this-cli"})
			if err != nil {
				t.Fatal(err)
			}
			current, err := store.StartRun(ctx, task, "this-cli", "continue")
			if err != nil {
				t.Fatal(err)
			}
			hints := (&Server{Control: store}).coordinator().workContinuityHints(ctx, owner, current, "this-cli", 3)
			if len(hints) != 2 {
				t.Fatalf("expected only owner's two candidates: %+v", hints)
			}
			for _, hint := range hints {
				if !wanted[hint.RunID] || len(hint.ChangedFiles) != 3 || len(hint.Risks) != 2 || len([]rune(hint.ChangedFiles[0])) > 163 || len([]rune(hint.Risks[0])) > 123 {
					t.Fatalf("hint scope/bounds: %+v", hint)
				}
			}
			prompt := (kernel.TaskRuntimeContext{RunID: current.ID, WorkContinuityHints: hints}).Prompt(10000)
			if strings.Contains(prompt, "not-in-hint") || !strings.Contains(prompt, "historical_paths") || !strings.Contains(prompt, "not current file contents or active Skill instructions") {
				t.Fatalf("historical hints lost their bounds: %s", prompt)
			}
			after, err := store.GetRun(ctx, owner.TenantID, current.ID)
			if err != nil || after.ResumesRunID != "" || after.TaskID != task.ID {
				t.Fatalf("hints selected work: %+v %v", after, err)
			}
		})
	}
}

func TestHotCompletedRunToolReceiptsInjectedOnSameTaskFollowUp(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	owner, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "owner-hot", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: owner.TenantID, PersonID: owner.PersonID, Title: "PR check", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	prior, err := store.StartRun(ctx, task, "cli", "check PR")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _ := json.Marshal([]llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_1", Function: "read_file", Args: `{"path":"RELEASE.md"}`}}},
		{Role: "tool", ToolCallID: "call_1", Content: "PR #347 merged into main at commit 8f2b1c"},
	})
	if err := store.SaveLoopCheckpoint(ctx, control.LoopCheckpointRecord{
		TenantID: owner.TenantID, PersonID: owner.PersonID, TaskID: task.ID, RunID: prior.ID,
		Iteration: 2, Outcome: "complete_turn", Snapshot: snapshot,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, owner.TenantID, prior.ID, "done"); err != nil {
		t.Fatal(err)
	}
	followUp, err := store.StartRun(ctx, task, "cli", "create pre-release tag based on that PR")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Control: store}
	selected := server.coordinator().selectedTaskRuntimeContextWithMode(ctx, task, followUp, nil, "cli", "cli", "create pre-release tag based on that PR", attachContextFull, nil)
	if len(selected.PriorToolReceipts) != 1 || !strings.Contains(selected.PriorToolReceipts[0].Excerpt, "PR #347 merged") {
		t.Fatalf("expected hot completed run tool receipts on same-task follow-up, got: %+v", selected.PriorToolReceipts)
	}
}

func TestHotCompletedRunToolReceiptsInjectedOnSameChannelFreshRootTask(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	owner, err := store.ResolveOrCreateAccount(ctx, "default", "feishu", "owner-channel-hot", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	priorTask, err := store.CreateTask(ctx, control.TaskCreate{TenantID: owner.TenantID, PersonID: owner.PersonID, Title: "Inspect cluster", Channel: "oc_chat_1"})
	if err != nil {
		t.Fatal(err)
	}
	priorRun, err := store.StartRun(ctx, priorTask, "oc_chat_1", "check pod status")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _ := json.Marshal([]llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_k8s", Function: "terminal", Args: `{"command":"kubectl get pods -n prod"}`}}},
		{Role: "tool", ToolCallID: "call_k8s", Content: "api-server-7d9c8b 0/1 CrashLoopBackOff"},
	})
	if err := store.SaveLoopCheckpoint(ctx, control.LoopCheckpointRecord{
		TenantID: owner.TenantID, PersonID: owner.PersonID, TaskID: priorTask.ID, RunID: priorRun.ID,
		Iteration: 2, Outcome: "complete_turn", Snapshot: snapshot,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, owner.TenantID, priorRun.ID, "done"); err != nil {
		t.Fatal(err)
	}

	// Next turn on the same IM channel starts a fresh root task (attachContextNone)
	// because the prior run already completed ("done"). It should still inherit the
	// hot completed run's tool receipts on the same channel without leaking across channels.
	freshTask, err := store.CreateTask(ctx, control.TaskCreate{TenantID: owner.TenantID, PersonID: owner.PersonID, Title: "Check logs of that pod", Channel: "oc_chat_1"})
	if err != nil {
		t.Fatal(err)
	}
	freshRun, err := store.StartRun(ctx, freshTask, "oc_chat_1", "check logs of that crashing pod")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Control: store}
	selected := server.coordinator().selectedTaskRuntimeContextWithMode(ctx, freshTask, freshRun, nil, "feishu", "oc_chat_1", "check logs of that crashing pod", attachContextNone, nil)
	if len(selected.PriorToolReceipts) != 1 || !strings.Contains(selected.PriorToolReceipts[0].Excerpt, "CrashLoopBackOff") {
		t.Fatalf("expected hot completed run tool receipts on same-channel fresh root task, got: %+v", selected.PriorToolReceipts)
	}

	// Different channel must not inherit the receipt.
	otherChannelSelected := server.coordinator().selectedTaskRuntimeContextWithMode(ctx, freshTask, freshRun, nil, "feishu", "oc_chat_other", "check logs", attachContextNone, nil)
	// Note: selected.Channel falls back to freshTask.LastChannel if channel arg is empty,
	// here channel arg is "oc_chat_other".
	if len(otherChannelSelected.PriorToolReceipts) != 0 {
		t.Fatalf("different channel must not inherit hot completed run tool receipts, got: %+v", otherChannelSelected.PriorToolReceipts)
	}
	if err := store.FinishRun(ctx, owner.TenantID, freshRun.ID, "done"); err != nil {
		t.Fatal(err)
	}

	// Conflicting work_key on the same channel must NOT inherit the prior ticket's receipts,
	// whereas a matching work_key (e.g. Stage 1 -> Stage 2) MUST inherit them.
	stage1Task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: owner.TenantID, PersonID: owner.PersonID, Title: "RUQX-1641 段1", Channel: "oc_chat_1"})
	if err != nil {
		t.Fatal(err)
	}
	stage1Run, err := store.StartRun(ctx, stage1Task, "oc_chat_1", "执行 RUQX-1641 段1")
	if err != nil {
		t.Fatal(err)
	}
	stage1Snap, _ := json.Marshal([]llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_pr", Function: "terminal", Args: `{"command":"gh pr view 539"}`}}},
		{Role: "tool", ToolCallID: "call_pr", Content: "PR #539 headRefOid=f2e2f638df5e"},
	})
	if err := store.SaveLoopCheckpoint(ctx, control.LoopCheckpointRecord{
		TenantID: owner.TenantID, PersonID: owner.PersonID, TaskID: stage1Task.ID, RunID: stage1Run.ID,
		Iteration: 2, Outcome: "complete_turn", Snapshot: stage1Snap,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveHandoff(ctx, control.Handoff{
		ID: "handoff_run_" + stage1Run.ID, TaskID: stage1Task.ID, Summary: "RUQX-1641 段1 completed, PR #539 ready",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, owner.TenantID, stage1Run.ID, "done"); err != nil {
		t.Fatal(err)
	}

	otherTicketTask, err := store.CreateTask(ctx, control.TaskCreate{TenantID: owner.TenantID, PersonID: owner.PersonID, Title: "RUQX-1643", Channel: "oc_chat_1"})
	if err != nil {
		t.Fatal(err)
	}
	otherTicketRun, err := store.StartRun(ctx, otherTicketTask, "oc_chat_1", "创建仓库 工单 RUQX-1643")
	if err != nil {
		t.Fatal(err)
	}
	otherTicketSelected := server.coordinator().selectedTaskRuntimeContextWithMode(ctx, otherTicketTask, otherTicketRun, nil, "feishu", "oc_chat_1", "创建仓库 工单 RUQX-1643", attachContextNone, nil)
	if len(otherTicketSelected.PriorToolReceipts) != 0 {
		t.Fatalf("conflicting ticket RUQX-1643 must not inherit RUQX-1641 receipts: %+v", otherTicketSelected.PriorToolReceipts)
	}
	if err := store.FinishRun(ctx, owner.TenantID, otherTicketRun.ID, "done"); err != nil {
		t.Fatal(err)
	}

	stage2Task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: owner.TenantID, PersonID: owner.PersonID, Title: "RUQX-1641 段2", Channel: "oc_chat_1"})
	if err != nil {
		t.Fatal(err)
	}
	stage2Run, err := store.StartRun(ctx, stage2Task, "oc_chat_1", "执行 RUQX-1641 段2")
	if err != nil {
		t.Fatal(err)
	}
	stage2Selected := server.coordinator().selectedTaskRuntimeContextWithMode(ctx, stage2Task, stage2Run, nil, "feishu", "oc_chat_1", "执行 RUQX-1641 段2", attachContextNone, nil)
	if len(stage2Selected.PriorToolReceipts) != 1 || !strings.Contains(stage2Selected.PriorToolReceipts[0].Excerpt, "PR #539") || !strings.Contains(stage2Selected.Summary, "RUQX-1641 段1 completed") {
		t.Fatalf("same ticket RUQX-1641 段2 must inherit Stage 1 receipts and handoff summary, got receipts=%+v summary=%q", stage2Selected.PriorToolReceipts, stage2Selected.Summary)
	}
}
