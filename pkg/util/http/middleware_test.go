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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewRequestLogger(t *testing.T) {
	for _, tt := range []struct {
		target string
		skip   bool
		status int
	}{
		{"/metrics", true, http.StatusOK},
		{"/static/", true, http.StatusOK},
		{"/static/js/app.js", true, http.StatusNotFound},
		{"/favicon.ico?v=1", true, http.StatusOK},
		{"/api/status", false, http.StatusOK},
		{"/metrics/detail", false, http.StatusNotFound},
		{"/static", false, http.StatusMovedPermanently},
		{"/favicon.ico.bak", false, http.StatusNotFound},
	} {
		t.Run(tt.target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.target, nil)
			rec := httptest.NewRecorder()
			handler := NewRequestLogger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Same(t, req, r)
				if tt.status != http.StatusOK {
					w.WriteHeader(tt.status)
				}
				_, err := w.Write([]byte("response"))
				require.NoError(t, err)

				if tt.skip {
					require.Same(t, rec, w)
					return
				}
				rw, ok := w.(*responseWriter)
				require.True(t, ok)
				require.Equal(t, tt.status, rw.code)
			}))

			handler.ServeHTTP(rec, req)
			require.Equal(t, tt.status, rec.Code)
			require.Equal(t, "response", rec.Body.String())
		})
	}
}
