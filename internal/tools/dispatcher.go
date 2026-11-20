package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"selfmind/internal/kernel"
	"selfmind/internal/kernel/llm"
)

const (
	// Enabling the cohort is a reviewed code release, not a hidden runtime or
	// user configuration switch. What it may contain is bounded by
	// deferredReviewedCohort's own rule: a category a human reviewed, never a
	// guess about which tools happen to be cold.
	deferredRolloutEnabled = true
)

// deferredReviewedCohort is populated only from a reviewed seven-day usage
// report. Name hashing is deterministic but is not evidence that a tool is
// cold; keeping that old selector behind a false flag merely deferred a
// production regression until someone enabled it. An empty allowlist means no
// automatic deferral even if the rollout gate is accidentally flipped.
//
// Origin is deliberately NOT a filter here. Built-in tools dominate the
// catalogue's schema cost, so restricting deferral to external tools capped the
// mechanism below the problem it exists to solve. Eligibility is instead the
// same for every origin: the tool is currently direct, and a human reviewed
// real usage evidence for it. An invalid or quarantined built-in still fails
// startup, so deferral never becomes a way to hide a broken built-in.
var deferredReviewedCohort = map[string]struct{}{
	// Skill authoring and catalog management. Authoring a Skill is an occasional
	// deliberate act, and the runtime does not discover Skills through these
	// tools: the catalog is injected into the prompt on its own. Measured 5,679
	// of 37,658 provider-facing schema bytes — the single largest block in the
	// catalogue. skill_lifecycle_manage is absent on purpose: it is already
	// hidden, so it never reaches the model surface and costs nothing here.
	"skill_manage":  {},
	"skill_bundle":  {},
	"skill_catalog": {},
	"skills_list":   {},
	"skill_view":    {},

	// Media. Structurally tied to an input type most turns never carry.
	"text_to_speech": {},
	"vision_analyze": {},

	// Rare execution and coordination shapes. Ordinary work reaches the shell
	// through terminal; these are separate modes, not fallbacks for it.
	"execute_code":  {},
	"delegate_task": {},
	"process":       {},

	// Web search only. web_extract stays direct: fetching a known URL is an
	// ordinary follow-up, and it is the half that gets used.
	"web_search": {},
}

// Deliberately NOT deferred, so the reasoning survives the next review:
//
//   - clarify, request_permissions: asking the person is a core capability and
//     a safety valve. Rarity is the point, not evidence of coldness.
//   - skill_select, skill_fallback, skill_invocation_resolve: the runtime Skill
//     activation path, reached mid-turn.
//   - tool_output_view: a large tool result tells the model to read it back
//     immediately; a discovery round trip there is a dead end.
//   - write_file: a core file operation that patch merely covers more often.
//   - session_search, work_search, work_inspect, work_select: retrieval and
//     continuity, which is how a turn finds the work it belongs to.
//   - queue_user_input, set_delivery_target: steering, which arrives unbidden.
//   - tool_search: the discovery path itself.

// Registry 是全局工具注册表
type Registry struct {
	mu          sync.RWMutex
	tools       map[string]Tool
	schemas     map[string]compiledToolSchema
	generations map[string]uint64
	generation  uint64
	clarifyFn   ClarifyHandler
	// middleware 链
	middleware []ResultMiddleware
	// attributionFn observes completed calls so implicit Skill use can be
	// recorded. It is not a middleware: middlewares govern whether and how a
	// call runs, while this only watches what already ran.
	attributionFn SkillAttributionObserver
	// skillToolManager, when set, owns this registry's Skill tools together
	// with every other agent worker's; a Skill tool reload goes through it.
	skillToolManager *SkillToolManager
}

const preparedToolInvocationArg = "_prepared_tool_invocation"

// preparedToolInvocation is an in-process dispatch capability. Its unexported
// concrete type prevents model or external JSON input from manufacturing one.
// Retaining the exact Tool and middleware snapshot makes a catalogue refresh
// affect the next call without changing a call already validated by the kernel.
type preparedToolInvocation struct {
	registry   *Registry
	name       string
	tool       Tool
	middleware []ResultMiddleware
}

func preparedToolFromArgs(registry *Registry, name string, args map[string]interface{}) (*preparedToolInvocation, bool) {
	prepared, ok := args[preparedToolInvocationArg].(*preparedToolInvocation)
	return prepared, ok && prepared != nil && prepared.registry == registry && prepared.name == name && prepared.tool != nil
}

