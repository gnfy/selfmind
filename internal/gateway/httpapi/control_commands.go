package httpapi

import (
	"context"
	"fmt"
	"selfmind/internal/control"
	"selfmind/internal/gateway/api"
	"selfmind/internal/gateway/command"
	"selfmind/internal/platform/log"
	"selfmind/internal/platform/textutil"
	"selfmind/internal/tools"
	"strconv"
	"strings"
	"time"
)

// tryHandleControlCommand returns whether a control command claimed the message,
// its reply, and — for the commands that select or re-trust a workspace — the
// resulting workspace in typed form so the client never parses the reply prose.
func (d *Server) tryHandleControlCommand(ctx context.Context, identity *control.IdentityContext, req api.MessageRequest) (bool, string, *api.DigestWorkspace, error) {
	trimmed := strings.TrimSpace(req.Content)
	lower := strings.ToLower(trimmed)
	// A platform-proven reply edge outranks implicit person-wide prompts. In a
	// multi-run chat, a short answer must not resolve a different live request.
	exactReply := req.NativeReplyMessageID != "" || req.ReplyToRunID != "" || req.ApprovalID != "" || req.ClarifyID != ""
	if req.ClarifyID != "" {
		if handled, reply, err := d.tryHandleClarifyAnswer(ctx, identity, req.ClarifyID, trimmed, req.Channel); handled {
			return true, reply, nil, err
		}
	}
	// Conversational approval: a bare "y"/"n" (or 好/可以/不行 …) answers a
	// pending approval without the /approve ceremony, so IM feels like asking
	// a human assistant. Only claimed when an approval is actually pending —
	// otherwise the word falls through to the agent (and to the continuation
	// cue handling for "ok"/"可以"). Runs before the "/" gate below.
	approvalTarget := ""
	if req.NativeReplyMessageID != "" {
		approvalTarget = req.ApprovalID
	}
	if (!exactReply && !req.ForceNew) || approvalTarget != "" {
		if handled, reply, err := d.tryHandleBareApprovalReplyTo(ctx, identity, trimmed, req.Channel, approvalTarget); handled {
			return true, reply, nil, err
		}
	}
	if approvalTarget != "" && !command.LooksLikeCommand(trimmed) {
		return true, "Reply with an offered approval choice, or use /approve <approval_id>.", nil, nil
	}
	// Pending question: a plain (non-slash) reply while a clarify_requests row is
	// pending IS the answer (G3) — resolve it here, above the new-task/queue
	// logic, so a blocking run gets its answer instead of the reply being queued
	// or steered. Runs after the bare y/n approval leg (which wins for y/n-looking
	// input) and before the "/" gate (slash commands are never answers).
	if !exactReply && !req.ForceNew {
		if handled, reply, err := d.tryHandleClarifyAnswer(ctx, identity, "", trimmed, req.Channel); handled {
			return true, reply, nil, err
		}
	}
	// Command-shaped tokens only: a "/"-leading file path ("/mnt/c/pic.png …")
	// is ordinary message text and must fall through to the agent-first path,
	// never into the command switch or the near-miss suggester.
	if !command.LooksLikeCommand(lower) {
		return false, "", nil, nil
	}
	switch {
	case lower == "/help":
		// Canonical gateway help comes from the shared command registry so the
		// help text, the switch below, and every other endpoint cannot drift.
		return true, command.HelpText(), nil, nil
	case lower == "/model" || strings.HasPrefix(lower, "/model "):
		reply, err := d.handleModelControl(ctx, req.Channel, trimmed)
		return true, reply, nil, err
	case lower == "/id":
		return true, formatIdentity(identity), nil, nil
	case lower == "/remember" || strings.HasPrefix(lower, "/remember "):
		reply, err := d.handleRememberCommand(ctx, identity, strings.TrimSpace(trimmed[len("/remember"):]))
		return true, reply, nil, err
	case lower == "/forget" || strings.HasPrefix(lower, "/forget "):
		reply, err := d.handleForgetCommand(ctx, identity, strings.TrimSpace(trimmed[len("/forget"):]))
		return true, reply, nil, err
	case strings.HasPrefix(lower, "/stop "):
		// `/stop <n>` clears ONE attention item without running it. Dismissing
		// used to require pinning the item first — `/resume <n>` then `/stop` —
		// which starts the work you were trying to put down. Stale items
		// therefore had no exit: automatic retention will not touch anything
		// with pending human input, so `waiting_user` residue accumulated (nine
		// items, six of them a day old, observed 2026-09-04).
		parts := strings.Fields(trimmed)
		if len(parts) < 2 {
			return true, "Usage: /stop <n|run_id>  (bare /stop cancels the active run)", nil, nil
		}
		return true, d.dismissAttentionByReference(ctx, identity, req.Channel, parts[1]), nil, nil
	case lower == "/stop":
		activeRuns := d.coordinator().activeRunsForPerson(identity.PersonID)
		if req.Platform == "cli" && d.coordinator().activeForIncoming(identity.PersonID, req) == nil {
			// A released human wait still belongs to this window even when
			// another window currently occupies a worker.
			return true, d.dismissCurrentAttention(ctx, identity, req), nil, nil
		}
		if len(activeRuns) > 1 {
			return true, "Several runs are active. Use /status to choose an exact run, then /stop <run_id>.", nil, nil
		}
		if len(activeRuns) == 0 {
			return true, d.dismissCurrentAttention(ctx, identity, req), nil, nil
		}
		active := activeRuns[0]
		// IM retains the single-work cross-endpoint control contract. A CLI
		// window owns only its foreground lane, unless an exact reply names it.
		if req.Platform == "cli" && d.coordinator().activeForIncoming(identity.PersonID, req) == nil {
			return true, "No active run in this session. Use /status to choose an exact run, then /stop <run_id>.", nil, nil
		}
		if err := d.requestActiveRunStop(ctx, identity, active); err != nil {
			return true, "Could not persist stop request: " + err.Error(), nil, err
		}
		reply := fmt.Sprintf("Stopping run %s.", fallback(active.RunID, "(starting)"))
		// Queued work auto-starts when this run finalizes (the G1+G2 drain
		// contract). Say so, or the next task popping up right after a /stop
		// reads as "stop did nothing" (observed live).
		if n, err := d.Control.CountQueued(ctx, identity.TenantID, identity.PersonID, control.QueueStatusQueued); err == nil && n > 0 {
			reply += fmt.Sprintf(" %d queued task(s) will start next — /queue clear to drop them.", n)
		}
		return true, reply, nil, nil
	case strings.HasPrefix(lower, "/cancel"):
		// With no live execution, cancel is the compatibility spelling for
		// dismissing the one unambiguous Attention item. It never rewrites a
		// historical Run outcome.
		return true, d.dismissCurrentAttention(ctx, identity, req), nil, nil
	case strings.HasPrefix(lower, "/new"):
		title := strings.TrimSpace(trimmed[len("/new"):])
		if title == "" {
			title = "New task"
		}
		workspaceID := req.WorkspaceID
		if workspaceID == "" {
			if ws, _ := d.Control.CurrentWorkspace(ctx, identity.TenantID, identity.PersonID); ws != nil {
				workspaceID = ws.ID
			}
		}
		task, err := d.Control.CreateTask(ctx, control.TaskCreate{
			TenantID:    identity.TenantID,
			PersonID:    identity.PersonID,
			WorkspaceID: workspaceID,
			Title:       title,
			Channel:     req.Channel,
		})
		if err != nil {
			return true, "", nil, err
		}
		return true, fmt.Sprintf("Created task: %s (%s)", task.Title, task.ID), nil, nil
	case lower == "/choose" || strings.HasPrefix(lower, "/choose "):
		// ProcessMessage handles /choose before this generic switch so it can
		// restore and continue the original request. Reaching this branch means
		// the invocation did not satisfy that typed contract.
		return true, "Usage: /choose <choice_id> <number>", nil, nil
	case strings.HasPrefix(lower, "/status "):
		parts := strings.Fields(trimmed)
		if len(parts) != 2 {
			return true, "Usage: /status [run_id]", nil, nil
		}
		reply, err := d.statusRunReply(ctx, identity, parts[1])
		return true, reply, nil, err
	case lower == "/status":
		reply, err := d.statusReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/views" || strings.HasPrefix(lower, "/views "):
		parts := strings.Fields(trimmed)
		if len(parts) == 3 && (strings.EqualFold(parts[1], "archive") || strings.EqualFold(parts[1], "restore")) {
			reply, err := d.archiveGitViewReply(ctx, identity, parts[2], strings.EqualFold(parts[1], "restore"))
			return true, reply, nil, err
		}
		if len(parts) == 3 && strings.EqualFold(parts[1], "prune") {
			reply, err := d.pruneGitViewReply(ctx, identity, parts[2])
			return true, reply, nil, err
		}
		if len(parts) > 2 || len(parts) == 2 && (strings.EqualFold(parts[1], "archive") || strings.EqualFold(parts[1], "restore") || strings.EqualFold(parts[1], "prune")) {
			return true, "Usage: /views [run_id] | /views archive|restore|prune <run_id>", nil, nil
		}
		runID := ""
		if len(parts) == 2 {
			runID = parts[1]
		}
		reply, err := d.gitViewsReply(ctx, identity, runID)
		return true, reply, nil, err
	case lower == "/apply" || strings.HasPrefix(lower, "/apply "):
		parts := strings.Fields(trimmed)
		if len(parts) != 2 {
			return true, "Usage: /apply <run_id>", nil, nil
		}
		reply, err := d.applyGitViewReply(ctx, identity, parts[1])
		return true, reply, nil, err
	case lower == "/resume":
		// Bare /resume IS the attention list. It used to relay to /tasks, which
		// made "what can I continue" a Task listing and put the ordinal
		// snapshot in a view about labels rather than about runs.
		reply, err := d.attentionListReply(ctx, identity, req.Channel)
		return true, reply, nil, err
	case strings.HasPrefix(lower, "/resume "):
		parts := strings.Fields(trimmed)
		if len(parts) < 2 {
			return true, "Usage: /resume <n|run_id>  (bare /resume lists what needs attention)", nil, nil
		}
		if ordinal, convErr := strconv.Atoi(parts[1]); convErr == nil {
			_, runID, count, found := d.taskLists.resolveRun(identity, req.Channel, ordinal, time.Now())
			if found {
				if runID == "" {
					return true, fmt.Sprintf("No resumable run number %d in the last list; it showed %d (run /resume to refresh).", ordinal, count), nil, nil
				}
				handled, reply, err := d.selectExactResumeRun(ctx, identity, req.Channel, runID)
				return handled, reply, nil, err
			}
		}
		if strings.HasPrefix(strings.ToLower(parts[1]), "run_") {
			handled, reply, err := d.selectExactResumeRun(ctx, identity, req.Channel, parts[1])
			return handled, reply, nil, err
		}
		// A bare number is a list ordinal against the last /resume listing;
		// anything else is a full run id, or a thread id kept working for
		// references copied out of older transcripts.
		task, userErr, err := d.resolveTaskReference(ctx, identity, parts[1], req.Channel)
		if err != nil {
			return true, "", nil, err
		}
		if userErr != "" {
			return true, userErr, nil, nil
		}
		runs, err := d.Control.ListUnresolvedRuns(ctx, identity.TenantID, identity.PersonID, task.ID, 20)
		if err != nil {
			return true, "", nil, err
		}
		switch len(runs) {
		case 0:
			return true, "That thread has no exact resumable run. Use /search to find the work, then /resume <run_id>.", nil, nil
		case 1:
			handled, reply, err := d.selectExactResumeRun(ctx, identity, req.Channel, runs[0].ID)
			return handled, reply, nil, err
		default:
			return true, fmt.Sprintf("That thread has %d resumable runs. Run /resume to list them, then /resume <run_id> to choose one exactly.", len(runs)), nil, nil
		}
	case lower == "/search" || strings.HasPrefix(lower, "/search "):
		reply, err := d.searchCommandReply(ctx, identity, strings.TrimSpace(trimmed[len("/search"):]))
		return true, reply, nil, err
	case lower == "/queue" || strings.HasPrefix(lower, "/queue "):
		arg := strings.TrimSpace(trimmed[len("/queue"):])
		if strings.EqualFold(arg, "clear") {
			n, err := d.Control.ClearQueued(ctx, identity.TenantID, identity.PersonID)
			if err != nil {
				return true, "", nil, err
			}
			if _, err := d.refreshExecutionWaits(ctx, identity.TenantID, identity.PersonID); err != nil {
				log.Warn("queue cleared but execution wait reconciliation failed", "person_id", identity.PersonID, "error", err)
			}
			return true, fmt.Sprintf("Cleared %d queued task(s).", n), nil, nil
		}
		queued, err := d.Control.ListQueued(ctx, identity.TenantID, identity.PersonID, control.QueueStatusQueued)
		if err != nil {
			return true, "", nil, err
		}
		d.markHeldContinuations(ctx, queued)
		// `/queue drop <n>` removes one item by its list position (same
		// ordering as the /queue listing), so a single unwanted task can be
		// dropped without clearing the whole queue.
		if rest := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(arg), "drop")); arg != "" && strings.HasPrefix(strings.ToLower(arg), "drop") {
			n, convErr := strconv.Atoi(strings.TrimSpace(rest))
			if convErr != nil || n < 1 || n > len(queued) {
				return true, fmt.Sprintf("Usage: /queue drop <n> (1-%d). Run /queue to see positions.", len(queued)), nil, nil
			}
			target := queued[n-1]
			dropped, err := d.Control.CancelQueued(ctx, identity.TenantID, identity.PersonID, target.ID)
			if err != nil {
				return true, "", nil, err
			}
			if !dropped {
				return true, "That queued item already started or disappeared. Run /queue to refresh.", nil, nil
			}
			d.ExecutionRuntime.YieldQueuedHostExecution(identity.TenantID, identity.PersonID, target.ReplyToRunID)
			return true, "Dropped queued task: " + textutil.Truncate(toOneLine(target.Content), 60), nil, nil
		}
		reasons := make(map[string]string, len(queued))
		active := d.coordinator().activeRunsForPerson(identity.PersonID)
		for _, item := range queued {
			reasons[item.ID] = d.queueWaitReason(ctx, identity, item, active)
		}
		return true, formatQueue(queued, reasons), nil, nil
	case lower == "/watchers" || strings.HasPrefix(lower, "/watchers "):
		reply, err := d.watchersCommandReply(ctx, identity, strings.Fields(trimmed)[1:])
		return true, reply, nil, err
	case lower == "/effects" || strings.HasPrefix(lower, "/effects "):
		reply, err := d.effectsCommandReply(ctx, identity, req.Channel, strings.Fields(trimmed)[1:])
		return true, reply, nil, err
	case lower == "/diag learning":
		reply, err := d.learningDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/diag memory":
		reply, err := d.memoryDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/diag context":
		reply, err := d.contextDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/diag models":
		reply, err := d.modelsDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/diag execution":
		reply, err := d.executionDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/diag tools":
		reply, err := d.toolsDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/tools" || strings.HasPrefix(lower, "/tools "):
		reply, err := d.toolsCommandReply(ctx, identity, req, strings.Fields(trimmed)[1:])
		return true, reply, nil, err
	case lower == "/diag inbound":
		reply, err := d.inboundDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/diag delivery recover stale-results":
		reply, err := d.recoverStaleDeliveryResultsReply(ctx, identity, req)
		return true, reply, nil, err
	case lower == "/diag delivery dismiss stale-results":
		reply, err := d.dismissStaleDeliveryResultsReply(ctx, identity, req)
		return true, reply, nil, err
	case strings.HasPrefix(lower, "/diag delivery retry "):
		ref := strings.TrimSpace(trimmed[len("/diag delivery retry "):])
		reply, err := d.retryDeliveryReply(ctx, identity, req, ref)
		return true, reply, nil, err
	case strings.HasPrefix(lower, "/diag delivery dismiss "):
		ref := strings.TrimSpace(trimmed[len("/diag delivery dismiss "):])
		reply, err := d.dismissDeliveryReply(ctx, identity, req, ref)
		return true, reply, nil, err
	case lower == "/diag delivery":
		reply, err := d.deliveryDiagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/diag":
		reply, err := d.diagReply(ctx, identity)
		return true, reply, nil, err
	case lower == "/report":
		return true, "Usage: /report daily [--since 24h]", nil, nil
	case lower == "/report daily" || strings.HasPrefix(lower, "/report daily "):
		window, err := parseDailyReportWindow(trimmed)
		if err != nil {
			return true, "Usage: /report daily [--since 24h]", nil, nil
		}
		reply, err := d.dailyQualityReport(ctx, identity, window)
		return true, reply, nil, err
	case strings.HasPrefix(lower, "/ws "):
		// One workspace verb, the short one. It used to have two more spellings
		// (/workspace and /workspaces) that behaved identically; three names for
		// one thing is something to read, remember, and keep in sync.
		parts := strings.Fields(req.Content)
		if len(parts) < 2 {
			return true, "Usage: /ws <n|id> | /ws default <n|id> | /ws trust|untrust|decline", nil, nil
		}
		switch strings.ToLower(parts[1]) {
		case "trust", "untrust", "decline":
			reply, ws, err := d.workspaceTrustReply(ctx, identity, req, strings.ToLower(parts[1]))
			return true, reply, ws, err
		case "default":
			// The DURABLE default, used by turns that carry no directory of
			// their own (IM, cron). Selecting a workspace for the session no
			// longer changes it: two terminals in different projects were
			// overwriting one person-level value, so each one's list showed the
			// other's choice as current while its own work ran elsewhere.
			if len(parts) < 3 {
				return true, "Usage: /ws default <n|workspace_id>", nil, nil
			}
			ws, userErr, err := d.resolveWorkspaceReference(ctx, identity, parts[2])
			if err != nil {
				return true, "", nil, err
			}
			if userErr != "" {
				return true, userErr, nil, nil
			}
			if err := d.Control.SetCurrentWorkspace(ctx, identity.TenantID, identity.PersonID, ws.ID); err != nil {
				return true, "", nil, err
			}
			return true, fmt.Sprintf("Default workspace for IM and scheduled work: %s (%s)\n%s", ws.Name, ws.ID, ws.LocalPath), nil, nil
		}
		ws, userErr, err := d.resolveWorkspaceReference(ctx, identity, parts[1])
		if err != nil {
			return true, "", nil, err
		}
		if userErr != "" {
			return true, userErr, nil, nil
		}
		if !isLocalCLIRequest(req) {
			// An IM turn has no session of its own, so selecting there IS the
			// durable default.
			if err := d.Control.SetCurrentWorkspace(ctx, identity.TenantID, identity.PersonID, ws.ID); err != nil {
				return true, "", nil, err
			}
			return true, formatWorkspaceSwitchForIM(ws), nil, nil
		}
		reply := fmt.Sprintf("Current workspace: %s (%s)\n%s", ws.Name, ws.ID, ws.LocalPath)
		// Entering an untrusted workspace is where the client asks the trust
		// question, so the switch publishes the workspace typed. The reply text
		// stays as-is for endpoints that render prose only.
		if note := sessionWorkspaceTrustNote(ws); note != "" {
			reply += "\n" + note
		}
		return true, reply, digestWorkspaceFrom(ws), nil
	case lower == "/ws":
		// Ensure the session's own directory is a workspace before listing:
		// control commands run before the run pipeline would create it, so a
		// fresh directory used to be missing from its own listing.
		session := d.ensureSessionWorkspace(ctx, identity, req)
		workspaces, err := d.listWorkspacesForDisplay(ctx, identity)
		if err != nil {
			return true, "", nil, err
		}
		defaultID := ""
		if current, _ := d.Control.CurrentWorkspace(ctx, identity.TenantID, identity.PersonID); current != nil {
			defaultID = current.ID
		}
		if !isLocalCLIRequest(req) {
			return true, formatWorkspacesForIM(workspaces, defaultID), nil, nil
		}
		sessionID := ""
		if session != nil {
			sessionID = session.ID
		}
		reply := formatWorkspaces(workspaces, sessionID, defaultID)
		if note := sessionWorkspaceTrustNote(session); note != "" {
			reply += "\n\n" + note
		}
		return true, reply, nil, nil
	case lower == "/approvals" || strings.HasPrefix(lower, "/approvals "):
		rest := strings.TrimSpace(trimmed[len("/approvals"):])
		if rest != "" {
			// Remembered classes are user-owned state, so they must be listable
			// and revocable. Without this surface ten person-scope host grants
			// accumulated in a single day with nothing able to show or withdraw
			// them.
			return true, d.approvalGrantsReply(ctx, identity, rest), nil, nil
		}
		approvals, titles, err := d.pendingApprovalsForDisplay(ctx, identity)
		if err != nil {
			return true, "", nil, err
		}
		return true, formatApprovals(approvals, titles), nil, nil
	case lower == "/notify" || strings.HasPrefix(lower, "/notify "):
		reply, err := d.notifyPreferenceReply(ctx, identity, strings.TrimSpace(trimmed[len("/notify"):]))
		return true, reply, nil, err
	case lower == "/mode" || strings.HasPrefix(lower, "/mode "):
		reply, err := d.approvalModeReply(ctx, identity, strings.TrimSpace(trimmed[len("/mode"):]))
		return true, reply, nil, err
	case lower == "/approve" || strings.HasPrefix(lower, "/approve "):
		return true, d.respondApprovalCommand(ctx, identity, strings.TrimSpace(trimmed[len("/approve"):]), "approved", req.Channel), nil, nil
	case lower == "/reject" || strings.HasPrefix(lower, "/reject "):
		return true, d.respondApprovalCommand(ctx, identity, strings.TrimSpace(trimmed[len("/reject"):]), "rejected", req.Channel), nil, nil
	case lower == "/answer" || strings.HasPrefix(lower, "/answer "):
		reply, err := d.handleAnswerCommand(ctx, identity, trimmed, req.Channel)
		return true, reply, nil, err
	case lower == "/events":
		task, err := d.Control.CurrentTask(ctx, identity.TenantID, identity.PersonID)
		if err != nil {
			return true, "", nil, err
		}
		if task == nil {
			return true, "No active task.", nil, nil
		}
		events, err := d.Control.ListTaskEvents(ctx, task.ID, 20)
		if err != nil {
			return true, "", nil, err
		}
		return true, formatEvents(events), nil, nil
	case lower == "/task status" || lower == "task status" || lower == "/status" || lower == "status" || strings.Contains(lower, "进度"):
		reply, err := d.statusReply(ctx, identity)
		return true, reply, nil, err
	default:
		// Near-miss typo help: "/approves" → suggest "/approvals". Only claim
		// the message when the token is close to a KNOWN control command —
		// unknown slashes may be skill invocations or agent input and must
		// keep flowing through unchanged.
		if suggestion := suggestControlCommand(lower); suggestion != "" {
			return true, fmt.Sprintf("Unknown command %s — did you mean %s?", strings.Fields(lower)[0], suggestion), nil, nil
		}
		return false, "", nil, nil
	}
}

