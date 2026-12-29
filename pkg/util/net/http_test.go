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

package net

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func gunzip(t *testing.T, data []byte) string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	defer zr.Close()
	plain, err := io.ReadAll(zr)
	require.NoError(t, err)
	return string(plain)
}

func TestHTTPGzipHandlerFileServer(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "subdir"), 0o700))

	srv := httptest.NewServer(MakeHTTPGzipHandler(http.StripPrefix("/static/", http.FileServer(http.Dir(dir)))))
	defer srv.Close()
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	request := func(t *testing.T, method, file string, headers http.Header) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/static/"+file, nil)
		require.NoError(t, err)
		// An explicit Accept-Encoding keeps the transport from decoding the body.
		req.Header.Set("Accept-Encoding", "gzip")
		maps.Copy(req.Header, headers)
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, []string{"Accept-Encoding"}, resp.Header.Values("Vary"))
		return resp, body
	}

	t.Run("found file is compressed", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "a.txt", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
		require.Empty(t, resp.Header.Get("Accept-Ranges"))
		require.Equal(t, "hello world", gunzip(t, body))
	})

	t.Run("not found error is compressed", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "missing.txt", nil)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
		require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
		require.Equal(t, "404 page not found\n", gunzip(t, body))
	})

	t.Run("empty file", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "empty.txt", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Empty(t, resp.Header.Get("Content-Encoding"))
		require.Equal(t, "0", resp.Header.Get("Content-Length"))
		require.Empty(t, body)
	})

	t.Run("directory redirect", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "subdir", nil)
		require.Equal(t, http.StatusMovedPermanently, resp.StatusCode)
		require.Equal(t, "subdir/", resp.Header.Get("Location"))
		require.Empty(t, resp.Header.Get("Content-Encoding"))
		require.Empty(t, body)
	})

	t.Run("not modified", func(t *testing.T) {
		info, err := os.Stat(filepath.Join(dir, "a.txt"))
		require.NoError(t, err)
		resp, body := request(t, http.MethodGet, "a.txt", http.Header{
			"If-Modified-Since": {info.ModTime().UTC().Format(http.TimeFormat)},
		})
		require.Equal(t, http.StatusNotModified, resp.StatusCode)
		require.Empty(t, resp.Header.Get("Content-Encoding"))
		require.Empty(t, body)
	})

	t.Run("single range", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "a.txt", http.Header{"Range": {"bytes=6-10"}})
		require.Equal(t, http.StatusPartialContent, resp.StatusCode)
		require.Empty(t, resp.Header.Get("Content-Encoding"))
		require.Equal(t, "bytes", resp.Header.Get("Accept-Ranges"))
		require.Equal(t, "bytes 6-10/11", resp.Header.Get("Content-Range"))
		require.Equal(t, "5", resp.Header.Get("Content-Length"))
		require.Equal(t, "world", string(body))
	})

	t.Run("multipart ranges", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "a.txt", http.Header{"Range": {"bytes=0-4,6-10"}})
		require.Equal(t, http.StatusPartialContent, resp.StatusCode)
		require.Empty(t, resp.Header.Get("Content-Encoding"))
		require.Empty(t, resp.Header.Get("Content-Range"))
		require.Equal(t, strconv.Itoa(len(body)), resp.Header.Get("Content-Length"))
		mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		require.NoError(t, err)
		require.Equal(t, "multipart/byteranges", mediaType)
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for _, want := range []struct{ contentRange, body string }{
			{"bytes 0-4/11", "hello"},
			{"bytes 6-10/11", "world"},
		} {
			part, err := mr.NextPart()
			require.NoError(t, err)
			require.Equal(t, want.contentRange, part.Header.Get("Content-Range"))
			data, err := io.ReadAll(part)
			require.NoError(t, err)
			require.Equal(t, want.body, string(data))
		}
		_, err = mr.NextPart()
		require.ErrorIs(t, err, io.EOF)
	})

	t.Run("unsatisfiable range preserves Content-Range", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "a.txt", http.Header{"Range": {"bytes=99-"}})
		require.Equal(t, http.StatusRequestedRangeNotSatisfiable, resp.StatusCode)
		require.Empty(t, resp.Header.Get("Content-Encoding"))
		require.Equal(t, "bytes */11", resp.Header.Get("Content-Range"))
		require.Contains(t, string(body), "invalid range")
	})

	t.Run("malformed range without Content-Range", func(t *testing.T) {
		resp, body := request(t, http.MethodGet, "a.txt", http.Header{"Range": {"bytes=bad"}})
		require.Equal(t, http.StatusRequestedRangeNotSatisfiable, resp.StatusCode)
		require.Empty(t, resp.Header.Get("Content-Range"))
		require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
		require.Equal(t, "invalid range\n", gunzip(t, body))
	})

	t.Run("HEAD preserves file length", func(t *testing.T) {
		resp, body := request(t, http.MethodHead, "a.txt", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Empty(t, resp.Header.Get("Content-Encoding"))
		require.Equal(t, "11", resp.Header.Get("Content-Length"))
		require.Equal(t, "bytes", resp.Header.Get("Accept-Ranges"))
		require.Empty(t, body)
	})
}

