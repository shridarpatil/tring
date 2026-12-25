package api

import (
	"testing"

	"github.com/shridarpatil/tring/internal/ivr"
)

func TestValidateCampaignFlowAllowsCondition(t *testing.T) {
	f := &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "c", Type: ivr.NodeCondition},
			{ID: "h", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{{From: "s", To: "c", Condition: "default"}, {From: "c", To: "h", Condition: "default"}},
	}
	if err := validateCampaignFlow(f); err != nil {
		t.Fatalf("validateCampaignFlow: %v", err)
	}
}