func (d *Server) selectExactResumeRun(ctx context.Context, identity *control.IdentityContext, channel, ref string) (bool, string, error) {
	run, err := d.Control.GetRun(ctx, identity.TenantID, ref)
	userErr := ""
	if err == nil && (run == nil || run.PersonID != identity.PersonID || run.Status != "running" || run.ExecutionClass == "coordination") {
		run, userErr, err = d.resolveUnresolvedRunReference(ctx, identity, ref)
	}
	if err != nil {
		return true, "", err
	}
	if userErr != "" {
		return true, userErr, nil
	}
	task, err := d.Control.GetTask(ctx, identity.TenantID, run.TaskID)
	if err != nil || task == nil || task.PersonID != identity.PersonID {
		if err != nil {
			return true, "", err
		}
		return true, "Run not found or no longer resumable.", nil
	}
	// Reopening the thread and recording this endpoint's exact selection is
	// atomic. It grants no authority beyond the selected Run's normal admission.
	if err := d.Control.PinSessionResumeSelection(ctx, identity.TenantID, identity.PersonID, resumeSelectionEndpoint(identity, channel), task.ID, run.ID); err != nil {
		return true, "", err
	}
	return true, fmt.Sprintf("Selected run %s under thread %s. Your next message in this session will continue that exact run.%s",
		shortRunID(run.ID), shortTaskID(task.ID), d.resumeWorkspaceNote(ctx, identity, task)), nil
}

