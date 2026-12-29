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

package validation

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

const (
	// Maximum values that avoid int64 time.Duration overflow or zero-interval
	// division when XTCPVisitor converts config values into durations.
	maxXTCPMaxRetriesAnHour  = int64(time.Hour)
	maxXTCPMinRetryInterval  = math.MaxInt64 / int64(time.Second)
	maxXTCPFallbackTimeoutMs = math.MaxInt64 / int64(time.Millisecond)
)

func ValidateVisitorConfigurer(c v1.VisitorConfigurer) error {
	base := c.GetBaseConfig()
	if err := validateVisitorBaseConfig(base); err != nil {
		return err
	}

	switch v := c.(type) {
	case *v1.STCPVisitorConfig:
	case *v1.SUDPVisitorConfig:
	case *v1.XTCPVisitorConfig:
		return validateXTCPVisitorConfig(v)
	default:
		return errors.New("unknown visitor config type")
	}
	return nil
}

func validateVisitorBaseConfig(c *v1.VisitorBaseConfig) error {
	if c.Name == "" {
		return errors.New("name is required")
	}

	if c.ServerName == "" {
		return errors.New("server name is required")
	}

	if c.BindPort == 0 {
		return errors.New("bind port is required")
	}
	return nil
}

func validateXTCPVisitorConfig(c *v1.XTCPVisitorConfig) error {
	if !slices.Contains([]string{"kcp", "quic"}, c.Protocol) {
		return fmt.Errorf("protocol should be kcp or quic")
	}

	if c.MaxRetriesAnHour < 0 {
		return fmt.Errorf("maxRetriesAnHour must be non-negative")
	}
	if c.KeepTunnelOpen && c.MaxRetriesAnHour == 0 {
		return fmt.Errorf("maxRetriesAnHour must be positive when keepTunnelOpen is enabled")
	}
	if int64(c.MaxRetriesAnHour) > maxXTCPMaxRetriesAnHour {
		return fmt.Errorf("maxRetriesAnHour must not exceed %d", maxXTCPMaxRetriesAnHour)
	}

	if c.MinRetryInterval < 0 {
		return fmt.Errorf("minRetryInterval must be non-negative")
	}
	if c.KeepTunnelOpen && c.MinRetryInterval == 0 {
		return fmt.Errorf("minRetryInterval must be positive when keepTunnelOpen is enabled")
	}
	if int64(c.MinRetryInterval) > maxXTCPMinRetryInterval {
		return fmt.Errorf("minRetryInterval must not exceed %d seconds", maxXTCPMinRetryInterval)
	}

	if c.FallbackTimeoutMs < 0 {
		return fmt.Errorf("fallbackTimeoutMs must be non-negative")
	}
	if int64(c.FallbackTimeoutMs) > maxXTCPFallbackTimeoutMs {
		return fmt.Errorf("fallbackTimeoutMs must not exceed %d ms", maxXTCPFallbackTimeoutMs)
	}
	return nil
}
