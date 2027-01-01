// Copyright 2023 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/samber/lo"
	yamlv3 "go.yaml.in/yaml/v3"
	"gopkg.in/ini.v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/fatedier/frp/pkg/config/legacy"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/config/v1/validation"
	"github.com/fatedier/frp/pkg/msg"
	"github.com/fatedier/frp/pkg/util/jsonx"
	"github.com/fatedier/frp/pkg/util/util"
)

var glbEnvs map[string]string

func init() {
	glbEnvs = make(map[string]string)
	envs := os.Environ()
	for _, env := range envs {
		pair := strings.SplitN(env, "=", 2)
		if len(pair) != 2 {
			continue
		}
		glbEnvs[pair[0]] = pair[1]
	}
}

type Values struct {
	Envs map[string]string // environment vars
}

func GetValues() *Values {
	return &Values{
		Envs: glbEnvs,
	}
}

func DetectLegacyINIFormat(content []byte) bool {
	f, err := ini.Load(content)
	if err != nil {
		return false
	}
	if _, err := f.GetSection("common"); err == nil {
		return true
	}
	return false
}

func DetectLegacyINIFormatFromFile(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return DetectLegacyINIFormat(b)
}

func RenderWithTemplate(in []byte, values *Values) ([]byte, error) {
	tmpl, err := template.New("frp").Funcs(template.FuncMap{
		"parseNumberRange":     parseNumberRange,
		"parseNumberRangePair": parseNumberRangePair,
	}).Parse(string(in))
	if err != nil {
		return nil, err
	}

	buffer := bytes.NewBufferString("")
	if err := tmpl.Execute(buffer, values); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func LoadFileContentWithTemplate(path string, values *Values) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return RenderWithTemplate(b, values)
}

func LoadConfigureFromFile(path string, c any, strict bool) error {
	content, err := LoadFileContentWithTemplate(path, GetValues())
	if err != nil {
		return err
	}
	return LoadConfigure(content, c, strict, detectFormatFromPath(path))
}

// detectFormatFromPath returns a format hint based on the file extension.
func detectFormatFromPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".toml":
		return "toml"
	case ".yaml", ".yml":
		return "yaml"
	case ".json":
		return "json"
	default:
		return ""
	}
}

// parseYAMLWithDotFieldsHandling parses YAML with dot-prefixed fields handling
// This function handles both cases efficiently: with or without dot fields
func parseYAMLWithDotFieldsHandling(content []byte, target any) error {
	var temp any
	if err := yaml.Unmarshal(content, &temp); err != nil {
		return err
	}

	// Remove dot fields if it's a map
	if tempMap, ok := temp.(map[string]any); ok {
		for key := range tempMap {
			if strings.HasPrefix(key, ".") {
				delete(tempMap, key)
			}
		}
	}

	// Convert to JSON and decode with strict validation
	jsonBytes, err := jsonx.Marshal(temp)
	if err != nil {
		return err
	}
	return decodeJSONContent(jsonBytes, target, true)
}

func decodeJSONContent(content []byte, target any, strict bool) error {
	if clientCfg, ok := target.(*v1.ClientConfig); ok {
		decoded, err := v1.DecodeClientConfigJSON(content, v1.DecodeOptions{
			DisallowUnknownFields: strict,
		})
		if err != nil {
			return err
		}
		*clientCfg = decoded
		return nil
	}

	return jsonx.UnmarshalWithOptions(content, target, jsonx.DecodeOptions{
		RejectUnknownMembers: strict,
	})
}

// LoadConfigure loads configuration from bytes and unmarshal into c.
// Now it supports json, yaml and toml format.
// An optional format hint (e.g. "toml", "yaml", "json") can be provided
// to enable better error messages with line number information.
func LoadConfigure(b []byte, c any, strict bool, formats ...string) error {
	format := ""
	if len(formats) > 0 {
		format = formats[0]
	}

	originalBytes := b
	parsedFromTOML := false

	var tomlObj any
	tomlErr := toml.Unmarshal(b, &tomlObj)
	if tomlErr == nil {
		parsedFromTOML = true
		var err error
		b, err = jsonx.Marshal(&tomlObj)
		if err != nil {
			return err
		}
	} else if format == "toml" {
		// File is known to be TOML but has syntax errors.
		return formatTOMLError(tomlErr)
	}

	// If the buffer smells like JSON (first non-whitespace character is '{'), unmarshal as JSON directly.
	if yaml.IsJSONBuffer(b) {
		if err := decodeJSONContent(b, c, strict); err != nil {
			return enhanceDecodeError(err, originalBytes, !parsedFromTOML)
		}
		return nil
	}

	// Handle YAML content
	if strict {
		// In strict mode, always use our custom handler to support YAML merge
		if err := parseYAMLWithDotFieldsHandling(b, c); err != nil {
			return enhanceDecodeError(err, originalBytes, !parsedFromTOML)
		}
		return nil
	}
	// Non-strict mode, parse normally
	return enhanceDecodeError(yaml.Unmarshal(b, c), originalBytes, !parsedFromTOML)
}