// notifyPreferenceReply handles /notify: show, set, or reset the person's
// preferred notify endpoint for detached CLI-origin pushes. Setting a concrete
// platform is validated against the person's OWN bound accounts — this bound
// check is a security boundary (never an arbitrary push target), not a
// convenience (docs/identity-continuity.md conversation-layer rule 1).
func (d *Server) notifyPreferenceReply(ctx context.Context, identity *control.IdentityContext, arg string) (string, error) {
	arg = strings.ToLower(strings.TrimSpace(arg))
	if arg == "" {
		current, err := d.Control.GetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingNotifyPlatform)
		if err != nil {
			return "", err
		}
		if current == "" {
			current = "auto (most recently active IM account)"
		}
		if current == "off" {
			current = "off (detached notifications disabled)"
		}
		surface, err := d.Control.GetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingApprovalSurface)
		if err != nil {
			return "", err
		}
		if surface == "" {
			surface = "desk-first"
		}
		return "Notify preference: " + current + "\nApproval surface: " + surface + "\nUsage: /notify <on|off|auto|platform|desk-first|phone-first>", nil
	}
	if arg == "desk-first" || arg == "phone-first" {
		value := arg
		if value == "desk-first" {
			value = ""
		}
		if err := d.Control.SetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingApprovalSurface, value); err != nil {
			return "", err
		}
		if arg == "phone-first" {
			return "Approval surface set to phone-first. CLI-origin approvals will also go immediately to the preferred IM endpoint.", nil
		}
		return "Approval surface set to desk-first. CLI-origin approvals escalate to IM only after the CLI detaches or T1 elapses.", nil
	}
	if arg == "on" || arg == "auto" {
		if err := d.Control.SetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingNotifyPlatform, ""); err != nil {
			return "", err
		}
		if arg == "on" {
			return "Notifications enabled (most recently active IM account).", nil
		}
		return "Notify preference set to auto (most recently active IM account).", nil
	}
	if arg == "off" {
		if err := d.Control.SetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingNotifyPlatform, "off"); err != nil {
			return "", err
		}
		return "Detached notifications disabled. Direct replies in this chat are unchanged.", nil
	}
	accounts, err := d.Control.ListAccountsByPerson(ctx, identity.TenantID, identity.PersonID)
	if err != nil {
		return "", err
	}
	var bound []string
	valid := false
	for _, account := range accounts {
		if account.Platform == "cli" {
			continue
		}
		bound = append(bound, account.Platform)
		if account.Platform == arg {
			valid = true
		}
	}
	if !valid {
		if len(bound) == 0 {
			return "You have no bound IM accounts yet, so there is nothing to notify. Bind an account first.", nil
		}
		return fmt.Sprintf("%s is not one of your bound IM accounts (bound: %s). Use /notify <on|off|auto|platform|desk-first|phone-first>.", arg, strings.Join(bound, ", ")), nil
	}
	if err := d.Control.SetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingNotifyPlatform, arg); err != nil {
		return "", err
	}
	return "Notify preference set to " + arg + ".", nil
}

