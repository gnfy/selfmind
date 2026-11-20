package httpapi

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"selfmind/internal/control"
	"selfmind/internal/control/controltest"
	"selfmind/internal/kernel"
)

func TestSkillDeliveryPreflightRefusalBlocksWithoutTransportRecovery(t *testing.T) {
	ctx := context.Background()
	store := controltest.NewStore(t)
	t.Cleanup(func() { _ = store.Close() })
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "local", "Local User")
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "release", Channel: "cli"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	run, err := store.StartRun(ctx, task, "cli", "A")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	server := &Server{Control: store, DefaultTenantID: "default"}
	refusal := fmt.Errorf("llm chat: %w", kernel.ErrActiveSkillDeliveryPreflight)
	outcome := server.coordinator().finalizeErroredRun(ctx, identity, task, run, "cli", refusal)
	if outcome.Status != "blocked" || outcome.CompletionReason != "skill_delivery_preflight_failed" ||
		outcome.Resumable || outcome.RecoveryScheduled {
		t.Fatalf("outcome = %#v", outcome)
	}
	if content, _ := interruptedRunResponse(task.Title, outcome); strings.Contains(content, "model connection") {
		t.Fatalf("a local refusal was reported as a model connection failure: %q", content)
	}
	runs, err := store.ListTaskRuns(ctx, identity.TenantID, task.ID, 10)
	if err != nil || len(runs) != 1 || runs[0].Status != "blocked" {
		t.Fatalf("runs = %#v, err=%v", runs, err)
	}
}
