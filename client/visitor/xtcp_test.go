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

package visitor

import (
	"io"
	"testing"
	"time"

	fmux "github.com/fatedier/yamux"
	"github.com/stretchr/testify/require"
)

func TestXTCPVisitorYamuxConfig(t *testing.T) {
	cfg := newXTCPYamuxConfig()
	require.Equal(t, uint32(512*1024), cfg.InitialStreamWindowSize)
	require.Equal(t, uint32(6*1024*1024), cfg.MaxStreamWindowSize)
	require.Equal(t, 10*time.Second, cfg.KeepAliveInterval)
	require.Equal(t, io.Discard, cfg.LogOutput)
	require.NoError(t, fmux.VerifyConfig(cfg))
}
