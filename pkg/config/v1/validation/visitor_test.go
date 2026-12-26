// Copyright 2026 The frp Authors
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
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func newTestXTCPVisitorConfig(mutate func(*v1.XTCPVisitorConfig)) *v1.XTCPVisitorConfig {
	cfg := &v1.XTCPVisitorConfig{
		VisitorBaseConfig: v1.VisitorBaseConfig{
			Name:       "xtcp-visitor",
			Type:       string(v1.VisitorTypeXTCP),
			ServerName: "xtcp-server",
			BindPort:   6000,
		},
		Protocol: "quic",
	}
	if mutate != nil {
		mutate(cfg)
	}
	return cfg
}

func TestValidateXTCPVisitorConfig(t *testing.T) {
	tests := []struct {
		name     string
		complete bool
		mutate   func(*v1.XTCPVisitorConfig)
		wantErr  string
	}{
		{
			name:     "completed defaults with keepTunnelOpen false",
			complete: true,
		},
		{
			name:     "completed defaults with keepTunnelOpen true and fallback",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.FallbackTo = "stcp-fallback"
			},
		},
		{
			name:     "valid custom values",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.Protocol = "kcp"
				c.KeepTunnelOpen = true
				c.MaxRetriesAnHour = 12
				c.MinRetryInterval = 30
				c.FallbackTo = "stcp-fallback"
				c.FallbackTimeoutMs = 2500
			},
		},
		{
			name: "uncompleted direct config with keepTunnelOpen false allows zero numeric fields",
		},
		{
			name: "uncompleted direct config with empty protocol fails",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.Protocol = ""
			},
			wantErr: "protocol should be kcp or quic",
		},
		{
			name: "uncompleted direct config with keepTunnelOpen true and zero maxRetriesAnHour fails",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.MinRetryInterval = 90
			},
			wantErr: "maxRetriesAnHour must be positive when keepTunnelOpen is enabled",
		},
		{
			name: "uncompleted direct config with keepTunnelOpen true and zero minRetryInterval fails",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.MaxRetriesAnHour = 8
			},
			wantErr: "minRetryInterval must be positive when keepTunnelOpen is enabled",
		},
		{
			name:     "negative maxRetriesAnHour rejected after Complete",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.MaxRetriesAnHour = -1
			},
			wantErr: "maxRetriesAnHour must be non-negative",
		},
		{
			name:     "min int maxRetriesAnHour rejected after Complete",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.MaxRetriesAnHour = math.MinInt
			},
			wantErr: "maxRetriesAnHour must be non-negative",
		},
		{
			name:     "negative minRetryInterval rejected after Complete",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.MinRetryInterval = -1
			},
			wantErr: "minRetryInterval must be non-negative",
		},
		{
			name:     "min int minRetryInterval rejected after Complete",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.MinRetryInterval = math.MinInt
			},
			wantErr: "minRetryInterval must be non-negative",
		},
		{
			name:     "negative fallbackTimeoutMs rejected after Complete",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.FallbackTimeoutMs = -1
			},
			wantErr: "fallbackTimeoutMs must be non-negative",
		},
		{
			name:     "min int fallbackTimeoutMs rejected after Complete",
			complete: true,
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.FallbackTo = "stcp-fallback"
				c.FallbackTimeoutMs = math.MinInt
			},
			wantErr: "fallbackTimeoutMs must be non-negative",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTestXTCPVisitorConfig(tc.mutate)
			if tc.complete {
				cfg.Complete()
			}

			err := ValidateVisitorConfigurer(cfg)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestValidateXTCPVisitorConfigOverflowBoundaries(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("64-bit int required to represent time.Duration overflow boundaries")
	}

	// Verify exact maximums convert cleanly into positive durations without overflow.
	require.Greater(t, time.Hour/time.Duration(maxXTCPMaxRetriesAnHour), time.Duration(0))
	require.Greater(t, time.Duration(maxXTCPMinRetryInterval)*time.Second, time.Duration(0))
	require.Greater(t, time.Duration(maxXTCPFallbackTimeoutMs)*time.Millisecond, time.Duration(0))

	toInt := func(v int64) int {
		return int(v)
	}

	tests := []struct {
		name    string
		mutate  func(*v1.XTCPVisitorConfig)
		wantErr string
	}{
		{
			name: "exact maximum boundaries accepted",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.FallbackTo = "stcp-fallback"
				c.MaxRetriesAnHour = toInt(maxXTCPMaxRetriesAnHour)
				c.MinRetryInterval = toInt(maxXTCPMinRetryInterval)
				c.FallbackTimeoutMs = toInt(maxXTCPFallbackTimeoutMs)
			},
		},
		{
			name: "maxRetriesAnHour above time.Hour rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.MaxRetriesAnHour = toInt(maxXTCPMaxRetriesAnHour + 1)
			},
			wantErr: "maxRetriesAnHour must not exceed",
		},
		{
			name: "maxRetriesAnHour math.MaxInt rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.MaxRetriesAnHour = math.MaxInt
			},
			wantErr: "maxRetriesAnHour must not exceed",
		},
		{
			name: "minRetryInterval overflow to negative duration rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.MinRetryInterval = toInt(maxXTCPMinRetryInterval + 1)
			},
			wantErr: "minRetryInterval must not exceed",
		},
		{
			name: "minRetryInterval wrap-around to positive duration rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.KeepTunnelOpen = true
				c.MinRetryInterval = toInt(maxXTCPMinRetryInterval*2 + 2)
			},
			wantErr: "minRetryInterval must not exceed",
		},
		{
			name: "minRetryInterval math.MaxInt rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.MinRetryInterval = math.MaxInt
			},
			wantErr: "minRetryInterval must not exceed",
		},
		{
			name: "fallbackTimeoutMs overflow to negative duration rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.FallbackTo = "stcp-fallback"
				c.FallbackTimeoutMs = toInt(maxXTCPFallbackTimeoutMs + 1)
			},
			wantErr: "fallbackTimeoutMs must not exceed",
		},
		{
			name: "fallbackTimeoutMs wrap-around to positive duration rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.FallbackTo = "stcp-fallback"
				c.FallbackTimeoutMs = toInt(maxXTCPFallbackTimeoutMs*2 + 2)
			},
			wantErr: "fallbackTimeoutMs must not exceed",
		},
		{
			name: "fallbackTimeoutMs math.MaxInt rejected",
			mutate: func(c *v1.XTCPVisitorConfig) {
				c.FallbackTimeoutMs = math.MaxInt
			},
			wantErr: "fallbackTimeoutMs must not exceed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTestXTCPVisitorConfig(tc.mutate)
			cfg.Complete()

			err := ValidateVisitorConfigurer(cfg)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
