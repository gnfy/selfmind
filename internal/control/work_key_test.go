package control

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestUniqueTaskWorkKeyExtractsTicketsAndIgnoresCompoundTokens(t *testing.T) {
	if got := UniqueTaskWorkKey("处理工单 RUQX-1617\n本地目录：/Users/cwill/Workspace/riqu"); got != "RUQX-1617" {
		t.Fatalf("UniqueTaskWorkKey = %q, want RUQX-1617", got)
	}
	for _, nonTicket := range []string{
		"us-east-1",
		"eu-west-1",
		"v1-alpha-2",
		"UTF-8 encoding with SHA-256 and HTTP-2",
		"compare RUQX-1601 and RUQX-1617",
	} {
		if got := UniqueTaskWorkKey(nonTicket); got != "" {
			t.Fatalf("UniqueTaskWorkKey(%q) = %q, want empty", nonTicket, got)
		}
	}
}

func TestContinuationRejectsCrossTicketWorkKeyMismatch(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	person, err := store.ResolveOrCreateAccount(ctx, "default", "weixin", "u1", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	oldTask, err := store.CreateTask(ctx, TaskCreate{
		TenantID: person.TenantID, PersonID: person.PersonID, Title: "工单 RUQX-1601", Channel: "wx-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldRun, err := store.StartRun(ctx, oldTask, "wx-1", "处理工单 RUQX-1601")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, person.TenantID, oldRun.ID, "interrupted"); err != nil {
		t.Fatal(err)
	}

	newTask, err := store.CreateTask(ctx, TaskCreate{
		TenantID: person.TenantID, PersonID: person.PersonID, Title: "工单 RUQX-1617", Channel: "wx-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	newRun, err := store.StartRun(ctx, newTask, "wx-1", "处理工单 RUQX-1617")
	if err != nil {
		t.Fatal(err)
	}

	srcKey, dstKey, conflict := store.CheckContinuationWorkKeyConflict(ctx, person.TenantID, newRun.ID, oldRun.ID)
	if !conflict || srcKey != "RUQX-1617" || dstKey != "RUQX-1601" {
		t.Fatalf("CheckContinuationWorkKeyConflict = (%q, %q, %v), want (RUQX-1617, RUQX-1601, true)", srcKey, dstKey, conflict)
	}

	if _, err := store.ClaimInteractionContinuation(ctx, person.TenantID, person.PersonID, newRun.ID, oldRun.ID); !errors.Is(err, ErrWorkKeyMismatch) {
		t.Fatalf("ClaimInteractionContinuation err = %v, want ErrWorkKeyMismatch", err)
	}
	if _, err := store.EnqueueSelectedContinuation(ctx, person.TenantID, person.PersonID, newRun.ID, oldRun.ID, QueuedTask{
		Platform: "weixin", PlatformUserID: "u1", Channel: "wx-1", Content: "处理工单 RUQX-1617",
	}); !errors.Is(err, ErrWorkKeyMismatch) {
		t.Fatalf("EnqueueSelectedContinuation err = %v, want ErrWorkKeyMismatch", err)
	}
}

func TestClarifyOptionPrecedentDoesNotCorruptInheritedWorkKey(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	person, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "u-clarify", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, TaskCreate{
		TenantID: person.TenantID, PersonID: person.PersonID, Title: "工单 RUQX-1678", Channel: "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.StartRunWithOptions(ctx, task, "cli", "处理工单 RUQX-1678", StartRunOptions{WorkKey: "RUQX-1678"})
	if err != nil {
		t.Fatal(err)
	}
	clarify, err := store.CreateClarifyRequest(ctx, ClarifyRequest{
		TenantID: person.TenantID,
		PersonID: person.PersonID,
		TaskID:   task.ID,
		RunID:    parent.ID,
		Question: "请选择处理方式",
		Options:  json.RawMessage(`["按 RUQX-1679 先例（无生产 DB schema 变更）继续","暂停发布"]`),
		Channel:  "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(ctx, person.TenantID, parent.ID, "waiting_user"); err != nil {
		t.Fatal(err)
	}
	answered, queued, err := store.AnswerClarifyRequestWithResume(ctx, person.TenantID, person.PersonID, clarify.ID, "1", "cli", QueuedTask{
		Platform: "cli", PlatformUserID: "u-clarify", Channel: "cli",
	})
	if err != nil || answered == nil || queued == nil {
		t.Fatalf("AnswerClarifyRequestWithResume = (%+v, %+v, %v)", answered, queued, err)
	}
	child, err := store.StartRunWithOptions(ctx, task, "cli", answered.Answer, StartRunOptions{
		ResumesRunID: parent.ID, ExactContinuation: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if child.WorkKey != "RUQX-1678" {
		t.Fatalf("child.WorkKey = %q, want inherited RUQX-1678", child.WorkKey)
	}
	if got := store.RunWorkKey(ctx, person.TenantID, child.ID); got != "RUQX-1678" {
		t.Fatalf("RunWorkKey(child) = %q, want RUQX-1678 (not precedent RUQX-1679)", got)
	}
}
