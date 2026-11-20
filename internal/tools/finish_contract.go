package tools

// Only semantic inputs belong on the normal completion surface. Runtime facts
// (files, checks, completed steps) already have durable projections. Remaining
// work and risks are optional Main judgments, not copies of the final reply.
func finishModelSchema(legacy ToolSchema) ToolSchema {
	properties := make(map[string]PropertyDef)
	for _, name := range []string{"status", "final_response", "plan_patch", "assessments", "next_steps", "risks"} {
		properties[name] = legacy.Properties[name]
	}
	properties["status"] = PropertyDef{Type: "string", Enum: []string{"done", "blocked", "failed", "waiting_external", "waiting_user"}, Description: "Main's stopping outcome for this Run. Necessary unfinished work prevents done; waiting requires an honest handoff."}
	properties["final_response"] = PropertyDef{Type: "string", Description: "Complete final reply. Written once, durably saved and shown after acceptance. Prose alone proves neither completion nor authority."}
	properties["next_steps"] = PropertyDef{Type: "array", Description: "Necessary remaining work or a handoff, when needed. Do not repeat the reply.", Items: &PropertyDef{Type: "string"}}
	properties["risks"] = PropertyDef{Type: "array", Description: "Unresolved risks needed for continuation, when any. Do not repeat the reply.", Items: &PropertyDef{Type: "string"}}
	return ToolSchema{Type: "object", AdditionalProperties: rejectAdditionalProperties(), Required: []string{"status", "final_response"}, Properties: properties}
}

func (t *FinishRunTool) argumentSchema() ToolSchema { return t.legacySchema }

func (t *FinishRunTool) NormalizeArguments(args map[string]interface{}) (map[string]interface{}, error) {
	if args == nil {
		return nil, nil
	}
	_, hasExplanation := args["explanation"].(string)
	normalizedAssessments, changedAssessments := normalizeEchoedAssessmentFields(args["assessments"])
	if !hasExplanation && !changedAssessments {
		return args, nil
	}
	cloned := make(map[string]interface{}, len(args))
	for k, v := range args {
		if k == "explanation" && hasExplanation {
			continue
		}
		cloned[k] = v
	}
	if changedAssessments {
		cloned["assessments"] = normalizedAssessments
	}
	return cloned, nil
}

func normalizeEchoedAssessmentFields(raw interface{}) ([]interface{}, bool) {
	items, ok := raw.([]interface{})
	if !ok || len(items) == 0 {
		return nil, false
	}
	var out []interface{}
	changed := false
	for i, item := range items {
		m, isMap := item.(map[string]interface{})
		if !isMap {
			if changed {
				out[i] = item
			}
			continue
		}
		strip := false
		for _, key := range []string{"target", "criterion", "plan_criterion", "cwd", "run_id"} {
			if _, isStr := m[key].(string); isStr {
				strip = true
				break
			}
		}
		if !strip {
			continue
		}
		if !changed {
			out = make([]interface{}, len(items))
			copy(out, items[:i])
			changed = true
		}
		clonedItem := make(map[string]interface{}, len(m))
		for k, v := range m {
			switch k {
			case "target", "criterion", "plan_criterion", "cwd", "run_id":
				if _, isStr := v.(string); isStr {
					continue
				}
			}
			clonedItem[k] = v
		}
		out[i] = clonedItem
	}
	if changed {
		for i := range items {
			if out[i] == nil {
				out[i] = items[i]
			}
		}
	}
	return out, changed
}
