package model

import (
	"fmt"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

type ProxyDefinition struct {
	Name string `json:"name"`
	Type string `json:"type"`

	TCP    *v1.TCPProxyConfig    `json:"tcp,omitempty"`
	UDP    *v1.UDPProxyConfig    `json:"udp,omitempty"`
	HTTP   *v1.HTTPProxyConfig   `json:"http,omitempty"`
	HTTPS  *v1.HTTPSProxyConfig  `json:"https,omitempty"`
	TCPMux *v1.TCPMuxProxyConfig `json:"tcpmux,omitempty"`
	STCP   *v1.STCPProxyConfig   `json:"stcp,omitempty"`
	SUDP   *v1.SUDPProxyConfig   `json:"sudp,omitempty"`
	XTCP   *v1.XTCPProxyConfig   `json:"xtcp,omitempty"`
}

func (p *ProxyDefinition) Validate(pathName string, isUpdate bool) error {
	return validateDefinition("proxy", p.Name, p.Type, pathName, isUpdate, IsProxyType, p.activeBlock)
}

func (p *ProxyDefinition) ToConfigurer() (v1.ProxyConfigurer, error) {
	cfg := p.activeBlock().cfg
	if cfg == nil {
		return nil, blockCountError("proxy")
	}
	base := cfg.GetBaseConfig()
	base.Name, base.Type = p.Name, p.Type
	return cfg, nil
}

func ProxyDefinitionFromConfigurer(cfg v1.ProxyConfigurer) (ProxyDefinition, error) {
	if cfg == nil {
		return ProxyDefinition{}, fmt.Errorf("proxy config is nil")
	}

	base := cfg.GetBaseConfig()
	payload := ProxyDefinition{Name: base.Name, Type: base.Type}
	switch c := cfg.(type) {
	case *v1.TCPProxyConfig:
		payload.TCP = c
	case *v1.UDPProxyConfig:
		payload.UDP = c
	case *v1.HTTPProxyConfig:
		payload.HTTP = c
	case *v1.HTTPSProxyConfig:
		payload.HTTPS = c
	case *v1.TCPMuxProxyConfig:
		payload.TCPMux = c
	case *v1.STCPProxyConfig:
		payload.STCP = c
	case *v1.SUDPProxyConfig:
		payload.SUDP = c
	case *v1.XTCPProxyConfig:
		payload.XTCP = c
	default:
		return ProxyDefinition{}, fmt.Errorf("unsupported proxy configurer type %T", cfg)
	}

	return payload, nil
}

func (p *ProxyDefinition) activeBlock() (block definitionBlock[v1.ProxyConfigurer]) {
	if p.TCP != nil {
		block.add("tcp", p.TCP)
	}
	if p.UDP != nil {
		block.add("udp", p.UDP)
	}
	if p.HTTP != nil {
		block.add("http", p.HTTP)
	}
	if p.HTTPS != nil {
		block.add("https", p.HTTPS)
	}
	if p.TCPMux != nil {
		block.add("tcpmux", p.TCPMux)
	}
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

func IsProxyType(typ string) bool {
	switch typ {
	case "tcp", "udp", "http", "https", "tcpmux", "stcp", "sudp", "xtcp":
		return true
	default:
		return false
	}
}
