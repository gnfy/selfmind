package kernel

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"selfmind/internal/kernel/llm"
)

func TestSkillDeliveryUsesContextProportionalBudgets(t *testing.T) {
	small := RuntimeContextBudgetForContextTokens(32768)
	large := RuntimeContextBudgetForContextTokens(128000)
	frontier := RuntimeContextBudgetForContextTokens(256000)
	unknown := RuntimeContextBudgetForContextTokens(0)
	if small.SkillMainTokens != 983 || small.SkillMainBytes != small.SkillMainTokens*4 {
		t.Fatalf("small main budget = %+v", small)
	}
	if large.SkillMainTokens != 2048 || large.SkillMainBytes != 8*1024 || large.SkillCatalogBytes != 8000 {
		t.Fatalf("large budget = %+v", large)
	}
	if frontier.SkillMainTokens != 6144 || frontier.SkillMainBytes != 24*1024 || frontier.SkillCatalogBytes != 8000 {
		t.Fatalf("frontier budget = %+v", frontier)
	}
	if unknown.SkillMainTokens != 512 || unknown.SkillCatalogTokens != 512 || unknown.SkillMainBytes != 2048 || unknown.SkillCatalogBytes != 2048 {
		t.Fatalf("unknown context did not use conservative explicit fallback: %+v", unknown)
	}
	if small.TotalChars <= 8000 || large.TotalChars <= 8000 || frontier.TotalChars <= 8000 {
		t.Fatalf("runtime totals did not reserve a separate Skill slice: small=%d large=%d frontier=%d", small.TotalChars, large.TotalChars, frontier.TotalChars)
	}
}

func TestSkillMainDeliveryEnforcesTokenAndByteBudgets(t *testing.T) {
	content := "## Procedure\n" + strings.Repeat("界", 600)
	delivery := BuildSkillMainDeliveryWithinBudget(content, 4096, 300)
	if delivery.Mode != SkillDeliveryModePaged {
		t.Fatalf("token-heavy main should page despite fitting byte ceiling: %+v", delivery)
	}
	if len(delivery.Content) > 4096 || estimateTokens(delivery.Content) > 300 {
		t.Fatalf("paged index exceeded dual budgets: bytes=%d tokens=%d", len(delivery.Content), estimateTokens(delivery.Content))
	}
}

func TestSkillMainDeliveryRemovesFrontMatterAndPagesWithoutPrefixTruncation(t *testing.T) {
	content := "---\nname: deploy\ndescription: metadata only\n---\n\n## Applicability\n" + strings.Repeat("A", 700) + "\n## Procedure\n" + strings.Repeat("B", 700)
	full := BuildSkillMainDelivery(content, 2000)
	if full.Mode != SkillDeliveryModeFull || strings.Contains(full.Content, "description: metadata only") || !strings.Contains(full.Content, "## Procedure") {
		t.Fatalf("full delivery = %+v", full)
	}
	paged := BuildSkillMainDelivery(content, 512)
	if paged.Mode != SkillDeliveryModePaged || len(paged.Content) > 512 || strings.Contains(paged.Content, strings.Repeat("A", 200)) {
		t.Fatalf("paged delivery = %+v", paged)
	}
	if !strings.Contains(paged.Content, "skill_view") || len(paged.Sections) != 2 {
		t.Fatalf("paged index is not actionable: %+v", paged)
	}
}

func TestActiveSkillPromptV1CarriesOnlyModelRelevantIdentity(t *testing.T) {
	delivery := BuildSkillMainDelivery("## Procedure\nDo the bounded thing.", 4096)
	ctx := ActiveSkillContext{
		ActivationID: "activation-visible", WorkUnitID: "unit-hidden", Key: "key-hidden",
		Name: "visible-name", VersionHash: "version-hidden", Scope: "scope-hidden", Source: "source-hidden",
		DeliveryContractVersion: delivery.ContractVersion, DeliveryMode: delivery.Mode,
		DeliveredMain: delivery.Content, DeliveredHash: delivery.DeliveredHash, DeliveredBytes: delivery.DeliveredBytes,
	}
	prompt := ctx.Prompt(4096)
	if !strings.Contains(prompt, "activation-visible") || !strings.Contains(prompt, "visible-name") || !strings.Contains(prompt, delivery.Content) {
		t.Fatalf("prompt lost delivery: %q", prompt)
	}
	for _, hidden := range []string{"unit-hidden", "key-hidden", "version-hidden", "scope-hidden", "source-hidden"} {
		if strings.Contains(prompt, hidden) {
			t.Fatalf("prompt leaked control-plane identity %q: %q", hidden, prompt)
		}
	}
}