func newGzipRequest() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	return req
}

func TestHTTPGzipHandlerAcceptEncoding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		gzip   bool
	}{
		{"missing", nil, false},
		{"empty", []string{""}, false},
		{"other codings", []string{"br, deflate"}, false},
		{"substring", []string{"notgzip, gzip2"}, false},
		{"wildcard", []string{"*"}, false},
		{"gzip", []string{"gzip"}, true},
		{"alias", []string{"x-gzip"}, true},
		{"mixed case and whitespace", []string{"br, \tGZip \t; Q=0.001\t, deflate"}, true},
		{"multiple fields", []string{"br", "deflate, X-GZIP;q=0.5"}, true},
		{"zero", []string{"gzip;q=0"}, false},
		{"fractional zero", []string{"x-gzip; q=0.000"}, false},
		{"one", []string{"gzip;q=1"}, true},
		{"trailing decimal point", []string{"gzip;q=1."}, true},
		{"fractional one", []string{"gzip;q=1.000"}, true},
		{"missing weight", []string{"gzip;q="}, false},
		{"non-numeric", []string{"gzip;q=bad"}, false},
		{"invalid fraction", []string{"gzip;q=0.1x"}, false},
		{"missing leading zero", []string{"gzip;q=.5"}, false},
		{"extra leading zero", []string{"gzip;q=00.1"}, false},
		{"negative", []string{"gzip;q=-1"}, false},
		{"above one", []string{"gzip;q=1.001"}, false},
		{"too many digits", []string{"gzip;q=0.1234"}, false},
		{"exponent", []string{"gzip;q=1e-1"}, false},
		{"unknown parameter", []string{"gzip;level=1"}, false},
		{"repeated weight", []string{"gzip;q=1;q=0"}, false},
		{"later valid coding", []string{"gzip;q=bad, x-gzip;q=0.2"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, value := range tc.values {
				req.Header.Add("Accept-Encoding", value)
			}
			rec := httptest.NewRecorder()
			MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				require.Empty(t, w.Header().Get("Content-Encoding"))
				if !tc.gzip {
					require.Same(t, rec, w)
				}
				_, _ = io.WriteString(w, "hello")
			})).ServeHTTP(rec, req)

			h := rec.Result().Header
			require.Equal(t, []string{"Accept-Encoding"}, h.Values("Vary"))
			if tc.gzip {
				require.Equal(t, "gzip", h.Get("Content-Encoding"))
				require.Equal(t, "hello", gunzip(t, rec.Body.Bytes()))
			} else {
				require.Empty(t, h.Get("Content-Encoding"))
				require.Equal(t, "hello", rec.Body.String())
			}
		})
	}
}

