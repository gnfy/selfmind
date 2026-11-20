package tools

import "selfmind/internal/platform/textutil"

// Bound complete quotations generously enough to retain numbered proposals and
// their qualifications. Any omitted evidence is explicit, including an earlier
// layer's omission; downstream prompt construction cannot silently erase it.
const approvalQuotationBytes = 16 * 1024
const approvalEvidenceBytes = 48 * 1024

func BoundApprovalEvidence(intent RunIntentSnapshot) RunIntentSnapshot {
	remaining := approvalEvidenceBytes
	bound := func(value string) string {
		limit := min(approvalQuotationBytes, remaining)
		if len(value) > limit {
			intent.AuthorizationEvidenceIncomplete = true
			value = textutil.TruncateBytes(value, limit)
		}
		remaining -= len(value)
		return value
	}
	intent.RawUserText = bound(intent.RawUserText)
	intent.PriorAssistantOffer = bound(intent.PriorAssistantOffer)
	intent.AddedRequirements = append([]string(nil), intent.AddedRequirements...)
	for i := range intent.AddedRequirements {
		intent.AddedRequirements[i] = bound(intent.AddedRequirements[i])
	}
	intent.AuthorizationEvidence = append([]AuthorizationEvidence(nil), intent.AuthorizationEvidence...)
	if len(intent.AuthorizationEvidence) > MaxAuthorizationEvidence {
		intent.AuthorizationEvidence = intent.AuthorizationEvidence[:MaxAuthorizationEvidence]
		intent.AuthorizationEvidenceIncomplete = true
	}
	for i := range intent.AuthorizationEvidence {
		intent.AuthorizationEvidence[i].UserText = bound(intent.AuthorizationEvidence[i].UserText)
		intent.AuthorizationEvidence[i].AcceptedOffer = bound(intent.AuthorizationEvidence[i].AcceptedOffer)
	}
	// Keep the original quotation budget independent; never hide truncation of
	// clarification evidence or let it displace current user restrictions.
	remaining = 16 * 1024
	intent.ClarifyExchanges = append([]ClarifyExchange(nil), intent.ClarifyExchanges...)
	if len(intent.ClarifyExchanges) > MaxClarifyExchanges {
		intent.ClarifyExchanges = intent.ClarifyExchanges[len(intent.ClarifyExchanges)-MaxClarifyExchanges:]
		intent.AuthorizationEvidenceIncomplete = true
	}
	for i := range intent.ClarifyExchanges {
		x := &intent.ClarifyExchanges[i]
		x.Question, x.Answer = bound(x.Question), bound(x.Answer)
		x.Options = append([]string(nil), x.Options...)
		if len(x.Options) > 16 {
			x.Options = x.Options[:16]
			intent.AuthorizationEvidenceIncomplete = true
		}
		for j := range x.Options {
			x.Options[j] = bound(x.Options[j])
		}
	}
	return intent
}
