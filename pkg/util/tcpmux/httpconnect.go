// Copyright 2020 guylewin, guy@lewin.co.il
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

package tcpmux

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	libio "github.com/fatedier/golib/io"
	libnet "github.com/fatedier/golib/net"

	httppkg "github.com/fatedier/frp/pkg/util/http"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/util"
	"github.com/fatedier/frp/pkg/util/vhost"
)

type HTTPConnectTCPMuxerOption func(*HTTPConnectTCPMuxer)

func WithNotFoundPage(page *vhost.NotFoundPage) HTTPConnectTCPMuxerOption {
	return func(m *HTTPConnectTCPMuxer) {
		m.notFoundPage = page
	}
}

type HTTPConnectTCPMuxer struct {
	*vhost.Muxer

	// If passthrough is set to true, the CONNECT request will be forwarded to the backend service.
	// Otherwise, it will return an OK response to the client and forward the remaining content to the backend service.
	passthrough  bool
	notFoundPage *vhost.NotFoundPage
}

func NewHTTPConnectTCPMuxer(
	listener net.Listener,
	passthrough bool,
	timeout time.Duration,
	opts ...HTTPConnectTCPMuxerOption,
) (*HTTPConnectTCPMuxer, error) {
	ret := &HTTPConnectTCPMuxer{
		passthrough:  passthrough,
		notFoundPage: vhost.NewNotFoundPage(""),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(ret)
		}
	}
	if ret.notFoundPage == nil {
		ret.notFoundPage = vhost.NewNotFoundPage("")
	}
	mux, err := vhost.NewMuxer(
		listener,
		ret.getHostFromHTTPConnect,
		timeout,
		vhost.WithCheckAuthFunc(ret.auth),
		vhost.WithSuccessHookFunc(ret.sendConnectResponse),
		vhost.WithFailHookFunc(ret.vhostFailed),
	)
	if err != nil {
		return nil, err
	}
	ret.Muxer = mux
	return ret, nil
}

func (muxer *HTTPConnectTCPMuxer) readHTTPConnectRequest(rd io.Reader) (host, httpUser, httpPwd string, err error) {
	return muxer.readHTTPConnectRequestBuf(bufio.NewReader(rd))
}

func (muxer *HTTPConnectTCPMuxer) readHTTPConnectRequestBuf(bufioReader *bufio.Reader) (host, httpUser, httpPwd string, err error) {
	req, err := http.ReadRequest(bufioReader)
	if err != nil {
		return
	}

	if req.Method != "CONNECT" {
		err = fmt.Errorf("connections to tcp vhost must be of method CONNECT")
		return
	}

	host, _ = httppkg.CanonicalHost(req.Host)
	proxyAuth := req.Header.Get("Proxy-Authorization")
	if proxyAuth != "" {
		httpUser, httpPwd, _ = httppkg.ParseBasicAuth(proxyAuth)
	}
	return
}

func (muxer *HTTPConnectTCPMuxer) sendConnectResponse(c net.Conn, _ map[string]string) error {
	if muxer.passthrough {
		return nil
	}
	res := httppkg.OkResponse()
	if res.Body != nil {
		defer res.Body.Close()
	}
	return res.Write(c)
}

func (muxer *HTTPConnectTCPMuxer) auth(c net.Conn, username, password string, reqInfo map[string]string) (bool, error) {
	reqUsername := reqInfo["HTTPUser"]
	reqPassword := reqInfo["HTTPPwd"]
	userOK := util.ConstantTimeEqString(username, reqUsername)
	pwdOK := util.ConstantTimeEqString(password, reqPassword)
	if userOK && pwdOK {
		return true, nil
	}

	resp := httppkg.ProxyUnauthorizedResponse()
	if resp.Body != nil {
		defer resp.Body.Close()
	}
	_ = resp.Write(c)
	return false, nil
}

func (muxer *HTTPConnectTCPMuxer) vhostFailed(c net.Conn) {
	res := muxer.notFoundPage.Response()
	if res.Body != nil {
		defer res.Body.Close()
	}
	_ = res.Write(c)
	_ = c.Close()
}

func (muxer *HTTPConnectTCPMuxer) getHostFromHTTPConnect(c net.Conn) (net.Conn, map[string]string, error) {
	reqInfoMap := make(map[string]string, 0)

	var (
		outConn net.Conn
		bufRd   *bufio.Reader
	)
	if muxer.passthrough {
		sc, rd := libnet.NewSharedConn(c)
		outConn = sc
		bufRd = bufio.NewReader(rd)
	} else {
		bufRd = bufio.NewReader(c)
	}

	host, httpUser, httpPwd, err := muxer.readHTTPConnectRequestBuf(bufRd)
	if err != nil {
		return nil, reqInfoMap, err
	}

	reqInfoMap["Host"] = host
	reqInfoMap["Scheme"] = "tcp"
	reqInfoMap["HTTPUser"] = httpUser
	reqInfoMap["HTTPPwd"] = httpPwd

	if !muxer.passthrough {
		if n := bufRd.Buffered(); n > 0 {
			buffered, err := bufRd.Peek(n)
			if err != nil {
				return nil, reqInfoMap, err
			}
			prefix := bytes.Clone(buffered)
			outConn = netpkg.WrapReadWriteCloserToConn(
				libio.WrapReadWriteCloser(io.MultiReader(bytes.NewReader(prefix), c), c, c.Close),
				c,
			)
		} else {
			outConn = c
		}
	}
	return outConn, reqInfoMap, nil
}
