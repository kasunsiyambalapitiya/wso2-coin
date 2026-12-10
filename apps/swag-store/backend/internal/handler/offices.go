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
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/reqctx"
)

// OfficeStore is the pickup-office persistence.
type OfficeStore interface {
	Offices(ctx context.Context, activeOnly bool) ([]repository.Office, error)
	DefaultOfficeID(ctx context.Context, email string, hrOfficeID func() *int) (string, error)
	SelectHROffice(ctx context.Context, a repository.Actor, h repository.HROffice) (*repository.Office, error)
	PatchOffice(ctx context.Context, a repository.Actor, id string, patch func(*repository.Office) error) (*repository.Office, error)
}

// HROffices reads HR's office list (hr.Client).
type HROffices interface {
	GetOffices(ctx context.Context) ([]hr.Office, error)
}

// employeeOfficeWait caps the HR lookup behind the default pickup office. The
// default is only a hint, so the office list doesn't wait long for it.
var employeeOfficeWait = 3 * time.Second

// OfficesHandler serves pickup offices to shoppers and Fulfilment Ops.
type OfficesHandler struct {
	store     OfficeStore
	hr        HROffices
	employees EmployeeLookup
}

// NewOfficesHandler builds the handler. employees is the cached HR employee
// lookup (hr.Cache), which carries the employee's office.
func NewOfficesHandler(s OfficeStore, offices HROffices, employees EmployeeLookup) *OfficesHandler {
	return &OfficesHandler{store: s, hr: offices, employees: employees}
}

func actorOf(c *gin.Context) repository.Actor {
	u := reqctx.UserFrom(c.Request.Context())
	return repository.Actor{Email: u.Email, UserID: u.UserID}
}

// List returns active offices and the caller's default (backend-spec §7.5):
// the last order's office while it is open, else the office picked from the
// caller's HR office. HR is asked only when the last order doesn't settle it,
// and only as a hint: when HR fails, there is no default.
func (h *OfficesHandler) List(c *gin.Context) {
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	offices, err := h.store.Offices(ctx, true)
	if err != nil {
		writeInternal(c, "offices: list failed", err)
		return
	}
	def, err := h.store.DefaultOfficeID(ctx, u.Email, func() *int { return h.employeeOfficeID(ctx, u.Email) })
	if err != nil {
		writeInternal(c, "offices: default failed", err)
		return
	}
	out := make([]officeJSON, 0, len(offices))
	for _, o := range offices {
		out = append(out, officeJSON{ID: o.ID, Name: o.Name, Address: o.Address, CollectionPoint: o.CollectionPoint,
			Hours: o.Hours, LeadTimeDays: o.LeadTimeDays})
	}
	writeJSON(c, http.StatusOK, gin.H{"items": out, "defaultOfficeId": strPtr(def)})
}

// employeeOfficeID is the caller's HR office id from the cached employee
// record, or nil when HR has none or doesn't answer within employeeOfficeWait.
func (h *OfficesHandler) employeeOfficeID(ctx context.Context, email string) *int {
	hctx, cancel := context.WithTimeout(ctx, employeeOfficeWait)
	defer cancel()
	emp, err := h.employees.Lookup(hctx, email)
	if err != nil {
		slog.WarnContext(ctx, "offices: HR lookup failed; default office without the HR office", "err", err)
		return nil
	}
	if emp == nil {
		return nil
	}
	return emp.OfficeID
}

// AdminList returns every pickup office, including closed ones.
func (h *OfficesHandler) AdminList(c *gin.Context) {
	offices, err := h.store.Offices(c.Request.Context(), false)
	if err != nil {
		writeInternal(c, "offices: list failed", err)
		return
	}
	writeJSON(c, http.StatusOK, gin.H{"items": offices})
}

type hrOfficeJSON struct {
	HROfficeID int      `json:"hrOfficeId"`
	Name       string   `json:"name"`
	Country    string   `json:"country"`
	Addresses  []string `json:"addresses"`
	// PickupOfficeID is the pickup office made from this HR office, or null when it was never picked.
	PickupOfficeID *string `json:"pickupOfficeId"`
	// Active is true while that pickup office is open for pickup.
	Active bool `json:"active"`
}

// HROfficeList returns HR's offices, each with the pickup office picked from it, if any.
func (h *OfficesHandler) HROfficeList(c *gin.Context) {
	ctx := c.Request.Context()
	offices, err := h.hr.GetOffices(ctx)
	if err != nil {
		writeHROfficesUnavailable(c, err)
		return
	}
	stored, err := h.store.Offices(ctx, false)
	if err != nil {
		writeInternal(c, "offices: list failed", err)
		return
	}
	picked := map[int]repository.Office{}
	for _, o := range stored {
		if o.HROfficeID != nil {
			picked[*o.HROfficeID] = o
		}
	}
	out := make([]hrOfficeJSON, 0, len(offices))
	for _, o := range offices {
		item := hrOfficeJSON{HROfficeID: o.ID, Name: o.Name, Country: o.Country, Addresses: o.Addresses}
		if p, ok := picked[o.ID]; ok {
			item.PickupOfficeID, item.Active = &p.ID, p.Active
		}
		out = append(out, item)
	}
	writeJSON(c, http.StatusOK, gin.H{"items": out})
}

func writeHROfficesUnavailable(c *gin.Context, err error) {
	slog.ErrorContext(c.Request.Context(), "offices: HR office list failed", "err", err)
	writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgHROfficesUnavailable, CodeHRUnavailable)
}