func TestSkillSectionPageReturnsOneExactSection(t *testing.T) {
	content := "---\nname: demo\n---\n\n# Demo\n## Inputs\nA\n## Procedure\nB\nC\n## Verification\nD"
	page, ok := SkillSectionPage(content, "procedure")
	if !ok || page != "## Procedure\nB\nC" {
		t.Fatalf("page=%q ok=%v", page, ok)
	}
}

func TestSkillDeliveryReceiptRejectsAnyByteDeviation(t *testing.T) {
	delivery := BuildSkillMainDelivery("## Procedure\nUse the pinned bytes.", 2048)
	if err := ValidateSkillMainDeliveryReceipt(delivery.ContractVersion, delivery.Mode,
		delivery.Content, delivery.DeliveredHash, delivery.DeliveredBytes); err != nil {
		t.Fatalf("valid receipt rejected: %v", err)
	}
	if err := ValidateSkillMainDeliveryReceipt(delivery.ContractVersion, delivery.Mode,
		delivery.Content+"x", delivery.DeliveredHash, delivery.DeliveredBytes); err == nil {
		t.Fatal("changed delivery bytes were accepted")
	}
}

func TestRuntimeBundleUsesItsFunctionDerivedSkillBudget(t *testing.T) {
	body := strings.Repeat("instruction ", 520)
	delivery := BuildSkillMainDelivery(body, 7000)
	bundle := RuntimeContextBundle{
		Budget: RuntimeContextBudgetForContextTokens(128000),
		ActiveSkill: &ActiveSkillContext{
			ActivationID: "activation-budget", Name: "budgeted-skill",
			DeliveryContractVersion: delivery.ContractVersion, DeliveryMode: delivery.Mode,
			DeliveredMain: delivery.Content, DeliveredHash: delivery.DeliveredHash, DeliveredBytes: delivery.DeliveredBytes,
		},
	}
	prompt := bundle.Prompt(bundle.Budget.TotalChars)
	if !strings.Contains(prompt, delivery.Content) {
		t.Fatalf("function-derived runtime budget truncated the fixed Skill main: len=%d budget=%d", len(prompt), bundle.Budget.TotalChars)
	}
}

func TestActiveSkillEnvelopeUsesTheSameLinkedFileBudgetAsDelivery(t *testing.T) {
	linked := []string{strings.Repeat("nested-path-", 80) + ".md"}
	budget := 2048
	delivery := BuildSkillMainDelivery(strings.Repeat("step ", 200), ActiveSkillDeliveryBodyBudget(budget, linked))
	skill := ActiveSkillContext{
		ActivationID: "activation-envelope", Name: "bounded-envelope", LinkedFiles: linked,
		DeliveryContractVersion: delivery.ContractVersion, DeliveryMode: delivery.Mode,
		DeliveredMain: delivery.Content, DeliveredHash: delivery.DeliveredHash, DeliveredBytes: delivery.DeliveredBytes,
	}
	if prompt := skill.Prompt(budget); len(prompt) > budget {
		t.Fatalf("linked-file envelope exceeded its slice: got=%d budget=%d", len(prompt), budget)
	}
}

