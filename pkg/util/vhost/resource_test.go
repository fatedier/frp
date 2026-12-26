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

func writeNotFoundPage(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

func TestNotFoundPageCache(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "404.html")
	pageStore := NewNotFoundPage(path)

	mtime := time.Unix(1700000000, 0)
	writeNotFoundPage(t, path, "first", mtime)
	page := pageStore.Content()
	require.Equal(t, "first", string(page))
	page[0] = 'X'

	// Keeping size and mtime unchanged forces a cache hit.
	writeNotFoundPage(t, path, "other", mtime)
	page = pageStore.Content()
	require.Equal(t, "first", string(page))
	page[0] = 'Y'
	require.Equal(t, "first", string(pageStore.Content()))

	mtime = mtime.Add(time.Minute)
	writeNotFoundPage(t, path, "other", mtime)
	require.Equal(t, "other", string(pageStore.Content()))
	writeNotFoundPage(t, path, "longer", mtime)
	require.Equal(t, "longer", string(pageStore.Content()))

	secondPath := path + ".second"
	writeNotFoundPage(t, secondPath, "second", mtime)
	require.Equal(t, "second", string(NewNotFoundPage(secondPath).Content()))
	require.Equal(t, []byte(NotFound), NewNotFoundPage("").Content())

	writeNotFoundPage(t, path, "", mtime)
	require.Equal(t, []byte{}, pageStore.Content())
	require.Equal(t, []byte{}, pageStore.Content())
}

func TestNotFoundPageCacheErrors(t *testing.T) {
	for _, name := range []string{"missing", "directory"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "404.html")
			pageStore := NewNotFoundPage(path)
			mtime := time.Unix(1700000000, 0)
			writeNotFoundPage(t, path, "first", mtime)
			require.Equal(t, "first", string(pageStore.Content()))
			require.NoError(t, os.Remove(path))
			if name == "directory" {
				// A directory passes Stat but cannot be read as a page.
				require.NoError(t, os.Mkdir(path, 0o700))
			}
			require.Equal(t, []byte(NotFound), pageStore.Content())
			if name == "directory" {
				require.NoError(t, os.Remove(path))
			}
			// Reusing the previous key must not bring back the invalidated page.
			writeNotFoundPage(t, path, "other", mtime)
			require.Equal(t, "other", string(pageStore.Content()))
		})
	}
}

func TestNotFoundPageConcurrentUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "404.html")
	pageStore := NewNotFoundPage(path)
	const first, second = "first", "second"
	require.NoError(t, os.WriteFile(path, []byte(first), 0o600))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				page := pageStore.Content()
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
			require.Equal(t, content, string(pageStore.Content()))
		}
	}
}

func TestNotFoundPageMultipleInstancesIsolated(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "404-a.html")
	pathB := filepath.Join(dir, "404-b.html")
	require.NoError(t, os.WriteFile(pathA, []byte("custom-page-a"), 0o600))
	require.NoError(t, os.WriteFile(pathB, []byte("custom-page-b"), 0o600))

	pageA := NewNotFoundPage(pathA)
	pageB := NewNotFoundPage(pathB)
	pageDefault := NewNotFoundPage("")

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 100 {
				require.Equal(t, "custom-page-a", string(pageA.Content()))
				require.Equal(t, "custom-page-b", string(pageB.Content()))
				require.Equal(t, NotFound, string(pageDefault.Content()))
			}
		})
	}
	wg.Wait()
}
