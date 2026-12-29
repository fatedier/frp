// Copyright 2017 fatedier, fatedier@gmail.com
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
	"bytes"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/fatedier/frp/pkg/util/log"
	"github.com/fatedier/frp/pkg/util/version"
)

const (
	NotFound = `<!DOCTYPE html>
<html>
<head>
<title>Not Found</title>
<style>
    body {
        width: 35em;
        margin: 0 auto;
        font-family: Tahoma, Verdana, Arial, sans-serif;
    }
</style>
</head>
<body>
<h1>The page you requested was not found.</h1>
<p>Sorry, the page you are looking for is currently unavailable.<br/>
Please try again later.</p>
<p>The server is powered by <a href="https://github.com/fatedier/frp">frp</a>.</p>
<p><em>Faithfully yours, frp.</em></p>
</body>
</html>
`
)

type notFoundPageCache struct {
	modTime time.Time
	size    int64
	content []byte
	valid   bool
}

func (c *notFoundPageCache) matches(info os.FileInfo) bool {
	return c.valid && c.size == info.Size() && c.modTime.Equal(info.ModTime())
}

func (c *notFoundPageCache) load(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Read metadata and content from the same file even if the path is replaced.
	info, err := f.Stat()
	if err != nil {
		return err
	}
	content, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	*c = notFoundPageCache{modTime: info.ModTime(), size: info.Size(), content: content, valid: true}
	return nil
}

// NotFoundPage serves the built-in 404 page or a hot-reloaded custom file
// cached by size and modification time.
type NotFoundPage struct {
	path  string
	mu    sync.RWMutex
	cache notFoundPageCache
}

func NewNotFoundPage(path string) *NotFoundPage {
	return &NotFoundPage{path: path}
}

func (p *NotFoundPage) Content() []byte {
	if p == nil || p.path == "" {
		return []byte(NotFound)
	}

	info, err := os.Stat(p.path)
	if err == nil {
		p.mu.RLock()
		cache := p.cache
		p.mu.RUnlock()
		if cache.matches(info) {
			return bytes.Clone(cache.content)
		}
	}

	p.mu.Lock()
	if err == nil && !p.cache.matches(info) {
		err = p.cache.load(p.path)
	}
	if err != nil {
		p.cache = notFoundPageCache{}
	}
	content := p.cache.content
	p.mu.Unlock()

	if err != nil {
		log.Warnf("read custom 404 page error: %v", err)
		return []byte(NotFound)
	}
	return bytes.Clone(content)
}

func (p *NotFoundPage) Response() *http.Response {
	header := make(http.Header)
	header.Set("server", "frp/"+version.Full())
	header.Set("Content-Type", "text/html")

	content := p.Content()
	return &http.Response{
		Status:        "Not Found",
		StatusCode:    404,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(content)),
		ContentLength: int64(len(content)),
	}
}
