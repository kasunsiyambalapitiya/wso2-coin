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
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/reqctx"
)

// ErrMsgDirectoryUnavailable is the 503 message of the organizer search.
const ErrMsgDirectoryUnavailable = "The employee search can't be reached right now. Please try again later."

// errMsgQueryTooShort names the field, as the other 400s do.
const errMsgQueryTooShort = "q must be at least 3 characters."

// DirectorySearcher is the HR directory (hr.Directory).
type DirectorySearcher interface {
	Search(ctx context.Context, q, excludeEmail string, limit int) ([]hr.Person, error)
}

// EmployeesHandler serves GET /employees.
type EmployeesHandler struct{ dir DirectorySearcher }

// NewEmployeesHandler builds the handler.
func NewEmployeesHandler(d DirectorySearcher) *EmployeesHandler { return &EmployeesHandler{dir: d} }

// employeeJSON is one search result (backend-spec §6.2). Only what the organizer picker shows.
type employeeJSON struct {
	Email     string `json:"email"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

// Search is the organizer search: at most 10 active employees whose name or email starts with q, the caller
// left out. q needs 3 characters (counted as characters, after trimming), so the directory cannot be listed
// a letter at a time; a shorter q is 400 and never reaches HR. With no directory to serve it is 503
// hr_unavailable. The query text and the people found are never logged.
func (h *EmployeesHandler) Search(c *gin.Context) {
	ctx := c.Request.Context()
	q := strings.TrimSpace(c.Query("q"))
	if utf8.RuneCountInString(q) < hr.MinQueryLength {
		writeError(c, http.StatusBadRequest, errMsgQueryTooShort)
		return
	}
	var self string
	if u := reqctx.UserFrom(ctx); u != nil {
		self = u.Email
	}
	people, err := h.dir.Search(ctx, q, self, hr.MaxResults)
	if err != nil {
		slog.ErrorContext(ctx, "employees: directory search failed", "err", apierror.LogSafe(err))
		if errors.Is(err, hr.ErrUnavailable) {
			writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgDirectoryUnavailable, CodeHRUnavailable)
			return
		}
		writeError(c, http.StatusInternalServerError, ErrMsgInternal)
		return
	}
	out := make([]employeeJSON, 0, len(people))
	for _, p := range people {
		out = append(out, employeeJSON{Email: p.Email, FirstName: p.FirstName, LastName: p.LastName})
	}
	writeJSON(c, http.StatusOK, out)
}
