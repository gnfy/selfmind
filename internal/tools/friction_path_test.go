package tools

import (
	"strings"
	"testing"
)

func TestReservedRuntimePlaceholderRejectedDuringPreparation(t *testing.T) {
	r := NewRegistry()
	r.Register(NewWriteFileTool())
	for _, path := range []string{"$SELFMIND_RUN_TMP/report.txt", "${SELFMIND_RUN_TMP}/report.txt"} {
		if _, err := r.prepareToolArguments("write_file", map[string]interface{}{"path": path, "content": "draft"}); err == nil || !strings.Contains(err.Error(), "shell") {
			t.Fatalf("reserved shell placeholder reached dispatch: path=%q err=%v", path, err)
		}
	}
	for _, path := range []string{"$PRICE/report.txt", "report$USD.txt", "literal/$SELFMIND_RUN_TMP-not-a-variable.txt"} {
		if _, err := r.prepareToolArguments("write_file", map[string]interface{}{"path": path, "content": "draft"}); err != nil {
			t.Fatalf("legal literal file name was refused: %v", err)
		}
	}
}

func TestReservedRuntimePlaceholderRejectedInBatchAndLatePatchPaths(t *testing.T) {
	r := NewRegistry()
	r.Register(NewPatchTool())
	r.Register(NewBatchReadTool(nil))
	patch := "*** Begin Patch\n*** Add File: safe.txt\n" + strings.Repeat("+safe\n", approvalSummaryMaxLines+1) + "*** Move File: old.txt -> ${SELFMIND_RUN_TMP}/new.txt\n*** End Patch"
	for _, tc := range []struct {
		name string
		args map[string]interface{}
	}{
		{"patch", map[string]interface{}{"patch": patch}},
		{"batch_read", map[string]interface{}{"operations": []interface{}{map[string]interface{}{"tool": "read_file", "path": "$SELFMIND_RUN_TMP/report.txt"}}}},
	} {
		if _, err := r.prepareToolArguments(tc.name, tc.args); err == nil || !strings.Contains(err.Error(), "shell-only") {
			t.Fatalf("%s placeholder reached approval: %v", tc.name, err)
		}
	}
}
