package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// Freeze the original quotation bundle, including correction identities. A
// decision for an earlier snapshot must neither execute nor arm a stale ask.
func approvalIntentGuard(intent RunIntentSnapshot, read func() RunIntentSnapshot) func() bool {
	if read == nil {
		return nil
	}
	expected, err := json.Marshal(intent)
	return func() bool {
		current, currentErr := json.Marshal(read())
		return err == nil && currentErr == nil && bytes.Equal(expected, current)
	}
}

// AuthorizationEvidence is a server-selected quotation from an exact owned
// resume lineage. It informs the judge; it is never a capability or grant.
type AuthorizationEvidence struct {
	RunID         string `json:"run_id"`
	UserText      string `json:"user_text"`
	AcceptedOffer string `json:"accepted_offer,omitempty"`
}

const MaxAuthorizationEvidence = 6

// A model decision is reusable evidence about one action, never an approval
// class. User steering and environment changes invalidate it without parsing
// the user's new words into another rule taxonomy.
func triageDecisionKey(fingerprint string, scope ExecutionScope, intent RunIntentSnapshot, mode ApprovalMode) string {
	if fingerprint == "" {
		return ""
	}
	raw, err := json.Marshal(struct {
		Action, Run, Environment string
		Generation               int64
		Intent                   RunIntentSnapshot
		Mode                     ApprovalMode
		Roots                    []string
	}{fingerprint, scope.RunID, scope.EnvironmentSnapshotID, int64(scope.EnvironmentGeneration), intent, mode, scope.AllowedRoots})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("triage:exact:%x", sum[:])
}

// triageIntentGrantKey binds a human-approved rule/class grant to the current
// Run, environment snapshot/generation, and RunIntentSnapshot. While the user's
// intent and environment remain unchanged inside the same Run, subsequent calls
// matching the human-approved rule or class do not re-trigger semantic review
// LLM calls; any new user steering or environment shift invalidates the key.
func triageIntentGrantKey(grantKey string, scope ExecutionScope, intent RunIntentSnapshot, mode ApprovalMode) string {
	if grantKey == "" || scope.RunID == "" {
		return ""
	}
	raw, err := json.Marshal(struct {
		Grant, Run, Environment string
		Generation              int64
		Intent                  RunIntentSnapshot
		Mode                    ApprovalMode
		Roots                   []string
	}{grantKey, scope.RunID, scope.EnvironmentSnapshotID, int64(scope.EnvironmentGeneration), intent, mode, scope.AllowedRoots})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("triage:grant:%x", sum[:])
}
