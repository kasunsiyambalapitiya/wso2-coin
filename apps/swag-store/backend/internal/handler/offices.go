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
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/reqctx"
)

// OfficeStore is the pickup-office persistence.
type OfficeStore interface {
	Offices(ctx context.Context, activeOnly bool) ([]repository.Office, error)
	DefaultOfficeID(ctx context.Context, email string, hrOfficeID *int) (string, error)
	SelectHROffice(ctx context.Context, a repository.Actor, h repository.HROffice) (*repository.Office, error)
	PatchOffice(ctx context.Context, a repository.Actor, id string, patch func(*repository.Office) error) (*repository.Office, error)
}

// HROffices reads offices from the HR Entity (hr.Client).
type HROffices interface {
	GetOffices(ctx context.Context) ([]hr.Office, error)
	GetEmployeeOfficeID(ctx context.Context, email string) (*int, error)
}

// employeeOfficeWait caps the HR call behind the default pickup office. The
// default is only a hint, so the office list doesn't wait long for it.
var employeeOfficeWait = 3 * time.Second

// OfficesHandler serves pickup offices to shoppers and Fulfilment Ops.
type OfficesHandler struct {
	store OfficeStore
	hr    HROffices
}

// NewOfficesHandler builds the handler.
func NewOfficesHandler(s OfficeStore, offices HROffices) *OfficesHandler {
	return &OfficesHandler{store: s, hr: offices}
}

func actorOf(c *gin.Context) repository.Actor {
	u := reqctx.UserFrom(c.Request.Context())
	return repository.Actor{Email: u.Email, UserID: u.UserID}
}

// List returns active offices and the caller's default (backend-spec §7.5).
// HR is only a hint here: when it fails, the default falls back to the last order.
func (h *OfficesHandler) List(c *gin.Context) {
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	offices, err := h.store.Offices(ctx, true)
	if err != nil {
		writeInternal(c, "offices: list failed", err)
		return
	}
	hctx, cancel := context.WithTimeout(ctx, employeeOfficeWait)
	hrOfficeID, err := h.hr.GetEmployeeOfficeID(hctx, u.Email)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "offices: HR office lookup failed; default office without it", "err", err)
		hrOfficeID = nil
	}
	def, err := h.store.DefaultOfficeID(ctx, u.Email, hrOfficeID)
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

// Column sizes of swag_pickup_offices, in characters.
const (
	maxOfficeName    = 120
	maxOfficeAddress = 500
	maxOfficeCountry = 80
	maxCollection    = 200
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

// Create makes an HR office a pickup office. Offices come only from HR: one
// that isn't on HR's list is refused.
func (h *OfficesHandler) Create(c *gin.Context) {
	var b selectOfficeBody
	if !readJSON(c, &b) {
		return
	}
	if b.HROfficeID == nil || *b.HROfficeID <= 0 {
		writeError(c, http.StatusBadRequest, "hrOfficeId is required.")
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

type officeBody struct {
	CollectionPoint *string `json:"collectionPoint"`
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
	if b.Active != nil {
		o.Active = *b.Active
	}
	return nil
}

// Update edits an office's collection point, or opens or closes it. The rest
// comes from HR. Offices are closed, never deleted.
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
		writeErrorCode(c, http.StatusConflict, "An office with this name already exists.", CodeStateConflict)
	case errors.Is(err, repository.ErrNotFound):
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
	case err != nil:
		writeInternal(c, "offices: save failed", err)
	default:
		writeJSON(c, status, saved)
	}
}