// formatTOMLError extracts line/column information from TOML decode errors.
func formatTOMLError(err error) error {
	if decErr, ok := errors.AsType[*toml.DecodeError](err); ok {
		row, col := decErr.Position()
		return fmt.Errorf("toml: line %d, column %d: %s", row, col, decErr.Error())
	}
	if strictErr, ok := errors.AsType[*toml.StrictMissingError](err); ok {
		return strictErr
	}
	return err
}

// enhanceDecodeError tries to add field path and line number information to JSON/YAML decode errors.
func enhanceDecodeError(err error, originalContent []byte, includeLine bool) error {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		if includeLine {
			line := findFieldLineInContent(originalContent, typeErr.Field)
			if line > 0 {
				return fmt.Errorf("line %d: field \"%s\": cannot unmarshal %s into %s", line, typeErr.Field, typeErr.Value, typeErr.Type)
			}
		}
		return fmt.Errorf("field \"%s\": cannot unmarshal %s into %s", typeErr.Field, typeErr.Value, typeErr.Type)
	}
	return err
}

// findFieldLineInContent returns the 1-indexed line of a field in YAML or JSON content,
// or 0 if not found. fieldPath is the path reported by json.UnmarshalTypeError,
// e.g. "webServer.port" or "allowPorts.1.end".
func findFieldLineInContent(content []byte, fieldPath string) int {
	// JSON is parsed as YAML flow style.
	var doc yamlv3.Node
	if err := yamlv3.Unmarshal(content, &doc); err != nil || len(doc.Content) == 0 {
		return 0
	}

	node := doc.Content[0]
	line := 0
	for part := range strings.SplitSeq(fieldPath, ".") {
		if node.Kind == yamlv3.AliasNode {
			node = node.Alias
		}
		key, value := findYAMLChild(node, part)
		if value == nil {
			return 0
		}
		node, line = value, key.Line
	}
	return line
}

// findYAMLChild returns the key and value nodes of a mapping entry. For a sequence
// item, both are the item itself. It returns nil if several keys match, since
// there is no telling which one failed to decode.
func findYAMLChild(node *yamlv3.Node, name string) (key, value *yamlv3.Node) {
	switch node.Kind {
	case yamlv3.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			// encoding/json matches field names case-insensitively.
			if strings.EqualFold(node.Content[i].Value, name) {
				if key != nil {
					return nil, nil
				}
				key, value = node.Content[i], node.Content[i+1]
			}
		}
		return key, value
	case yamlv3.SequenceNode:
		if i, err := strconv.Atoi(name); err == nil && i >= 0 && i < len(node.Content) {
			return node.Content[i], node.Content[i]
		}
	}
	return nil, nil
}

func NewProxyConfigurerFromMsg(m *msg.NewProxy, serverCfg *v1.ServerConfig) (v1.ProxyConfigurer, error) {
	m.ProxyType = util.EmptyOr(m.ProxyType, string(v1.ProxyTypeTCP))

	configurer := v1.NewProxyConfigurerByType(v1.ProxyType(m.ProxyType))
	if configurer == nil {
		return nil, fmt.Errorf("unknown proxy type: %s", m.ProxyType)
	}

	configurer.UnmarshalFromMsg(m)
	configurer.Complete()

	if err := validation.ValidateProxyConfigurerForServer(configurer, serverCfg); err != nil {
		return nil, err
	}
	return configurer, nil
}

