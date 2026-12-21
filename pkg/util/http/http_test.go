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

package http

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCanonicalHost(t *testing.T) {
	tests := []struct {
		host string
		want string
	}{
		{host: "example.com", want: "example.com"},
		{host: "EXAMPLE.com.", want: "example.com"},
		{host: "example.com:8080", want: "example.com"},
		{host: "127.0.0.1", want: "127.0.0.1"},
		{host: "127.0.0.1:8080", want: "127.0.0.1"},
		{host: "[::1]", want: "::1"},
		{host: "[::1]:8080", want: "::1"},
		{host: "::1", want: "::1"},
		{host: "[2001:DB8::1]", want: "2001:db8::1"},
		{host: "[2001:DB8::1]:443", want: "2001:db8::1"},
		{host: "[example.com]", want: "[example.com]"},
		{host: "[*.example.com]", want: "[*.example.com]"},
	}
	for _, tt := range tests {
		got, err := CanonicalHost(tt.host)
		require.NoError(t, err, tt.host)
		require.Equal(t, tt.want, got, tt.host)
	}
}
