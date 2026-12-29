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
	"fmt"
	"testing"
)

var routerBenchmarkSink *Router

func BenchmarkRouters(b *testing.B) {
	for _, count := range []int{10, 200} {
		for _, tc := range []struct {
			name, domain string
		}{
			{"exact", "app.example.com"},
			{"wildcard", "*.example.com"},
			{"catch-all", "*"},
		} {
			routers := NewRouters()
			// Keep the hit last in the descending location list at both sizes.
			for i := range count {
				if err := routers.Add(tc.domain, fmt.Sprintf("/api/%03d/", i), "", i); err != nil {
					b.Fatal(err)
				}
			}

			// Get takes the literal registered key. Only getByRoute resolves a hostname.
			for _, lookup := range []struct {
				name, host string
				get        func(string, string, string) (*Router, bool)
			}{
				{"Get", tc.domain, routers.Get},
				{"getByRoute", "app.example.com", routers.getByRoute},
			} {
				b.Run(fmt.Sprintf("%s/%s/routes-%d", lookup.name, tc.name, count), func(b *testing.B) {
					var route *Router
					var ok bool
					b.ReportAllocs()
					for b.Loop() {
						route, ok = lookup.get(lookup.host, "/api/000/items", "")
					}
					if !ok || route.domain != tc.domain || route.payload != 0 {
						b.Fatalf("unexpected route: %+v", route)
					}
					routerBenchmarkSink = route
				})
			}
		}
	}
}
