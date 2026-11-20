package kernel

import (
	"strings"
	"testing"
)

func TestSkillPagingExplainsTokenOnlyBudget(t *testing.T) {
	body := strings.Repeat("中文说明", 200)
	result := BuildSkillMainDeliveryWithinBudget(body, 10000, 80)
	if result.Mode != SkillDeliveryModePaged || !strings.Contains(result.Content, "estimated-token limit") || strings.Contains(result.Content, "exceeds this activation's 10000-byte") {
		t.Fatalf("misleading paging reason: %s", result.Content)
	}
}
