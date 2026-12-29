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
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"testing"
)

var httpsBenchmarkSink map[string]string

type clientHelloRecorder struct {
	readOnlyConn
	buf bytes.Buffer
}

func (c *clientHelloRecorder) Write(p []byte) (int, error) {
	return c.buf.Write(p)
}

func BenchmarkGetHTTPSHostname(b *testing.B) {
	const host = "app.example.com"
	// Capture a real ClientHello once. The empty reader ends the handshake before ServerHello.
	recorder := &clientHelloRecorder{readOnlyConn: readOnlyConn{reader: bytes.NewReader(nil)}}
	client := tls.Client(recorder, &tls.Config{ServerName: host})
	defer client.Close()
	if err := client.Handshake(); !errors.Is(err, io.EOF) {
		b.Fatalf("expected EOF after ClientHello, got %v", err)
	}

	hello := recorder.buf.Bytes()
	var src bytes.Reader
	conn := &readOnlyConn{reader: &src}
	var info map[string]string
	b.ReportAllocs()
	b.SetBytes(int64(len(hello)))
	for b.Loop() {
		src.Reset(hello)
		shared, parsed, err := GetHTTPSHostname(conn)
		if err != nil {
			b.Fatal(err)
		}
		_ = shared.Close()
		info = parsed
	}
	if info["Host"] != host || info["Scheme"] != "https" {
		b.Fatalf("unexpected ClientHello info: %v", info)
	}
	httpsBenchmarkSink = info
}