func LoadServerConfig(path string, strict bool) (*v1.ServerConfig, bool, error) {
	var (
		svrCfg         *v1.ServerConfig
		isLegacyFormat bool
	)
	// detect legacy ini format
	if DetectLegacyINIFormatFromFile(path) {
		content, err := legacy.GetRenderedConfFromFile(path)
		if err != nil {
			return nil, true, err
		}
		legacyCfg, err := legacy.UnmarshalServerConfFromIni(content)
		if err != nil {
			return nil, true, err
		}
		svrCfg = legacy.Convert_ServerCommonConf_To_v1(&legacyCfg)
		isLegacyFormat = true
	} else {
		svrCfg = &v1.ServerConfig{}
		if err := LoadConfigureFromFile(path, svrCfg, strict); err != nil {
			return nil, false, err
		}
	}
	if svrCfg != nil {
		if err := svrCfg.Complete(); err != nil {
			return nil, isLegacyFormat, err
		}
	}
	return svrCfg, isLegacyFormat, nil
}

// ClientConfigLoadResult contains the result of loading a client configuration file.
type ClientConfigLoadResult struct {
	// Common contains the common client configuration.
	Common *v1.ClientCommonConfig

	// Proxies contains proxy configurations from inline [[proxies]] and includeConfigFiles.
	// These are NOT completed (user prefix not added).
	Proxies []v1.ProxyConfigurer

	// Visitors contains visitor configurations from inline [[visitors]] and includeConfigFiles.
	// These are NOT completed.
	Visitors []v1.VisitorConfigurer

	// IsLegacyFormat indicates whether the config file is in legacy INI format.
	IsLegacyFormat bool
}

// LoadClientConfigResult loads and parses a client configuration file.
// It returns the raw configuration without completing proxies/visitors.
// The caller should call Complete on the configs manually for legacy behavior.
func LoadClientConfigResult(path string, strict bool) (*ClientConfigLoadResult, error) {
	result := &ClientConfigLoadResult{
		Proxies:  make([]v1.ProxyConfigurer, 0),
		Visitors: make([]v1.VisitorConfigurer, 0),
	}

	if DetectLegacyINIFormatFromFile(path) {
		legacyCommon, legacyProxyCfgs, legacyVisitorCfgs, err := legacy.ParseClientConfig(path)
		if err != nil {
			return nil, err
		}
		result.Common = legacy.Convert_ClientCommonConf_To_v1(&legacyCommon)
		for _, c := range legacyProxyCfgs {
			result.Proxies = append(result.Proxies, legacy.Convert_ProxyConf_To_v1(c))
		}
		for _, c := range legacyVisitorCfgs {
			result.Visitors = append(result.Visitors, legacy.Convert_VisitorConf_To_v1(c))
		}
		result.IsLegacyFormat = true
	} else {
		allCfg := v1.ClientConfig{}
		if err := LoadConfigureFromFile(path, &allCfg, strict); err != nil {
			return nil, err
		}
		result.Common = &allCfg.ClientCommonConfig
		for _, c := range allCfg.Proxies {
			result.Proxies = append(result.Proxies, c.ProxyConfigurer)
		}
		for _, c := range allCfg.Visitors {
			result.Visitors = append(result.Visitors, c.VisitorConfigurer)
		}
	}

	// Load additional config from includes.
	// legacy ini format already handle this in ParseClientConfig.
	if len(result.Common.IncludeConfigFiles) > 0 && !result.IsLegacyFormat {
		extProxyCfgs, extVisitorCfgs, err := LoadAdditionalClientConfigs(result.Common.IncludeConfigFiles, result.IsLegacyFormat, strict)
		if err != nil {
			return nil, err
		}
		result.Proxies = append(result.Proxies, extProxyCfgs...)
		result.Visitors = append(result.Visitors, extVisitorCfgs...)
	}

	// Complete the common config
	if result.Common != nil {
		if err := result.Common.Complete(); err != nil {
			return nil, err
		}
	}

	if err := validateNoDuplicateNames(result.Proxies, result.Visitors); err != nil {
		return nil, err
	}

	return result, nil
}

func LoadClientConfig(path string, strict bool) (
	*v1.ClientCommonConfig,
	[]v1.ProxyConfigurer,
	[]v1.VisitorConfigurer,
	bool, error,
) {
	result, err := LoadClientConfigResult(path, strict)
	if err != nil {
		return nil, nil, nil, result != nil && result.IsLegacyFormat, err
	}

	proxyCfgs := result.Proxies
	visitorCfgs := result.Visitors

	proxyCfgs, visitorCfgs = FilterClientConfigurers(result.Common, proxyCfgs, visitorCfgs)
	proxyCfgs = CompleteProxyConfigurers(proxyCfgs)
	visitorCfgs = CompleteVisitorConfigurers(visitorCfgs)
	return result.Common, proxyCfgs, visitorCfgs, result.IsLegacyFormat, nil
}

