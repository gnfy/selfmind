package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"selfmind/internal/gateway/api"
	"selfmind/internal/gateway/command"
	"selfmind/internal/kernel"
	"selfmind/internal/kernel/llm"
	"selfmind/internal/modelchange"
	"selfmind/internal/platform/textutil"
	"selfmind/internal/tools"
	"selfmind/internal/ui/components"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
)

func (m *uiModel) updateInner(msg tea.Msg) (tea.Model, tea.Cmd) {
	if events := m.clarifyBridge.Events(); events != nil {
		select {
		case req := <-events:
			m.armClarifyPrompt(req, false)
			return m, nil
		default:
		}
	}

	// In-session update announcement: consumed only when idle (update_notice.go).
	m.maybeAnnounceUpdate()

	var spinnerCmd tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		resized := m.width > 0 && m.height > 0 && (m.width != msg.Width || m.height != msg.Height)
		m.width, m.height = msg.Width, msg.Height
		m.common.Width, m.common.Height = msg.Width, msg.Height
		if m.editor != nil {
			m.editor.SetLayout(msg.Width, msg.Height)
		}
		if m.pager != nil {
			m.pager.Resize(msg.Width, msg.Height)
		}
		if m.modelManager != nil {
			m.modelManager.Resize(msg.Width, msg.Height)
		}
		// Hybrid: commit the startup card to scrollback once, now that the width
		// is known, so it persists at the top of history (like Codex) instead of
		// vanishing when the first message scrolls the active region.
		if !m.modelSetup && !m.startupCommitted && msg.Width > 0 {
			m.startupCommitted = true
			if card := strings.TrimRight(strings.Join(m.renderStartupCard(msg.Width), "\n"), "\n"); card != "" {
				m.pendingPrintln = append(m.pendingPrintln, card)
			}
		}
		// Attach digest waits for the first sized frame so it lands after the
		// startup card and renders at a real width in both renderers.
		cmd := m.maybeShowStartupDigest(msg.Width)
		if resized {
			// In inline mode the terminal may reflow the previous active region
			// before Bubble Tea learns the new width. Its cached logical line
			// count then no longer matches the physical rows, which leaves stale
			// composer/status fragments on the screen. Clear only the visible
			// screen and let the next frame repaint the bounded active region;
			// committed history remains in native scrollback.
			if cmd != nil {
				return m, tea.Sequence(tea.ClearScreen, cmd)
			}
			return m, tea.ClearScreen
		}
		return m, cmd

	case spinner.TickMsg:
		// animatingTurn is the ONE predicate: the progress row is visible exactly
		// when the animation runs. Two conditions meant a row could be shown by
		// one and starved by the other, freezing at whatever second the chain
		// died — "Working (37s)" over a finished run, reported live. The chain
		// spans the whole turn rather than the model wait alone, because a frame
		// that stops moving during a long tool reads as a hang.
		if !m.animatingTurn() {
			m.spinnerRunning = false
			return m, nil
		}
		m.spinner, spinnerCmd = m.spinner.Update(msg)
		return m, spinnerCmd

	case MsgWorkingTick:
		if !m.animatingTurn() {
			m.spinnerRunning = false
			return m, nil
		}
		// The 1 Hz tick advances the elapsed counter and revives the animation if
		// its chain ever died. Reviving here keeps a single owner: whatever killed
		// it, the next second restores it, and spinnerRunning prevents a second.
		if !m.spinnerRunning {
			m.spinnerRunning = true
			return m, tea.Batch(workingTick(), m.spinner.Tick)
		}
		return m, workingTick()

	case MsgBackgroundTick:
		if msg.RunID != m.backgroundRunID || !m.backgroundDaemonRunActive() {
			return m, nil
		}
		return m, backgroundTick(msg.RunID)

	case MsgTerminalGone:
		// The controlling terminal is gone. Quit rather than run on against it:
		// the read loop already ended silently, so only timers are left and the
		// session would otherwise live until the machine restarts.
		m.quitting = true
		return m, tea.Quit

	case MsgTerminalLivenessTick:
		return m, terminalLivenessTick()

	case MsgCursorBlinkTick:
		// Once the person has been away long enough that nobody is watching the
		// caret, hold it steady and check back rarely instead of twice a
		// second. Re-arming on one path keeps this self-healing: the next
		// keystroke updates the input clock and the following tick returns to
		// the normal rate on its own.
		if time.Since(m.lastInputActivityAt) > cursorBlinkIdleAfter {
			if !m.cursorVisible {
				m.cursorVisible = true
				if m.editor != nil {
					m.editor.SetCursorVisible(true)
				}
			}
			return m, idleCursorBlinkTick()
		}
		m.cursorVisible = !m.cursorVisible
		if m.editor != nil {
			m.editor.SetCursorVisible(m.cursorVisible)
		}
		return m, cursorBlinkTick()

	case MsgAgentActivity:
		if !m.acceptEvent(msg.Event) || m.backgroundRunEvent(msg.Event) || !m.currentRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		if animatedModelPhase(msg.Phase) && !m.passiveDaemonEvent(msg.Event) {
			return m, m.startModelWait(msg.Content)
		}
		m.stopModelWait()
		m.activityText = ""
		return m, spinnerCmd

	case MsgBackgroundNotice:
		if !m.acceptEvent(msg.Event) {
			return m, nil
		}
		if content := strings.TrimSpace(textutil.CleanUTF8(msg.Content)); content != "" {
			kind := noticeWarning
			if msg.Success {
				kind = noticeSuccess
			} else {
				// A routine success is not worth a bell; a failure is exactly
				// what the person needs to hear about while looking elsewhere.
				m.signalAttention(attentionBackgroundFailed, "")
			}
			m.addNotice(kind, content)
		}
		return m, nil

	case MsgModelValidationDone:
		m.finishModelOperation()
		if m.modelManager == nil {
			return m, nil
		}
		if msg.Route == components.SetupValidationRoute {
			m.finishSetupValidation(msg)
			return m, nil
		}
		if msg.Err != nil {
			m.modelManager.SetRouteValidation(msg.Route, false, msg.Err.Error(), "")
			return m, nil
		}
		ok := len(msg.Response.Probes) > 0
		var failures []string
		for _, probe := range msg.Response.Probes {
			if probe.OK {
				continue
			}
			ok = false
			failure := strings.TrimSpace(probe.Error)
			if failure == "" {
				failure = "probe failed"
			}
			failures = append(failures, string(probe.Route)+": "+failure)
		}
		message := strings.Join(failures, "; ")
		if !ok && message == "" {
			message = "validation returned no evidence"
		}
		m.modelManager.SetRouteValidation(msg.Route, ok, message, msg.Response.CredentialStage)
		return m, nil

	case MsgModelRememberedForgotten:
		m.finishModelOperation()
		if msg.Err != nil {
			m.addErrorMessage("Could not forget remembered model: " + msg.Err.Error())
			return m, nil
		}
		forgetModelManagerRoute(m.modelManagerRoutes, msg.Provider, msg.Model)
		if m.modelManager != nil {
			m.modelManager.ForgetRememberedModel(msg.Provider, msg.Model)
		}
		m.setStatusNotice(noticeSuccess, "Forgot remembered model "+msg.Provider+"/"+msg.Model+".")
		return m, nil

	case MsgModelChangeDone:
		if msg.Err != nil {
			m.finishModelOperation()
			m.addErrorMessage("Model change failed: " + msg.Err.Error())
			return m, nil
		}
		if msg.Response.Change == nil {
			m.finishModelOperation()
			m.addErrorMessage("Model change failed: the daemon returned no transaction receipt.")
			return m, nil
		}
		m.modelManager = nil
		change := msg.Response.Change
		applyModelManagerChange(m.modelManagerRoutes, *change)
		m.modelManagerStatus.ConfiguredPrimary = selectionDisplay(change.Candidate.Primary)
		m.modelManagerStatus.ConfiguredBackground = selectionDisplay(change.Candidate.Auxiliary)
		m.modelManagerStatus.PrimaryProvider = change.Candidate.Primary.Provider
		m.modelManagerStatus.PrimaryModel = change.Candidate.Primary.Model
		m.modelManagerStatus.PrimaryReasoning = change.Candidate.Primary.Reasoning
		m.modelManagerStatus.PrimaryReasoningLabel = reasoningStatusLabel(change.Candidate.Primary, modelchange.RouteTuning{})
		m.modelManagerStatus.PrimaryServiceTier = change.Candidate.Primary.ServiceTier
		m.modelManagerStatus.BackgroundProvider = change.Candidate.Auxiliary.Provider
		m.modelManagerStatus.BackgroundModel = change.Candidate.Auxiliary.Model
		m.modelManagerStatus.BackgroundReasoning = change.Candidate.Auxiliary.Reasoning
		m.modelManagerStatus.BackgroundReasoningLabel = reasoningStatusLabel(change.Candidate.Auxiliary, modelchange.RouteTuning{})
		m.modelManagerStatus.BackgroundServiceTier = change.Candidate.Auxiliary.ServiceTier
		m.modelManagerStatus.RoleOverrides = make(map[string]components.ModelManagerSubmission)
		for _, route := range modelchange.ManagedRoleRoutes() {
			selection := modelchange.SelectionForRoute(change.Candidate, route)
			if strings.TrimSpace(selection.Provider) == "" && strings.TrimSpace(selection.Model) == "" {
				continue
			}
			m.modelManagerStatus.RoleOverrides[string(route)] = components.ModelManagerSubmission{
				Route: string(route), Provider: selection.Provider, Model: selection.Model,
				Reasoning: selection.Reasoning, ServiceTier: selection.ServiceTier,
			}
		}
		m.modelManagerStatus.Pending = fmt.Sprintf("%s (%s)", change.ID, change.Status)
		m.modelChangeID = change.ID
		m.modelChangePhase = change.Status
		m.modelChangePhaseAt = change.PhaseStartedAt
		for _, notice := range msg.Response.Notices {
			m.addMessage("notice", "Model change notice: "+notice)
		}
		if msg.Response.RestartScheduled {
			m.addMessage("notice", fmt.Sprintf("Model change %s validated and saved. Running remains %s until the safe restart is healthy.", change.ID, m.displayModelName()))
			m.modelApplying = true
			progress := m.startModelOperation("Waiting for the configured daemon to become healthy")
			return m, tea.Batch(progress, m.observeModelChange(false, 100*time.Millisecond))
		} else {
			m.finishModelOperation()
			m.addMessage("notice", fmt.Sprintf("Model change %s validated and saved. Run `selfmind gateway restart --drain` to apply it.", change.ID))
			if m.modelSetup {
				m.modelSetupError = fmt.Errorf("model change is saved but could not schedule a restart; run `selfmind gateway restart --drain`, then resume setup")
				return m, m.quitNow()
			}
		}
		if m.modelManagerOnly {
			return m, m.quitNow()
		}
		return m, nil

	case MsgModelChangeObserved:
		if msg.Err != nil {
			if msg.OpenManager {
				m.addErrorMessage("Could not inspect model change state: " + msg.Err.Error())
				return m, nil
			}
			// A planned restart may briefly make HTTP unavailable, but the local
			// observer normally still has the durable transaction file. A transient
			// observation failure is retried without leaking connection errors.
			return m, m.observeModelChange(false, 250*time.Millisecond)
		}
		observedID := m.modelChangeID
		status := msg.Observation.Status
		m.applyModelStatus(status)
		if observedID != "" && status.Pending == nil {
			if cmd, handled := m.completeManagedModelChange(observedID, msg.Observation); handled {
				return m, cmd
			}
		}
		if status.Pending != nil {
			m.modelGatewayOffline = !msg.Observation.GatewayReachable &&
				(status.Pending.Status == modelchange.StatusDraining || status.Pending.Status == modelchange.StatusRestarting || status.Pending.Status == modelchange.StatusStarting)
			if !m.modelChangeSlowWarned && !status.Pending.CreatedAt.IsZero() && time.Since(status.Pending.CreatedAt) >= 30*time.Second {
				m.modelChangeSlowWarned = true
				m.addMessage("notice", fmt.Sprintf("Model change %s is taking longer than 30 seconds. SelfMind is still waiting for a safe run boundary or gateway health.", status.Pending.ID))
			}
			if status.Pending.Status == modelchange.StatusRecoveryRequired {
				m.finishModelOperation()
				m.addErrorMessage(fmt.Sprintf("Model change %s requires recovery: %s", status.Pending.ID, status.Pending.Failure))
				m.reopenModelManager()
				if m.modelSetup {
					m.modelManager.SetSetupMode()
				}
			} else {
				if msg.OpenManager {
					m.modelManager = components.NewModelManagerWithTheme(m.modelManagerStatus, m.modelManagerRoutes, m.width, m.height, m.common.Theme)
				}
				return m, m.observeModelChange(false, 250*time.Millisecond)
			}
		} else if observedID != "" {
			for i := len(status.History) - 1; i >= 0; i-- {
				change := status.History[i]
				if change.ID != observedID {
					continue
				}
				switch change.Status {
				case modelchange.StatusApplied:
					m.addMessage("notice", fmt.Sprintf("Model change %s applied. Running is now %s.", change.ID, m.displayModelName()))
				case modelchange.StatusRolledBack:
					m.addErrorMessage(fmt.Sprintf("Model change %s was rolled back: %s", change.ID, change.Failure))
				case modelchange.StatusConflict, modelchange.StatusFailed, modelchange.StatusCancelled, modelchange.StatusSuperseded:
					m.addErrorMessage(fmt.Sprintf("Model change %s ended as %s: %s", change.ID, change.Status, change.Failure))
				}
				break
			}
		}
		if msg.OpenManager {
			m.modelManager = components.NewModelManagerWithTheme(m.modelManagerStatus, m.modelManagerRoutes, m.width, m.height, m.common.Theme)
		}
		return m, nil

	case MsgModelRecoveryDone:
		if msg.Err != nil {
			m.finishModelOperation()
			m.addErrorMessage("Model recovery failed: " + msg.Err.Error())
			m.reopenModelManager()
			if m.modelSetup {
				m.modelManager.SetSetupMode()
			}
			return m, nil
		}
		m.addMessage("notice", "Model recovery action accepted: "+msg.Action+".")
		m.modelApplying = true
		progress := m.startModelOperation("Waiting for model recovery to reach a healthy state")
		return m, tea.Batch(progress, m.observeModelChange(false, 100*time.Millisecond))

	case MsgModelManagerOpen:
		m.finishModelOperation()
		if msg.Err != nil {
			m.addErrorMessage("Could not load model routes: " + msg.Err.Error())
			if m.modelSetup {
				m.modelSetupError = msg.Err
				return m, m.quitNow()
			}
			return m, nil
		}
		if msg.Response.Status == nil {
			m.addErrorMessage("Could not load model routes: the daemon returned no status.")
			if m.modelSetup {
				m.modelSetupError = fmt.Errorf("the daemon returned no model status")
				return m, m.quitNow()
			}
			return m, nil
		}
		if msg.Response.ProtocolVersion < api.ModelControlProtocolVersion {
			m.addErrorMessage("The running SelfMind service is too old for Provider connections. Run `selfmind gateway restart --drain`, then reopen Model Manager.")
			if m.modelSetup {
				m.modelSetupError = fmt.Errorf("the running daemon needs an update; run `selfmind gateway restart --drain`, then resume setup")
				return m, m.quitNow()
			}
			return m, nil
		}
		m.applyModelStatus(*msg.Response.Status)
		m.modelManager = components.NewModelManagerWithTheme(m.modelManagerStatus, m.modelManagerRoutes, m.width, m.height, m.common.Theme)
		if m.modelSetup {
			m.modelManager.SetSetupMode()
		}
		return m, nil

	case tea.FocusMsg:
		m.terminalFocused = true
		return m, nil

	case tea.BlurMsg:
		m.terminalFocused = false
		return m, nil

	case tea.KeyMsg:
		// Same signal, different purpose: the approval panel must not arm while
		// the person is mid-keystroke (approvalTypingIdleDelay).
		m.noteInputActivity(time.Now())
		if m.approvalPrompt != nil {
			return m.handleKey(msg)
		}
		if m.modelApplying {
			if msg.String() == "ctrl+c" {
				return m, m.quitNow()
			}
			return m, nil
		}
		if m.modelSetup && m.modelManager == nil {
			if msg.String() == "ctrl+c" {
				return m, m.quitNow()
			}
			return m, nil
		}
		if m.modelManager != nil {
			// An apply is a multi-second daemon round trip. Swallow keys until
			// it resolves: the wizard's own answer is already given, and a
			// second Enter would post a duplicate apply the daemon rejects as a
			// pending conflict.
			action := m.modelManager.Update(msg)
			if action.RecoveryAction != "" {
				m.modelManager = nil
				m.modelApplying = true
				m.thinkingStart = time.Time{}
				progress := m.startModelOperation("Applying model recovery")
				return m, tea.Batch(progress, m.recoverModelChange(action.RecoveryAction))
			}
			if action.ForgetModel != nil {
				m.modelApplying = true
				m.modelChangePhase = ""
				m.modelChangePhaseAt = time.Time{}
				m.thinkingStart = time.Time{}
				progress := m.startModelOperation("Forgetting remembered model")
				return m, tea.Batch(progress, m.forgetRememberedModel(action.ForgetModel.Provider, action.ForgetModel.Model))
			}
			if action.ValidationRoute != "" {
				if len(action.Draft) == 0 {
					m.modelManager.SetRouteValidation(action.ValidationRoute, true, "", "")
					return m, nil
				}
				m.modelApplying = true
				m.modelChangePhase = ""
				m.modelChangePhaseAt = time.Time{}
				m.thinkingStart = time.Time{}
				progress := m.startModelOperation("Validating model selection")
				return m, tea.Batch(progress, m.validateModelManager(action.ValidationRoute, action.Draft, action.ProviderDraft, m.modelManager.CredentialStage()))
			}
			if action.Closed && (len(action.Draft) > 0 || len(action.ProviderDraft) > 0) {
				m.modelApplying = true
				m.modelChangePhase = ""
				m.modelChangePhaseAt = time.Time{}
				m.thinkingStart = time.Time{}
				progress := m.startModelOperation("Applying model changes")
				return m, tea.Batch(progress, m.submitModelManager(action.Draft, action.ProviderDraft, m.modelManager.CredentialStage()))
			}
			if action.Closed {
				m.modelManager = nil
				if m.modelManagerOnly {
					return m, m.quitNow()
				}
			}
			return m, nil
		}
		if m.pager != nil {
			if handled, cmd := m.runViewKey(msg); handled {
				return m, cmd
			}
			closed, cmd := m.pager.Update(msg)
			if closed {
				m.pager = nil
			}
			return m, cmd
		}
		return m.handleKey(msg)

	case MsgStream:
		if !m.acceptEvent(msg.Event) || m.backgroundRunEvent(msg.Event) || !m.currentRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		msg.Content = textutil.CleanUTF8(msg.Content)
		m.stopModelWait()
		m.thinking = false
		m.activityText = ""
		m.applyProcessEffects(m.processState().Update(processEvent{
			kind: processStreamDelta, content: msg.Content, phase: msg.Phase,
		}))
		return m, spinnerCmd

	case MsgSkillCompletionLoaded:
		// A refresh failure leaves the previous inventory in place: completion is
		// an affordance, and losing it silently is better than replacing it with
		// an empty popup or an error the person did not ask for.
		if msg.Err == nil {
			m.skillCompletion = msg.Candidates
		}
		return m, nil
	case MsgSkillInvocationResolved:
		return m, m.finishSkillInvocationResolution(msg)

	case MsgDaemonStopResult:
		if msg.Err != nil {
			m.addNotice(noticeError, msg.Err.Error())
		} else if reply := strings.TrimSpace(textutil.CleanUTF8(msg.Reply)); reply != "" {
			m.addNotice(noticeInfo, reply)
		}
		return m, nil

	case MsgAgentDone:
		// An HTTP acknowledgement is not execution completion. Control replies
		// and late parent replies own no part of another live Run's projection.
		if m.replyOutsideLiveRun(msg) {
			m.localRequestActive, m.localRequestInput = false, ""
			m.steerCh, m.cancelFn = nil, nil
			if msg.Err != nil {
				m.addErrorMessage(fmt.Sprintf("Error: %v", msg.Err))
			} else if response := strings.TrimSpace(textutil.CleanUTF8(msg.Response)); response != "" {
				m.addMessage("assistant", response)
			}
			return m, spinnerCmd
		}
		if !m.daemonRunActive || msg.Turn == nil || strings.TrimSpace(msg.Turn.RunID) == "" || strings.TrimSpace(msg.Turn.RunID) == m.daemonRunID {
			m.stopModelWait()
		}
		m.exitPromptActive = false
		if msg.Turn != nil {
			m.rememberQueuedRun(msg.Turn.QueueID)
		}
		if queuedTurn(msg.Turn) {
			msg.Response = textutil.CleanUTF8(msg.Response)
			m.localRequestActive = false
			m.localRequestInput = ""
			m.thinking = false
			m.activityText = ""
			m.steerCh = nil
			m.cancelFn = nil
			if msg.Turn == nil || strings.TrimSpace(msg.Turn.QueueID) == "" {
				input := strings.TrimSpace(msg.Input)
				if input != "" {
					m.queuedInputs = append(m.queuedInputs, input)
					m.queuedCount++
				}
			}
			m.finalizeLiveStream(msg.Response, llm.AssistantPhaseFinalAnswer)
			if m.daemonRunActive {
				m.runStatus = "working"
			} else {
				m.runStatus = "queued"
			}
			return m, spinnerCmd
		}
		if acceptedTurn(msg.Turn) {
			// The daemon steered this message into the live run. The local
			// request is over, but the run is not: keep its tool cells, plan,
			// and status; its own events continue to drive the animation.
			m.thinking = false
			m.activityText = ""
			m.localRequestActive = false
			m.localRequestInput = ""
			m.steerCh = nil
			m.cancelFn = nil
			if m.daemonRunActive {
				m.runStatus = "working"
			}
			if runID := strings.TrimSpace(msg.Turn.RunID); runID != "" && runID != m.daemonRunID {
				// The run is another session's: this message now belongs to that
				// task, and nothing more of it will appear here. Say so where it
				// stays readable.
				title := m.otherRunTitle
				if runID != m.otherRunID || title == "" {
					title = msg.Turn.Message
				}
				m.addNotice(noticeGuidance, otherSessionReceipt(title))
				return m, spinnerCmd
			}
			noticeID := m.setStatusNotice(noticeGuidance, "Sent to the running task as guidance.")
			return m, tea.Batch(spinnerCmd, clearStatusNoticeAfter(noticeID, 3*time.Second))
		}
		newerDaemonRun := m.daemonRunID != "" && m.daemonRunID != msg.PreviousRunID && msg.Turn != nil &&
			strings.TrimSpace(msg.Turn.RunID) != "" &&
			strings.TrimSpace(msg.Turn.RunID) != m.daemonRunID
		if newerDaemonRun {
			// A continuation can start before its parent's HTTP response arrives.
			// That response owns no part of the child's live plan or stream.
			m.localRequestActive = false
			m.localRequestInput = ""
			m.steerCh, m.cancelFn = nil, nil
			if response := strings.TrimSpace(textutil.CleanUTF8(msg.Response)); response != "" {
				m.appendAssistantResponse(response)
			}
			if m.daemonRunActive {
				m.runStatus = "working"
			}
			return m, spinnerCmd
		}
		if msg.Turn != nil && strings.TrimSpace(msg.Turn.RunID) != "" {
			// The HTTP outcome is authoritative even if run.started was missed.
			m.daemonRunID = strings.TrimSpace(msg.Turn.RunID)
		}
		// Live waiters die with the run, but a parked approval deliberately stays
		// answerable and starts a continuation. Preserve those panels.
		if !newerDaemonRun {
			m.settleApprovalFlowAtRunEnd()
		}
		msg.Response = textutil.CleanUTF8(msg.Response)
		m.thinking = false
		m.activityText = ""
		if !newerDaemonRun {
			m.clearActivePlan()
			m.toolExecuting = ""
			m.finalizeOpenToolMessages("Completion was not observed before the run ended.")
		}
		m.steerCh = nil // run finished; stop accepting mid-turn guidance for it
		m.cancelFn = nil
		m.localRequestActive = false
		m.localRequestInput = ""
		if !newerDaemonRun {
			m.daemonRunActive = false
			m.daemonRunAwaitingDone = false
			m.daemonRunOwned = false
			if !(msg.Err == nil && (msg.Turn == nil || replyOutcomeStatus(msg.Turn) == "waiting_user") && m.clarifyGateway && m.clarifyMode) {
				m.clarifyMode = false
				m.clarifyGateway = false
				m.clarifyChoices = nil
				m.clarifyReq = tools.ClarifyRequest{}
			}
		}
		// The mid-turn guidance notice is stale once the run ends — clear it.
		if strings.HasPrefix(m.statusMsg, "Sent to the running task") || strings.Contains(m.statusMsg, "Guidance queue") {
			m.clearStatusNotice()
		}
		turnTokens := msg.Usage.InputTokens + msg.Usage.OutputTokens
		if turnTokens > 0 {
			m.runTokens = turnTokens
			m.totalTokens += turnTokens
		}
		if msg.Err != nil {
			m.runStatus = "error"
			m.finalizeLiveStream(msg.Response, llm.AssistantPhaseFinalAnswer)
			m.addErrorMessage(fmt.Sprintf("Error: %v", msg.Err))
		} else if m.finalizeLiveStream(msg.Response, llm.AssistantPhaseFinalAnswer) {
			if m.clarifyGateway && m.clarifyMode {
				m.runStatus = "waiting_user"
			} else {
				m.runStatus = replyOutcomeStatus(msg.Turn)
			}
			if strings.TrimSpace(msg.Input) != "" && !strings.HasPrefix(strings.TrimSpace(msg.Input), "/") {
				m.completeFirstOnboardingTask()
			}
		} else {
			m.runStatus = "error"
			m.addErrorMessage("Error: model returned an empty response without any error details. Check the provider credentials and endpoint, then retry.")
		}
		if newerDaemonRun {
			m.runStatus = "working"
		} else if m.queuedCount > 0 {
			m.runStatus = "queued"
		}
		return m, spinnerCmd

	case MsgDaemonRunStarted:
		if !m.acceptEvent(msg.Event) {
			return m, spinnerCmd
		}
		follow := m.followWatchedContinuation(msg)
		if m.otherSession(msg.Event.Channel) {
			// Another session's run: say that work runs there, and leave this
			// terminal's run state, plan and tool cells as they are.
			m.otherSessionRunStarted(msg)
			return m, tea.Batch(spinnerCmd, follow)
		}
		localMatch := m.localRequestActive && sameQueuedInput(m.localRequestInput, msg.Input)
		queuedMatch := m.consumeQueuedRun(msg.QueueID)
		if !localMatch {
			if !queuedMatch && strings.TrimSpace(msg.QueueID) == "" {
				queuedMatch = m.consumeQueuedInput(msg.Input)
			}
		}
		if m.watchingRun && m.watchedRunID != msg.RunID && (localMatch || queuedMatch || msg.Presentation == "foreground") {
			m.detachWatchedRunForNewTurn()
		}
		m.daemonRunActive = true
		m.daemonRunID = msg.RunID
		m.daemonRunQueueID = strings.TrimSpace(msg.QueueID)
		m.daemonRunStarted = msg.Started
		if m.daemonRunStarted.IsZero() {
			m.daemonRunStarted = time.Now()
		}
		m.daemonRunAwaitingDone = localMatch
		// A queued message the person typed here is their own work once it
		// drains; only its final answer arrives differently (run.finished
		// instead of a synchronous reply). Treating it as passive left the
		// spinner dark for every queued turn.
		m.daemonRunOwned = localMatch || queuedMatch || msg.Presentation == "foreground"
		m.runStatus = "working"
		m.runTokens = 0
		m.lastRequestTokens = 0
		m.clearActivePlan()
		if m.daemonRunOwned {
			m.clarifyMode = false
			m.clarifyGateway = false
			m.clarifyChoices = nil
			m.clarifyReq = tools.ClarifyRequest{}
		}
		if !localMatch {
			m.stopModelWait()
			m.thinking = false
			m.activityText = ""
			m.toolExecuting = ""
			if m.daemonRunOwned {
				m.flushStaleLiveStream()
			}
			m.finalizeOpenToolMessages("Completion was not observed before the next run started.")
		}
		watchID := strings.TrimSpace(msg.WatchID)
		// The daemon started this run on the person's behalf, so it reports its
		// result and not its process (markBackgroundRun). That includes a
		// watcher finalization: "the daemon is busy finalizing this watcher" is
		// live state the status bar already renders ("background watcher
		// finalizing"), so it must not also become a permanent transcript line.
		// One watcher lifecycle leaves exactly one notice — the terminal one.
		if msg.Presentation != "foreground" && (watchID != "" || strings.TrimSpace(msg.Origin) != "") {
			m.markBackgroundRun(msg.RunID, watchID, msg.Origin)
		}
		if watchID == "" && queuedMatch && strings.TrimSpace(msg.Origin) == "" {
			title := strings.TrimSpace(msg.Input)
			if title == "" {
				title = "queued task"
			}
			m.addMessage("notice", "Queued task started: "+title)
		}
		if m.backgroundDaemonRunActive() {
			if !m.backgroundTickRunning {
				m.backgroundTickRunning = true
				return m, backgroundTick(msg.RunID)
			}
			return m, spinnerCmd
		}
		return m, workingTick()

	case MsgDaemonRunFinished:
		if !m.acceptEvent(msg.Event) {
			return m, spinnerCmd
		}
		if m.otherSession(msg.Event.Channel) {
			return m, tea.Batch(spinnerCmd, m.otherSessionRunFinished(msg))
		}
		backgroundWatchID, backgroundOrigin, backgroundRun := m.finishedBackgroundRun(msg.RunID)
		if backgroundRun {
			m.finishWatcherNotice(backgroundWatchID, msg.Event.Cursor)
			m.addMessage("notice", backgroundResultNotice(backgroundWatchID, backgroundOrigin, msg.Status, msg.Summary))
			// The person delegated this so they could look away; its outcome is
			// the moment to look back.
			m.signalAttention(attentionBackgroundDone, backgroundWatchID)
		}
		if !m.daemonRunActive {
			return m, spinnerCmd
		}
		if m.daemonRunID != "" && msg.RunID != "" && msg.RunID != m.daemonRunID {
			return m, spinnerCmd
		}
		awaitingSynchronousDone := m.daemonRunAwaitingDone
		m.daemonRunOwned = false
		m.daemonRunActive = false
		m.backgroundTickRunning = false
		// Retain the latest bound Run identity after it stops. A delayed parent
		// HTTP reply must not overwrite this child's waiting or final outcome.
		m.daemonRunQueueID = ""
		m.daemonRunStarted = time.Time{}
		m.daemonRunAwaitingDone = false
		if awaitingSynchronousDone {
			return m, spinnerCmd
		}
		if backgroundRun {
			// Nothing of this run entered the transcript, the live stream, or
			// the tool cells, so none of the foreground cleanup below applies —
			// running it would discard state that belongs to this terminal.
			// The recorded outcome is the whole visible result.
			if m.queuedCount > 0 {
				m.runStatus = "queued"
			} else {
				m.runStatus = uiStatusForDaemonOutcome(msg.Status)
			}
			return m, spinnerCmd
		}
		m.stopModelWait()
		m.thinking = false
		m.activityText = ""
		m.toolExecuting = ""
		m.clearActivePlan()
		m.finalizeOpenToolMessages("Completion was not observed before the run ended.")
		if uiStatusForDaemonOutcome(msg.Status) != "waiting_user" {
			m.clarifyMode = false
			m.clarifyGateway = false
			m.clarifyChoices = nil
			m.clarifyReq = tools.ClarifyRequest{}
		}
		if strings.TrimSpace(msg.FinalAnswer) != "" {
			m.finalizeLiveStream(msg.FinalAnswer, llm.AssistantPhaseFinalAnswer)
		} else if m.processState().HasStreamContent() {
			m.finalizeLiveStream("", llm.AssistantPhaseFinalAnswer)
		} else {
			m.finalizeLiveStream(msg.Summary, llm.AssistantPhaseFinalAnswer)
		}
		if m.queuedCount > 0 {
			m.runStatus = "queued"
		} else {
			m.runStatus = uiStatusForDaemonOutcome(msg.Status)
		}
		return m, spinnerCmd

	case MsgRunViewLoaded:
		return m, m.showRunView(msg)

	case MsgAttachedRunDone:
		// The watched (re-attached) daemon run ended. Unlike MsgAgentDone there
		// is no synchronous answer to finalize — the conversation reply follows
		// the run's ORIGIN endpoint (docs/identity-continuity.md); this watcher
		// only reports that the observation ended and the recorded outcome.
		if !m.watchingRun {
			return m, spinnerCmd
		}
		if msg.RunID != "" && m.watchedRunID != "" && msg.RunID != m.watchedRunID {
			return m, spinnerCmd
		}
		if m.daemonRunActive && m.daemonRunID != msg.RunID {
			// The old observer can end after an exact continuation starts. It
			// may release its own subscription, never the child's live state.
			m.watchingRun, m.watchedRunID, m.watchedTaskTitle = false, "", ""
			m.watchCancel = nil
			return m, spinnerCmd
		}
		if !msg.Cancelled && msg.Err == nil && msg.Status == "running" && msg.ObservedRunID != "" {
			m.watchingRun = false
			m.watchCancel = nil
			m.watchedRunID = msg.ObservedRunID
			return m, m.attachToActiveRun()
		}
		wasWatching := m.watchingRun
		if !msg.Cancelled && msg.Err == nil && strings.TrimSpace(msg.FinalAnswer) != "" {
			m.finalizeLiveStream(msg.FinalAnswer, llm.AssistantPhaseFinalAnswer)
		} else {
			m.finalizeLiveStream("", llm.AssistantPhaseCommentary)
		}
		m.watchingRun = false
		m.watchedRunID = ""
		m.watchedTaskTitle = ""
		m.watchCancel = nil
		m.toolExecuting = ""
		m.clearActivePlan()
		if msg.Cancelled {
			// This terminal detached from a still-running daemon task. Its durable
			// tool ledger remains authoritative; transient spectator rows need not
			// be committed as failures.
			m.discardOpenToolMessages()
		} else {
			m.finalizeOpenToolMessages("Completion was not observed before the watched run ended.")
		}
		if strings.HasPrefix(m.statusMsg, "Watching ") {
			m.clearStatusNotice()
		}
		if msg.Cancelled {
			// The user detached (ctrl+c during watch) — the run keeps running on
			// the daemon; just stop reporting. No "finished" line.
			if wasWatching {
				m.setStatusNotice(noticeInfo, "Detached — the task keeps running in the background.")
			}
			return m, spinnerCmd
		}
		m.runStatus = uiStatusForDaemonOutcome(msg.Status)
		if msg.Err != nil || msg.Status == "" {
			m.runStatus = "interrupted"
			notice := "Observation stopped without a recorded outcome. /resume shows the current Run state."
			if msg.Err != nil {
				notice += " " + msg.Err.Error()
			}
			m.addNotice(noticeWarning, notice)
		} else if strings.TrimSpace(msg.FinalAnswer) == "" {
			label := "Run stopped (" + strings.ReplaceAll(msg.Status, "_", " ") + ")"
			if m.runStatus == "done" {
				label = "The running task finished"
			}
			if summary := strings.TrimSpace(msg.Summary); summary != "" {
				label += ": " + summary
			}
			m.addMessage("notice", label)
		}
		return m, spinnerCmd

	case MsgApprovalRequest:
		if m.otherSession(msg.Channel) {
			m.otherSessionApproval(msg)
			return m, nil
		}
		m.closeRunViewForHumanWait()
		m.stopModelWait()
		if m.hasApprovalRequest(msg.ID) {
			return m, nil
		}
		// The daemon is blocked waiting for approval. Arm the inline panel;
		// if one is already up, queue FIFO and re-arm after the
		// current decision. No redundant text notice — the panel is the prompt.
		if m.approvalFlowActive() {
			m.approvalQueue = append(m.approvalQueue, msg)
			return m, nil
		}
		// Typing-idle guard: a panel that arms mid-keystroke can read the next
		// letter as a decision. Hold it (FIFO with anything already held) until
		// input settles; the daemon-side request is durable meanwhile.
		if len(m.delayedApprovals) > 0 {
			return m, m.holdApprovalRequest(msg, approvalTypingIdleDelay)
		}
		if wait := m.approvalDelayRemaining(time.Now()); wait > 0 {
			return m, m.holdApprovalRequest(msg, wait)
		}
		m.armApprovalPrompt(msg)
		return m, nil

	case MsgApprovalDelayElapsed:
		return m, m.releaseDelayedApprovals(time.Now())

	case MsgApprovalResolved:
		if !m.acceptEvent(msg.Event) {
			return m, nil
		}
		if m.otherSessionApprovalResolved(msg.ID) {
			return m, nil
		}
		return m, m.resolveApprovalElsewhere(msg)

	case MsgApprovalParked:
		if !m.acceptEvent(msg.Event) {
			return m, nil
		}
		m.markApprovalParked(msg.ID)
		return m, nil

	case MsgClarifyRequest:
		if m.otherSession(msg.Channel) {
			m.otherSessionClarify(msg)
			return m, nil
		}
		m.closeRunViewForHumanWait()
		m.stopModelWait()
		m.armClarifyPrompt(tools.ClarifyRequest{ID: msg.ID, Question: msg.Question, Choices: msg.Choices}, true)
		return m, nil

	case MsgClarifyResolved:
		m.resolveClarifyElsewhere(msg)
		return m, nil

	case MsgClarifyAnswerResult:
		if msg.Err != nil {
			m.addErrorMessage(fmt.Sprintf("Could not send clarify answer: %v", msg.Err))
			m.runStatus = "error"
			noticeID := m.setStatusNotice(noticeWarning, "Clarify answer was not accepted.")
			return m, clearStatusNoticeAfter(noticeID, 3*time.Second)
		} else {
			noticeID := m.setStatusNotice(noticeGuidance, "Answer sent. The task is continuing.")
			m.runStatus = "working"
			return m, clearStatusNoticeAfter(noticeID, 3*time.Second)
		}

	case MsgToolStart:
		if !m.acceptEvent(msg.Event) {
			return m, spinnerCmd
		}
		if m.backgroundRunEvent(msg.Event) {
			m.backgroundToolCount++
			m.backgroundLastAction = toolAction(msg.ToolName, nil, "", false)
			return m, spinnerCmd
		}
		// Anonymous mutable rows cannot be completed deterministically and would
		// remain in the redraw region forever. Producers must provide identity;
		// legacy compatibility belongs at the event adapter boundary.
		if strings.TrimSpace(msg.ToolCallID) == "" {
			return m, spinnerCmd
		}
		if !m.currentRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		effects := m.processState().Update(processEvent{
			kind: processToolStarted, toolName: msg.ToolName, toolCallID: msg.ToolCallID,
			toolArgs: msg.Args, runID: msg.Event.RunID, delegated: msg.Delegated,
		})
		m.applyProcessEffects(effects)
		m.countPlanAction(msg.Event.RunID)
		m.stopModelWait()
		m.thinking = false
		m.activityText = ""
		if !m.passiveDaemonEvent(msg.Event) {
			m.toolExecuting = msg.ToolName
		}
		return m, spinnerCmd

	case MsgToolDone:
		if !m.acceptEvent(msg.Event) || m.backgroundRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		if !m.currentRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		msg.Result = textutil.CleanUTF8(msg.Result)
		m.applyProcessEffects(m.processState().Update(processEvent{
			kind: processToolCompleted, toolName: msg.ToolName, toolCallID: msg.ToolCallID,
			runID: msg.Event.RunID, result: msg.Result, err: msg.Err, effectState: msg.EffectState, duration: msg.Duration,
			allowOrphan: m.currentToolEvent(msg.Event),
		}))
		if !m.processState().HasRunningTools() && !m.passiveDaemonEvent(msg.Event) {
			m.toolExecuting = ""
		}
		return m, spinnerCmd

	case MsgPlanUpdated:
		if !m.acceptEvent(msg.Event) {
			return m, spinnerCmd
		}
		if m.backgroundRunEvent(msg.Event) {
			m.applyBackgroundPlanSnapshot(msg.Content, msg.Event)
			return m, spinnerCmd
		}
		if !m.currentRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		m.applyPlanSnapshot(msg.Content, msg.Event)
		return m, spinnerCmd

	case MsgToolOutput:
		if !m.acceptEvent(msg.Event) || m.backgroundRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		if !m.currentRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		m.stopModelWait()
		m.thinking = false
		m.activityText = ""
		m.applyProcessEffects(m.processState().Update(processEvent{
			kind: processToolOutput, toolName: msg.ToolName, toolCallID: msg.ToolCallID,
			runID: msg.Event.RunID, content: textutil.CleanUTF8(msg.Content),
		}))
		return m, spinnerCmd

	case MsgToolHeartbeat:
		if !m.acceptEvent(msg.Event) || m.backgroundRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		if !m.currentRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		if msg.ToolName != "" && !m.passiveDaemonEvent(msg.Event) {
			m.toolExecuting = msg.ToolName
		}
		m.applyProcessEffects(m.processState().Update(processEvent{
			kind: processToolHeartbeat, toolName: msg.ToolName, toolCallID: msg.ToolCallID,
			runID: msg.Event.RunID, detail: textutil.CleanUTF8(msg.Content),
		}))
		return m, spinnerCmd

	case MsgLearningEvent:
		if !m.acceptEvent(msg.Event) || m.backgroundRunEvent(msg.Event) {
			return m, spinnerCmd
		}
		m.setStatusNotice(noticeInfo, msg.Content)
		m.addMessage("system", msg.Content)
		return m, nil

	case MsgWatcherCompleted:
		if !m.acceptEvent(msg.Event) {
			return m, spinnerCmd
		}
		// The observation reached a terminal state, but the outcome the person
		// acts on is the finalization result that follows within seconds. This
		// is therefore the transient half of the watcher's report: it stays on
		// the status bar (no timer, so it is not lost while finalization is
		// still pending). The matching finalization clears the bar and writes
		// the terminal result to the transcript.
		m.showWatcherNotice(msg)
		return m, nil

	case MsgClearStatus:
		if msg.NoticeID == 0 || msg.NoticeID == m.statusNoticeID {
			m.clearStatusNotice()
		}
		return m, nil

	case MsgTokens:
		if !m.acceptEvent(msg.Event) {
			return m, spinnerCmd
		}
		// Live cumulative usage snapshot for the active run (token.updated).
		// Only runTokens ticks here; totalTokens stays untouched so the final
		// MsgAgentDone usage remains the single authoritative session
		// increment (no double counting).
		if msg.Run > 0 {
			m.runTokens = msg.Run
		}
		if msg.LastRequest > 0 {
			m.lastRequestTokens = msg.LastRequest
		}
		return m, nil

	case MsgWorkspaceTrustAnswered:
		if msg.Err != nil {
			m.addErrorMessage("Workspace trust was not changed: " + msg.Err.Error())
			return m, nil
		}
		// The daemon is the authority on the resulting trust level; adopt what
		// it published rather than assuming the answer took, and confirm from
		// that typed state rather than echoing its CLI reply.
		reply := msg.Reply
		if msg.Workspace != nil {
			m.sessionWorkspace = msg.Workspace
			reply = workspaceTrustConfirmation(msg.Workspace)
		}
		m.addNotice(noticeSuccess, reply)
		return m, nil

	case MsgWorkspaceSwitched:
		// A successful /workspace switch: pin the session override, then render
		// the gateway's reply through the normal done path so the transcript
		// looks identical to a plain control passthrough.
		m.workspaceOverrideID = msg.ID
		m.workspaceOverrideName = msg.Name
		m.workspaceOverridePath = msg.Path
		// Entering a workspace is exactly when its trust question is worth
		// asking, so a switch re-arms it the same way startup does.
		if msg.Workspace != nil {
			m.sessionWorkspace = msg.Workspace
			m.armWorkspaceTrustPrompt()
		}
		return m.Update(MsgAgentDone{Response: msg.Reply})

	default:
		cmd := m.editor.Update(msg)
		return m, cmd
	}
}

