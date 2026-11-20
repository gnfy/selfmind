package httpapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"selfmind/internal/control"
	"selfmind/internal/control/controltest"
	"selfmind/internal/gateway/router"
	"selfmind/internal/kernel"
	"selfmind/internal/tools"
)

func TestTaskSkillBindingRequiresDeterministicAttachAndHonorsFailureGuard(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, _ := store.ResolveOrCreateAccount(ctx, "default", "cli", "selector", "Selector")
	task, _ := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "inspect build", Channel: "cli"})
	if _, err := tools.NewSkillManageTool().Execute(map[string]interface{}{
		"action": "create", "name": "inspect-build", "content": "Inspect the declared build metadata and verify it.",
		"source": tools.SkillSourceAgentCreated, "_tenant_id": identity.TenantID,
		"_invocation_scope": kernel.ToolInvocationScope{
			ControlTenantID: identity.TenantID, SkillMutationMode: kernel.SkillMutationDirect,
		},
	}); err != nil {
		t.Fatal(err)
	}
	info, content, _, err := tools.ReadSkillPayloadForTenant(identity.TenantID, "inspect-build", "")
	if err != nil {
		t.Fatal(err)
	}
	rel, _ := filepath.Rel(info.Root, skillInfoMainPath(info))
	key := control.SkillKey(identity.TenantID, info.Name, info.Scope, info.Source, info.Root, rel)
	digest := sha256.Sum256([]byte(content))
	version := fmt.Sprintf("%x", digest[:])
	if _, err := store.BindTaskSkill(ctx, control.BindTaskSkillInput{
		IdentityTenantID: identity.TenantID, PersonID: identity.PersonID, TaskID: task.ID,
		ControlTenantID: identity.TenantID, SkillKey: key, SkillName: info.Name,
		BindingSource: "explicit", VersionHash: version,
	}); err != nil {
		t.Fatal(err)
	}
	run, _ := store.StartRun(ctx, task, "cli", "inspect build 12345 at /tmp/build-123")
	scope := kernel.ToolInvocationScope{
		ControlTenantID: identity.TenantID, PersonID: identity.PersonID, TaskID: task.ID,
		RunID: run.ID, WorkUnitID: run.WorkUnitID, ExecutionLane: "main", AttachmentMode: string(taskAttachExplicitTaskID),
	}
	runCtx := kernel.WithToolInvocationScope(ctx, scope)
	coordinator := (&Server{Control: store}).coordinator()
	weak := coordinator.selectSkillRuntimeContext(runCtx, identity, task, run, taskAttach{reason: taskAttachCurrentPreLabel, preLabel: true}, "inspect build")
	if weak.Active != nil {
		t.Fatal("weak pre-label loaded a durable task Skill binding")
	}
	explicit := coordinator.selectSkillRuntimeContext(runCtx, identity, task, run, taskAttach{reason: taskAttachExplicitTaskID}, "inspect build")
	if explicit.Active == nil || explicit.Active.Key != key || len(explicit.Candidates) != 0 {
		t.Fatalf("deterministic attach did not load exactly one bound Skill: %+v", explicit)
	}
	for _, reason := range []taskAttachReason{taskAttachReplyToRun, taskAttachApprovalResume, taskAttachClarifyResume} {
		attach := newTaskAttach(reason, "", false, false)
		attach.resumesRunID = "exact-parent"
		continued := coordinator.selectSkillRuntimeContext(runCtx, identity, task, run, attach, "inspect build")
		if continued.Active == nil || continued.Active.Key != key || len(continued.Candidates) != 0 {
			t.Fatalf("exact %s continuation lost bound Skill: %+v", reason, continued)
		}
	}
	if _, err := store.FallbackCurrentSkill(ctx, control.SkillFallbackInput{
		IdentityTenantID: identity.TenantID, RunID: run.ID, WorkUnitID: run.WorkUnitID,
		Reason: "known stale step", FailureSignature: "known-stale", FailedStepID: "inspect",
		ErrorCategory: "stale_precondition",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MaterializeRunFinalization(ctx, control.RunFinalization{
		Identity: *identity, RunID: run.ID, RunStatus: "done", TaskID: task.ID,
		TaskStatus: "in_progress", Summary: "recovered without the Skill", VerificationState: "passed",
		Channel: "cli", Event: control.Event{Type: "run.finished", Payload: []byte(`{"status":"done"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	run2, _ := store.StartRun(ctx, task, "cli", "inspect build 67890 at /tmp/build-456")
	scope.RunID, scope.WorkUnitID = run2.ID, run2.WorkUnitID
	guarded := coordinator.selectSkillRuntimeContext(kernel.WithToolInvocationScope(ctx, scope), identity, task, run2, taskAttach{reason: taskAttachContinuation}, "inspect build")
	if guarded.Active != nil || len(guarded.Candidates) != 0 {
		t.Fatalf("known failure guard did not return directly to ordinary planning: %+v", guarded)
	}
	binding, err := store.GetTaskSkillBinding(ctx, identity.TenantID, identity.PersonID, task.ID)
	if err != nil || binding == nil || binding.State != control.TaskSkillBindingSuspended {
		t.Fatalf("repeated known guard did not suspend the binding: %+v err=%v", binding, err)
	}
}

func TestSkillCandidateCatalogueIssuesDurableWorkUnitRefs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Candidate count must not depend on skills in the developer's checkout
	// ancestors (for example ~/.codex/skills when testing a Codex worktree).
	t.Chdir(t.TempDir())
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, _ := store.ResolveOrCreateAccount(ctx, "default", "cli", "candidate-selector", "Candidate Selector")
	task, _ := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "inspect", Channel: "cli"})
	run, _ := store.StartRun(ctx, task, "cli", "inspect")
	for _, name := range []string{"inspect-alpha", "inspect-beta"} {
		if _, err := tools.NewSkillManageTool().Execute(map[string]interface{}{
			"action": "create", "name": name, "description": "inspect metadata",
			"content": "## Procedure\nInspect and verify.", "source": tools.SkillSourceAgentCreated,
			"_tenant_id":        identity.TenantID,
			"_invocation_scope": kernel.ToolInvocationScope{ControlTenantID: identity.TenantID, SkillMutationMode: kernel.SkillMutationDirect},
		}); err != nil {
			t.Fatal(err)
		}
	}
	scope := kernel.ToolInvocationScope{ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
		TaskID: task.ID, RunID: run.ID, WorkUnitID: run.WorkUnitID, ExecutionLane: "main"}
	selected := (&Server{Control: store}).coordinator().selectSkillRuntimeContext(
		kernel.WithToolInvocationScope(ctx, scope), identity, task, run,
		taskAttach{reason: taskAttachCurrentPreLabel, preLabel: true}, "inspect metadata")
	if selected.Active != nil || len(selected.Candidates) != 2 {
		t.Fatalf("candidate context = %+v", selected)
	}
	for _, candidate := range selected.Candidates {
		if candidate.CandidateRef == "" {
			t.Fatalf("candidate has no ref: %+v", candidate)
		}
		resolved, err := store.ResolveSkillCandidateRef(ctx, identity.TenantID, identity.PersonID, run.ID, run.WorkUnitID, candidate.CandidateRef)
		if err != nil || resolved == nil || resolved.SkillKey != candidate.Key {
			t.Fatalf("durable ref=%+v err=%v candidate=%+v", resolved, err, candidate)
		}
	}
	units, err := store.SyncRunWorkUnits(ctx, identity.TenantID, run.ID, []control.WorkUnitPlanInput{
		{WorkUnitID: run.WorkUnitID, GoalDigest: "inspect alpha", PlanStatus: "completed"},
		{GoalDigest: "inspect beta", PlanStatus: "in_progress"},
	})
	if err != nil || len(units) != 2 {
		t.Fatalf("new work-unit projection=%+v err=%v", units, err)
	}
	newScope := scope
	newScope.WorkUnitID = units[1].ID
	coordinator := (&Server{Control: store}).coordinator()
	candidates, catalog, report, ok := coordinator.prepareSkillCandidateSnapshot(
		kernel.WithToolInvocationScope(ctx, newScope), identity, run.ID, units[1].ID,
		"inspect metadata", newScope, tools.WithSkillStorage(map[string]interface{}{
			"_tenant_id": identity.TenantID, "_context": ctx, "_invocation_scope": newScope,
		}, nil),
	)
	if !ok || report.Included != 2 || !strings.Contains(catalog, "## Skill Candidates for Current Work Unit") {
		t.Fatalf("new work-unit catalogue ok=%v report=%+v catalog=%q", ok, report, catalog)
	}
	if len(catalog) > kernel.DefaultRuntimeContextBudget().SkillCatalogBytes || report.Tokens > report.TokenBudget {
		t.Fatalf("new work-unit catalogue exceeded budget: %+v", report)
	}
	for _, candidate := range candidates[:report.Included] {
		if !strings.Contains(catalog, candidate.CandidateRef) {
			t.Fatalf("issued ref %q missing from new work-unit catalogue %q", candidate.CandidateRef, catalog)
		}
		resolved, resolveErr := store.ResolveSkillCandidateRef(ctx, identity.TenantID, identity.PersonID, run.ID, units[1].ID, candidate.CandidateRef)
		if resolveErr != nil || resolved == nil || resolved.SkillKey != candidate.Key {
			t.Fatalf("new work-unit ref=%+v err=%v candidate=%+v", resolved, resolveErr, candidate)
		}
	}
}

func TestExplicitSlashSkillActivatesSamePinnedDeliveryBeforeDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, _ := store.ResolveOrCreateAccount(ctx, "default", "cli", "slash-selector", "Slash Selector")
	task, _ := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "slash", Channel: "cli"})
	run, _ := store.StartRun(ctx, task, "cli", "slash")
	if _, err := tools.NewSkillManageTool().Execute(map[string]interface{}{
		"action": "create", "name": "slash-flow", "description": "slash flow",
		"content": "## Procedure\nApply exact slash procedure.", "source": tools.SkillSourceAgentCreated,
		"_tenant_id":        identity.TenantID,
		"_invocation_scope": kernel.ToolInvocationScope{ControlTenantID: identity.TenantID, SkillMutationMode: kernel.SkillMutationDirect},
	}); err != nil {
		t.Fatal(err)
	}
	explicit, invocation, _, kind, ok, err := tools.ResolveTypedSkillInvocationForTenant(identity.TenantID, "/slash-flow", "perform it")
	if err != nil || !ok {
		t.Fatalf("slash resolution=%q ok=%v err=%v", invocation, ok, err)
	}
	if kind != "skill" {
		t.Fatalf("slash kind=%q", kind)
	}
	scope := kernel.ToolInvocationScope{ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
		TaskID: task.ID, RunID: run.ID, WorkUnitID: run.WorkUnitID, ExecutionLane: "main"}
	selected := (&Server{Control: store}).coordinator().selectSkillRuntimeContext(
		kernel.WithExplicitSkillInvocation(kernel.WithToolInvocationScope(ctx, scope), explicit), identity, task, run,
		taskAttach{reason: taskAttachCurrentPreLabel, preLabel: true}, invocation)
	if selected.Active == nil || selected.Active.Name != "slash-flow" || len(selected.Candidates) != 0 || !strings.Contains(selected.Active.DeliveredMain, "Apply exact slash procedure") {
		t.Fatalf("explicit selection = %+v", selected)
	}
	activation, err := store.ActiveSkillActivation(ctx, identity.TenantID, run.ID, run.WorkUnitID, "main")
	if err != nil || activation == nil || activation.ActivationSource != "slash" || activation.DeliveredMainHash != selected.Active.DeliveredHash {
		t.Fatalf("slash activation=%+v err=%v", activation, err)
	}
}

func TestProjectWorkUnitPlanGroupsRefinementsAndKeepsIndependentBoundaries(t *testing.T) {
	plan := projectWorkUnitPlan([]workUnitProjectionStep{
		{Step: "inspect files", Status: "completed"},
		{Step: "edit implementation", Status: "in_progress"},
		{Step: "run tests", Status: "pending"},
	})
	if len(plan) != 1 || plan[0].PlanStatus != "in_progress" {
		t.Fatalf("ordinary refinements became separate work units: %+v", plan)
	}
	plan = projectWorkUnitPlan([]workUnitProjectionStep{
		{Step: "finish task A", Status: "completed", WorkUnitID: "wu-a"},
		{Step: "inspect task B", Status: "in_progress", WorkUnit: true, RelatedTaskID: "task-b", WorkUnitID: "wu-b"},
		{Step: "verify task B", Status: "pending"},
	})
	if len(plan) != 2 || plan[0].WorkUnitID != "wu-a" || plan[1].WorkUnitID != "wu-b" || plan[1].RelatedTaskID != "task-b" {
		t.Fatalf("independent work-unit boundaries were not preserved: %+v", plan)
	}
}

func TestGatewayContinuationInheritsParkedPagedSkillAndViewedSections(t *testing.T) {
	for _, parentStatus := range []string{"waiting_user", "interrupted"} {
		t.Run(parentStatus, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Chdir(t.TempDir())
			ctx := context.Background()
			store := controltest.NewStore(t)
			identity, _ := store.ResolveOrCreateAccount(ctx, "default", "cli", "parked-continuation-"+parentStatus, "Parked Continuation")
			task, _ := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "release", Channel: "cli"})
			run1, _ := store.StartRun(ctx, task, "cli", "release binary")
			longBody := "## Overview\n" + strings.Repeat("Release overview prose that exceeds the inline Skill budget. ", 35) +
				"\n\n## Release Steps\nBuild linux/amd64 and darwin/arm64, verify checksums, and upload release notes."
			if _, err := tools.NewSkillManageTool().Execute(map[string]interface{}{
				"action": "create", "name": "paged-release", "description": "release workflow",
				"content": longBody, "source": tools.SkillSourceAgentCreated,
				"_tenant_id":        identity.TenantID,
				"_invocation_scope": kernel.ToolInvocationScope{ControlTenantID: identity.TenantID, SkillMutationMode: kernel.SkillMutationDirect},
			}); err != nil {
				t.Fatal(err)
			}
			explicit, invocation, _, _, ok, err := tools.ResolveTypedSkillInvocationForTenant(identity.TenantID, "/paged-release", "run release")
			if err != nil || !ok {
				t.Fatalf("slash resolution ok=%v err=%v", ok, err)
			}
			scope1 := kernel.ToolInvocationScope{
				ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
				TaskID: task.ID, RunID: run1.ID, WorkUnitID: run1.WorkUnitID, ExecutionLane: "main",
			}
			coordinator := (&Server{Control: store}).coordinator()
			selected1 := coordinator.selectSkillRuntimeContext(
				kernel.WithExplicitSkillInvocation(kernel.WithToolInvocationScope(ctx, scope1), explicit),
				identity, task, run1, taskAttach{reason: taskAttachCurrentPreLabel, preLabel: true}, invocation,
			)
			if selected1.Active == nil || selected1.Active.DeliveryMode != kernel.SkillDeliveryModePaged {
				t.Fatalf("expected paged active skill on run1, got %+v", selected1)
			}
			// Simulate an active stream event channel during tool execution to verify
			// skill.viewed is durably persisted to store even when ch != nil.
			eventCh := make(chan string, 4)
			viewCtx := kernel.WithEventChannel(kernel.WithToolInvocationScope(ctx, scope1), eventCh)
			if _, err := tools.NewSkillViewTool(store).Execute(map[string]interface{}{
				"name":              "paged-release",
				"_tenant_id":        identity.TenantID,
				"_context":          viewCtx,
				"_invocation_scope": scope1,
			}); err != nil {
				t.Fatal(err)
			}
			// Finalize run1 as waiting_user or interrupted before task_skill_bindings is ever created.
			if _, err := store.MaterializeRunFinalization(ctx, control.RunFinalization{
				Identity: *identity, RunID: run1.ID, RunStatus: parentStatus, TaskID: task.ID,
				TaskStatus: parentStatus, Summary: "paused mid-release",
				Channel: "cli", Event: control.Event{Type: "run.paused", Payload: []byte(`{"status":"` + parentStatus + `"}`)},
			}); err != nil {
				t.Fatal(err)
			}
			if binding, _ := store.GetTaskSkillBinding(ctx, identity.TenantID, identity.PersonID, task.ID); binding != nil {
				t.Fatalf("expected no task_skill_binding while %s, got %+v", parentStatus, binding)
			}
			run2, err := store.StartRunWithOptions(ctx, task, "cli", "approved, continue", control.StartRunOptions{
				ResumesRunID: run1.ID,
			})
			if err != nil {
				t.Fatal(err)
			}
			scope2 := kernel.ToolInvocationScope{
				ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
				TaskID: task.ID, RunID: run2.ID, WorkUnitID: run2.WorkUnitID, ExecutionLane: "main",
				AttachmentMode: string(taskAttachApprovalResume),
			}
			attach2 := newTaskAttach(taskAttachApprovalResume, "", false, false)
			attach2.resumesRunID = run1.ID
			selected2 := coordinator.selectSkillRuntimeContext(
				kernel.WithToolInvocationScope(ctx, scope2), identity, task, run2, attach2, "approved, continue",
			)
			if selected2.Active == nil || selected2.Active.Name != "paged-release" || len(selected2.Candidates) != 0 {
				t.Fatalf("gateway continuation did not inherit %s Skill activation: %+v", parentStatus, selected2)
			}
			act2, err := store.ActiveSkillActivation(ctx, identity.TenantID, run2.ID, run2.WorkUnitID, "main")
			if err != nil || act2 == nil || act2.ActivationSource != "continuation" {
				t.Fatalf("expected continuation activation row on run2, got %+v err=%v", act2, err)
			}
			resumedPrompt := coordinator.withResumeContext(ctx, identity, task, run1, router.IntentResult{Intent: router.IntentContinue}, true, "approved, continue")
			if !strings.Contains(resumedPrompt, "[Previously viewed Skill sections in continued run: paged-release]") ||
				!strings.Contains(resumedPrompt, "Build linux/amd64 and darwin/arm64, verify checksums, and upload release notes.") {
				t.Fatalf("gateway resume context did not include previously viewed paged Skill sections:\n%s", resumedPrompt)
			}
		})
	}
}

func TestGatewayFollowUpAfterDoneInheritsTaskBoundSkillViewedSections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, _ := store.ResolveOrCreateAccount(ctx, "default", "cli", "done-followup-skill", "Done FollowUp Skill")
	task, _ := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "release", Channel: "cli"})
	run1, _ := store.StartRun(ctx, task, "cli", "release binary")
	longBody := "## Overview\n" + strings.Repeat("Release overview prose that exceeds the inline Skill budget. ", 35) +
		"\n\n## Release Steps\nBuild linux/amd64 and darwin/arm64, verify checksums, and upload release notes."
	if _, err := tools.NewSkillManageTool().Execute(map[string]interface{}{
		"action": "create", "name": "paged-release", "description": "release workflow",
		"content": longBody, "source": tools.SkillSourceAgentCreated,
		"_tenant_id":        identity.TenantID,
		"_invocation_scope": kernel.ToolInvocationScope{ControlTenantID: identity.TenantID, SkillMutationMode: kernel.SkillMutationDirect},
	}); err != nil {
		t.Fatal(err)
	}
	explicit, invocation, _, _, ok, err := tools.ResolveTypedSkillInvocationForTenant(identity.TenantID, "/paged-release", "run release")
	if err != nil || !ok {
		t.Fatalf("slash resolution ok=%v err=%v", ok, err)
	}
	scope1 := kernel.ToolInvocationScope{
		ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
		TaskID: task.ID, RunID: run1.ID, WorkUnitID: run1.WorkUnitID, ExecutionLane: "main",
	}
	coordinator := (&Server{Control: store}).coordinator()
	selected1 := coordinator.selectSkillRuntimeContext(
		kernel.WithExplicitSkillInvocation(kernel.WithToolInvocationScope(ctx, scope1), explicit),
		identity, task, run1, taskAttach{reason: taskAttachCurrentPreLabel, preLabel: true}, invocation,
	)
	if selected1.Active == nil || selected1.Active.DeliveryMode != kernel.SkillDeliveryModePaged {
		t.Fatalf("expected paged active skill on run1, got %+v", selected1)
	}
	if _, err := tools.NewSkillViewTool(store).Execute(map[string]interface{}{
		"name":              "paged-release",
		"section":           "Release Steps",
		"_tenant_id":        identity.TenantID,
		"_context":          kernel.WithToolInvocationScope(ctx, scope1),
		"_invocation_scope": scope1,
	}); err != nil {
		t.Fatal(err)
	}
	// Finalize run1 as done, which binds the Skill onto task_skill_bindings.
	if _, err := store.MaterializeRunFinalization(ctx, control.RunFinalization{
		Identity: *identity, RunID: run1.ID, RunStatus: "done", TaskID: task.ID,
		TaskStatus: "done", Summary: "initial release built", VerificationState: "passed",
		Channel: "cli", Event: control.Event{Type: "run.finished", Payload: []byte(`{"status":"done"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	// Run2 is a follow-up turn on the same task after run1 finished as done (parent == nil).
	run2, err := store.StartRun(ctx, task, "cli", "also sign the checksums")
	if err != nil {
		t.Fatal(err)
	}
	scope2 := kernel.ToolInvocationScope{
		ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
		TaskID: task.ID, RunID: run2.ID, WorkUnitID: run2.WorkUnitID, ExecutionLane: "main",
	}
	selected2 := coordinator.selectSkillRuntimeContext(
		kernel.WithToolInvocationScope(ctx, scope2),
		identity, task, run2, taskAttach{reason: taskAttachExplicitTaskID}, "also sign the checksums",
	)
	if selected2.Active == nil || selected2.Active.Name != "paged-release" {
		t.Fatalf("expected bound skill on run2, got %+v", selected2)
	}
	prompt2 := coordinator.withResumeContext(ctx, identity, task, nil, router.IntentResult{Intent: router.IntentTask}, false, "also sign the checksums")
	prompt2 = coordinator.withTaskSkillViewedContext(ctx, identity, task, run2, prompt2)
	if !strings.Contains(prompt2, "[Previously viewed Skill sections in continued run: paged-release]") ||
		!strings.Contains(prompt2, "Build linux/amd64 and darwin/arm64, verify checksums, and upload release notes.") {
		t.Fatalf("follow-up run after done did not inherit task-viewed Skill sections:\n%s", prompt2)
	}
	// Now finalize run2 as verification_partial (without calling skill_view in run2)
	// and verify run3 resuming run2 still inherits run1's viewed sections via task thread events.
	if _, err := store.MaterializeRunFinalization(ctx, control.RunFinalization{
		Identity: *identity, RunID: run2.ID, RunStatus: "verification_partial", TaskID: task.ID,
		TaskStatus: "verification_partial", Summary: "checksum signing needs verification",
		Channel: "cli", Event: control.Event{Type: "run.finished", Payload: []byte(`{"status":"verification_partial"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	run3, err := store.StartRunWithOptions(ctx, task, "cli", "continue verification", control.StartRunOptions{
		ResumesRunID: run2.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	scope3 := kernel.ToolInvocationScope{
		ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
		TaskID: task.ID, RunID: run3.ID, WorkUnitID: run3.WorkUnitID, ExecutionLane: "main",
	}
	_ = coordinator.selectSkillRuntimeContext(
		kernel.WithToolInvocationScope(ctx, scope3),
		identity, task, run3, taskAttach{reason: taskAttachContinuation, resumesRunID: run2.ID}, "continue verification",
	)
	prompt3 := coordinator.withResumeContext(ctx, identity, task, run2, router.IntentResult{Intent: router.IntentContinue}, true, "continue verification")
	prompt3 = coordinator.withTaskSkillViewedContext(ctx, identity, task, run3, prompt3)
	if strings.Count(prompt3, "[Previously viewed Skill sections in continued run: paged-release]") != 1 ||
		!strings.Contains(prompt3, "Build linux/amd64 and darwin/arm64, verify checksums, and upload release notes.") {
		t.Fatalf("expected exactly one injected viewed-section block in run3 prompt:\n%s", prompt3)
	}
}

func TestFullModeOver8KiBMultiFileSkillViewAvoidsRedundantPaginationAndServesLinkedFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	ctx := context.Background()
	store := controltest.NewStore(t)
	identity, _ := store.ResolveOrCreateAccount(ctx, "default", "cli", "frontier-full-skill", "Frontier Full Skill")
	task, _ := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "deploy", Channel: "cli"})
	run, _ := store.StartRun(ctx, task, "cli", "deploy release")

	body := "## Procedure\n" + strings.Repeat("Verify artifact signature and rollout readiness before promoting.\n", 160) + "\n## Tail\nFINAL_SECTION_REACHED"
	if len(body) <= 8*1024 {
		t.Fatalf("expected fixture > 8 KiB, got %d", len(body))
	}
	if _, err := tools.NewSkillManageTool().Execute(map[string]interface{}{
		"action":      "create",
		"name":        "frontier-multi",
		"description": "frontier multi-file workflow",
		"content":     body,
		"source":      tools.SkillSourceAgentCreated,
		"_tenant_id":  identity.TenantID,
		"_invocation_scope": kernel.ToolInvocationScope{
			ControlTenantID: identity.TenantID, SkillMutationMode: kernel.SkillMutationDirect,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tools.NewSkillManageTool().Execute(map[string]interface{}{
		"action":            "write_file",
		"name":              "frontier-multi",
		"file_path":         "references/checklist.md",
		"file_content":      "# Checklist\n- Verify canary metrics\n",
		"_tenant_id":        identity.TenantID,
		"_invocation_scope": kernel.ToolInvocationScope{ControlTenantID: identity.TenantID, SkillMutationMode: kernel.SkillMutationDirect},
	}); err != nil {
		t.Fatal(err)
	}
	explicit, invocation, _, _, ok, err := tools.ResolveTypedSkillInvocationForTenant(identity.TenantID, "/frontier-multi", "deploy release")
	if err != nil || !ok {
		t.Fatalf("slash resolution ok=%v err=%v", ok, err)
	}
	scope := kernel.ToolInvocationScope{
		ControlTenantID: identity.TenantID, PersonID: identity.PersonID,
		TaskID: task.ID, RunID: run.ID, WorkUnitID: run.WorkUnitID, ExecutionLane: "main",
	}
	frontierCtx := kernel.WithRuntimeContextBundle(
		kernel.WithExplicitSkillInvocation(kernel.WithToolInvocationScope(ctx, scope), explicit),
		kernel.RuntimeContextBundle{
			Task:   &kernel.TaskRuntimeContext{TaskID: task.ID, RunID: run.ID},
			Budget: kernel.RuntimeContextBudgetForContextTokens(256000),
		},
	)
	coordinator := (&Server{Control: store}).coordinator()
	selected := coordinator.selectSkillRuntimeContext(
		frontierCtx, identity, task, run, taskAttach{reason: taskAttachCurrentPreLabel, preLabel: true}, invocation,
	)
	if selected.Active == nil || selected.Active.DeliveryMode != kernel.SkillDeliveryModeFull || len(selected.Active.LinkedFiles) != 1 {
		t.Fatalf("expected full active skill with 1 linked file under 256k budget, got %+v", selected.Active)
	}
	mainOut, err := tools.NewSkillViewTool(store).Execute(map[string]interface{}{
		"name":              "frontier-multi",
		"_tenant_id":        identity.TenantID,
		"_context":          frontierCtx,
		"_invocation_scope": scope,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mainOut, `"already_delivered_in_context": true`) ||
		!strings.Contains(mainOut, `"complete": true`) ||
		strings.Contains(mainOut, `"next_offset_bytes"`) ||
		!strings.Contains(mainOut, "FINAL_SECTION_REACHED") {
		t.Fatalf("skill_view on >8 KiB full-mode SKILL.md paged or omitted already_delivered_in_context:\n%s", mainOut)
	}
	linkedOut, err := tools.NewSkillViewTool(store).Execute(map[string]interface{}{
		"name":              "frontier-multi",
		"file_path":         "references/checklist.md",
		"_tenant_id":        identity.TenantID,
		"_context":          frontierCtx,
		"_invocation_scope": scope,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(linkedOut, "Verify canary metrics") || strings.Contains(linkedOut, `"already_delivered_in_context"`) {
		t.Fatalf("unexpected linked file skill_view output:\n%s", linkedOut)
	}
}
