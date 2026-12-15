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

package sub

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultConfigFileIsTOML(t *testing.T) {
	flag := rootCmd.PersistentFlags().Lookup("config")
	require.NotNil(t, flag)
	require.Equal(t, "./frpc.toml", flag.DefValue)
}

func TestResolveConfigFile(t *testing.T) {
	tests := []struct {
		name     string
		files    []string
		path     string
		explicit bool
		want     string
	}{
		{
			name:  "default toml exists",
			files: []string{"frpc.toml", "frpc.ini"},
			path:  defaultConfigFile,
			want:  defaultConfigFile,
		},
		{
			name:  "fall back to legacy ini",
			files: []string{"frpc.ini"},
			path:  defaultConfigFile,
			want:  legacyDefaultConfigFile,
		},
		{
			name: "no config file",
			path: defaultConfigFile,
			want: defaultConfigFile,
		},
		{
			name:     "explicit default path is kept",
			files:    []string{"frpc.ini"},
			path:     defaultConfigFile,
			explicit: true,
			want:     defaultConfigFile,
		},
		{
			name:     "explicit other path is kept",
			files:    []string{"frpc.ini"},
			path:     "./custom.toml",
			explicit: true,
			want:     "./custom.toml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for _, f := range tc.files {
				require.NoError(t, os.WriteFile(f, nil, 0o600))
			}
			require.Equal(t, tc.want, resolveConfigFile(tc.path, tc.explicit))
		})
	}
}
