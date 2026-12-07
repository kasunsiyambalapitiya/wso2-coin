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

package handler

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
)

// Fixed messages. Clients branch on errorCode, never on these. Each feature
// adds its own next to its handler.
const (
	ErrMsgUnauthorized     = "You are not authorized to perform this action. Please try again."
	ErrMsgForbidden        = "Access to the requested resource is forbidden!"
	ErrMsgNotWSO2          = "Rewards is open to WSO2 employees only."
	ErrMsgNotFound         = "The requested resource was not found!"
	ErrMsgMethodNotAllowed = "Method not allowed."
	ErrMsgBadRequest       = "Invalid request payload."
	ErrMsgTooLarge         = "Request body too large."
	ErrMsgInternal         = "An internal server error occurred. Please try again later."
	ErrMsgInvalidUUID      = "Invalid UUID format."
	ErrMsgCoinsUnavailable = "Your wallets can't be reached right now. Please try again later."
)

// Stable error codes (snake_case).
const (
	CodeNotWSO2          = "not_wso2"
	CodeCoinsUnavailable = "coins_unavailable"
	CodeHRUnavailable    = "hr_unavailable"
)

type errorBody struct {
	Message   string `json:"message"`
	ErrorCode string `json:"errorCode,omitempty"`
}

func writeError(c *gin.Context, status int, message string) {
	writeErrorCode(c, status, message, "")
}

func writeErrorCode(c *gin.Context, status int, message, code string) {
	c.JSON(status, errorBody{Message: message, ErrorCode: code})
}

func abortError(c *gin.Context, status int, message, code string) {
	c.AbortWithStatusJSON(status, errorBody{Message: message, ErrorCode: code})
}

func writeJSON(c *gin.Context, status int, v any) {
	c.JSON(status, v)
}

// writeInternal logs err with the correlation id and writes the fixed 500. The log holds apierror.LogSafe(err):
// a MySQL error's number and an upstream status, never their text, which can quote an email.
func writeInternal(c *gin.Context, msg string, err error) {
	slog.ErrorContext(c.Request.Context(), msg, "err", apierror.LogSafe(err))
	writeError(c, http.StatusInternalServerError, ErrMsgInternal)
}

// mapUpstreamErrorGeneric logs an upstream error (its status, never its body)
// and maps it without echoing the upstream body: 502/503/504 → 503 with fallback, 404 → 404,
// anything else (including network errors) → 500 with fallback.
func mapUpstreamErrorGeneric(c *gin.Context, err error, fallback string) {
	slog.ErrorContext(c.Request.Context(), "upstream call failed", "err", apierror.LogSafe(err))
	var apiErr *apierror.Error
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusNotFound:
			writeError(c, http.StatusNotFound, ErrMsgNotFound)
			return
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			writeError(c, http.StatusServiceUnavailable, fallback)
			return
		}
	}
	writeError(c, http.StatusInternalServerError, fallback)
}

// NoStore sets Cache-Control: no-store. The route table puts it first in the chain of every /approvals/ and
// /admin/ route, before the guard and the limiter, so the guard's refusals (401, 403) and the limiter's 429 carry
// it as well as the handler's answer: these answers hold other people's claims and signed URLs and change as
// claims are decided. The auth middleware's 401 and Gin's 404 and 405 are answered before the chain, with none.
func NoStore() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Next()
	}
}

// NoRoute is the JSON 404 for unknown paths.
func NoRoute(c *gin.Context) { writeError(c, http.StatusNotFound, ErrMsgNotFound) }

// NoMethod is the JSON 405 for a known path with the wrong method.
func NoMethod(c *gin.Context) { writeError(c, http.StatusMethodNotAllowed, ErrMsgMethodNotAllowed) }