// Column sizes of swag_pickup_offices, in characters, and the lead time bound.
const (
	maxOfficeName    = 120
	maxOfficeAddress = 500
	maxOfficeCountry = 80
	maxCollection    = 200
	maxHours         = 200
	maxLeadTimeDays  = 60
)

// clip trims s and cuts it to max characters, so a long HR value still fits its column.
func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return strings.TrimSpace(string(r[:max]))
	}
	return s
}

// pickupOfficeFrom is an HR office as the store keeps it. Several working
// locations become one address line.
func pickupOfficeFrom(o hr.Office) repository.HROffice {
	addrs := make([]string, 0, len(o.Addresses))
	for _, a := range o.Addresses {
		if a = strings.TrimSpace(a); a != "" {
			addrs = append(addrs, a)
		}
	}
	name := clip(o.Name, maxOfficeName)
	if name == "" {
		name = "Office " + itoa(o.ID)
	}
	return repository.HROffice{ID: o.ID, Name: name, Country: clip(o.Country, maxOfficeCountry),
		Address: clip(strings.Join(addrs, "; "), maxOfficeAddress)}
}

type selectOfficeBody struct {
	HROfficeID *int `json:"hrOfficeId"`
}

// Create makes an HR office a pickup office and answers 200 with it.
// Offices come only from HR: one that isn't on HR's list is refused. Picking
// an office again opens it and refreshes it from HR; picking the HR office
// whose name matches an office added by hand links that office
// (repository.Store.SelectHROffice).
func (h *OfficesHandler) Create(c *gin.Context) {
	var b selectOfficeBody
	if !readJSON(c, &b) {
		return
	}
	if b.HROfficeID == nil {
		writeError(c, http.StatusBadRequest, "hrOfficeId is required.")
		return
	}
	// hr_office_id is an INT: a larger id would wrap onto another office's.
	if *b.HROfficeID < 1 || *b.HROfficeID > math.MaxInt32 {
		writeError(c, http.StatusBadRequest, "hrOfficeId must be between 1 and 2147483647.")
		return
	}
	offices, err := h.hr.GetOffices(c.Request.Context())
	if err != nil {
		writeHROfficesUnavailable(c, err)
		return
	}
	for _, o := range offices {
		if o.ID == *b.HROfficeID {
			saved, err := h.store.SelectHROffice(c.Request.Context(), actorOf(c), pickupOfficeFrom(o))
			h.respond(c, saved, err, http.StatusOK)
			return
		}
	}
	writeError(c, http.StatusNotFound, ErrMsgNotFound)
}

// officeBody is what Fulfilment Ops set on an office: what HR doesn't supply.
type officeBody struct {
	CollectionPoint *string `json:"collectionPoint"`
	Hours           *string `json:"hours"`
	LeadTimeDays    *int    `json:"leadTimeDays"`
	Sort            *int    `json:"sort"`
	Active          *bool   `json:"active"`
}

func (b officeBody) apply(o *repository.Office) error {
	if b.CollectionPoint != nil {
		cp := strings.TrimSpace(*b.CollectionPoint)
		if len([]rune(cp)) > maxCollection {
			return errors.New("collectionPoint must be at most " + itoa(maxCollection) + " characters.")
		}
		if cp == "" {
			cp = repository.DefaultCollectionPoint
		}
		o.CollectionPoint = cp
	}
	if b.Hours != nil {
		hours := strings.TrimSpace(*b.Hours)
		if len([]rune(hours)) > maxHours {
			return errors.New("hours must be at most " + itoa(maxHours) + " characters.")
		}
		o.Hours = hours
	}
	if b.LeadTimeDays != nil {
		if *b.LeadTimeDays < 0 || *b.LeadTimeDays > maxLeadTimeDays {
			return errors.New("leadTimeDays must be between 0 and " + itoa(maxLeadTimeDays) + ".")
		}
		o.LeadTimeDays = *b.LeadTimeDays
	}
	if b.Sort != nil {
		// sort is an INT column: a value outside it would wrap.
		if *b.Sort < math.MinInt32 || *b.Sort > math.MaxInt32 {
			return errors.New("sort must be between -2147483648 and 2147483647.")
		}
		o.Sort = *b.Sort
	}
	if b.Active != nil {
		o.Active = *b.Active
	}
	return nil
}

// Update edits what HR doesn't supply: the collection point, opening hours,
// lead time and sort order, and opens or closes the office. The name, address
// and country come from HR (pick the office again to refresh them). Offices
// are closed, never deleted.
func (h *OfficesHandler) Update(c *gin.Context) {
	id, ok := uuidParam(c, "id")
	if !ok {
		return
	}
	var b officeBody
	if !readJSON(c, &b) {
		return
	}
	// The patch is applied to the row as locked inside the save, so a
	// concurrent edit of another field is not undone.
	var invalid error
	saved, err := h.store.PatchOffice(c.Request.Context(), actorOf(c), id, func(o *repository.Office) error {
		invalid = b.apply(o)
		return invalid
	})
	if invalid != nil {
		writeError(c, http.StatusBadRequest, invalid.Error())
		return
	}
	h.respond(c, saved, err, http.StatusOK)
}

func (h *OfficesHandler) respond(c *gin.Context, saved *repository.Office, err error, status int) {
	switch {
	case errors.Is(err, repository.ErrConflict):
		writeErrorCode(c, http.StatusConflict, ErrMsgStateConflict, CodeStateConflict)
	case errors.Is(err, repository.ErrNotFound):
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
	case err != nil:
		writeInternal(c, "offices: save failed", err)
	default:
		writeJSON(c, status, saved)
	}
}
