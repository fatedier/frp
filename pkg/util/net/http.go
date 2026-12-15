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

package net

import (
	"bufio"
	"compress/gzip"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fatedier/frp/pkg/util/util"
)

type HTTPAuthMiddleware struct {
	user          string
	passwd        string
	authFailDelay time.Duration
}

func NewHTTPAuthMiddleware(user, passwd string) *HTTPAuthMiddleware {
	return &HTTPAuthMiddleware{
		user:   user,
		passwd: passwd,
	}
}

func (authMid *HTTPAuthMiddleware) SetAuthFailDelay(delay time.Duration) *HTTPAuthMiddleware {
	authMid.authFailDelay = delay
	return authMid
}

func (authMid *HTTPAuthMiddleware) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqUser, reqPasswd, hasAuth := r.BasicAuth()
		if (authMid.user == "" && authMid.passwd == "") ||
			(hasAuth && util.ConstantTimeEqString(reqUser, authMid.user) &&
				util.ConstantTimeEqString(reqPasswd, authMid.passwd)) {
			next.ServeHTTP(w, r)
		} else {
			if authMid.authFailDelay > 0 {
				time.Sleep(authMid.authFailDelay)
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		}
	})
}

type HTTPGzipWrapper struct {
	h http.Handler
}

func (gw *HTTPGzipWrapper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		gw.h.ServeHTTP(w, r)
		return
	}
	addVaryAcceptEncoding(w.Header())
	if r.Method == http.MethodHead || !acceptsGzip(r) {
		gw.h.ServeHTTP(w, r)
		return
	}

	gzr := &gzipResponseWriter{ResponseWriter: w}
	completed := false
	defer func() {
		if completed {
			_ = gzr.Close()
		} else {
			// A panic must not turn a partial response into a valid gzip stream.
			gzr.discard()
		}
	}()
	gw.h.ServeHTTP(gzr, r)
	completed = true
}

func MakeHTTPGzipHandler(h http.Handler) http.Handler {
	return &HTTPGzipWrapper{
		h: h,
	}
}

func addVaryAcceptEncoding(h http.Header) {
	for _, value := range h.Values("Vary") {
		for token := range strings.SplitSeq(value, ",") {
			token = strings.Trim(token, " \t")
			if token == "*" || strings.EqualFold(token, "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

func acceptsGzip(r *http.Request) bool {
	for _, value := range r.Header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(value, ",") {
			coding, weight, hasWeight := strings.Cut(item, ";")
			coding = strings.Trim(coding, " \t")
			if !strings.EqualFold(coding, "gzip") && !strings.EqualFold(coding, "x-gzip") {
				continue
			}
			if !hasWeight || positiveGzipWeight(strings.Trim(weight, " \t")) {
				return true
			}
		}
	}
	return false
}

// RFC 9110 permits up to three fractional digits, all zero for a weight of one.
func positiveGzipWeight(weight string) bool {
	name, q, ok := strings.Cut(weight, "=")
	if !ok || !strings.EqualFold(name, "q") {
		return false
	}
	whole, fraction, _ := strings.Cut(q, ".")
	if len(fraction) > 3 {
		return false
	}
	for _, digit := range fraction {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	nonzero := strings.Trim(fraction, "0") != ""
	return whole == "1" && !nonzero || whole == "0" && nonzero
}

var gzipWriterPool = sync.Pool{
	New: func() any { return gzip.NewWriter(io.Discard) },
}

// gzipResponseWriter records the final status but delays committing it until
// the first non-empty write, a flush, or the end of the handler.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	snapshot    http.Header
	code        int
	wroteHeader bool
	decided     bool
	hijacked    bool
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	if code == http.StatusSwitchingProtocols {
		w.wroteHeader = true
		w.decided = true
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if code >= http.StatusContinue && code < http.StatusOK {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.wroteHeader = true
	w.code = code
	if !bodyAllowedForStatus(code) {
		w.decided = true
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if !w.decided {
		w.snapshot = w.Header().Clone()
	}
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if len(b) == 0 {
		if !w.wroteHeader {
			// Freeze the headers now and defer compression until there is a body.
			w.WriteHeader(http.StatusOK)
		}
		return 0, nil
	}
	if !w.wroteHeader {
		w.wroteHeader = true
		w.code = http.StatusOK
	}
	if !w.decided {
		w.decide(b)
	}
	if w.gz != nil {
		return w.gz.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *gzipResponseWriter) decide(firstChunk []byte) {
	hdr := w.snapshot
	if hdr == nil {
		hdr = w.Header()
	}
	if !bodyAllowedForStatus(w.code) || w.code == http.StatusPartialContent ||
		hdr.Get("Content-Range") != "" || hdr.Get("Content-Encoding") != "" {
		w.commitHeader()
		return
	}

	if _, hasType := hdr["Content-Type"]; !hasType {
		hdr.Set("Content-Type", http.DetectContentType(firstChunk))
	}
	addVaryAcceptEncoding(hdr)
	hdr.Set("Content-Encoding", "gzip")
	hdr.Del("Content-Length")
	hdr.Del("Accept-Ranges")
	w.commitHeader()

	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
}

func (w *gzipResponseWriter) commitHeader() {
	w.decided = true
	if w.snapshot == nil {
		w.ResponseWriter.WriteHeader(w.code)
		return
	}

	hdr := w.Header()
	declared := w.snapshot.Values("Trailer")
	var live http.Header
	if len(declared) > 0 {
		live = maps.Clone(hdr)
	}

	// Keep prefixed trailers live while restoring the ordinary headers in place.
	for key := range hdr {
		if !strings.HasPrefix(key, http.TrailerPrefix) {
			delete(hdr, key)
		}
	}
	for key, values := range w.snapshot {
		if !strings.HasPrefix(key, http.TrailerPrefix) {
			hdr[key] = values
		}
	}
	w.snapshot = nil
	w.ResponseWriter.WriteHeader(w.code)

	// Apply declared trailers after the commit so they aren't also sent as headers.
	for _, value := range declared {
		for token := range strings.SplitSeq(value, ",") {
			key := http.CanonicalHeaderKey(strings.Trim(token, " \t"))
			if values, ok := live[key]; ok {
				hdr[key] = values
			} else {
				delete(hdr, key)
			}
		}
	}
}

func (w *gzipResponseWriter) Close() error {
	if w.hijacked {
		return nil
	}
	if w.gz != nil {
		err := w.gz.Close()
		w.discard()
		return err
	}
	if !w.decided && w.wroteHeader {
		w.commitHeader()
	}
	return nil
}

func (w *gzipResponseWriter) discard() {
	if w.hijacked || w.gz == nil {
		return
	}
	w.gz.Reset(io.Discard)
	gzipWriterPool.Put(w.gz)
	w.gz = nil
}

func (w *gzipResponseWriter) Flush() {
	_ = w.FlushError()
}

func (w *gzipResponseWriter) FlushError() error {
	if !w.decided {
		if !w.wroteHeader {
			w.wroteHeader = true
			w.code = http.StatusOK
		}
		w.commitHeader()
	}
	if w.gz != nil {
		if err := w.gz.Flush(); err != nil {
			return err
		}
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if !w.decided && w.wroteHeader {
		w.commitHeader()
	}
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
		w.decided = true
	}
	return conn, rw, err
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func bodyAllowedForStatus(code int) bool {
	return (code < http.StatusContinue || code >= http.StatusOK) &&
		code != http.StatusNoContent && code != http.StatusNotModified
}