// approvalModeReply handles /mode from any channel: show the person's current
// approval mode, or persist a new one (per person via person_settings). The
// persisted mode is applied when a later request carries no explicit per-request
// mode (see installExecutionScope). full-auto gets a warning that the hard-floor
// safety deny set still applies — it is not blocked, only flagged.
func (d *Server) approvalModeReply(ctx context.Context, identity *control.IdentityContext, arg string) (string, error) {
	const usage = "Usage: /mode <on-request|read-only|auto-edit|full-auto|smart>"
	arg = strings.TrimSpace(arg)
	if arg == "" {
		current, err := d.Control.GetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingApprovalMode)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(current) == "" {
			current = string(tools.DefaultApprovalMode) + " (default)"
		}
		return "Approval mode: " + current + "\n" + usage, nil
	}
	// Reject unknown words instead of silently defaulting: a typo'd mode should
	// not quietly leave the person on on-request thinking they set full-auto.
	if tools.NormalizeApprovalMode(arg) == tools.ApprovalOnRequest && !tools.IsKnownApprovalModeWord(arg) {
		return "Unknown mode " + arg + ".\n" + usage, nil
	}
	normalized := tools.NormalizeApprovalMode(arg)
	mode := string(normalized)
	if err := d.Control.SetPersonSetting(ctx, identity.TenantID, identity.PersonID, personSettingApprovalMode, mode); err != nil {
		return "", err
	}
	reply := "Approval mode set to " + mode + " for new Runs. Tightening applies to queued and parked work; loosening does not. A Run that is already running keeps its mode (use /stop to stop it). Answer a pending request with /approve or /reject."
	if mode == string(tools.ApprovalFullAuto) {
		reply += " Note: the hard-floor safety limits still apply (filesystem-root deletes, disk formatting, host shutdown, and similar are always blocked)."
	}
	return reply, nil
}