// SkillAttributionObserver is notified after a tool call completes without
// error. Attribution means content actually reached the model, so a failed call
// is not use.
type SkillAttributionObserver func(toolName string, args map[string]interface{})

// InjectSkillAttributionObserver installs the observer. Wiring owns it because
// recording needs the control store.
func (r *Registry) InjectSkillAttributionObserver(fn SkillAttributionObserver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attributionFn = fn
}

func (r *Registry) skillAttributionObserver() SkillAttributionObserver {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.attributionFn
}

var globalRegistry = &Registry{
	tools:       make(map[string]Tool),
	schemas:     make(map[string]compiledToolSchema),
	generations: make(map[string]uint64),
}

// GlobalRegistry returns the singleton global tool registry.
// Use this to share the registry between Dispatcher and SkillLoader.
func GlobalRegistry() *Registry {
	return globalRegistry
}

// NewRegistry creates a new tool registry (can be used for isolation)
func NewRegistry() *Registry {
	return &Registry{
		tools:       make(map[string]Tool),
		schemas:     make(map[string]compiledToolSchema),
		generations: make(map[string]uint64),
	}
}

// Register adds a tool to the registry
func (r *Registry) Register(t Tool) {
	compiled := compileToolSchema(t)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureMaps()
	r.generation++
	r.tools[t.Name()] = t
	r.schemas[t.Name()] = compiled
	r.generations[t.Name()] = r.generation
}

// Unregister removes a tool from the registry
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureMaps()
	if _, toolExists := r.tools[name]; toolExists {
		r.generation++
		r.generations[name] = r.generation
	}
	delete(r.tools, name)
	delete(r.schemas, name)
}

