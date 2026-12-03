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
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/reqctx"
)

// EmployeeLookup reads an HR record (hr.Cache). (nil, nil) means HR has no such employee.
type EmployeeLookup interface {
	Lookup(ctx context.Context, email string) (*hr.Employee, error)
}

// UsersHandler serves GET /users/me.
type UsersHandler struct {
	hr EmployeeLookup
}

// NewUsersHandler builds the handler.
func NewUsersHandler(employees EmployeeLookup) *UsersHandler {
	return &UsersHandler{hr: employees}
}

type houseJSON struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// meResponse is backend-spec §6.2. The four HR fields are null when HR could not be read
// (hrAvailable false); employeeStatus, leadName and house are also null for a gap in the record.
// The lead's email is never sent: the form shows the lead's name only.
type meResponse struct {
	Email          string     `json:"email"`
	FirstName      string     `json:"firstName"`
	LastName       string     `json:"lastName"`
	HRAvailable    bool       `json:"hrAvailable"`
	EmployeeStatus *string    `json:"employeeStatus"`
	CanClaim       *bool      `json:"canClaim"`
	LeadName       *string    `json:"leadName"`
	House          *houseJSON `json:"house"`
}

// Me returns the caller and what HR says about them. It never fails because of HR: when the caller's own
// lookup fails it answers 200 with hrAvailable false. A caller HR does not know is hrAvailable true, with
// canClaim false. The lead's name is a second lookup that, when it fails, leaves leadName null.
func (h *UsersHandler) Me(c *gin.Context) {
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	resp := meResponse{Email: u.Email, FirstName: u.FirstName, LastName: u.LastName}
	emp, err := h.hr.Lookup(ctx, u.Email)
	if err != nil {
		slog.WarnContext(ctx, "users/me: HR lookup failed", "err", apierror.LogSafe(err))
		writeJSON(c, http.StatusOK, resp)
		return
	}
	resp.HRAvailable = true
	canClaim := hr.CanClaim(emp)
	resp.CanClaim = &canClaim
	if emp != nil {
		status := emp.EmployeeStatus
		resp.EmployeeStatus = &status
		if resp.FirstName == "" && resp.LastName == "" {
			resp.FirstName, resp.LastName = emp.FirstName, emp.LastName
		}
		if emp.HouseID != nil {
			resp.House = &houseJSON{ID: *emp.HouseID, Name: emp.House}
		}
		resp.LeadName = h.leadName(ctx, emp.ManagerEmail)
	}
	writeJSON(c, http.StatusOK, resp)
}

// leadName is the display name of the employee at managerEmail, or nil when there is no lead, HR has no
// record of them, they have no name, or the lookup fails.
func (h *UsersHandler) leadName(ctx context.Context, managerEmail string) *string {
	managerEmail = strings.TrimSpace(managerEmail)
	if managerEmail == "" {
		return nil
	}
	lead, err := h.hr.Lookup(ctx, managerEmail)
	if err != nil {
		slog.WarnContext(ctx, "users/me: lead lookup failed", "err", apierror.LogSafe(err))
		return nil
	}
	if lead == nil {
		return nil
	}
	return nullable(strings.TrimSpace(lead.FirstName + " " + lead.LastName))
}
