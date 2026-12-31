// Copyright 2019 fatedier, fatedier@gmail.com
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

package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

const maxResponseBodySize = 4 << 20

type httpPlugin struct {
	options v1.HTTPPluginOptions

	url    string
	client *http.Client
}

func NewHTTPPluginOptions(options v1.HTTPPluginOptions) Plugin {
	endpoint := options.Addr + options.Path
	lowerEndpoint := strings.ToLower(endpoint)
	if !strings.HasPrefix(lowerEndpoint, "https://") && !strings.HasPrefix(lowerEndpoint, "http://") {
		endpoint = "http://" + endpoint
		lowerEndpoint = "http://" + lowerEndpoint
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 100
	tr.MaxIdleConns = max(tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	if strings.HasPrefix(lowerEndpoint, "https://") {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: !options.TLSVerify}
	}

	// Direct callers may skip config completion and validation.
	if options.TimeoutSeconds < 0 || int64(options.TimeoutSeconds) > math.MaxInt64/int64(time.Second) {
		options.TimeoutSeconds = 0
	}
	options.Complete()
	return &httpPlugin{
		options: options,
		url:     endpoint,
		client: &http.Client{
			Transport: tr,
			Timeout:   time.Duration(options.TimeoutSeconds) * time.Second,
		},
	}
}

func (p *httpPlugin) Name() string {
	return p.options.Name
}

func (p *httpPlugin) IsSupport(op string) bool {
	return slices.Contains(p.options.Ops, op)
}

func (p *httpPlugin) Handle(ctx context.Context, op string, content any) (*Response, any, error) {
	r := &Request{
		Version: APIVersion,
		Op:      op,
		Content: content,
	}
	var res Response
	res.Content = reflect.New(reflect.TypeOf(content)).Interface()
	if err := p.do(ctx, r, &res); err != nil {
		return nil, nil, err
	}
	// OpCloseProxy is notification-only. Existing plugins return a zero-value
	// Response encoded as JSON with "content": null.
	if op != OpCloseProxy && !res.Reject && !res.Unchange && res.Content == nil {
		return nil, nil, errors.New("unchange is false but content is null")
	}
	return &res, res.Content, nil
}

func (p *httpPlugin) do(ctx context.Context, r *Request, res *Response) error {
	buf, err := json.Marshal(r)
	if err != nil {
		return err
	}
	v := url.Values{}
	v.Set("version", r.Version)
	v.Set("op", r.Op)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+"?"+v.Encode(), bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("X-Frp-Reqid", GetReqidFromContext(ctx))
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("do http request error code: %d", resp.StatusCode)
	}
	buf, err = io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize+1))
	if err != nil {
		return err
	}
	if len(buf) > maxResponseBodySize {
		return fmt.Errorf("HTTP plugin response body exceeds %d bytes", maxResponseBodySize)
	}
	return json.Unmarshal(buf, res)
}