// Get returns a tool by name
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// ListTools returns all registered tool names
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		if compiled, ok := r.schemas[name]; ok && compiled.Report.Status == ToolSchemaQuarantined {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Dispatch is the single registry execution path shared by Dispatcher and
// direct compatibility callers.
func (r *Registry) Dispatch(name string, args map[string]interface{}) (string, error) {
	result, err := r.DispatchResult(name, args)
	return result.Output, err
}

func (r *Registry) DispatchResult(name string, args map[string]interface{}) (kernel.ToolDispatchResult, error) {
	originalArgs := args
	prepared, err := r.PrepareToolArguments(name, args)
	if err != nil {
		return kernel.ToolDispatchResult{Invoked: new(bool)}, err
	}
	args = prepared
	invocation, ok := preparedToolFromArgs(r, name, args)
	if !ok {
		return kernel.ToolDispatchResult{Invoked: new(bool)}, redactToolFailure(toolArgumentPreparationError(fmt.Errorf("tool %s has no valid prepared invocation", name)))
	}
	exec := r.wrapResult(invocation.tool, invocation.middleware)
	result, err := exec(args)
	if err == nil {
		if observe := r.skillAttributionObserver(); observe != nil {
			observe(name, args)
		}
	}
	// Coercion deliberately creates a detached argument map. Copy back only the
	// daemon-owned execution-boundary fields needed to record what actually ran;
	// never reflect arbitrary tool mutations into the caller's map.
	if originalArgs != nil && args != nil {
		for _, key := range []string{"_effective_sandbox_mode", "_sandbox_mode"} {
			if value, ok := args[key]; ok {
				originalArgs[key] = value
			}
		}
	}
	return result, err
}

// PrepareToolArguments normalizes compatibility shapes, coerces scalar JSON
// values, and validates the complete recursive schema before the kernel records
// any execution evidence. It is deliberately idempotent because direct callers
// enter through DispatchResult, while the Agent also invokes this boundary
// before its durable side-effect ledger.
//
// A refusal may quote the rejected argument, and it never passes the result
// middleware, so it is redacted here as a tool failure would be there.
func (r *Registry) PrepareToolArguments(name string, args map[string]interface{}) (map[string]interface{}, error) {
	prepared, err := r.prepareToolArguments(name, args)
	return prepared, redactToolFailure(err)
}

func (r *Registry) prepareToolArguments(name string, args map[string]interface{}) (map[string]interface{}, error) {
	if _, ok := preparedToolFromArgs(r, name, args); ok {
		return args, nil
	}
	if _, reserved := args[preparedToolInvocationArg]; reserved {
		return nil, toolArgumentPreparationError(fmt.Errorf("reserved runtime argument: %s", preparedToolInvocationArg))
	}
	r.mu.RLock()
	t, toolOK := r.tools[name]
	compiled, schemaOK := r.schemas[name]
	middleware := append([]ResultMiddleware(nil), r.middleware...)
	r.mu.RUnlock()
	if !toolOK {
		return nil, toolAvailabilityPreparationError(
			fmt.Errorf("tool %s not found", name), "tool_unavailable",
		)
	}
	if schemaOK && compiled.Report.Status == ToolSchemaQuarantined {
		reason := "invalid schema"
		for _, issue := range compiled.Report.Issues {
			if issue.Severity == ToolSchemaError {
				reason = issue.Code + " at " + issue.Path
				break
			}
		}
		return nil, toolAvailabilityPreparationError(
			fmt.Errorf("tool %s unavailable: schema quarantined (%s)", name, reason), "tool_schema_unavailable",
		)
	}
	if !schemaOK {
		return nil, toolAvailabilityPreparationError(
			fmt.Errorf("tool %s unavailable: schema is not registered", name), "tool_schema_unavailable",
		)
	}
	if normalizer, ok := t.(ToolArgumentNormalizer); ok {
		var normalizeErr error
		args, normalizeErr = normalizer.NormalizeArguments(args)
		if normalizeErr != nil {
			return nil, toolArgumentPreparationError(fmt.Errorf("failed to normalize arguments for %s: %w", name, normalizeErr))
		}
	}
	argumentSchema := t.Schema()
	if compatibility, ok := t.(argumentSchemaProvider); ok {
		argumentSchema = compatibility.argumentSchema()
	}
	prepared, err := checkToolArguments(argumentSchema, args, true, true)
	if err != nil {
		return nil, toolArgumentPreparationError(fmt.Errorf("argument validation failed for %s: %w", name, err))
	}
	if err := validateLiteralRuntimePaths(name, prepared); err != nil {
		return nil, toolArgumentPreparationError(err)
	}
	args = prepared
	args[preparedToolInvocationArg] = &preparedToolInvocation{
		registry: r, name: name, tool: t, middleware: middleware,
	}
	return args, nil
}

func toolArgumentPreparationError(err error) error {
	return newStableToolRecoveryError(
		err,
		"tool_arguments_invalid",
		"invalid_input",
		err.Error(),
		"Correct the arguments to match the published tool schema.",
		"preparation",
		"corrected_input",
		"not_dispatched",
		false,
		"inspect_tool_schema",
		"correct_arguments",
	)
}

func toolAvailabilityPreparationError(err error, code string) error {
	return newStableToolRecoveryError(
		err,
		code,
		"blocked_tool_capability",
		err.Error(),
		"Refresh tool discovery or choose another available capability; argument edits cannot restore an unavailable tool.",
		"preparation",
		"different_strategy",
		"not_dispatched",
		false,
		"refresh_tool_catalog",
		"choose_available_tool",
		"report_actionable_blocker",
	)
}

// ToolDefinitions returns all tools as LLM-compatible tool definitions
func (r *Registry) ToolDefinitions() []map[string]interface{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	defs := make([]map[string]interface{}, 0, len(r.tools))
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	exposures := r.effectiveToolExposuresLocked(deferredRolloutEnabled)
	for _, name := range names {
		compiled, ok := r.schemas[name]
		if !ok || compiled.Report.Status == ToolSchemaQuarantined {
			continue
		}
		parameters, err := detachedSchemaMap(compiled.Parameters)
		if err != nil {
			continue
		}
		definition := toolDefinitionFromCompiled(r.tools[name], parameters)
		if metadata, ok := definition["selfmind"].(map[string]interface{}); ok {
			metadata["exposure"] = string(exposures[name])
		}
		defs = append(defs, definition)
	}
	return defs
}

// LookupToolExposure answers ONE tool's catalogue exposure without building the
// full definition list. The availability guard on the tool-dispatch hot path
// needs exactly this question; materializing every definition to answer it ran
// a JSON marshal/unmarshal round trip per registered tool (114 pairs per call
// in this workspace) inside the streaming loop.
//
// known is false for an unregistered or quarantined tool, matching what
// ToolDefinitions omits, so callers keep treating those as "not in the model
// tool surface" rather than as hidden.
func (r *Registry) LookupToolExposure(name string) (ToolExposure, bool) {
	if r == nil {
		return "", false
	}
	name = strings.TrimSpace(name)
	r.mu.RLock()
	defer r.mu.RUnlock()
	tool, ok := r.tools[name]
	if !ok {
		return "", false
	}
	if compiled, ok := r.schemas[name]; !ok || compiled.Report.Status == ToolSchemaQuarantined {
		return "", false
	}
	// While the automatic cohort is code-gated off, a tool's own metadata is the
	// whole answer, so the common path allocates nothing.
	if !deferredRolloutEnabled {
		return ToolMetadataFor(tool).Exposure, true
	}
	return r.effectiveToolExposuresLocked(deferredRolloutEnabled)[name], true
}

// EffectiveToolExposure returns the catalogue policy seen by the model.
// Explicit hidden/deferred metadata always wins. The reviewed external cohort
// remains code-gated until its evidence review enables it.
func (r *Registry) EffectiveToolExposure(name string) ToolExposure {
	if r == nil {
		return ToolExposureHidden
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.effectiveToolExposuresLocked(deferredRolloutEnabled)[strings.TrimSpace(name)]
}

func (r *Registry) effectiveToolExposuresLocked(automaticCohort bool) map[string]ToolExposure {
	exposures := make(map[string]ToolExposure, len(r.tools))
	for name, tool := range r.tools {
		metadata := ToolMetadataFor(tool)
		exposures[name] = metadata.Exposure
	}
	if !automaticCohort {
		return exposures
	}
	for name := range deferredReviewedCohort {
		if _, ok := r.tools[name]; !ok || exposures[name] != ToolExposureDirect {
			continue
		}
		exposures[name] = ToolExposureDeferred
	}
	return exposures
}

func (r *Registry) ensureMaps() {
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	if r.schemas == nil {
		r.schemas = make(map[string]compiledToolSchema)
	}
	if r.generations == nil {
		r.generations = make(map[string]uint64)
	}
}

func (r *Registry) ToolPreparationState(name string) string {
	r.mu.RLock()
	generation := r.generations[name]
	r.mu.RUnlock()
	return fmt.Sprintf("%d", generation)
}

func (r *Registry) schemaAvailabilityError(name string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	compiled, ok := r.schemas[name]
	if !ok || compiled.Report.Status != ToolSchemaQuarantined {
		return nil
	}
	reason := "invalid schema"
	for _, issue := range compiled.Report.Issues {
		if issue.Severity == ToolSchemaError {
			reason = issue.Code + " at " + issue.Path
			break
		}
	}
	return fmt.Errorf("tool %s unavailable: schema quarantined (%s)", name, reason)
}

// ToolSchemaReport returns a stable, detached diagnostic catalogue.
func (r *Registry) ToolSchemaReport() []ToolSchemaReport {
	r.mu.RLock()
	defer r.mu.RUnlock()
	reports := make([]ToolSchemaReport, 0, len(r.schemas))
	exposures := r.effectiveToolExposuresLocked(deferredRolloutEnabled)
	for _, compiled := range r.schemas {
		report := compiled.Report
		report.Exposure = exposures[report.Name]
		report.Issues = append([]ToolSchemaIssue(nil), report.Issues...)
		reports = append(reports, report)
	}
	sort.Slice(reports, func(i, j int) bool { return reports[i].Name < reports[j].Name })
	return reports
}

// ValidateInternalToolSchemas makes built-in schema mistakes a startup error.
// External schemas are isolated at registration and intentionally excluded.
func (r *Registry) ValidateInternalToolSchemas() error {
	for _, report := range r.ToolSchemaReport() {
		if report.Origin == ToolSchemaOriginExternal || report.Status == ToolSchemaActive {
			continue
		}
		reason := "invalid schema"
		if len(report.Issues) > 0 {
			reason = report.Issues[0].Code + " at " + report.Issues[0].Path
		}
		return fmt.Errorf("built-in tool %s schema is not strict: %s", report.Name, reason)
	}
	return nil
}

// ---- Middleware pipeline ----

// Middleware defines a tool execution middleware
type Middleware func(next ToolExecutor) ToolExecutor

// ToolExecutor 执行工具的函数签名
type ToolExecutor func(args map[string]interface{}) (string, error)

// Wrap wraps a handler with middleware chain
func (r *Registry) Wrap(t Tool, mw []Middleware) ToolExecutor {
	typed := make([]ResultMiddleware, len(mw))
	for i, middleware := range mw {
		typed[i] = adaptMiddleware(middleware)
	}
	exec := r.wrapResult(t, typed)
	return func(args map[string]interface{}) (string, error) {
		result, err := exec(args)
		return result.Output, err
	}
}

// Subset returns a registry holding the tools keep admits, dispatched through
// this registry's middleware chain, clarify handler and attribution observer.
// A delegated sub-agent gets fewer tools, never a weaker policy: a bare
// registry would run them past the safety floor, approvals and workspace
// scope. Registering into the subset leaves this registry unchanged.
func (r *Registry) Subset(keep func(name string) bool) *Registry {
	r.mu.RLock()
	var kept []Tool
	for name, t := range r.tools {
		if compiled, ok := r.schemas[name]; ok && compiled.Report.Status == ToolSchemaQuarantined {
			continue
		}
		if keep(name) {
			kept = append(kept, t)
		}
	}
	middleware := append([]ResultMiddleware(nil), r.middleware...)
	clarify, attribution := r.clarifyFn, r.attributionFn
	r.mu.RUnlock()

	sub := NewRegistry()
	for _, t := range kept {
		sub.Register(t)
	}
	sub.middleware = middleware
	sub.clarifyFn = clarify
	sub.attributionFn = attribution
	return sub
}

// UseMiddleware appends a middleware to the global registry
func (r *Registry) UseMiddleware(mw Middleware) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.middleware = append(r.middleware, adaptMiddleware(mw))
}

func (r *Registry) SetClarifyHandler(fn ClarifyHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clarifyFn = fn
}

func (r *Registry) ClarifyHandler() ClarifyHandler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.clarifyFn
}