func TestHTTPGzipHandlerVary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		initial   []string
		overwrite string
		want      []string
	}{
		{"append", []string{"Origin"}, "", []string{"Origin", "Accept-Encoding"}},
		{"mixed case token", []string{"Origin", "User-Agent, aCcEpT-EnCoDiNg\t"}, "", []string{"Origin", "User-Agent, aCcEpT-EnCoDiNg\t"}},
		{"wildcard", []string{"Origin, *"}, "", []string{"Origin, *"}},
		{"overwritten", nil, "Origin", []string{"Origin", "Accept-Encoding"}},
		{"overwritten with wildcard", nil, "*", []string{"*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			for _, value := range tc.initial {
				rec.Header().Add("Vary", value)
			}
			MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.overwrite != "" {
					w.Header().Set("Vary", tc.overwrite)
				}
				_, _ = io.WriteString(w, "hello")
			})).ServeHTTP(rec, newGzipRequest())
			require.Equal(t, tc.want, rec.Result().Header.Values("Vary"))
		})
	}
}

func TestHTTPGzipHandlerContentType(t *testing.T) {
	const html = "<html><body>hello</body></html>"
	for _, tc := range []struct {
		name string
		hdr  http.Header
		want string
	}{
		{"sniff HTML", nil, "text/html; charset=utf-8"},
		{"suppress sniffing", http.Header{"Content-Type": nil}, ""},
		{"preserve explicit type", http.Header{"Content-Type": {"text/plain"}}, "text/plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				maps.Copy(w.Header(), tc.hdr)
				w.Header().Set("Content-Length", strconv.Itoa(len(html)))
				n, err := w.Write([]byte{})
				require.NoError(t, err)
				require.Zero(t, n)
				_, _ = io.WriteString(w, html)
			})).ServeHTTP(rec, newGzipRequest())
			h := rec.Result().Header
			require.Equal(t, tc.want, h.Get("Content-Type"))
			require.Empty(t, h.Get("Content-Length"))
			require.Equal(t, "gzip", h.Get("Content-Encoding"))
			require.Equal(t, html, gunzip(t, rec.Body.Bytes()))
		})
	}
}

func TestHTTPGzipHandlerAlreadyEncoded(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, err := io.WriteString(gz, "hello")
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	for _, tc := range []struct {
		encoding string
		body     []byte
	}{
		{"br", []byte("\x0b\x02\x80hello\x03")},
		{"gzip", compressed.Bytes()},
	} {
		t.Run(tc.encoding, func(t *testing.T) {
			rec := httptest.NewRecorder()
			MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", tc.encoding)
				w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)))
				w.Header().Set("Accept-Ranges", "bytes")
				_, _ = w.Write(tc.body)
			})).ServeHTTP(rec, newGzipRequest())
			h := rec.Result().Header
			require.Equal(t, tc.encoding, h.Get("Content-Encoding"))
			require.Equal(t, strconv.Itoa(len(tc.body)), h.Get("Content-Length"))
			require.Equal(t, "bytes", h.Get("Accept-Ranges"))
			require.Equal(t, tc.body, rec.Body.Bytes())
		})
	}
}

// ResponseRecorder only keeps the first status. Record every call so that
// informational responses and duplicate final headers are observable.
type gzipStatusRecorder struct {
	*httptest.ResponseRecorder
	codes []int
}

func (r *gzipStatusRecorder) WriteHeader(code int) {
	r.codes = append(r.codes, code)
	if code == http.StatusSwitchingProtocols || code >= http.StatusOK {
		r.ResponseRecorder.WriteHeader(code)
	}
}

