package httpapi

import "selfmind/internal/control"

func taskWorkKeys(values ...string) map[string]struct{} {
	return control.TaskWorkKeys(values...)
}

// uniqueTaskWorkKey returns a key only when the evidence names exactly one.
// Ambiguous multi-ticket turns remain under model/human governance.
func uniqueTaskWorkKey(values ...string) string {
	return control.UniqueTaskWorkKey(values...)
}
