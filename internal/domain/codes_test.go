package domain

import "testing"

// Invariant: every error code constant must be listed in KnownCodes, which
// mirrors the PRD §6.3 table plus documented additions. This prevents ad-hoc
// codes from drifting in without a PRD update.
func TestErrorCodesAreInKnownCodes(t *testing.T) {
	all := []string{
		CodeEndpointUnavailable, CodeEndpointGone, CodeAgentStale,
		CodeTaskNotFound, CodeAlreadyTerminal, CodeDecisionUnavailable,
		CodeNoGoodMatch, CodeAlreadyExists, CodeInvalidAgentID,
		CodeAgentNotFound, CodeAuthRequired, CodeRequestCanceled,
	}
	for _, c := range all {
		if !KnownCodes[c] {
			t.Errorf("code %q missing from KnownCodes; update PRD §6.3 and KnownCodes", c)
		}
	}
}
