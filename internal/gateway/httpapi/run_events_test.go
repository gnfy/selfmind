package httpapi

import (
	"context"
	"strings"
	"testing"

	"selfmind/internal/control"
	"selfmind/internal/control/controltest"
	"selfmind/internal/gateway/api"
	"selfmind/internal/gateway/delivery"
	"selfmind/internal/gateway/router"
	"selfmind/internal/kernel"
	"selfmind/internal/kernel/llm"
)

func TestAggregateGatewayResponseRequiresProseAfterLastTool(t *testing.T) {
	stream := make(chan llm.StreamEvent, 5)
	stream <- llm.StreamEvent{EventType: "stream", Content: "I will inspect the repository."}
	stream <- llm.StreamEvent{EventType: "tool.started", ToolName: "read_file"}
	stream <- llm.StreamEvent{EventType: "tool.completed", ToolName: "read_file", ToolResult: "ok"}
	stream <- llm.StreamEvent{EventType: "turn.completed", Payload: map[string]interface{}{
		"status": "completed", "completion_reason": "completed",
	}}
	close(stream)

	server := &Server{}
	content, _, _, hasFinal, err := server.coordinator().aggregateGatewayResponse(
		context.Background(), "cli", nil, nil,
		&router.HandleResponse{Stream: stream, IsStreaming: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if hasFinal {
		t.Fatal("progress prose before a tool call must not count as a final response")
	}
	if strings.Contains(content, "inspect the repository") {
		t.Fatalf("progress prose leaked into the materialized final response: %q", content)
	}
}

func TestAggregateGatewayResponseKeepsProseAfterLastTool(t *testing.T) {
	stream := make(chan llm.StreamEvent, 4)
	stream <- llm.StreamEvent{EventType: "tool.started", ToolName: "read_file"}
	stream <- llm.StreamEvent{EventType: "tool.completed", ToolName: "read_file", ToolResult: "ok"}
	stream <- llm.StreamEvent{EventType: "stream", Content: "The repository is healthy."}
	close(stream)

	server := &Server{}
	content, _, _, hasFinal, err := server.coordinator().aggregateGatewayResponse(
		context.Background(), "cli", nil, nil,
		&router.HandleResponse{Stream: stream, IsStreaming: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !hasFinal || content != "The repository is healthy." {
		t.Fatalf("content=%q hasFinal=%v", content, hasFinal)
	}
}

func TestAggregateGatewayResponseMaterializesKernelFallbackAtTurnCompletion(t *testing.T) {
	stream := make(chan llm.StreamEvent, 4)
	stream <- llm.StreamEvent{EventType: "tool.started", ToolName: "finish_run"}
	stream <- llm.StreamEvent{EventType: "tool.completed", ToolName: "finish_run", ToolResult: "invalid arguments"}
	stream <- llm.StreamEvent{
		EventType: "turn.completed",
		Content:   "I could not record completion because the final lifecycle call was invalid.",
		Payload:   map[string]interface{}{"status": "incomplete", "completion_reason": "tool_budget_exhausted"},
	}
	close(stream)

	server := &Server{}
	content, _, _, hasFinal, err := server.coordinator().aggregateGatewayResponse(
		context.Background(), "cli", nil, nil,
		&router.HandleResponse{Stream: stream, IsStreaming: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !hasFinal || !strings.HasPrefix(content, "I could not record completion because the final lifecycle call was invalid.") {
		t.Fatalf("content=%q hasFinal=%v", content, hasFinal)
	}
}

func TestAggregateGatewayResponseUsesTypedAssistantPhase(t *testing.T) {
	stream := make(chan llm.StreamEvent, 3)
	stream <- llm.StreamEvent{EventType: "stream", Phase: llm.AssistantPhaseCommentary, Content: "I am still checking."}
	stream <- llm.StreamEvent{EventType: "stream", Phase: llm.AssistantPhaseFinalAnswer, Content: "Everything is healthy."}
	close(stream)

	server := &Server{}
	content, _, _, hasFinal, err := server.coordinator().aggregateGatewayResponse(
		context.Background(), "cli", nil, nil,
		&router.HandleResponse{Stream: stream, IsStreaming: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !hasFinal || content != "Everything is healthy." {
		t.Fatalf("content=%q hasFinal=%v, want typed final only", content, hasFinal)
	}
}

// The run's own answer arrives on the result channel, which never drops. When
// the kernel reports that live deltas were lost, that whole answer replaces the
// streamed copy, and live events the forwarder delivers after it cannot change
// it. Without that report the streamed copy stands, as it always has.
func TestAggregateGatewayResponseTakesTheWholeAnswerWhenDeltasWereLost(t *testing.T) {
	whole := "The report begins and ends here."
	lost := map[string]interface{}{"stream_incomplete": true}
	for _, tc := range []struct {
		name   string
		events []llm.StreamEvent
		want   string
	}{
		{name: "lost deltas", want: whole, events: []llm.StreamEvent{
			{EventType: "stream", Content: "The report begins"},
			{Content: whole, Payload: lost},
		}},
		{name: "live delta after the whole answer", want: whole, events: []llm.StreamEvent{
			{EventType: "stream", Content: "The report begins"},
			{Content: whole, Payload: lost},
			{EventType: "stream", Content: " and ends"},
		}},
		{name: "stale tool start after the whole answer", want: whole, events: []llm.StreamEvent{
			{EventType: "stream", Content: "The report begins"},
			{Content: whole, Payload: lost},
			{EventType: "tool.started", ToolName: "read_file"},
		}},
		{name: "whole answer before any live delta", want: whole, events: []llm.StreamEvent{
			{Content: whole},
			{EventType: "stream", Content: whole},
		}},
		{name: "nothing lost", want: "The report begins", events: []llm.StreamEvent{
			{EventType: "stream", Content: "The report begins"},
			{Content: whole},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := make(chan llm.StreamEvent, len(tc.events))
			for _, event := range tc.events {
				stream <- event
			}
			close(stream)
			server := &Server{}
			content, _, _, hasFinal, err := server.coordinator().aggregateGatewayResponse(
				context.Background(), "cli", nil, nil,
				&router.HandleResponse{Stream: stream, IsStreaming: true},
			)
			if err != nil {
				t.Fatal(err)
			}
			if !hasFinal || content != tc.want {
				t.Fatalf("content=%q hasFinal=%v, want %q", content, hasFinal, tc.want)
			}
		})
	}
}

// TestCLIAsyncResultRoutesToPreferredIM encodes the continuity promise for
// fire-and-forget terminal runs: the final answer must reach the person's
// preferred IM endpoint instead of vanishing (observed live: a rejected
// approval's acknowledgment was invisible, so the rejection looked like a
// no-op). With a single bound account, that account is the preferred one.
func TestCLIAsyncResultRoutesToPreferredIM(t *testing.T) {
	daemon, store, identity, task, _ := newApprovalTestServer(t)
	ctx := context.Background()

	if _, err := store.BindAccount(ctx, identity.TenantID, identity.PersonID, "weixin", "wxid_123", "Me on WeChat"); err != nil {
		t.Fatal(err)
	}
	recorder := &recordingSender{}
	daemon.Delivery = delivery.NewService(store, recorder, delivery.Options{})

	daemon.coordinator().deliverAsyncResult(ctx, identity,
		api.MessageRequest{Platform: "cli", Channel: "cli"},
		api.MessageResponse{
			Content: "The user rejected chmod; nothing else was run.",
			Task:    task,
		})

	if len(recorder.messages) != 1 {
		t.Fatalf("messages = %+v", recorder.messages)
	}
	msg := recorder.messages[0]
	if msg.Platform != "weixin" || msg.PlatformUserID != "wxid_123" {
		t.Fatalf("target = %s/%s", msg.Platform, msg.PlatformUserID)
	}
	if msg.Content != "The user rejected chmod; nothing else was run." {
		t.Fatalf("result content should be the final answer only:\n%s", msg.Content)
	}
}

func TestDurableDeliveryOverrideSurvivesCoordinatorRestart(t *testing.T) {
	daemon, store, identity, task, _ := newApprovalTestServer(t)
	ctx := context.Background()
	run, err := store.StartRun(ctx, task, "cli", "long release")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindAccount(ctx, identity.TenantID, identity.PersonID, "weixin", "wx-current", "Current IM"); err != nil {
		t.Fatal(err)
	}
	steering, err := store.AcceptSteering(ctx, control.SteeringMessage{
		TenantID: identity.TenantID, PersonID: identity.PersonID, TaskID: task.ID, RunID: run.ID,
		Platform: "weixin", PlatformUserID: "wx-current", Channel: "wx-chat", Content: "send the final result here",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetRunDeliveryOverrideFromSteering(ctx, identity.TenantID, identity.PersonID, run.ID, steering.ID); err != nil {
		t.Fatal(err)
	}
	recorder := &recordingSender{}
	daemon.Delivery = delivery.NewService(store, recorder, delivery.Options{})
	// No active-run registry entry: this is the state after a daemon restart.
	if !daemon.coordinator().deliverAsyncResult(ctx, identity, api.MessageRequest{Platform: "cli", Channel: "cli"}, api.MessageResponse{
		Task: task, Run: run, Content: "release finished",
	}) {
		t.Fatal("delivery was not accepted")
	}
	if len(recorder.messages) != 1 || recorder.messages[0].Platform != "weixin" ||
		recorder.messages[0].PlatformUserID != "wx-current" || recorder.messages[0].Channel != "wx-chat" {
		t.Fatalf("messages=%+v", recorder.messages)
	}
}

func TestCrossEndpointDeliveryOverrideDetectedForSyncCLIRun(t *testing.T) {
	daemon, store, identity, task, _ := newApprovalTestServer(t)
	ctx := context.Background()
	run, err := store.StartRun(ctx, task, "cli", "summarize today and send to wechat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindAccount(ctx, identity.TenantID, identity.PersonID, "weixin", "wx-sync-bound", "WeChat Bound"); err != nil {
		t.Fatal(err)
	}
	recorder := &recordingSender{}
	daemon.Delivery = delivery.NewService(store, recorder, delivery.Options{})
	req := api.MessageRequest{Platform: "cli", Channel: "cli"}
	resp := api.MessageResponse{Task: task, Run: run, Content: "Today's summary"}
	if daemon.coordinator().hasCrossEndpointDeliveryOverride(ctx, identity, req, resp) {
		t.Fatal("should not report cross-endpoint override before set_delivery_target")
	}
	if _, err := store.SetRunDeliveryOverrideToBoundPlatform(ctx, identity.TenantID, identity.PersonID, run.ID, "wechat"); err != nil {
		t.Fatal(err)
	}
	if !daemon.coordinator().hasCrossEndpointDeliveryOverride(ctx, identity, req, resp) {
		t.Fatal("expected cross-endpoint override to be detected for sync CLI run")
	}
	if !daemon.coordinator().deliverAsyncResult(ctx, identity, req, resp) {
		t.Fatal("expected delivery to bound weixin account to be accepted")
	}
	if len(recorder.messages) != 1 || recorder.messages[0].Platform != "weixin" || recorder.messages[0].PlatformUserID != "wx-sync-bound" {
		t.Fatalf("messages=%+v", recorder.messages)
	}
}

func TestAttachedCLISessionSuppressesDuplicatePreferredIMPush(t *testing.T) {
	daemon, store, identity, task, _ := newApprovalTestServer(t)
	ctx := context.Background()
	run, err := store.StartRun(ctx, task, "cli-session-live", "resumed approval continuation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindAccount(ctx, identity.TenantID, identity.PersonID, "weixin", "wx-bound", "WeChat"); err != nil {
		t.Fatal(err)
	}
	recorder := &recordingSender{}
	daemon.Delivery = delivery.NewService(store, recorder, delivery.Options{})

	_, unsubscribe := daemon.events().subscribe(identity.PersonID, "cli-session-live", "")
	req := api.MessageRequest{Platform: "cli", Channel: "cli-session-live"}
	resp := api.MessageResponse{Task: task, Run: run, Content: "Final answer already shown in TUI"}

	if !daemon.coordinator().deliverAsyncResult(ctx, identity, req, resp) {
		t.Fatal("expected attached CLI session delivery to be accepted")
	}
	if len(recorder.messages) != 0 {
		t.Fatalf("expected no duplicate IM push while CLI session is attached, got %+v", recorder.messages)
	}

	// Once the TUI detaches, a background completion falls back to preferred IM.
	unsubscribe()
	if !daemon.coordinator().deliverAsyncResult(ctx, identity, req, resp) {
		t.Fatal("expected detached CLI delivery to fall back to preferred IM")
	}
	if len(recorder.messages) != 1 || recorder.messages[0].Platform != "weixin" {
		t.Fatalf("expected fallback IM delivery after detach, got %+v", recorder.messages)
	}
}


func TestRecordToolOutputIsLiveOnly(t *testing.T) {
	store := controltest.NewStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "local", "Local")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Output", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, task, "cli", "run command")
	if err != nil {
		t.Fatal(err)
	}

	server := &Server{Control: store, DefaultTenantID: "default"}
	server.coordinator().recordStreamEvent(ctx, "cli", task, run, llm.StreamEvent{
		EventType:  "tool.output",
		ToolName:   "terminal",
		ToolCallID: "call-1",
		Content:    "line one",
	})

	events, err := store.ListTaskEvents(ctx, task.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "tool.output" {
			t.Fatalf("tool.output must remain live-only, got durable event %+v", event)
		}
	}
}

func TestRecordSteeringConsumedIsDurableAndRedacted(t *testing.T) {
	store := controltest.NewStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	identity, err := store.ResolveOrCreateAccount(ctx, "default", "cli", "local", "Local")
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Steer", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, task, "cli", "start")
	if err != nil {
		t.Fatal(err)
	}
	steering, err := store.AcceptSteering(ctx, control.SteeringMessage{
		TenantID: identity.TenantID, PersonID: identity.PersonID,
		TaskID: task.ID, RunID: run.ID, Channel: "cli", Platform: "cli",
		Content: "retry with token sk-secret-value",
	})
	if err != nil {
		t.Fatal(err)
	}

	server := &Server{Control: store, DefaultTenantID: "default"}
	server.coordinator().recordStreamEvent(ctx, "cli", task, run, llm.StreamEvent{
		EventType: "agent.steering",
		Payload: map[string]interface{}{
			"steering_id":  steering.ID,
			"content_hash": steering.ContentHash,
			"input_length": len([]rune(steering.Content)),
		},
	})

	events, err := store.ListTaskEvents(ctx, task.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != "run.steering_consumed" {
			continue
		}
		if strings.Contains(string(event.Payload), "sk-secret-value") || !strings.Contains(string(event.Payload), "Mid-turn guidance was applied") || !strings.Contains(string(event.Payload), steering.ID) {
			t.Fatalf("consumed payload must be useful and redacted: %s", event.Payload)
		}
		if leftovers, err := store.ListUnconsumedSteering(ctx, identity.TenantID, run.ID, 10); err != nil || len(leftovers) != 0 {
			t.Fatalf("mailbox not consumed: %+v err=%v", leftovers, err)
		}
		return
	}
	t.Fatal("run.steering_consumed event was not recorded")
}

// Prose around the run's bookkeeping calls stays in its answer. qwen wrote a
// full review in the same response as finish_run and then one closing line;
// resetting the answer at finish_run kept only that line, which the TUI then
// showed in place of the review, and IM and work history got the same.
func TestAggregateGatewayResponseKeepsAnswerProseAcrossBookkeepingCalls(t *testing.T) {
	started := func(tool string) llm.StreamEvent { return llm.StreamEvent{EventType: "tool.started", ToolName: tool} }
	completed := func(tool string) llm.StreamEvent {
		return llm.StreamEvent{EventType: "tool.completed", ToolName: tool, ToolResult: "ok"}
	}
	prose := func(text string) llm.StreamEvent { return llm.StreamEvent{EventType: "stream", Content: text} }
	planGate := llm.StreamEvent{EventType: "agent.thinking", Content: "reconciling the plan",
		Payload: map[string]interface{}{"phase": kernel.PlanReconciliationPhase}}
	for _, tc := range []struct {
		name   string
		events []llm.StreamEvent
		want   string
	}{
		{"answer with finish_run, then a closing line", []llm.StreamEvent{
			started("read_file"), completed("read_file"),
			prose("## Review\n1 high, 2 medium findings."), started("finish_run"), completed("finish_run"),
			prose("Review closed; conclusion above."),
		}, "## Review\n1 high, 2 medium findings.\n\nReview closed; conclusion above."},
		{"answer with the final plan and finish_run", []llm.StreamEvent{
			started("terminal"), completed("terminal"),
			prose("Released and verified."), started("update_plan"), completed("update_plan"),
			started("finish_run"), completed("finish_run"),
		}, "Released and verified."},
		{"work after a plan update ends the narration", []llm.StreamEvent{
			prose("Plan updated, checking the logs next."), started("update_plan"), completed("update_plan"),
			started("terminal"), completed("terminal"), prose("The logs are clean."),
		}, "The logs are clean."},
		{"an answer the plan gate sends back is not the answer", []llm.StreamEvent{
			started("terminal"), completed("terminal"), prose("Everything is done."), planGate,
			started("update_plan"), completed("update_plan"), prose("Implemented and verified."),
		}, "Implemented and verified."},
		{"prose kept by a bookkeeping call survives the plan gate", []llm.StreamEvent{
			started("terminal"), completed("terminal"),
			prose("## Review\nOne finding."), started("update_plan"), completed("update_plan"),
			prose("Closed."), planGate, started("update_plan"), completed("update_plan"),
			prose("Closed after reconciling the plan."),
		}, "## Review\nOne finding.\n\nClosed after reconciling the plan."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := make(chan llm.StreamEvent, len(tc.events)+1)
			for _, event := range tc.events {
				stream <- event
			}
			stream <- llm.StreamEvent{EventType: "turn.completed", Payload: map[string]interface{}{"status": "completed", "completion_reason": "completed"}}
			close(stream)
			content, _, _, hasFinal, err := (&Server{}).coordinator().aggregateGatewayResponse(
				context.Background(), "cli", nil, nil, &router.HandleResponse{Stream: stream, IsStreaming: true})
			if err != nil || !hasFinal || content != tc.want {
				t.Fatalf("content=%q hasFinal=%v err=%v, want %q", content, hasFinal, err, tc.want)
			}
		})
	}
}

func TestAggregateGatewayResponseDoesNotPublishAssistantAfterCommittedTurn(t *testing.T) {
	srv := &Server{}
	task := &control.Task{ID: "task-1", TenantID: "default", PersonID: "person-1"}
	run := &control.Run{ID: "run-1", TaskID: task.ID, TenantID: task.TenantID, PersonID: task.PersonID}
	sub, unsub := srv.events().subscribe(task.PersonID, "cli", "")
	defer unsub()

	session := &runCompletionSession{
		coordinator: srv.coordinator(),
		task:        task,
		run:         run,
		result: &api.MessageResponse{
			Content: "Final conclusion.\n\nObserved condition: met.",
			Outcome: &api.RunOutcome{Status: "done"},
		},
	}
	ctx := context.WithValue(context.Background(), runCompletionSessionKey{}, session)

	stream := make(chan llm.StreamEvent, 2)
	stream <- llm.StreamEvent{
		EventType: "turn.completed",
		Content:   "Final conclusion.\n\nObserved condition: met.",
		Payload: map[string]interface{}{
			"status":                  "done",
			"completion_reason":       "completed",
			"declared_final_response": "true",
		},
	}
	close(stream)

	content, _, _, hasFinal, err := srv.coordinator().aggregateGatewayResponse(
		ctx, "cli", task, run, &router.HandleResponse{Stream: stream, IsStreaming: true},
	)
	if err != nil || !hasFinal || content != "Final conclusion.\n\nObserved condition: met." {
		t.Fatalf("content=%q hasFinal=%v err=%v", content, hasFinal, err)
	}
	select {
	case evt := <-sub.ch:
		t.Fatalf("unexpected live event published after committed turn: %+v", evt)
	default:
	}
}