// Middlewares returns a stable snapshot of the registry middleware chain.
func (r *Registry) Middlewares() []ResultMiddleware {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ResultMiddleware{}, r.middleware...)
}

// ---- Dispatcher ----

// Dispatcher 负责工具的调度（兼容旧接口）
type Dispatcher struct {
	registry *Registry
}

func NewDispatcher() *Dispatcher {
	return &Dispatcher{registry: NewRegistry()}
}

func NewGlobalDispatcher() *Dispatcher {
	return &Dispatcher{registry: globalRegistry}
}

func NewDispatcherWithRegistry(r *Registry) *Dispatcher {
	if r == nil {
		r = NewRegistry()
	}
	return &Dispatcher{registry: r}
}

// Register implements legacy handler-based registration by wrapping into BaseTool
func (d *Dispatcher) Register(name string, handler func(args string) (string, error)) {
	d.registry.Register(&BaseTool{
		name:        name,
		description: fmt.Sprintf("Tool registered as %s", name),
		schema:      ToolSchema{Type: "object"},
		handler: func(args map[string]interface{}) (string, error) {
			b, _ := json.Marshal(args)
			return handler(string(b))
		},
	})
}

// RegisterTool 注册一个 Tool 接口实现
func (d *Dispatcher) RegisterTool(t Tool) {
	d.registry.Register(t)
}

