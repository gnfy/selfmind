package verification

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Mutation contains runtime-observed changes, including partial failed writes.
type Mutation struct {
	Path       string
	FinishedAt int64
	ToolCallID string
}

func RelevantMutationAt(check Check, mutations []Mutation) int64 {
	mutation, _ := RelevantMutation(check, mutations)
	return mutation.FinishedAt
}

// RelevantMutation uses the same conservative input rule for verdicts and diagnostics.
func RelevantMutation(check Check, mutations []Mutation) (Mutation, bool) {
	latest := Mutation{}
	for _, mutation := range mutations {
		affected := true
		if check.Binding != nil && filepath.IsAbs(mutation.Path) && isReleaseAuditRecordPath(mutation.Path) {
			// Writing or updating release stage/audit records under .release/,
			// /releases/, or *.evidence.json does not mutate build/service/deployment
			// inputs and should not mark prior verification checks stale.
			affected = false
		} else if ValidBinding(check.Binding) && check.Binding.Version >= 2 && check.Binding.LocalDependencies != nil && len(check.Binding.UnresolvedLocalDependencies) == 0 && filepath.IsAbs(mutation.Path) {
			affected = false
			dependencies := append(append([]string(nil), (*check.Binding.LocalDependencies)...), check.Binding.ResolvedLocalDependencies...)
			for _, dependency := range dependencies {
				// Missing/invalid persisted input identities remain conservative.
				if !filepath.IsAbs(dependency) || overlapsPath(dependency, mutation.Path) {
					affected = true
					break
				}
			}
		}
		if affected && mutation.FinishedAt > latest.FinishedAt {
			latest = mutation
		}
	}
	return latest, latest.FinishedAt > 0
}

func isReleaseAuditRecordPath(path string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(path))
	return strings.Contains(cleaned, "/.release/") || strings.HasSuffix(cleaned, "/.release") ||
		strings.Contains(cleaned, "/releases/") || strings.HasSuffix(cleaned, "/releases") ||
		strings.HasSuffix(cleaned, ".evidence.json")
}

func overlapsPath(a, b string) bool {
	contains := func(root, target string) bool {
		rel, err := filepath.Rel(root, target)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return contains(a, b) || contains(b, a)
}

func StateWithMutations(mutations []Mutation, checks []Check) (string, string) {
	// Static observations support Main's investigation findings, never an
	// executable verification verdict, even after explicit adoption.
	executed := make([]Check, 0, len(checks))
	for _, check := range checks {
		if check.Observation == nil || check.Observation.Kind != "file" {
			executed = append(executed, check)
		}
	}
	checks = executed
	latest := RelevantMutationAt(Check{}, mutations)
	status, summary := state(latest, checks, func(check Check) int64 { return RelevantMutationAt(check, mutations) })
	if status == "stale" {
		var gaps []string
		latestChecks := Latest(checks)
		affectedAt := func(check Check) int64 { return RelevantMutationAt(check, mutations) }
		for _, check := range latestChecks {
			if check.StartedAt >= affectedAt(check) || stepCheckSupersededByFreshPass(check, latestChecks, affectedAt) {
				continue
			}
			target := "undeclared inputs"
			if check.Binding != nil {
				target = check.Binding.Target
			}
			if r := []rune(target); len(r) > 200 {
				target = string(r[:200]) + "…"
			}
			gaps = append(gaps, fmt.Sprintf("%s: %s (target %q)", check.ToolCallID, mutationDiagnostic(check, mutations), target))
			if len(gaps) == 4 {
				break
			}
		}
		summary += " Recheck: " + strings.Join(gaps, "; ") + "."
	}
	if status != "passed" {
		summary += Blockers(mutations, checks)
	}
	return status, summary
}

func mutationDiagnostic(check Check, mutations []Mutation) string {
	mutation, ok := RelevantMutation(check, mutations)
	if !ok {
		return "mutation source unavailable"
	}
	path := []rune(mutation.Path)
	if len(path) > 120 {
		path = append(path[:120], '…')
	}
	description := fmt.Sprintf("invalidated by path=%q at_unix_nano=%d", string(path), mutation.FinishedAt)
	if mutation.ToolCallID != "" {
		description += fmt.Sprintf(" tool_call_id=%q", mutation.ToolCallID)
	}
	if check.Binding == nil || check.Binding.LocalDependencies == nil {
		description += "; local_dependencies omitted: all workspace changes apply"
	}
	return description
}