// dismissCurrentAttention is the /stop-without-a-run and /cancel compatibility
// path. It only ever dismisses one exact Run: the pinned /resume Run when a run
// pin exists, else the single unambiguous Attention item. A thread pin without
// an exact Run dismisses nothing, because a Thread is history, not something
// to stop. Run outcomes and pending control rows remain intact, and a Run that
// still owns an approval, question, or watcher refuses.
func (d *Server) dismissCurrentAttention(ctx context.Context, identity *control.IdentityContext, req api.MessageRequest) string {
	if d == nil || d.Control == nil || identity == nil {
		return "No active run to stop."
	}
	if req.ReplyToRunID != "" {
		return d.dismissAttentionByReference(ctx, identity, req.Channel, req.ReplyToRunID)
	}
	timeline := control.NewWorkTimeline(d.Control)
	selection, err := d.Control.SessionResumeSelection(ctx, identity.TenantID, identity.PersonID, resumeSelectionEndpoint(identity, req.Channel))
	if err != nil {
		return "Could not inspect current attention: " + err.Error()
	}
	runPin, err := d.Control.GetPersonSetting(ctx, identity.TenantID, identity.PersonID, resumeRunPinKey)
	if err != nil {
		return "Could not inspect current attention: " + err.Error()
	}
	threadPin, err := d.Control.GetPersonSetting(ctx, identity.TenantID, identity.PersonID, resumePinKey)
	if err != nil {
		return "Could not inspect current attention: " + err.Error()
	}
	if selection != nil {
		runPin, threadPin = selection.RunID, selection.ThreadID
	}
	clearPins := func() {
		if selection != nil {
			_ = d.Control.ClearRunResumeSelections(ctx, identity.TenantID, identity.PersonID, selection.RunID)
			return
		}
		_ = d.Control.SetPersonSetting(ctx, identity.TenantID, identity.PersonID, resumePinKey, "")
		_ = d.Control.SetPersonSetting(ctx, identity.TenantID, identity.PersonID, resumeRunPinKey, "")
	}
	if runPin = strings.TrimSpace(runPin); runPin != "" {
		run, err := d.Control.GetRun(ctx, identity.TenantID, runPin)
		if err != nil {
			return "Could not inspect current attention: " + err.Error()
		}
		if run == nil || run.PersonID != identity.PersonID {
			clearPins()
			return "No active run to stop. The pinned resume selection no longer exists, so the pin was cleared."
		}
		if selection == nil && req.Platform == "cli" && (req.Channel == "" || run.Channel != req.Channel) {
			return "No active run in this session. Use /status to choose an exact run, then /stop <run_id>."
		}
		if handled, reply, err := d.stopParkedRun(ctx, identity, run.ID); handled {
			if err == nil {
				clearPins()
			}
			return reply
		}
		dismissed, err := timeline.DismissAttentionRun(ctx, identity.TenantID, identity.PersonID, run.TaskID, run.ID)
		if err != nil {
			if refusal, ok := attentionDismissalRefusal(err); ok {
				return "No active run to stop. " + refusal
			}
			return "Could not dismiss attention: " + err.Error()
		}
		clearPins()
		if !dismissed {
			return fmt.Sprintf("No active run to stop. Pinned run %s is not current attention (already dismissed or superseded); the resume pin was cleared.", shortRunID(run.ID))
		}
		return d.reportDismissedAttentionRun(ctx, identity, run.TaskID, run.ID, "user dismissed the pinned resume run")
	}
	if strings.TrimSpace(threadPin) != "" {
		return "No active run to stop. A thread is selected for /resume but no exact run is pinned, so nothing was dismissed; run /resume to see what needs attention."
	}
	attention, err := timeline.Attention(ctx, identity.TenantID, identity.PersonID, 2)
	if err != nil {
		return "Could not inspect current attention: " + err.Error()
	}
	if handled, reply := d.stopSoleParkedRun(ctx, identity, req, attention); handled {
		return reply
	}
	switch len(attention) {
	case 0:
		return "No active run to stop, and nothing currently needs attention."
	case 1:
		item := attention[0]
		dismissed, err := timeline.DismissAttentionRun(ctx, identity.TenantID, identity.PersonID, item.Thread.ID, item.RunID)
		if err != nil {
			if refusal, ok := attentionDismissalRefusal(err); ok {
				return "No active run to stop. " + refusal
			}
			return "Could not dismiss attention: " + err.Error()
		}
		if !dismissed {
			return "No active run to stop, and nothing currently needs attention."
		}
		return d.reportDismissedAttentionRun(ctx, identity, item.Thread.ID, item.RunID, "user dismissed inactive attention")
	default:
		return "No active run. Several items need attention; run /resume to see them."
	}
}