// UnregisterTool removes a tool from this dispatcher's registry.
func (d *Dispatcher) UnregisterTool(name string) {
	d.registry.Unregister(name)
}

// Dispatch 调用已注册的工具，自动执行 middleware 链
func (d *Dispatcher) Dispatch(name string, args map[string]interface{}) (string, error) {
	return d.registry.Dispatch(name, args)
}

// DispatchRaw 兼容旧接口：接收 JSON 字符串，解析后 dispatch
func (d *Dispatcher) DispatchRaw(name string, rawArgs string) (string, error) {
	var args map[string]interface{}
	if rawArgs != "" {
		json.Unmarshal([]byte(rawArgs), &args)
	}
	return d.Dispatch(name, args)
}

// RegisterSkill 动态注册新生成的技能（兼容旧接口）
func (d *Dispatcher) RegisterSkill(name string, handler func(args string) (string, error)) {
	d.Register(name, handler)
}

// CoerceArgs 将动态类型强制转换为 tool schema 声明的类型
func (d *Dispatcher) CoerceArgs(toolName string, args map[string]interface{}) (map[string]interface{}, error) {
	t, ok := d.registry.Get(toolName)
	if !ok {
		return nil, fmt.Errorf("tool %s not found", toolName)
	}
	return CoerceArgs(t.Schema(), args)
}

