package model

import (
	"testing"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestDefinitionMissingBlock(t *testing.T) {
	p := ProxyDefinition{Name: "p", Type: "tcp"}
	if cfg, err := p.ToConfigurer(); cfg != nil || err == nil || err.Error() != "exactly one proxy type block is required" {
		t.Fatalf("missing proxy block: got (%v, %v)", cfg, err)
	}
	v := VisitorDefinition{Name: "v", Type: "stcp"}
	if cfg, err := v.ToConfigurer(); cfg != nil || err == nil || err.Error() != "exactly one visitor type block is required" {
		t.Fatalf("missing visitor block: got (%v, %v)", cfg, err)
	}
}

func TestVisitorDefinitionTypeBlocks(t *testing.T) {
	v := VisitorDefinition{Name: "v", Type: "stcp", SUDP: &v1.SUDPVisitorConfig{}}
	if err := v.Validate("v", true); err == nil || err.Error() != `visitor type block "sudp" does not match type "stcp"` {
		t.Fatalf("mismatched block: %v", err)
	}
	v.XTCP = &v1.XTCPVisitorConfig{}
	if err := v.Validate("v", true); err == nil || err.Error() != "exactly one visitor type block is required" {
		t.Fatalf("multiple blocks: %v", err)
	}

	// Direct conversion uses the last populated block even without validation.
	cfg, err := v.ToConfigurer()
	if err != nil || cfg != v.XTCP || v.XTCP.Name != v.Name || v.XTCP.Type != v.Type {
		t.Fatalf("unexpected conversion: got (%v, %v)", cfg, err)
	}
}
