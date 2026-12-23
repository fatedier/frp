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

package vhost

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func tempNotFoundPage(t *testing.T) string {
	t.Helper()
	original := NotFoundPagePath
	t.Cleanup(func() { NotFoundPagePath = original })
	NotFoundPagePath = filepath.Join(t.TempDir(), "404.html")
	return NotFoundPagePath
}

func writeNotFoundPage(t *testing.T, content string, mtime time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(NotFoundPagePath, []byte(content), 0o600))
	require.NoError(t, os.Chtimes(NotFoundPagePath, mtime, mtime))
}

func TestNotFoundPageCache(t *testing.T) {
	path := tempNotFoundPage(t)
	mtime := time.Unix(1700000000, 0)
	writeNotFoundPage(t, "first", mtime)
	page := getNotFoundPageContent()
	require.Equal(t, "first", string(page))
	page[0] = 'X'

	// Keeping all three keys unchanged forces a cache hit.
	writeNotFoundPage(t, "other", mtime)
	page = getNotFoundPageContent()
	require.Equal(t, "first", string(page))
	page[0] = 'Y'
	require.Equal(t, "first", string(getNotFoundPageContent()))

	mtime = mtime.Add(time.Minute)
	writeNotFoundPage(t, "other", mtime)
	require.Equal(t, "other", string(getNotFoundPageContent()))
	writeNotFoundPage(t, "longer", mtime)
	require.Equal(t, "longer", string(getNotFoundPageContent()))
	NotFoundPagePath = path + ".second"
	writeNotFoundPage(t, "second", mtime)
	require.Equal(t, "second", string(getNotFoundPageContent()))
	NotFoundPagePath = ""
	require.Equal(t, []byte(NotFound), getNotFoundPageContent())
	NotFoundPagePath = path
	writeNotFoundPage(t, "", mtime)
	require.Equal(t, []byte{}, getNotFoundPageContent())
	require.Equal(t, []byte{}, getNotFoundPageContent())
}

func TestNotFoundPageCacheErrors(t *testing.T) {
	for _, name := range []string{"missing", "directory"} {
		t.Run(name, func(t *testing.T) {
			path := tempNotFoundPage(t)
			mtime := time.Unix(1700000000, 0)
			writeNotFoundPage(t, "first", mtime)
			require.Equal(t, "first", string(getNotFoundPageContent()))
			require.NoError(t, os.Remove(path))
			if name == "directory" {
				// A directory passes Stat but cannot be read as a page.
				require.NoError(t, os.Mkdir(path, 0o700))
			}
			require.Equal(t, []byte(NotFound), getNotFoundPageContent())
			if name == "directory" {
				require.NoError(t, os.Remove(path))
			}
			// Reusing the previous key must not bring back the invalidated page.
			writeNotFoundPage(t, "other", mtime)
			require.Equal(t, "other", string(getNotFoundPageContent()))
		})
	}
}

func TestNotFoundPageConcurrentUpdates(t *testing.T) {
	path := tempNotFoundPage(t)
	const first, second = "first", "second"
	require.NoError(t, os.WriteFile(path, []byte(first), 0o600))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				page := getNotFoundPageContent()
				if string(page) != first && string(page) != second {
					t.Errorf("unexpected page: %q", page)
					return
				}
				page[0] = 'X'
			}
		})
	}
	defer wg.Wait()
	for range 10 {
		for _, content := range []string{second, first} {
			require.NoError(t, os.WriteFile(path+".tmp", []byte(content), 0o600))
			require.NoError(t, os.Rename(path+".tmp", path))
			require.Equal(t, content, string(getNotFoundPageContent()))
		}
	}
}
