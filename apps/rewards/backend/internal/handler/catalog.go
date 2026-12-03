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
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/repository"
)

// catalogCacheControl lets the browser keep the catalog for five minutes. It is private: the response is
// the same for everyone, but it sits behind the signed-in user's token.
const catalogCacheControl = "private, max-age=300"

// CatalogReader is the catalog's read side.
type CatalogReader interface {
	Catalog(ctx context.Context) ([]repository.CategoryTree, error)
}

// CatalogHandler serves GET /catalog: the claim rules and the activity tree. It reads only the database,
// so browsing works while HR and the wallet service are down.
type CatalogHandler struct {
	store      CatalogReader
	launch     time.Time
	windowDays int
}

// NewCatalogHandler builds the handler. launch is REWARDS_LAUNCH_DATE and windowDays is
// REWARDS_CLAIM_WINDOW_DAYS (0 = no window); both are sent so the form can bound its date picker.
func NewCatalogHandler(store CatalogReader, launch time.Time, windowDays int) *CatalogHandler {
	return &CatalogHandler{store: store, launch: launch, windowDays: windowDays}
}

type catalogJSON struct {
	LaunchDate      string         `json:"launchDate"`
	ClaimWindowDays int            `json:"claimWindowDays"`
	Categories      []categoryJSON `json:"categories"`
}

type categoryJSON struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Caption       string            `json:"caption"`
	Subcategories []subcategoryJSON `json:"subcategories"`
}

type subcategoryJSON struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Activities []activityJSON `json:"activities"`
}

type activityJSON struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Coins          int     `json:"coins"`
	MaxPerYear     *int    `json:"maxPerYear"`
	Approver       string  `json:"approver"`
	TakesOrganizer bool    `json:"takesOrganizer"`
	EventGroup     *string `json:"eventGroup"`
	Automatic      bool    `json:"automatic"`
	LimitText      *string `json:"limitText"`
	Hint           *string `json:"hint"`
}

// takesOrganizer is true for the two approver kinds that let the employee name an organizer.
func takesOrganizer(a catalog.Approver) bool {
	return a == catalog.ApproverOrganizer || a == catalog.ApproverOrganizerOrPeopleOps
}

// nullable turns the repository's "empty means NULL" strings into JSON null.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Get returns the rules and the tree of active activities, in shelf order.
func (h *CatalogHandler) Get(c *gin.Context) {
	tree, err := h.store.Catalog(c.Request.Context())
	if err != nil {
		writeInternal(c, "catalog: read failed", err)
		return
	}
	out := catalogJSON{
		LaunchDate:      h.launch.Format(time.DateOnly),
		ClaimWindowDays: h.windowDays,
		Categories:      make([]categoryJSON, 0, len(tree)),
	}
	for _, cat := range tree {
		cj := categoryJSON{ID: cat.ID, Name: cat.Name, Caption: cat.Caption, Subcategories: make([]subcategoryJSON, 0, len(cat.Subcategories))}
		for _, sub := range cat.Subcategories {
			sj := subcategoryJSON{ID: sub.ID, Name: sub.Name, Activities: make([]activityJSON, 0, len(sub.Activities))}
			for _, a := range sub.Activities {
				sj.Activities = append(sj.Activities, activityJSON{
					ID: a.ID, Name: a.Name, Coins: a.Coins, MaxPerYear: a.MaxPerYear, Approver: string(a.Approver),
					TakesOrganizer: takesOrganizer(a.Approver), EventGroup: nullable(a.EventGroup), Automatic: a.Automatic,
					LimitText: nullable(a.LimitText), Hint: nullable(a.Hint),
				})
			}
			cj.Subcategories = append(cj.Subcategories, sj)
		}
		out.Categories = append(out.Categories, cj)
	}
	c.Header("Cache-Control", catalogCacheControl)
	writeJSON(c, http.StatusOK, out)
}