func TestHTTPGzipHandlerEmptyResponse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(http.ResponseWriter)
		codes []int
	}{
		{"implicit OK", func(http.ResponseWriter) {}, nil},
		{"explicit OK", func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }, []int{http.StatusOK}},
		{"empty write", func(w http.ResponseWriter) { _, _ = w.Write([]byte{}) }, []int{http.StatusOK}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &gzipStatusRecorder{ResponseRecorder: httptest.NewRecorder()}
			MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tc.write(w)
				require.Empty(t, rec.codes)
			})).ServeHTTP(rec, newGzipRequest())
			require.Equal(t, tc.codes, rec.codes)
			require.Equal(t, http.StatusOK, rec.Result().StatusCode)
			require.Empty(t, rec.Result().Header.Get("Content-Encoding"))
			require.Empty(t, rec.Body.Bytes())
		})
	}
}

func TestHTTPGzipHandlerWriteHeader(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusNotModified, http.StatusSwitchingProtocols} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			rec := &gzipStatusRecorder{ResponseRecorder: httptest.NewRecorder()}
			MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
				require.Equal(t, []int{code}, rec.codes)
				w.WriteHeader(http.StatusOK)
			})).ServeHTTP(rec, newGzipRequest())
			require.Equal(t, []int{code}, rec.codes)
			require.Empty(t, rec.Result().Header.Get("Content-Encoding"))
			require.Empty(t, rec.Body.Bytes())
		})
	}

	t.Run("early hints followed by OK", func(t *testing.T) {
		rec := &gzipStatusRecorder{ResponseRecorder: httptest.NewRecorder()}
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			require.Equal(t, []int{http.StatusEarlyHints}, rec.codes)
			require.Empty(t, rec.Header().Get("Content-Encoding"))
			w.WriteHeader(http.StatusOK)
			require.Equal(t, []int{http.StatusEarlyHints}, rec.codes)
			_, _ = io.WriteString(w, "hello")
		})).ServeHTTP(rec, newGzipRequest())
		require.Equal(t, []int{http.StatusEarlyHints, http.StatusOK}, rec.codes)
		require.Equal(t, "gzip", rec.Result().Header.Get("Content-Encoding"))
		require.Equal(t, "hello", gunzip(t, rec.Body.Bytes()))
	})

	t.Run("first final status wins", func(t *testing.T) {
		rec := &gzipStatusRecorder{ResponseRecorder: httptest.NewRecorder()}
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			w.WriteHeader(http.StatusNoContent)
			require.Empty(t, rec.codes)
			_, _ = io.WriteString(w, "created")
			w.WriteHeader(http.StatusInternalServerError)
		})).ServeHTTP(rec, newGzipRequest())
		require.Equal(t, []int{http.StatusCreated}, rec.codes)
		require.Equal(t, "created", gunzip(t, rec.Body.Bytes()))
	})
}