// dismissAttentionByReference resolves ONE attention item — a list ordinal from
// the same snapshot `/resume` owns, or an exact run id — and dismisses it
// without executing anything. Cancelling the active run stays the job of bare
// `/stop`, so naming the running item here routes there instead of pretending a
// live run can be put down without stopping it.
func (d *Server) dismissAttentionByReference(ctx context.Context, identity *control.IdentityContext, channel, ref string) string {
	if d == nil || d.Control == nil || identity == nil {
		return "Could not dismiss attention: the control store is unavailable."
	}
	ref = strings.TrimSpace(ref)
	runID := ""
	if ordinal, convErr := strconv.Atoi(ref); convErr == nil {
		_, resolved, count, found := d.taskLists.resolveRun(identity, channel, ordinal, time.Now())
		if !found {
			return fmt.Sprintf("No list to number %d against; run /resume first.", ordinal)
		}
		if resolved == "" {
			return fmt.Sprintf("No item number %d in the last list; it showed %d (run /resume to refresh).", ordinal, count)
		}
		runID = resolved
	} else if strings.HasPrefix(strings.ToLower(ref), "run_") {
		runID = ref
	} else {
		return "Usage: /stop <n|run_id>  (bare /stop cancels the active run)"
	}

	run, err := d.Control.GetRun(ctx, identity.TenantID, runID)
	if err != nil {
		return "Could not dismiss attention: " + err.Error()
	}
	if run == nil {
		// The list prints SHORT run ids and this command advertises
		// `/stop <n|run_id>`, so the id a person can actually see has to
		// resolve here exactly as it already does for /resume. Expansion uses
		// the person's current Attention and cancellable provider waits.
		if expanded := d.expandAttentionRunRef(ctx, identity, channel, runID); expanded != "" {
			if run, err = d.Control.GetRun(ctx, identity.TenantID, expanded); err != nil {
				return "Could not dismiss attention: " + err.Error()
			}
		}
	}
	if run == nil || run.PersonID != identity.PersonID {
		return "That run is not yours or no longer exists."
	}
	if active := d.coordinator().activeForRun(identity.PersonID, run.ID); active != nil {
		if err := d.requestActiveRunStop(ctx, identity, active); err != nil {
			return "Could not persist stop request: " + err.Error()
		}
		return fmt.Sprintf("Stopping run %s.", shortRunID(run.ID))
	}
	if handled, reply, _ := d.stopParkedRun(ctx, identity, run.ID); handled {
		return reply
	}
	dismissed, err := control.NewWorkTimeline(d.Control).DismissAttentionRun(ctx, identity.TenantID, identity.PersonID, run.TaskID, run.ID)
	if err != nil {
		if refusal, ok := attentionDismissalRefusal(err); ok {
			return refusal
		}
		return "Could not dismiss attention: " + err.Error()
	}
	if !dismissed {
		return fmt.Sprintf("Run %s is not current attention (already dismissed or superseded).", shortRunID(run.ID))
	}
	return d.reportDismissedAttentionRun(ctx, identity, run.TaskID, run.ID, "user dismissed an attention item by reference")
}