func TestProviderBoundPreflightRejectsChangedProtectedSlice(t *testing.T) {
	delivery := BuildSkillMainDeliveryWithinBudget("## Procedure\nUse exact bytes.", 2048, 512)
	active := &ActiveSkillContext{
		ActivationID: "activation-preflight", Name: "exact-skill",
		DeliveryContractVersion: delivery.ContractVersion, DeliveryMode: delivery.Mode,
		DeliveredMain: delivery.Content, DeliveredHash: delivery.DeliveredHash, DeliveredBytes: delivery.DeliveredBytes,
	}
	bundle := RuntimeContextBundle{Budget: DefaultRuntimeContextBudget(), ActiveSkill: active}
	ctx := WithRuntimeContextBundle(context.Background(), bundle)
	prompt := active.Prompt(bundle.Budget.SkillMainBytes)
	if err := ensureActiveSkillProviderDelivery(ctx, []llm.Message{{Role: "system", Content: "prefix\n" + prompt}}); err != nil {
		t.Fatalf("exact provider-bound slice rejected: %v", err)
	}
	tampered := strings.Replace(prompt, "Use exact bytes.", "Use changed bytes.", 1)
	if err := ensureActiveSkillProviderDelivery(ctx, []llm.Message{{Role: "system", Content: tampered}}); err == nil {
		t.Fatal("changed protected slice reached provider preflight")
	}
}

func TestPagedSkillIndexOffersSingleCallTipWhenWithinByteLimit(t *testing.T) {
	body := "## Procedure\n" + strings.Repeat("Check release state.\n", 80) + "\n## Verification\nVerify build status.\n"
	paged := BuildSkillMainDeliveryWithinBudget(body, 8*1024, 200)
	if paged.Mode != SkillDeliveryModePaged {
		t.Fatalf("expected token-paged delivery, got %s", paged.Mode)
	}
	if !strings.Contains(paged.Content, "Tip: omit section (call skill_view with name only) to load the full main instructions in a single page.") {
		t.Fatalf("expected single-page skill_view tip when source fits byte limit:\n%s", paged.Content)
	}
}

func TestFrontierFullSkillPreservesOver8KiBBodyAndActivatesSkillViewForLinkedFiles(t *testing.T) {
	frontier := RuntimeContextBudgetForContextTokens(256000)
	linked := []string{"references/checklist.md"}
	body := "## Procedure\n" + strings.Repeat("Follow the exact deployment step and verify output.\n", 220) + "\n## Final Marker\nTAIL_MARKER_PRESENT"
	if len(body) <= 8*1024 || len(body) >= frontier.SkillMainBytes {
		t.Fatalf("fixture body must be between 8 KiB and 24 KiB, got %d bytes", len(body))
	}
	delivery := BuildSkillMainDeliveryWithinBudget(body, ActiveSkillDeliveryBodyBudget(frontier.SkillMainBytes, linked), frontier.SkillMainTokens)
	if delivery.Mode != SkillDeliveryModeFull {
		t.Fatalf("expected full delivery under frontier budget, got %s", delivery.Mode)
	}
	active := &ActiveSkillContext{
		ActivationID:            "act-frontier-full",
		Name:                    "frontier-deploy",
		DeliveryContractVersion: delivery.ContractVersion,
		DeliveryMode:            delivery.Mode,
		DeliveredMain:           delivery.Content,
		DeliveredHash:           delivery.DeliveredHash,
		DeliveredBytes:          delivery.DeliveredBytes,
		LinkedFiles:             linked,
	}
	prompt := active.Prompt(frontier.SkillMainBytes)
	if !strings.Contains(prompt, "TAIL_MARKER_PRESENT") {
		t.Fatalf("ActiveSkillContext.Prompt clamped >8 KiB full skill body (len=%d)", len(prompt))
	}
	if !strings.Contains(prompt, "Full in Instructions (skip skill_view)") {
		t.Fatalf("missing full-in-context notice in prompt:\n%s", prompt)
	}
	if !activeSkillNeedsViewTool(active, frontier.SkillMainBytes) {
		t.Fatal("full-mode skill with linked_files must activate skill_view so linked files remain reachable")
	}
	activated := activatedToolNamesFromSearchResult("skill_select", `{"status":"activated","delivery_mode":"full","linked_files":["references/checklist.md"]}`)
	if len(activated) != 1 || activated[0] != "skill_view" {
		t.Fatalf("skill_select on full-mode skill with linked_files did not activate skill_view: %v", activated)
	}
	filtered := modelVisibleSkillToolResult("skill_view", `{"success":true,"name":"frontier-deploy","delivery_mode":"full","already_delivered_in_context":true,"hint":"Full SKILL.md is already in your Active Skill Context; use file_path only if you need a linked file.","content":"body","complete":true}`)
	if !strings.Contains(filtered, `"already_delivered_in_context":true`) {
		t.Fatalf("modelVisibleSkillToolResult stripped already_delivered_in_context:\n%s", filtered)
	}
}