// ToolExists checks if a tool is registered
func (d *Dispatcher) ToolExists(name string) bool {
	if err := d.registry.schemaAvailabilityError(name); err != nil {
		return false
	}
	_, ok := d.registry.Get(name)
	return ok
}

// Subset is Registry.Subset for a dispatcher.
func (d *Dispatcher) Subset(keep func(name string) bool) *Dispatcher {
	return NewDispatcherWithRegistry(d.registry.Subset(keep))
}

// GetTool returns a registered tool by name
func (d *Dispatcher) GetTool(name string) (Tool, bool) {
	return d.registry.Get(name)
}

// ToolExecutionMetadata exposes daemon-owned registry facts to the kernel's
// durable event stream. Model-provided arguments cannot override this view.
func (d *Dispatcher) ToolExecutionMetadata(name string, args map[string]interface{}) kernel.ToolExecutionMetadata {
	var t Tool
	prepared, preparedOK := preparedToolFromArgs(d.registry, name, args)
	if preparedOK {
		t = prepared.tool
	}
	if t == nil {
		t, _ = d.registry.Get(name)
	}
	ok := t != nil
	if !ok {
		return kernel.ToolExecutionMetadata{Origin: string(ToolSchemaOriginExternal), RiskLevel: string(ToolRiskHigh)}
	}
	policy := executionPolicyForCall(t, args)
	classifiedArgs := make(map[string]interface{}, len(args)+2)
	for key, value := range args {
		classifiedArgs[key] = value
	}
	classifiedArgs[toolExecutionPolicyArg] = policy
	classifiedArgs["_tool_name"] = name
	annotateEffectiveSandboxMode(classifiedArgs)
	// A completed execution records its actual plan mode. It is stronger than
	// the preflight prediction and prevents a runtime host fallback from being
	// published as isolated evidence.
	if actual := SandboxMode(strings.ToLower(strings.TrimSpace(stringArg(classifiedArgs, "_sandbox_mode")))); actual == SandboxHost || actual == SandboxIsolated {
		classifiedArgs["_effective_sandbox_mode"] = string(actual)
	}
	projectRoot := ""
	if scope, ok := currentExecutionScopeAny(classifiedArgs); ok {
		projectRoot = approvalProjectRoot("", scope, classifiedArgs)
	}
	dangerous, _ := dangerousToolCall(projectRoot, name, classifiedArgs)
	classes := operationClassesFor(name, classifiedArgs, dangerous)
	classes = uniqueOperationClasses(classes)
	classNames := make([]string, 0, len(classes))
	observation := false
	for _, class := range classes {
		classNames = append(classNames, string(class))
		// operationClassesFor marks an exec call observe only when the
		// deterministic proof holds, wherever the command will run.
		observation = observation || (class == OpClassObserve && isExecTool(name))
	}
	// A marked external read is a look, not work. Its replay stays governed by
	// the external origin's retry class.
	observation = observation || policy.ReadOnlyMarkedBy != ""
	return kernel.ToolExecutionMetadata{
		Origin: string(policy.Origin), Category: policy.Category,
		RiskLevel: string(policy.Risk), ReadOnly: policy.ReadOnly,
		OperationClasses: classNames, ObservationOnly: observation,
		BookkeepingOnly: policy.BookkeepingOnly,
	}
}

func (d *Dispatcher) SupportsParallelTool(name string) bool {
	t, ok := d.registry.Get(name)
	if !ok {
		return false
	}
	return ToolMetadataFor(t).SupportsParallel
}

// SupportsParallelToolCall answers for one call of a batch: args carry its
// trusted runtime scope, so an external tool the call's person or the
// operator marked read-only may join a read-only batch.
func (d *Dispatcher) SupportsParallelToolCall(name string, args map[string]interface{}) bool {
	t, ok := d.registry.Get(name)
	if !ok {
		return false
	}
	return ToolMetadataFor(t).SupportsParallel || executionPolicyForCall(t, args).ReadOnlyMarkedBy != ""
}

// ListTools returns all registered tool names
func (d *Dispatcher) ListTools() []string {
	return d.registry.List()
}