// expandAttentionRunRef resolves a shortened run reference against what
// currently needs attention or is parked on a provider. An ambiguous prefix
// resolves to nothing: a dismissal must name one exact Run, never the first of
// several matches.
func (d *Server) expandAttentionRunRef(ctx context.Context, identity *control.IdentityContext, channel, ref string) string {
	items, _, err := d.openAttentionPage(ctx, identity, "", channel, attentionListLimit, 0)
	if err != nil {
		return ""
	}
	matched := ""
	ids, err := d.Control.ParkedProviderRunIDs(ctx, identity.TenantID, identity.PersonID)
	if err != nil {
		return ""
	}
	humanIDs, err := d.Control.ParkedHumanRunIDs(ctx, identity.TenantID, identity.PersonID)
	if err != nil {
		return ""
	}
	ids = append(ids, humanIDs...)
	for _, item := range items {
		ids = append(ids, item.RunID)
	}
	for _, id := range ids {
		if id != ref && shortRunID(id) != ref && !strings.HasPrefix(id, ref) {
			continue
		}
		if matched != "" && matched != id {
			return ""
		}
		matched = id
	}
	return matched
}

// reportDismissedAttentionRun records the exact-run dismissal and names it.
func (d *Server) reportDismissedAttentionRun(ctx context.Context, identity *control.IdentityContext, threadID, runID, reason string) string {
	_, _ = d.Control.AppendEvent(ctx, control.Event{
		TaskID:     threadID,
		RunID:      runID,
		Type:       "attention.dismissed",
		Visibility: "task",
		Payload:    mustJSON(map[string]string{"reason": reason, "run_id": runID}),
	})
	title := shortTaskID(threadID)
	if task, err := d.Control.GetTask(ctx, identity.TenantID, threadID); err == nil && task != nil && strings.TrimSpace(task.Title) != "" {
		title = textutil.Truncate(toOneLine(task.Title), 60)
	}
	return fmt.Sprintf("No live run was executing. Dismissed current attention for exact run %s in %s. Explicit /resume %s can still continue it.",
		shortRunID(runID), title, shortRunID(runID))
}

// statusReply builds the /status card shared by every channel. The active Run
// wins; without one, an explicit resume pin then the highest derived Attention
// item supplies the presentation Thread. Recency never invents a current item.
// When the card is about one exact parked Run (a pinned or Attention Run), its
// handoff and plan come from that Run, never from whichever Run in the Thread
// happens to be newest.
func (d *Server) statusReply(ctx context.Context, identity *control.IdentityContext) (string, error) {
	activeRuns := d.coordinator().activeRunsForPerson(identity.PersonID)
	if len(activeRuns) > 1 {
		var card strings.Builder
		fmt.Fprintf(&card, "%d runs active:\n", len(activeRuns))
		for _, run := range activeRuns {
			title := run.Summary
			if task, err := d.Control.GetTask(ctx, identity.TenantID, run.TaskID); err == nil && task != nil && task.PersonID == identity.PersonID && strings.TrimSpace(task.Title) != "" {
				title = task.Title
			}
			fmt.Fprintf(&card, "- %s  %s  %s\n", shortRunID(run.RunID), truncate(toOneLine(title), 60), humanDuration(time.Since(run.StartedAt)))
		}
		card.WriteString("Use /status <run_id> for details or /stop <run_id> to cancel one run.")
		return card.String(), nil
	}
	var active *activeRun
	if len(activeRuns) == 1 {
		active = activeRuns[0]
	}
	var task *control.Task
	exactRunID := ""
	if active != nil && active.TaskID != "" {
		// Best-effort lookup: a missing/errored row falls back to the pointer.
		task, _ = d.Control.GetTask(ctx, identity.TenantID, active.TaskID)
		exactRunID = active.RunID
	}
	if task == nil {
		var err error
		task, err = d.Control.CurrentTask(ctx, identity.TenantID, identity.PersonID)
		if err != nil {
			return "", err
		}
		if task != nil {
			// Without a process handle, a valid exact /resume pin names the Run
			// being observed, even while its durable child is executing.
			if pinned, err := d.Control.GetPersonSetting(ctx, identity.TenantID, identity.PersonID, resumeRunPinKey); err == nil {
				if run, err := d.Control.GetRun(ctx, identity.TenantID, strings.TrimSpace(pinned)); err == nil && run != nil && run.TaskID == task.ID {
					exactRunID = run.ID
				}
			}
		}
	}
	if task == nil {
		attention, err := control.NewWorkTimeline(d.Control).Attention(ctx, identity.TenantID, identity.PersonID, 1)
		if err != nil {
			return "", err
		}
		if len(attention) > 0 {
			task, err = d.Control.GetTask(ctx, identity.TenantID, attention[0].Thread.ID)
			if err != nil {
				return "", err
			}
			exactRunID = attention[0].RunID
		}
	}
	if task == nil {
		return "No active task.", nil
	}
	if active == nil && exactRunID != "" {
		run, err := d.Control.GetRun(ctx, identity.TenantID, exactRunID)
		if err != nil {
			return "", err
		}
		if run != nil && run.PersonID == identity.PersonID {
			leaf, err := d.waitingRunDisplayLeaf(ctx, identity, run)
			if err != nil {
				return "", err
			}
			if leaf.ID != run.ID {
				return d.statusRunReply(ctx, identity, run.ID)
			}
		}
	}
	if active != nil && task.ID == active.TaskID {
		current := *task
		current.Status = "running"
		current.CurrentSummary = ""
		current.NextSteps = nil
		task = &current
	}
	var handoff *control.Handoff
	var plan []taskPlanStep
	if exactRunID != "" {
		handoff, _ = d.Control.RunHandoff(ctx, identity.TenantID, identity.PersonID, exactRunID)
		plan = d.latestPlanForRun(ctx, identity.TenantID, identity.PersonID, task.ID, exactRunID)
	} else {
		handoff, _ = d.Control.LatestHandoff(ctx, task.ID)
		plan = d.latestPlanForTask(ctx, task.ID)
	}
	card := formatTaskStatus(task, handoff, active, plan)
	if waits, err := d.Control.ListExternalResourceWaits(ctx, identity.TenantID, identity.PersonID, 100); err == nil {
		for _, wait := range waits {
			if wait.RunID == exactRunID {
				card += "\n\n" + formatResourceWaitDetail(wait)
			}
		}
	}

	if active != nil {
		card += "\n\n" + d.activeProgress(ctx, identity, active)
	}
	if recovery := d.latestRecoveryHandoffForTask(ctx, identity, task.ID); recovery != nil && active == nil {
		card += "\n\n" + formatRecoveryHandoff(recovery)
	}
	// A run blocked on an approval looks "stuck" unless the card says the run
	// is waiting for the HUMAN (observed live: 15 minutes of staring at
	// "running" while an ls_r approval sat pending). Surface it with the same
	// conversational summary the push uses.
	if pending, err := d.Control.ListApprovalRequests(ctx, identity.TenantID, identity.PersonID, "pending", 5); err == nil && len(pending) > 0 {
		sortApprovalsForDisplay(pending)
		waitAge := humanDuration(time.Since(pending[0].CreatedAt))
		card += "\n⚠ Waiting for your approval — reply y or n:\n"
		// Pending input is person-scoped: an approval raised by another Thread
		// still blocks this person, so it belongs on the card. Name its Thread
		// whenever it is not the one this card describes, or a foreign item
		// reads as if it came from the work shown above.
		titles := d.taskTitlesFor(ctx, identity.TenantID, pending)
		foreignTitle := func(threadID string) string {
			if strings.TrimSpace(threadID) == "" || threadID == task.ID {
				return ""
			}
			return titles[threadID]
		}
		for i, approval := range pending {
			if len(pending) == 1 {
				card += approvalSummaryLine(approval, foreignTitle(approval.TaskID)) + "\n"
				break
			}
			card += fmt.Sprintf("%d. %s\n", i+1, approvalSummaryLine(approval, titles[approval.TaskID]))
		}
		card = strings.Replace(card, "Waiting for your approval", fmt.Sprintf("Waiting for your approval (%s elapsed)", waitAge), 1)
	}
	// A run blocked on a clarify looks just as "stuck" as one blocked on an
	// approval: surface the pending question(s) so the person knows their reply
	// is what unblocks the run. ListClarifyRequests is already oldest-first, the
	// order tryHandleClarifyAnswer answers in.
	if clarifies, err := d.Control.ListClarifyRequests(ctx, identity.TenantID, identity.PersonID, "pending", 5); err == nil && len(clarifies) > 0 {
		waitAge := humanDuration(time.Since(clarifies[0].CreatedAt))
		card += "\n⚠ Waiting for your answer — just reply with it:\n"
		// Same rule as the approvals above: a question from another Thread is
		// still the person's to answer, but it must say which work it belongs to.
		clarifyLine := func(clarify control.ClarifyRequest) string {
			line := clarifySummaryLine(clarify)
			if strings.TrimSpace(clarify.TaskID) == "" || clarify.TaskID == task.ID {
				return line
			}
			if other, err := d.Control.GetTask(ctx, identity.TenantID, clarify.TaskID); err == nil && other != nil && strings.TrimSpace(other.Title) != "" {
				line += fmt.Sprintf(" (task: %s)", truncate(toOneLine(other.Title), 30))
			}
			return line
		}
		for i, clarify := range clarifies {
			if len(clarifies) == 1 {
				card += clarifyLine(clarify) + "\n"
				break
			}
			card += fmt.Sprintf("%d. %s\n", i+1, clarifyLine(clarify))
		}
		card = strings.Replace(card, "Waiting for your answer", fmt.Sprintf("Waiting for your answer (%s elapsed)", waitAge), 1)
	}
	return card, nil
}