func (m *uiModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// An active approval panel captures every key by default. Esc and Ctrl+C
	// explicitly reject the current request; Ctrl+G (or Shift+Tab) toggles
	// keyboard focus between the approval panel and the composer so the person
	// can draft or run local commands without dismissing the pending approval.
	if m.approvalPrompt != nil {
		if key := msg.String(); key == "ctrl+g" || key == "shift+tab" {
			m.approvalComposerFocused = !m.approvalComposerFocused
			m.approvalPrompt.SetComposerFocused(m.approvalComposerFocused)
			if m.approvalComposerFocused {
				id := m.setStatusNotice(noticeInfo, "Composer focused — press Ctrl+G to return to approval prompt.")
				return m, clearStatusNoticeAfter(id, 2500*time.Millisecond)
			}
			id := m.setStatusNotice(noticeInfo, "Approval prompt focused.")
			return m, clearStatusNoticeAfter(id, 1500*time.Millisecond)
		}
		if !m.approvalComposerFocused {
			if cmd, handled := m.handleApprovalPromptKey(msg); handled {
				return m, cmd
			}
		}
	}
	// The trust question owns the keyboard while armed, for the same reason:
	// stray keys must not leak into the composer past an unanswered question.
	if m.approvalPrompt == nil && m.workspaceTrustPrompt != nil {
		if cmd, handled := m.handleWorkspaceTrustPromptKey(msg); handled {
			return m, cmd
		}
	}

	// Ctrl+V, or an empty bracketed paste (how a screenshot paste arrives — the
	// image has no text payload), may be an image paste. Check the clipboard for
	// an image and route it to the attachment pipeline. If there is no image it
	// stays silent: an empty paste is swallowed; Ctrl+V falls through to normal
	// handling so text paste is unaffected.
	if msg.Type == tea.KeyCtrlV || (msg.Paste && strings.TrimSpace(string(msg.Runes)) == "") {
		if cmd, handled := m.tryClipboardImagePaste(); handled {
			return m, cmd
		}
		if msg.Paste {
			return m, nil
		}
	}

	switch msg.Type {

	// Composer-local navigation and completion are arbitrated inside Editor so
	// recalled slash commands cannot reopen a popup that steals history arrows.
	// Ctrl+J inserts a newline (multi-line input); plain Enter submits.
	case tea.KeyCtrlJ:
		result := m.editor.HandleKey(msg)
		return m, result.Cmd
	case tea.KeyUp, tea.KeyDown, tea.KeyTab:
		result := m.editor.HandleKey(msg)
		return m, result.Cmd

	default:
		if m.exitPromptActive {
			if cmd, handled := m.handleExitPromptKey(msg.String()); handled {
				return m, cmd
			}
		}
		switch msg.String() {
		case "esc":
			if result := m.editor.HandleKey(msg); result.Handled() {
				return m, result.Cmd
			}
			if m.approvalPrompt != nil && m.approvalComposerFocused {
				m.approvalComposerFocused = false
				m.approvalPrompt.SetComposerFocused(false)
				id := m.setStatusNotice(noticeInfo, "Approval prompt focused.")
				return m, clearStatusNoticeAfter(id, 1500*time.Millisecond)
			}
			return m, nil
		case "ctrl+c":
			// Priority 1: if input has content, clear it (don't quit)
			if m.editor.Clear(components.ComposerHistorySessionOnly) {
				return m, nil
			}
			// Priority 1.5: passively watching a daemon run (not our turn).
			// ctrl+c leaves the spectator view — the run keeps running on the
			// daemon; it is not the "cancel my task" prompt.
			if m.watchingRun {
				if m.watchCancel != nil {
					m.watchCancel()
				}
				return m, nil
			}
			// Priority 2: a run is active. Runs are daemon-owned (G0-a), so
			// quitting does NOT cancel — offer the choice explicitly. This
			// prompt doubles as the moment the user learns the detached-run
			// design. A second ctrl+c means "background + quit".
			if m.localRequestActive || (m.daemonRunActive && m.daemonRunOwned) {
				if m.exitPromptActive {
					return m, m.quitNow()
				}
				m.exitPromptActive = true
				m.addMessage("assistant", "A task is still running. Choose:\n  b — quit and leave it running in the background; return later to view the result\n  c — cancel the task and stay\n  esc — keep watching")
				return m, nil
			}
			// Priority 3: quit
			return m, m.quitNow()
		case "ctrl+l":
			m.messages = []ChatMessage{}
			m.clearLiveStream()
			m.clearActivePlan()
			return m, m.clearHybridScreen()
		case "enter":
			// Enter accepts an eligible completion before the immutable submission
			// preview is read, so history stores the canonical completed command.
			if result := m.editor.HandleKey(msg); result.Action != components.ComposerActionSubmit {
				return m, result.Cmd
			}
			if m.approvalPrompt != nil && m.approvalComposerFocused {
				m.approvalComposerFocused = false
				m.approvalPrompt.SetComposerFocused(false)
				id := m.setStatusNotice(noticeInfo, "Draft kept in composer — answer the approval prompt first.")
				return m, clearStatusNoticeAfter(id, 2000*time.Millisecond)
			}
			// Ctrl+J is handled above via KeyCtrlJ.
			// Here plain Enter submits
			// Use ExpandValue() to replace paste placeholders with actual content.
			// The display form (with compact [Paste #N · size] / [Image #N · name] tokens)
			// is what the transcript echoes; the expanded form is what runs.
			preview := m.editor.PreviewSubmission()
			display := preview.Display
			input := preview.Expanded
			if input == "" {
				return m, nil
			}
			// A placeholder that survived expansion means its payload can no
			// longer be recovered (an edited token or unmatched current-format
			// token). Refuse locally and KEEP the composer: resetting it here is
			// what previously turned the daemon's "paste it again" into a dead
			// end, because the snippet buffer was already gone.
			if stranded := preview.Unresolved; stranded != "" {
				m.addMessage("notice", "This paste placeholder lost its content and was not sent: "+stranded+"\nThe text is still in your clipboard — delete the placeholder and paste it again.")
				return m, nil
			}
			if m.modelGatewayOffline && !localCommandDuringModelRestart(input) {
				m.setStatusNotice(noticeWarning, "The gateway is restarting. Your draft is preserved; submit it after the model change is healthy.")
				return m, nil
			}
			submission := m.editor.Submit(composerHistoryDisposition(input))
			if submission.Persist {
				m.inputHistoryStore.Append(submission.PersistentText)
			}

			if m.clarifyMode && !command.LooksLikeCommand(input) {
				response := m.resolveClarifyResponse(input)
				m.addMessage("user", response)
				if m.clarifyGateway {
					answerCmd := m.answerClarifyViaGateway(response)
					m.clarifyMode = false
					m.clarifyGateway = false
					m.clarifyChoices = nil
					m.clarifyReq = tools.ClarifyRequest{}
					m.runStatus = "working"
					waitCmd := m.startModelWait("Waiting for the model to continue the task")
					return m, tea.Batch(answerCmd, waitCmd, workingTick())
				}
				m.clarifyBridge.Submit(m.clarifyReq, response)
				m.clarifyMode = false
				m.clarifyGateway = false
				m.clarifyChoices = nil
				m.clarifyReq = tools.ClarifyRequest{}
				m.runStatus = "working"
				m.runTokens = 0
				m.lastRequestTokens = 0
				waitCmd := m.startModelWait("Waiting for the model to respond")
				return m, tea.Batch(waitCmd, workingTick())
			}

			// An armed /resume picker reads the next bare number as a menu pick.
			// Anything else disarms it, so a digit-leading sentence typed later
			// still reaches the agent as ordinary text.
			if m.resumePickerArmed {
				m.resumePickerArmed = false
				if n := bareListNumber(input); n != "" {
					input = "/resume " + n
					display = input
				}
			}

			// Only command-SHAPED tokens enter command handling ("/help",
			// "/paste-image"). A "/"-leading absolute path ("/mnt/c/pic.png …")
			// is ordinary agent-first message text (shared predicate with the
			// gateway reject gate — observed live as a bogus Unknown command).
			if command.LooksLikeCommand(input) {
				return m, m.handleCommand(input)
			}
			// Mid-turn steering: if a run is active, inject this as guidance into
			// the running turn instead of starting a competing run (which the
			// busy-guard would reject) or overwriting the in-flight cancelFn.
			if m.localRequestActive {
				return m, m.injectMidRunGuidance(input)
			}
			m.detachWatchedRunForNewTurn()
			m.flushStaleLiveStream()
			// Echo the compact display form: a 200-line paste or an attached
			// image shows as its token, not as the expanded payload.
			m.addMessage("user", display)
			m.clearActivePlan()
			m.steerCh = make(chan string, 16)
			m.localRequestActive = true
			m.localRequestInput = input
			m.runStatus = "working"
			m.runTokens = 0
			m.lastRequestTokens = 0
			waitCmd := m.startModelWait("Waiting for the model to choose the first step")
			ctx, cancel := context.WithCancel(context.Background())
			m.cancelFn = cancel
			ctx = kernel.WithSteering(ctx, m.steerCh)
			return m, tea.Batch(m.runAgent(ctx, input), waitCmd, workingTick())
		}
	}
	result := m.editor.HandleKey(msg)
	return m, result.Cmd
}

func composerHistoryDisposition(input string) components.ComposerHistoryDisposition {
	fields := strings.Fields(strings.TrimSpace(input))
	if len(fields) > 0 && strings.EqualFold(fields[0], "/clear") {
		return components.ComposerHistoryNone
	}
	return components.ComposerHistoryPersistent
}

func localCommandDuringModelRestart(input string) bool {
	fields := strings.Fields(strings.TrimSpace(input))
	if len(fields) == 0 {
		return true
	}
	switch strings.ToLower(fields[0]) {
	case "/help", "/model", "/clear", "/exit":
		return true
	default:
		return false
	}
}