func TestHTTPGzipHandlerHeadersAfterWriteHeader(t *testing.T) {
	writeHeader := func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }
	writeNil := func(w http.ResponseWriter) { _, _ = w.Write(nil) }
	writeEmpty := func(w http.ResponseWriter) { _, _ = w.Write([]byte{}) }

	for _, tc := range []struct {
		name     string
		start    func(http.ResponseWriter)
		status   int
		flush    bool
		body     string
		encoding string
	}{
		{"compressed body", writeHeader, http.StatusAccepted, false, "accepted", "gzip"},
		{"empty response", writeHeader, http.StatusAccepted, false, "", ""},
		{"flush before body", writeHeader, http.StatusAccepted, true, "accepted", ""},
		{"nil write then body", writeNil, http.StatusOK, false, "accepted", "gzip"},
		{"nil write only", writeNil, http.StatusOK, false, "", ""},
		{"empty slice then body", writeEmpty, http.StatusOK, false, "accepted", "gzip"},
		{"empty slice only", writeEmpty, http.StatusOK, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				h := w.Header()
				h["Content-Type"] = nil
				h.Set("X-Original", "before")
				h.Add("Trailer", "X-First, \tx-ReSuLt")
				h.Add("Trailer", "x-last")
				tc.start(w)

				h["X-Original"][0] = "after"
				h.Del("Content-Type")
				h.Set("Content-Encoding", "br")
				h.Set("Trailer", "X-Late")
				h.Set("X-Late", "ignored")
				h.Set("X-First", "one")
				h.Set("X-Result", "two")
				h.Set("X-Last", "three")
				h.Set(http.TrailerPrefix+"X-Dynamic", "four")

				if tc.flush {
					w.(http.Flusher).Flush()
				}
				if tc.body != "" {
					_, _ = io.WriteString(w, tc.body)
				}
			})))
			defer srv.Close()

			req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
			require.NoError(t, err)
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, tc.encoding, resp.Header.Get("Content-Encoding"))
			require.Equal(t, "before", resp.Header.Get("X-Original"))
			require.NotContains(t, resp.Header, "Content-Type")
			require.NotContains(t, resp.Header, "X-Late")
			require.NotContains(t, resp.Trailer, "X-Late")
			for key, want := range map[string]string{
				"X-First": "one", "X-Result": "two", "X-Last": "three", "X-Dynamic": "four",
			} {
				require.NotContains(t, resp.Header, key)
				require.Equal(t, want, resp.Trailer.Get(key), key)
			}
			if tc.encoding == "gzip" {
				require.Equal(t, tc.body, gunzip(t, body))
			} else {
				require.Equal(t, tc.body, string(body))
			}
		})
	}
}

type failingGzipRecorder struct{ *httptest.ResponseRecorder }

func (*failingGzipRecorder) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestHTTPGzipHandlerFlush(t *testing.T) {
	t.Run("before write", func(t *testing.T) {
		rec := httptest.NewRecorder()
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			require.True(t, rec.Flushed)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "plain")
		})).ServeHTTP(rec, newGzipRequest())
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Result().Header.Get("Content-Encoding"))
		require.Equal(t, "plain", rec.Body.String())
	})

	t.Run("after write", func(t *testing.T) {
		rec := httptest.NewRecorder()
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "first")
			require.NoError(t, http.NewResponseController(w).Flush())
			require.True(t, rec.Flushed)
			zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
			require.NoError(t, err)
			defer zr.Close()
			buf := make([]byte, len("first"))
			_, err = io.ReadFull(zr, buf)
			require.NoError(t, err)
			require.Equal(t, "first", string(buf))
			_, _ = io.WriteString(w, " second")
		})).ServeHTTP(rec, newGzipRequest())
		require.Equal(t, "gzip", rec.Result().Header.Get("Content-Encoding"))
		require.Equal(t, "first second", gunzip(t, rec.Body.Bytes()))
	})

	t.Run("unsupported flush still commits pending status", func(t *testing.T) {
		rec := httptest.NewRecorder()
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			require.ErrorIs(t, http.NewResponseController(w).Flush(), http.ErrNotSupported)
			require.Equal(t, http.StatusAccepted, rec.Code)
		})).ServeHTTP(struct{ http.ResponseWriter }{rec}, newGzipRequest())
	})

	t.Run("compression errors reach flush and close", func(t *testing.T) {
		rec := &failingGzipRecorder{httptest.NewRecorder()}
		w := &gzipResponseWriter{ResponseWriter: rec}
		_, err := w.Write([]byte("hello"))
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.ErrorIs(t, w.FlushError(), io.ErrClosedPipe)
		require.ErrorIs(t, w.Close(), io.ErrClosedPipe)
		require.Nil(t, w.gz)
	})
}