func (d *Server) statusRunReply(ctx context.Context, identity *control.IdentityContext, ref string) (string, error) {
	var selected *activeRun
	for _, active := range d.coordinator().activeRunsForPerson(identity.PersonID) {
		if active.RunID != ref && shortRunID(active.RunID) != ref {
			continue
		}
		if selected != nil {
			return "Run ID is ambiguous; use the full ID.", nil
		}
		selected = active
	}
	if selected == nil || selected.RunID == "" {
		// A stable Run ID remains useful after execution parks or finishes.
		// Return a bounded Run-owned status card rather than whichever newer
		// Run now happens to be current on the same Thread.
		run, err := d.Control.GetRun(ctx, identity.TenantID, ref)
		if err != nil {
			return "", err
		}
		if run == nil && len(ref) >= len("run_")+8 && strings.HasPrefix(ref, "run_") {
			recent, err := d.Control.ListRecentRunsForPerson(ctx, identity.TenantID, identity.PersonID, 100)
			if err != nil {
				return "", err
			}
			matched := ""
			for _, item := range recent {
				if !strings.HasPrefix(item.RunID, ref) {
					continue
				}
				if matched != "" {
					return "Run ID is ambiguous; use the full ID.", nil
				}
				matched = item.RunID
			}
			if matched != "" {
				run, err = d.Control.GetRun(ctx, identity.TenantID, matched)
				if err != nil {
					return "", err
				}
			}
		}
		if run == nil || run.PersonID != identity.PersonID || run.ExecutionClass == "coordination" {
			return "That run is not active or not yours.", nil
		}
		leaf, err := d.waitingRunDisplayLeaf(ctx, identity, run)
		if err != nil {
			return "", err
		}
		if leaf.ID != run.ID {
			card, err := d.statusRunReply(ctx, identity, leaf.ID)
			return fmt.Sprintf("Run %s continued as %s.\n", shortRunID(run.ID), shortRunID(leaf.ID)) + card, err
		}
		candidate, ok := d.continuityCandidateForRun(ctx, identity, *run, nil, 0, nil)
		if !ok {
			return "That run is not active or not yours.", nil
		}
		return continuityProgressContent(candidate), nil
	}
	task, err := d.Control.GetTask(ctx, identity.TenantID, selected.TaskID)
	if err != nil {
		return "", err
	}
	if task == nil || task.PersonID != identity.PersonID {
		return "That run is not active or not yours.", nil
	}
	current := *task
	current.Status = "running"
	current.CurrentSummary = ""
	current.NextSteps = nil
	handoff, _ := d.Control.RunHandoff(ctx, identity.TenantID, identity.PersonID, selected.RunID)
	plan := d.latestPlanForRun(ctx, identity.TenantID, identity.PersonID, task.ID, selected.RunID)
	return formatTaskStatus(&current, handoff, selected, plan) + "\n\n" + d.activeProgress(ctx, identity, selected), nil
}