// GetToolDefinitions returns all tools as LLM tool definitions
func (d *Dispatcher) GetToolDefinitions() []map[string]interface{} {
	return d.registry.ToolDefinitions()
}

// ResolveToolExposure is the optional single-lookup capability the kernel's
// dispatch-time availability guard prefers over materializing the whole
// catalogue. Returning known=false lets the caller fall back to its previous
// behaviour for unregistered names.
func (d *Dispatcher) ResolveToolExposure(name string) (exposure string, known bool) {
	if d == nil {
		return "", false
	}
	value, ok := d.registry.LookupToolExposure(name)
	if !ok {
		return "", false
	}
	return string(value), true
}

func (d *Dispatcher) ToolSchemaReport() []ToolSchemaReport {
	return d.registry.ToolSchemaReport()
}

func (d *Dispatcher) ValidateInternalToolSchemas() error {
	return d.registry.ValidateInternalToolSchemas()
}

// InjectMiddleware adds a middleware to the dispatcher (for Approval/Auth chain)
func (d *Dispatcher) InjectMiddleware(mw Middleware) {
	d.registry.UseMiddleware(mw)
}

func (d *Dispatcher) InjectClarifyHandler(fn ClarifyHandler) {
	d.registry.SetClarifyHandler(fn)
}

// InjectSessionSearch 将 memory 模块的 searchFn 注入到 SessionSearchTool
func (d *Dispatcher) InjectSessionSearch(fn func(query string, limit int) (interface{}, error)) {
	t, ok := d.registry.Get("session_search")
	if !ok {
		return
	}
	if sst, ok := t.(*SessionSearchTool); ok {
		sst.RegisterSearchFn(fn)
	}
}

func (d *Dispatcher) InjectSessionAccess(
	searchFn func(query string, limit int) (interface{}, error),
	recentFn func(limit int) (interface{}, error),
	messagesFn func(sessionID string, aroundMessageID, window int) (interface{}, error),
) {
	t, ok := d.registry.Get("session_search")
	if !ok {
		return
	}
	if sst, ok := t.(*SessionSearchTool); ok {
		sst.RegisterAccessFns(searchFn, recentFn, messagesFn)
	}
}

func (d *Dispatcher) InjectTenantSessionAccess(
	searchFn func(tenantID, query string, limit int) (interface{}, error),
	recentFn func(tenantID string, limit int) (interface{}, error),
	messagesFn func(tenantID, sessionID string, aroundMessageID, window int) (interface{}, error),
) {
	t, ok := d.registry.Get("session_search")
	if !ok {
		return
	}
	if sst, ok := t.(*SessionSearchTool); ok {
		sst.RegisterTenantAccessFns(searchFn, recentFn, messagesFn)
	}
}

// InjectDelegateFn 将 delegate_fn 注入到 DelegateTool
func (d *Dispatcher) InjectDelegateFn(fn func(context.Context, string, string, []string) (string, llm.UsageStats, error)) {
	t, ok := d.registry.Get("delegate_task")
	if !ok {
		return
	}
	if dt, ok := t.(*DelegateTool); ok {
		dt.RegisterDelegateFn(fn)
	}
}

// InjectVisionLLM 将视觉分析所需的 LLM 接口注入到 VisionTool
func (d *Dispatcher) InjectDelegateBatchFn(fn func(context.Context, []DelegateTaskSpec) ([]DelegateTaskResult, error)) {
	t, ok := d.registry.Get("delegate_task")
	if !ok {
		return
	}
	if dt, ok := t.(*DelegateTool); ok {
		dt.RegisterBatchDelegateFn(fn)
	}
}

func (d *Dispatcher) InjectVisionLLM(provider VisionLLM) {
	t, ok := d.registry.Get("vision_analyze")
	if !ok {
		return
	}
	if vt, ok := t.(*VisionTool); ok {
		RegisterVisionTool(vt, provider)
	}
}

// ParseToolCalls 从 LLM 响应文本中提取 [TOOL:name] 格式的工具调用
func ParseToolCalls(text string) []string {
	var calls []string
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		if strings.Contains(line, "[TOOL:") {
			idx := strings.Index(line, "[TOOL:")
			rest := line[idx+6:]
			if idx := strings.Index(rest, "]"); idx >= 0 {
				calls = append(calls, strings.TrimSpace(rest[:idx]))
			}
		}
	}
	return calls
}
