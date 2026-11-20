package kernel

import (
	"context"
	"encoding/json"

	"selfmind/internal/kernel/llm"
)

// Fold only recorded resume lineage, never a workspace, Thread label, work
// key, or similarity guess. Full stored records remain available to search.
func boundedHistoryMessagesForContext(ctx context.Context, blobs [][]byte) []llm.Message {
	runtime, _ := TaskRuntimeContextFromContext(ctx)
	lineage := make(map[string]bool, len(runtime.SpineLineageRunIDs))
	for _, id := range runtime.SpineLineageRunIDs {
		lineage[id] = true
	}
	superseded := make(map[string]SupersededSpineRun, len(runtime.SupersededSpineRuns))
	for oldRunID, repl := range runtime.SupersededSpineRuns {
		if oldRunID != "" && repl.LatestRunID != "" && oldRunID != repl.LatestRunID {
			superseded[oldRunID] = repl
		}
	}
	for _, hint := range runtime.WorkContinuityHints {
		if hint.RunID == "" || len(hint.LineageRunIDs) < 2 {
			continue
		}
		chainRoot := hint.LineageRunIDs[len(hint.LineageRunIDs)-1]
		for _, ancestorID := range hint.LineageRunIDs[1:] {
			if ancestorID == "" || ancestorID == hint.RunID {
				continue
			}
			if _, exists := superseded[ancestorID]; !exists {
				superseded[ancestorID] = SupersededSpineRun{
					LatestRunID:  hint.RunID,
					LatestStatus: hint.RunStatus,
					ChainID:      chainRoot,
				}
			}
		}
	}
	seen := make(map[string]int)
	selected := make([][]byte, 0, composerSpineTailEntries)
	for _, blob := range blobs { // latest first: the last result represents its chain
		entry, ok := parseSpineEntry(blob)
		if !ok {
			selected = append(selected, blob)
			continue
		}
		if !lineage[entry.RunID] {
			if repl, ok := superseded[entry.RunID]; ok {
				if (entry.ChainID == "" || entry.ChainID == entry.RunID) && repl.ChainID != "" {
					entry.ChainID = repl.ChainID
				}
				entry.RunID = repl.LatestRunID
				if repl.LatestStatus != "" {
					entry.Outcome = repl.LatestStatus
				}
				blob, _ = json.Marshal(entry)
			}
		}
		chain := entry.ChainID
		if lineage[entry.RunID] {
			chain = runtime.SpineChainID
		}
		if chain == "" {
			chain = entry.RunID
		} // unknown legacy edges remain distinct
		if index, found := seen[chain]; chain != "" && found {
			latest, _ := parseSpineEntry(selected[index])
			latest.FoldedTurns++
			if entry.User != "" {
				latest.EarlierUser, latest.EarlierObservedAt = entry.User, entry.ObservedAt
			}
			selected[index], _ = json.Marshal(latest)
			continue
		}
		if chain != "" {
			seen[chain] = len(selected)
		}
		selected = append(selected, blob)
		if len(selected) >= composerSpineTailEntries {
			break
		}
	}
	return boundedHistoryMessages(selected)
}