// validateNoDuplicateNames rejects proxies or visitors that share a name. They are
// keyed by name in the config sources, so a duplicate would otherwise be silently
// overwritten and never started, with no error or log.
func validateNoDuplicateNames(proxies []v1.ProxyConfigurer, visitors []v1.VisitorConfigurer) error {
	if err := validateUniqueNames(proxies, "proxy", proxyName); err != nil {
		return err
	}
	return validateUniqueNames(visitors, "visitor", visitorName)
}

func proxyName(c v1.ProxyConfigurer) string     { return c.GetBaseConfig().Name }
func visitorName(c v1.VisitorConfigurer) string { return c.GetBaseConfig().Name }

func validateUniqueNames[T any](configs []T, kind string, nameOf func(T) string) error {
	names := make(map[string]struct{}, len(configs))
	for _, c := range configs {
		name := nameOf(c)
		if _, ok := names[name]; ok {
			return fmt.Errorf("%s name [%s] is duplicated", kind, name)
		}
		names[name] = struct{}{}
	}
	return nil
}

func CompleteProxyConfigurers(proxies []v1.ProxyConfigurer) []v1.ProxyConfigurer {
	return completeConfigurers(proxies)
}

func CompleteVisitorConfigurers(visitors []v1.VisitorConfigurer) []v1.VisitorConfigurer {
	return completeConfigurers(visitors)
}

func completeConfigurers[T interface{ Complete() }](configs []T) []T {
	for _, c := range configs {
		c.Complete()
	}
	return configs
}

func FilterClientConfigurers(
	common *v1.ClientCommonConfig,
	proxies []v1.ProxyConfigurer,
	visitors []v1.VisitorConfigurer,
) ([]v1.ProxyConfigurer, []v1.VisitorConfigurer) {
	// Filter by start across merged configurers from all sources.
	// For example, store entries are also filtered by this set.
	if common != nil && len(common.Start) > 0 {
		startSet := sets.New(common.Start...)
		proxies = filterByStart(proxies, startSet, proxyName)
		visitors = filterByStart(visitors, startSet, visitorName)
	}

	proxies = filterEnabled(proxies, func(c v1.ProxyConfigurer) *bool { return c.GetBaseConfig().Enabled })
	visitors = filterEnabled(visitors, func(c v1.VisitorConfigurer) *bool { return c.GetBaseConfig().Enabled })
	return proxies, visitors
}

func filterByStart[T any](configs []T, start sets.Set[string], nameOf func(T) string) []T {
	return lo.Filter(configs, func(c T, _ int) bool {
		return start.Has(nameOf(c))
	})
}

func filterEnabled[T any](configs []T, enabledOf func(T) *bool) []T {
	return lo.Filter(configs, func(c T, _ int) bool {
		enabled := enabledOf(c)
		return enabled == nil || *enabled
	})
}

func LoadAdditionalClientConfigs(paths []string, isLegacyFormat bool, strict bool) ([]v1.ProxyConfigurer, []v1.VisitorConfigurer, error) {
	proxyCfgs := make([]v1.ProxyConfigurer, 0)
	visitorCfgs := make([]v1.VisitorConfigurer, 0)
	for _, path := range paths {
		absDir, err := filepath.Abs(filepath.Dir(path))
		if err != nil {
			return nil, nil, err
		}
		if _, err := os.Stat(absDir); os.IsNotExist(err) {
			return nil, nil, err
		}
		files, err := os.ReadDir(absDir)
		if err != nil {
			return nil, nil, err
		}
		pattern := filepath.Base(path)
		for _, fi := range files {
			if fi.IsDir() {
				continue
			}
			if matched, _ := filepath.Match(pattern, fi.Name()); matched {
				absFile := filepath.Join(absDir, fi.Name())
				// support yaml/json/toml
				cfg := v1.ClientConfig{}
				if err := LoadConfigureFromFile(absFile, &cfg, strict); err != nil {
					return nil, nil, fmt.Errorf("load additional config from %s error: %v", absFile, err)
				}
				for _, c := range cfg.Proxies {
					proxyCfgs = append(proxyCfgs, c.ProxyConfigurer)
				}
				for _, c := range cfg.Visitors {
					visitorCfgs = append(visitorCfgs, c.VisitorConfigurer)
				}
			}
		}
	}
	return proxyCfgs, visitorCfgs, nil
}