func TestHTTPGzipHandlerHijack(t *testing.T) {
	t.Run("direct hijack leaves headers uncommitted", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()
		rec := &websocketPipeHijacker{
			ResponseRecorder: &httptest.ResponseRecorder{Body: new(bytes.Buffer)},
			conn:             server,
			rw:               bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server)),
		}
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			require.Same(t, rec, w.(*gzipResponseWriter).Unwrap())
			conn, rw, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			require.True(t, w.(*gzipResponseWriter).hijacked)
			require.Same(t, server, conn)
			require.Same(t, rec.rw, rw)
		})).ServeHTTP(rec, newGzipRequest())
		require.Zero(t, rec.Code)
		require.Empty(t, rec.Body.Bytes())
	})

	t.Run("failed hijack still allows compression", func(t *testing.T) {
		rec := httptest.NewRecorder()
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _, err := http.NewResponseController(w).Hijack()
			require.ErrorIs(t, err, http.ErrNotSupported)
			require.False(t, w.(*gzipResponseWriter).decided)
			_, _ = io.WriteString(w, "hello")
		})).ServeHTTP(rec, newGzipRequest())
		require.Equal(t, "hello", gunzip(t, rec.Body.Bytes()))
	})

	t.Run("CONNECT flushes pending headers before tunnel traffic", func(t *testing.T) {
		const payload = "\x00tunnel\xff"
		srv := httptest.NewServer(MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Tunnel", "ready")
			w.WriteHeader(http.StatusOK)
			w.Header().Set("X-Tunnel", "late")
			w.Header().Set("Content-Encoding", "br")

			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("Hijack failed: %v", err)
				return
			}
			defer conn.Close()
			_, _ = io.CopyN(conn, rw, int64(len(payload)))
		})))
		defer srv.Close()

		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, err = io.WriteString(conn, "CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\nAccept-Encoding: gzip\r\n\r\n")
		require.NoError(t, err)

		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "ready", resp.Header.Get("X-Tunnel"))
		require.Empty(t, resp.Header.Get("Content-Encoding"))

		// Send tunnel bytes only after the client has received the handshake.
		_, err = io.WriteString(conn, payload)
		require.NoError(t, err)
		echo, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, payload, string(echo))
	})
}

func TestHTTPGzipHandlerWebsocketUpgrade(t *testing.T) {
	rec := httptest.NewRecorder()
	req := newGzipRequest()
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.Same(t, rec, w)
		w.WriteHeader(http.StatusSwitchingProtocols)
	})).ServeHTTP(rec, req)
	require.Equal(t, http.StatusSwitchingProtocols, rec.Code)
	require.Empty(t, rec.Result().Header.Values("Vary"))
	require.Empty(t, rec.Result().Header.Get("Content-Encoding"))
}

func TestHTTPGzipHandlerPanic(t *testing.T) {
	t.Run("pending status is discarded", func(t *testing.T) {
		rec := &gzipStatusRecorder{ResponseRecorder: httptest.NewRecorder()}
		handler := MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			panic("aborted")
		}))
		require.PanicsWithValue(t, "aborted", func() { handler.ServeHTTP(rec, newGzipRequest()) })
		require.Empty(t, rec.codes)
		require.Empty(t, rec.Body.Bytes())
	})

	t.Run("partial stream has no trailer and next response is valid", func(t *testing.T) {
		rec := httptest.NewRecorder()
		var writer *gzipResponseWriter
		handler := MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writer = w.(*gzipResponseWriter)
			_, _ = io.WriteString(w, "partial")
			writer.Flush()
			panic("aborted")
		}))
		require.PanicsWithValue(t, "aborted", func() { handler.ServeHTTP(rec, newGzipRequest()) })
		require.Nil(t, writer.gz)
		require.Equal(t, "gzip", rec.Result().Header.Get("Content-Encoding"))
		zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		require.NoError(t, err)
		defer zr.Close()
		plain, err := io.ReadAll(zr)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Equal(t, "partial", string(plain))

		next := httptest.NewRecorder()
		MakeHTTPGzipHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "complete")
		})).ServeHTTP(next, newGzipRequest())
		require.Equal(t, "complete", gunzip(t, next.Body.Bytes()))
	})
}
