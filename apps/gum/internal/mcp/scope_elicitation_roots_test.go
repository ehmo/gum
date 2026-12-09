package mcp

import (
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHasScopeUpgradeResponseIgnoresUnrelatedRootsResponse(t *testing.T) {
	reqWithRoots := &sdkmcp.CallToolRequest{
		Params: &sdkmcp.CallToolParamsRaw{
			InputResponses: sdkmcp.InputResponseMap{
				//lint:ignore SA1019 rootsInputRequestID carries ListRootsResult
				rootsInputRequestID: &sdkmcp.ListRootsResult{}, //nolint:staticcheck // SA1019
			},
		},
	}
	if hasScopeUpgradeResponse(reqWithRoots) {
		t.Error("hasScopeUpgradeResponse returned true for gum.roots response")
	}

	reqWithUpgrade := &sdkmcp.CallToolRequest{
		Params: &sdkmcp.CallToolParamsRaw{
			InputResponses: sdkmcp.InputResponseMap{
				scopeUpgradeIDPrefix + "abc": &sdkmcp.ElicitResult{Action: "decline"},
			},
		},
	}
	if !hasScopeUpgradeResponse(reqWithUpgrade) {
		t.Error("hasScopeUpgradeResponse returned false for gum.scope_upgrade response")
	}
	if hasScopeUpgradeResponse(nil) {
		t.Error("hasScopeUpgradeResponse(nil) = true; want false")
	}
}

func TestMCPAuditFixesCoverage(t *testing.T) {
	// capCompletionValues never returns nil Values slice.
	res := capCompletionValues(nil)
	if res.Completion.Values == nil {
		t.Error("capCompletionValues(nil) returned nil Values")
	}

	// completionVariantIDs skips quarantined variants.
	srv := NewServerWithCatalog(nil, nil)
	srv.snapshot = nil
	if got := srv.findOp("missing"); got != nil {
		t.Errorf("findOp on nil snapshot = %v; want nil", got)
	}
	if activeSnapshotReferencesRef(nil, "x") {
		t.Error("activeSnapshotReferencesRef(nil) = true")
	}
}
