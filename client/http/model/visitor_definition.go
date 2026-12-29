package model

import (
	"fmt"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

type VisitorDefinition struct {
	Name string `json:"name"`
	Type string `json:"type"`

	STCP *v1.STCPVisitorConfig `json:"stcp,omitempty"`
	SUDP *v1.SUDPVisitorConfig `json:"sudp,omitempty"`
	XTCP *v1.XTCPVisitorConfig `json:"xtcp,omitempty"`
}

func (p *VisitorDefinition) Validate(pathName string, isUpdate bool) error {
	return validateDefinition("visitor", p.Name, p.Type, pathName, isUpdate, IsVisitorType, p.activeBlock)
}

func (p *VisitorDefinition) ToConfigurer() (v1.VisitorConfigurer, error) {
	cfg := p.activeBlock().cfg
	if cfg == nil {
		return nil, blockCountError("visitor")
	}
	base := cfg.GetBaseConfig()
	base.Name, base.Type = p.Name, p.Type
	return cfg, nil
}

func VisitorDefinitionFromConfigurer(cfg v1.VisitorConfigurer) (VisitorDefinition, error) {
	if cfg == nil {
		return VisitorDefinition{}, fmt.Errorf("visitor config is nil")
	}

	base := cfg.GetBaseConfig()
	payload := VisitorDefinition{Name: base.Name, Type: base.Type}
	switch c := cfg.(type) {
	case *v1.STCPVisitorConfig:
		payload.STCP = c
	case *v1.SUDPVisitorConfig:
		payload.SUDP = c
	case *v1.XTCPVisitorConfig:
		payload.XTCP = c
	default:
		return VisitorDefinition{}, fmt.Errorf("unsupported visitor configurer type %T", cfg)
	}

	return payload, nil
}

func (p *VisitorDefinition) activeBlock() (block definitionBlock[v1.VisitorConfigurer]) {
	if p.STCP != nil {
		block.add("stcp", p.STCP)
	}
	if p.SUDP != nil {
		block.add("sudp", p.SUDP)
	}
	if p.XTCP != nil {
		block.add("xtcp", p.XTCP)
	}
	return block
}

func IsVisitorType(typ string) bool {
	switch typ {
	case "stcp", "sudp", "xtcp":
		return true
	default:
		return false
	}
}
