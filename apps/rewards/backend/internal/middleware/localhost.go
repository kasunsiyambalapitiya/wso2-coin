// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package middleware

import (
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/httpsec"
)

// LocalHostOnly answers 403 to a request whose Host is not this machine (localhost or a loopback address, any
// port). It is mounted only when tokens are decoded without a signature check (AUTH_TOKEN_VALIDATOR_ENABLED=false).
// The listener is loopback-only then, but a web page can rebind its own name to 127.0.0.1 and send a hand-made
// token from the browser as a same-origin request; such a request carries the page's name as its Host, so this
// refuses it (security review TM-6).
func LocalHostOnly() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !httpsec.IsLoopbackHost(hostName(c.Request.Host)) {
			abortError(c, http.StatusForbidden, "Host not allowed.", "")
			return
		}
		c.Next()
	}
}

// hostName is a Host header's name or address, without the port or an IPv6 address's brackets.
func hostName(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}
