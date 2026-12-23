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

var NotFoundPagePath = ""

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

type notFoundPage struct {
	path    string
	modTime time.Time
	size    int64
	content []byte
	valid   bool
}

var (
	notFoundPageMu     sync.RWMutex
	cachedNotFoundPage notFoundPage
)

func (p *notFoundPage) matches(path string, info os.FileInfo) bool {
	return p.valid && p.path == path && p.size == info.Size() && p.modTime.Equal(info.ModTime())
}

func (p *notFoundPage) load(path string) error {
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
	*p = notFoundPage{path: path, modTime: info.ModTime(), size: info.Size(), content: content, valid: true}
	return nil
}

func getNotFoundPageContent() []byte {
	path := NotFoundPagePath
	if path == "" {
		return []byte(NotFound)
	}
	return getCustomNotFoundPageContent(path)
}

func getCustomNotFoundPageContent(path string) []byte {
	info, err := os.Stat(path)
	if err == nil {
		notFoundPageMu.RLock()
		page := cachedNotFoundPage
		notFoundPageMu.RUnlock()
		if page.matches(path, info) {
			return bytes.Clone(page.content)
		}
	}

	notFoundPageMu.Lock()
	if err == nil && !cachedNotFoundPage.matches(path, info) {
		err = cachedNotFoundPage.load(path)
	}
	if err != nil && cachedNotFoundPage.path == path {
		cachedNotFoundPage = notFoundPage{}
	}
	content := cachedNotFoundPage.content
	notFoundPageMu.Unlock()

	if err != nil {
		log.Warnf("read custom 404 page error: %v", err)
		return []byte(NotFound)
	}
	return bytes.Clone(content)
}

func NotFoundResponse() *http.Response {
	header := make(http.Header)
	header.Set("server", "frp/"+version.Full())
	header.Set("Content-Type", "text/html")

	content := getNotFoundPageContent()
	res := &http.Response{
		Status:        "Not Found",
		StatusCode:    404,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(content)),
		ContentLength: int64(len(content)),
	}
	return res
}