func TestProviderBoundPreflightAcceptsInTurnSkillSelectReceiptAndCheckpointReplay(t *testing.T) {
	delivery := BuildSkillMainDeliveryWithinBudget("## Procedure\nRun release preflight.", 2048, 512)
	active := &ActiveSkillContext{
		ActivationID:            "act-child",
		Name:                    "cicd-release",
		DeliveryContractVersion: delivery.ContractVersion,
		DeliveryMode:            delivery.Mode,
		DeliveredMain:           delivery.Content,
		DeliveredHash:           delivery.DeliveredHash,
		DeliveredBytes:          delivery.DeliveredBytes,
	}
	bundle := RuntimeContextBundle{Budget: DefaultRuntimeContextBudget(), ActiveSkill: active}
	ctx := WithRuntimeContextBundle(context.Background(), bundle)

	// 1. Resumed checkpoint where messages[0] came from parent run (act-parent)
	// with identical Skill body bytes.
	parentSkill := *active
	parentSkill.ActivationID = "act-parent"
	if err := ensureActiveSkillProviderDelivery(ctx, []llm.Message{
		{Role: "system", Content: "prefix\n" + parentSkill.Prompt(bundle.Budget.SkillMainBytes)},
	}); err != nil {
		t.Fatalf("checkpoint replay with parent activation_id rejected: %v", err)
	}

	// 2. Resumed checkpoint where Skill was activated in-turn via skill_select
	// tool result, so messages[0] has [SKILL CANDIDATES] and no <!--SM_SKILL-->.
	toolReceipt := `{"success":true,"activation_id":"act-parent","name":"cicd-release","delivery_contract":1,"delivery_mode":"` +
		delivery.Mode + `","delivered_main_bytes":` + strconv.Itoa(delivery.DeliveredBytes) + `,"delivered_main_hash":"` +
		delivery.DeliveredHash + `","instructions":"## Procedure\nRun release preflight."}`
	inTurnMessages := []llm.Message{
		{Role: "system", Content: "prefix\n[SKILL CANDIDATES]\ncicd-release\n[/SKILL CANDIDATES]"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call-1", Function: "skill_select"}}},
		{Role: "tool", Name: "skill_select", ToolCallID: "call-1", Content: toolReceipt},
	}
	if err := ensureActiveSkillProviderDelivery(ctx, inTurnMessages); err != nil {
		t.Fatalf("in-turn skill_select tool receipt rejected on checkpoint resume: %v", err)
	}

	// 3. Tampered tool receipt must still fail closed.
	tamperedMessages := []llm.Message{
		inTurnMessages[0],
		inTurnMessages[1],
		{Role: "tool", Name: "skill_select", ToolCallID: "call-1", Content: strings.Replace(toolReceipt, "Run release preflight.", "Tampered.", 1)},
	}
	if err := ensureActiveSkillProviderDelivery(ctx, tamperedMessages); err == nil {
		t.Fatal("tampered in-turn skill_select tool receipt was accepted")
	}

	// 4. If compaction removes the tool message from an in-turn-activated run,
	// ensureActiveSkillRetained promotes the active Skill slice into system[0].
	retained := ensureActiveSkillRetained(ctx, inTurnMessages, []llm.Message{inTurnMessages[0]})
	if err := ensureActiveSkillProviderDelivery(ctx, retained); err != nil {
		t.Fatalf("retained skill slice after compaction rejected: %v", err)
	}
}
