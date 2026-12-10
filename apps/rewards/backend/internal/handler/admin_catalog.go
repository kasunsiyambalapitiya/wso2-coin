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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// Messages and codes of the catalog management routes. Each message is fixed: it holds none of the request, and
// the formats are filled only with the nouns of catalogNoun, parentNoun and childNoun.
const (
	ErrMsgCatalogVersionConflict = "Someone changed this %s. Reload to see their change."
	ErrMsgCatalogParentRetired   = "This %s's %s is retired. Restore it first."
	ErrMsgCatalogHasChildren     = "This %s still has %s. Remove them first."
	ErrMsgCatalogHasActive       = "This %s still has active %s. Retire them first."
	ErrMsgCatalogInUse           = "A claim used this activity, so it can't be deleted. Retire it instead."
	ErrMsgCatalogAutomatic       = "Automatic activities are added by the system and can't be changed."
	ErrMsgCatalogBusy            = "The catalog is busy. Try again in a moment."

	errMsgFieldRequired     = "%s is required."
	errMsgNullableRequired  = "%s is required. Send null for none."
	errMsgBadCatalogID      = "The id in the path is not a catalog id."
	errMsgBadCatalogVersion = "version is required and must be 0 or more."
	errMsgBadDirection      = `direction must be "up" or "down".`
	errMsgBadEntityType     = "entityType must be CATEGORY, SUBCATEGORY or ACTIVITY."
	errMsgBadEntityID       = "entityId must be a catalog id."
	errMsgBadCategoryID     = "categoryId must be a category id."
	errMsgBadSubcategoryID  = "subcategoryId must be a sub-category id."

	CodeVersionConflict   = "version_conflict"
	CodeParentRetired     = "parent_retired"
	CodeHasChildren       = "has_children"
	CodeHasActiveChildren = "has_active_children"
	CodeInUse             = "in_use"
	CodeAutomaticActivity = "automatic_activity"
	CodeCatalogBusy       = "catalog_busy"
)

// The directions of a move, and the audit actions a write logs: the same words as rw_catalog_audit.action.
const (
	directionUp   = "up"
	directionDown = "down"

	actionCatalogCreated   = "created"
	actionCatalogUpdated   = "updated"
	actionCatalogMovedUp   = "moved_up"
	actionCatalogMovedDown = "moved_down"
	actionCatalogRetired   = "retired"
	actionCatalogRestored  = "restored"
	actionCatalogDeleted   = "deleted"
)

// AdminCatalogStore is the catalog manager's side of the store (repository.Store). Every write takes the actor
// whose audit row it writes, and answers the item as it is afterwards, without its children. The errors are the
// repository's: a *catalog.FieldError for a field a rule refuses, ErrNotFound for an unknown item or parent,
// ErrVersionConflict, ErrParentRetired, ErrAutomaticActivity, ErrInUse, ErrHasChildren, ErrHasActiveChildren, and
// ErrCategorySetBusy when a write that takes the category lock (a create or a delete of any item, a move, retire or
// restore of a category) could not get it. An edit, a move, a retire or a
// restore reports whether it changed anything: an edit that gives the item the fields it has, a move with no sibling
// to swap with, a retire of a retired item and a restore of an active one answer changed false, with the same status
// as a change (200 with the item for an edit, 204 for the others) but are not logged.
type AdminCatalogStore interface {
	AdminCatalog(ctx context.Context) ([]repository.AdminCategory, error)
	CatalogAudit(ctx context.Context, k catalog.Kind, id string, limit, offset int) ([]repository.AuditEntry, int, error)
	CreateCategory(ctx context.Context, a repository.Actor, f catalog.CategoryFields) (*repository.AdminCategory, error)
	UpdateCategory(ctx context.Context, a repository.Actor, id string, version int, f catalog.CategoryFields) (item *repository.AdminCategory, changed bool, err error)
	CreateSubcategory(ctx context.Context, a repository.Actor, categoryID string, f catalog.SubcategoryFields) (*repository.AdminSubcategory, error)
	UpdateSubcategory(ctx context.Context, a repository.Actor, id string, version int, f catalog.SubcategoryFields) (item *repository.AdminSubcategory, changed bool, err error)
	CreateActivity(ctx context.Context, a repository.Actor, subcategoryID string, f catalog.ActivityFields) (*repository.AdminActivity, error)
	UpdateActivity(ctx context.Context, a repository.Actor, id string, version int, f catalog.ActivityFields) (item *repository.AdminActivity, changed bool, err error)
	MoveCatalogItem(ctx context.Context, a repository.Actor, k catalog.Kind, id string, up bool) (changed bool, err error)
	RetireCatalogItem(ctx context.Context, a repository.Actor, k catalog.Kind, id string, version int) (changed bool, err error)
	RestoreCatalogItem(ctx context.Context, a repository.Actor, k catalog.Kind, id string, version int) (changed bool, err error)
	DeleteCatalogItem(ctx context.Context, a repository.Actor, k catalog.Kind, id string, version int) error
}

// AdminCatalogHandler serves the catalog manager's routes under /admin: the whole catalog, its change history, and
// the writes that create, edit, order, retire, restore and delete categories, sub-categories and activities. The
// route chain sets Cache-Control (NoStore); these handlers set no header.
type AdminCatalogHandler struct{ store AdminCatalogStore }

// NewAdminCatalogHandler builds the handler.
func NewAdminCatalogHandler(store AdminCatalogStore) *AdminCatalogHandler {
	return &AdminCatalogHandler{store: store}
}

// The catalog manager's view of an activity, a sub-category and a category: retired ones too, each with the
// version a write must name. A write answers an item with its list of children empty; the tree is read again.
type (
	adminActivityJSON struct {
		ID            string  `json:"id"`
		SubcategoryID string  `json:"subcategoryId"`
		Name          string  `json:"name"`
		Hint          *string `json:"hint"`
		Coins         int     `json:"coins"`
		MaxPerYear    *int    `json:"maxPerYear"`
		LimitText     *string `json:"limitText"`
		Approver      string  `json:"approver"`
		Hackathon     bool    `json:"hackathon"`
		Automatic     bool    `json:"automatic"`
		Active        bool    `json:"active"`
		Claimed       bool    `json:"claimed"`
		Version       int     `json:"version"`
	}
	adminSubcategoryJSON struct {
		ID         string              `json:"id"`
		CategoryID string              `json:"categoryId"`
		Name       string              `json:"name"`
		Active     bool                `json:"active"`
		Version    int                 `json:"version"`
		Activities []adminActivityJSON `json:"activities"`
	}
	adminCategoryJSON struct {
		ID            string                 `json:"id"`
		Name          string                 `json:"name"`
		Caption       string                 `json:"caption"`
		Icon          *string                `json:"icon"` // null for none
		Active        bool                   `json:"active"`
		Version       int                    `json:"version"`
		Subcategories []adminSubcategoryJSON `json:"subcategories"`
	}
	adminCatalogJSON struct {
		Categories []adminCategoryJSON `json:"categories"`
	}
)

func toAdminActivity(a repository.AdminActivity) adminActivityJSON {
	f := a.Fields
	return adminActivityJSON{
		ID: a.ID, SubcategoryID: a.SubcategoryID, Name: f.Name, Hint: nullable(f.Hint), Coins: f.Coins, MaxPerYear: f.MaxPerYear,
		LimitText: nullable(f.LimitText), Approver: string(f.Approver), Hackathon: f.Hackathon, Automatic: a.Automatic,
		Active: a.Active, Claimed: a.Claimed, Version: a.Version,
	}
}

func toAdminSubcategory(s repository.AdminSubcategory) adminSubcategoryJSON {
	out := adminSubcategoryJSON{ID: s.ID, CategoryID: s.CategoryID, Name: s.Name, Active: s.Active, Version: s.Version,
		Activities: make([]adminActivityJSON, 0, len(s.Activities))}
	for _, a := range s.Activities {
		out.Activities = append(out.Activities, toAdminActivity(a))
	}
	return out
}

func toAdminCategory(c repository.AdminCategory) adminCategoryJSON {
	out := adminCategoryJSON{ID: c.ID, Name: c.Name, Caption: c.Caption, Icon: nullable(c.Icon), Active: c.Active, Version: c.Version,
		Subcategories: make([]adminSubcategoryJSON, 0, len(c.Subcategories))}
	for _, s := range c.Subcategories {
		out.Subcategories = append(out.Subcategories, toAdminSubcategory(s))
	}
	return out
}

// Tree answers GET /admin/catalog: every category with its sub-categories and activities, retired ones too, in
// shelf order.
func (h *AdminCatalogHandler) Tree(c *gin.Context) {
	tree, err := h.store.AdminCatalog(c.Request.Context())
	if err != nil {
		writeInternal(c, "catalog: read the tree failed", err)
		return
	}
	out := adminCatalogJSON{Categories: make([]adminCategoryJSON, 0, len(tree))}
	for _, cat := range tree {
		out.Categories = append(out.Categories, toAdminCategory(cat))
	}
	writeJSON(c, http.StatusOK, out)
}

// auditEntryJSON is one change: who, when, and the item's fields before and after (null before a create and after
// a delete). The actor's name is null when their token gave none.
type auditEntryJSON struct {
	ID         int64           `json:"id"`
	EntityType string          `json:"entityType"`
	EntityID   string          `json:"entityId"`
	Action     string          `json:"action"`
	ActorName  *string         `json:"actorName"`
	ActorEmail string          `json:"actorEmail"`
	At         time.Time       `json:"at"`
	Before     json.RawMessage `json:"before"`
	After      json.RawMessage `json:"after"`
}

type auditListJSON struct {
	Items []auditEntryJSON `json:"items"`
	Total int              `json:"total"`
}

// Audit answers GET /admin/catalog/audit?entityType=&entityId=&limit=&offset=: one page of the changes, newest
// first, and how many there are before paging. entityType is CATEGORY, SUBCATEGORY or ACTIVITY and entityId a
// catalog id; each narrows the list and either may be left out (an id alone is that id of any kind). Anything else
// is 400 before the store is asked.
func (h *AdminCatalogHandler) Audit(c *gin.Context) {
	k := catalog.Kind(c.Query("entityType"))
	switch k {
	case "", catalog.KindCategory, catalog.KindSubcategory, catalog.KindActivity:
	default:
		writeError(c, http.StatusBadRequest, errMsgBadEntityType)
		return
	}
	id := c.Query("entityId")
	if id != "" && !catalog.ValidSlug(id) {
		writeError(c, http.StatusBadRequest, errMsgBadEntityID)
		return
	}
	limit, offset, ok := paging(c)
	if !ok {
		return
	}
	entries, total, err := h.store.CatalogAudit(c.Request.Context(), k, id, limit, offset)
	if err != nil {
		writeInternal(c, "catalog: read the audit failed", err)
		return
	}
	out := auditListJSON{Items: make([]auditEntryJSON, 0, len(entries)), Total: total}
	for _, e := range entries {
		out.Items = append(out.Items, auditEntryJSON{
			ID: e.ID, EntityType: string(e.Kind), EntityID: e.EntityID, Action: e.Action, ActorName: nullable(e.ActorName),
			ActorEmail: e.ActorEmail, At: e.At, Before: e.Before, After: e.After,
		})
	}
	writeJSON(c, http.StatusOK, out)
}

// nullableField is a body field that may be null but must be in the body: a *T cannot tell a field left out from one
// sent as null, and an edit replaces every field, so a hint left out would otherwise wipe the stored one.
type nullableField[T any] struct {
	present bool
	value   *T // nil for null
}

// UnmarshalJSON is called for a field that is in the body, null included (a *T field would be set to nil without
// a call), and not for one that is left out. A wrong type is the decoder's own error, so the answer is the generic
// 400 (the decoder names the field of a mistyped plain field, not of a custom unmarshaler's).
func (n *nullableField[T]) UnmarshalJSON(raw []byte) error {
	n.present = true
	if string(raw) == "null" {
		n.value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	n.value = &v
	return nil
}

// The request bodies. readJSON refuses an unknown field, so a create that names a version, or an edit that names
// a parent, is 400. A version is a *int so that a missing one is told from 0, the version of a seeded item. Every
// field the contract marks required is required here too, except the three whose own rules refuse their absence
// (name, coins, approver: "", 0 and "" are name_required, coins_out_of_range and approver_not_allowed), so the
// pointer and nullableField fields below are the ones a missing value could not be told from an empty one. A
// category's icon is the one optional field: a create with none left out or null makes none, and an edit that leaves
// it out keeps the stored one (categoryEditBody.fields).
type (
	categoryBody struct {
		Name    string                `json:"name"`
		Caption *string               `json:"caption"`
		Icon    nullableField[string] `json:"icon"`
	}
	categoryEditBody struct {
		Version *int `json:"version"`
		categoryBody
	}
	subcategoryBody struct {
		Name string `json:"name"`
	}
	subcategoryCreateBody struct {
		CategoryID string `json:"categoryId"`
		subcategoryBody
	}
	subcategoryEditBody struct {
		Version *int `json:"version"`
		subcategoryBody
	}
	activityBody struct {
		Name       string                `json:"name"`
		Hint       nullableField[string] `json:"hint"`
		Coins      int                   `json:"coins"`
		MaxPerYear nullableField[int]    `json:"maxPerYear"`
		LimitText  nullableField[string] `json:"limitText"`
		Approver   catalog.Approver      `json:"approver"`
		Hackathon  *bool                 `json:"hackathon"`
	}
	activityCreateBody struct {
		SubcategoryID string `json:"subcategoryId"`
		activityBody
	}
	activityEditBody struct {
		Version *int `json:"version"`
		activityBody
	}
	moveBody struct {
		Direction string `json:"direction"`
	}
	versionBody struct {
		Version *int `json:"version"`
	}
)

func checkVersion(v *int) error {
	if v == nil || *v < 0 {
		return errors.New(errMsgBadCatalogVersion)
	}
	return nil
}

// validate refuses a caption that was left out or null (an empty one is a value).
func (b categoryBody) validate() error {
	if b.Caption == nil {
		return fmt.Errorf(errMsgFieldRequired, "caption")
	}
	return nil
}

// validate refuses a nullable field that was left out and a hackathon that is left out or null, in the order of
// the contract.
func (b activityBody) validate() error {
	for _, f := range []struct {
		name    string
		present bool
	}{{"hint", b.Hint.present}, {"maxPerYear", b.MaxPerYear.present}, {"limitText", b.LimitText.present}} {
		if !f.present {
			return fmt.Errorf(errMsgNullableRequired, f.name)
		}
	}
	if b.Hackathon == nil {
		return fmt.Errorf(errMsgFieldRequired, "hackathon")
	}
	return nil
}

func (b categoryEditBody) validate() error {
	if err := checkVersion(b.Version); err != nil {
		return err
	}
	return b.categoryBody.validate()
}

func (b subcategoryEditBody) validate() error { return checkVersion(b.Version) }

func (b activityEditBody) validate() error {
	if err := checkVersion(b.Version); err != nil {
		return err
	}
	return b.activityBody.validate()
}

func (b versionBody) validate() error { return checkVersion(b.Version) }

func (b subcategoryCreateBody) validate() error {
	if !catalog.ValidSlug(b.CategoryID) {
		return errors.New(errMsgBadCategoryID)
	}
	return nil
}

func (b activityCreateBody) validate() error {
	if !catalog.ValidSlug(b.SubcategoryID) {
		return errors.New(errMsgBadSubcategoryID)
	}
	return b.activityBody.validate()
}

func (b moveBody) validate() error {
	if b.Direction != directionUp && b.Direction != directionDown {
		return errors.New(errMsgBadDirection)
	}
	return nil
}

// fields is the body's category as the rules check it, for a create that validate accepted: an icon that is null
// or left out is none. The store checks the icon's form; "" reaches it as a value it refuses.
func (b categoryBody) fields() catalog.CategoryFields {
	return catalog.CategoryFields{Name: b.Name, Caption: *b.Caption, Icon: b.Icon.value}
}

// fields is the body's category for an edit: as for a create, but an icon left out keeps the stored one (KeepIcon),
// while null clears it.
func (b categoryEditBody) fields() catalog.CategoryFields {
	f := b.categoryBody.fields()
	f.KeepIcon = !b.Icon.present
	return f
}

// fields is the body's activity as the rules check it, for a body that validate accepted. The store trims and
// checks every field; a null text is "" and a null yearly limit is none.
func (b activityBody) fields() catalog.ActivityFields {
	f := catalog.ActivityFields{Name: b.Name, Coins: b.Coins, MaxPerYear: b.MaxPerYear.value, Approver: b.Approver, Hackathon: *b.Hackathon}
	if b.Hint.value != nil {
		f.Hint = *b.Hint.value
	}
	if b.LimitText.value != nil {
		f.LimitText = *b.LimitText.value
	}
	return f
}

// actorOf is the caller as the audit names them: the token's address and name.
func actorOf(c *gin.Context) repository.Actor {
	u := reqctx.UserFrom(c.Request.Context())
	return repository.Actor{Email: u.Email, Name: displayName(u)}
}

// pathID is the item's id in the path, which must be a catalog id: anything else is 400 before the store is asked.
func pathID(c *gin.Context) (string, bool) {
	id := c.Param("id")
	if !catalog.ValidSlug(id) {
		writeError(c, http.StatusBadRequest, errMsgBadCatalogID)
		return "", false
	}
	return id, true
}

// logChanged is the one line a successful write logs: the item's kind and id and the audit action, never a name,
// a field or the actor.
func logChanged(c *gin.Context, k catalog.Kind, id, action string) {
	slog.InfoContext(c.Request.Context(), "catalog_changed", "kind", string(k), "id", id, "action", action)
}

// CreateCategory answers POST /admin/categories {name, caption, icon?}: 201 and the new category, whose id is the slug
// of its name, at the end of the shelf, with the icon given (none when it is left out or null).
func (h *AdminCatalogHandler) CreateCategory(c *gin.Context) {
	var body categoryBody
	if !readJSON(c, &body) {
		return
	}
	cat, err := h.store.CreateCategory(c.Request.Context(), actorOf(c), body.fields())
	if err != nil {
		writeCatalogError(c, catalog.KindCategory, actionCatalogCreated, err)
		return
	}
	logChanged(c, catalog.KindCategory, cat.ID, actionCatalogCreated)
	writeJSON(c, http.StatusCreated, toAdminCategory(*cat))
}

// UpdateCategory answers PUT /admin/categories/{id} {version, name, caption, icon?}: 200 and the category as it is
// now. An icon left out stays as it is, null clears it, a name sets it. A body that changes nothing is the same 200
// with the item at the version the caller named, and nothing is logged.
func (h *AdminCatalogHandler) UpdateCategory(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	var body categoryEditBody
	if !readJSON(c, &body) {
		return
	}
	cat, changed, err := h.store.UpdateCategory(c.Request.Context(), actorOf(c), id, *body.Version, body.fields())
	if err != nil {
		writeCatalogError(c, catalog.KindCategory, actionCatalogUpdated, err)
		return
	}
	if changed {
		logChanged(c, catalog.KindCategory, cat.ID, actionCatalogUpdated)
	}
	writeJSON(c, http.StatusOK, toAdminCategory(*cat))
}

// CreateSubcategory answers POST /admin/subcategories {categoryId, name}: 201 and the new sub-category, at the end
// of its category. An unknown category is 404, a retired one 409 parent_retired.
func (h *AdminCatalogHandler) CreateSubcategory(c *gin.Context) {
	var body subcategoryCreateBody
	if !readJSON(c, &body) {
		return
	}
	sub, err := h.store.CreateSubcategory(c.Request.Context(), actorOf(c), body.CategoryID, catalog.SubcategoryFields{Name: body.Name})
	if err != nil {
		writeCatalogError(c, catalog.KindSubcategory, actionCatalogCreated, err)
		return
	}
	logChanged(c, catalog.KindSubcategory, sub.ID, actionCatalogCreated)
	writeJSON(c, http.StatusCreated, toAdminSubcategory(*sub))
}

// UpdateSubcategory answers PUT /admin/subcategories/{id} {version, name}: 200 and the sub-category as it is now (a
// body that changes nothing: as for UpdateCategory).
func (h *AdminCatalogHandler) UpdateSubcategory(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	var body subcategoryEditBody
	if !readJSON(c, &body) {
		return
	}
	sub, changed, err := h.store.UpdateSubcategory(c.Request.Context(), actorOf(c), id, *body.Version, catalog.SubcategoryFields{Name: body.Name})
	if err != nil {
		writeCatalogError(c, catalog.KindSubcategory, actionCatalogUpdated, err)
		return
	}
	if changed {
		logChanged(c, catalog.KindSubcategory, sub.ID, actionCatalogUpdated)
	}
	writeJSON(c, http.StatusOK, toAdminSubcategory(*sub))
}

// CreateActivity answers POST /admin/activities {subcategoryId, name, hint, coins, maxPerYear, limitText, approver,
// hackathon}: 201 and the new activity, at the end of its sub-category. An unknown sub-category is 404, a retired
// one 409 parent_retired; an approver of AUTOMATIC is 400 approver_not_allowed.
func (h *AdminCatalogHandler) CreateActivity(c *gin.Context) {
	var body activityCreateBody
	if !readJSON(c, &body) {
		return
	}
	act, err := h.store.CreateActivity(c.Request.Context(), actorOf(c), body.SubcategoryID, body.fields())
	if err != nil {
		writeCatalogError(c, catalog.KindActivity, actionCatalogCreated, err)
		return
	}
	logChanged(c, catalog.KindActivity, act.ID, actionCatalogCreated)
	writeJSON(c, http.StatusCreated, toAdminActivity(*act))
}

// UpdateActivity answers PUT /admin/activities/{id} {version, name, hint, coins, maxPerYear, limitText, approver,
// hackathon}: 200 and the activity as it is now (a body that changes nothing: as for UpdateCategory). An AUTOMATIC
// activity is 409 automatic_activity.
func (h *AdminCatalogHandler) UpdateActivity(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	var body activityEditBody
	if !readJSON(c, &body) {
		return
	}
	act, changed, err := h.store.UpdateActivity(c.Request.Context(), actorOf(c), id, *body.Version, body.fields())
	if err != nil {
		writeCatalogError(c, catalog.KindActivity, actionCatalogUpdated, err)
		return
	}
	if changed {
		logChanged(c, catalog.KindActivity, act.ID, actionCatalogUpdated)
	}
	writeJSON(c, http.StatusOK, toAdminActivity(*act))
}

// The four handlers below serve one kind of item each, so they are built by kind: POST
// /admin/{categories,subcategories,activities}/{id}/move, /retirement and /restoration, and DELETE on the item. They
// answer 204 and no body, and they read nothing of the receiver until a request comes (the route table builds them
// from a zero app). The route chain sets Cache-Control; these set no header.

// Move answers POST …/{id}/move {direction: "up" | "down"}: an active item swaps places with the nearest active
// sibling before it, or after it, passing over retired ones (they keep their place); a retired item swaps with the
// sibling next to it. An item with no sibling to swap with (at the edge, or with only retired ones beyond it) stays,
// and the answer is 204 as for a move (but nothing is logged).
func (h *AdminCatalogHandler) Move(k catalog.Kind) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := pathID(c)
		if !ok {
			return
		}
		var body moveBody
		if !readJSON(c, &body) {
			return
		}
		up := body.Direction == directionUp
		action := actionCatalogMovedDown
		if up {
			action = actionCatalogMovedUp
		}
		changed, err := h.store.MoveCatalogItem(c.Request.Context(), actorOf(c), k, id, up)
		finishCatalogWrite(c, k, id, action, changed, err)
	}
}

// Retire answers POST …/{id}/retirement {version}: the item comes off the claim form. A retired item stays
// retired, and the answer is 204 as for a retirement.
func (h *AdminCatalogHandler) Retire(k catalog.Kind) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, version, ok := idAndBodyVersion(c)
		if !ok {
			return
		}
		changed, err := h.store.RetireCatalogItem(c.Request.Context(), actorOf(c), k, id, version)
		finishCatalogWrite(c, k, id, actionCatalogRetired, changed, err)
	}
}

// Restore answers POST …/{id}/restoration {version}: a retired item goes back on the claim form. An active item
// stays, and the answer is 204 as for a restoration.
func (h *AdminCatalogHandler) Restore(k catalog.Kind) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, version, ok := idAndBodyVersion(c)
		if !ok {
			return
		}
		changed, err := h.store.RestoreCatalogItem(c.Request.Context(), actorOf(c), k, id, version)
		finishCatalogWrite(c, k, id, actionCatalogRestored, changed, err)
	}
}

// Delete answers DELETE …/{id}?version=: the item is removed for good. The version is in the query, since a
// DELETE has no body.
func (h *AdminCatalogHandler) Delete(k catalog.Kind) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := pathID(c)
		if !ok {
			return
		}
		version, err := strconv.Atoi(c.Query("version"))
		if err != nil || version < 0 {
			writeError(c, http.StatusBadRequest, errMsgBadCatalogVersion)
			return
		}
		finishCatalogWrite(c, k, id, actionCatalogDeleted, true, h.store.DeleteCatalogItem(c.Request.Context(), actorOf(c), k, id, version))
	}
}

// idAndBodyVersion reads the path id and the body's {version}, or answers 400.
func idAndBodyVersion(c *gin.Context) (id string, version int, ok bool) {
	id, ok = pathID(c)
	if !ok {
		return "", 0, false
	}
	var body versionBody
	if !readJSON(c, &body) {
		return "", 0, false
	}
	return id, *body.Version, true
}

// finishCatalogWrite answers a write that returns no item: 204, and one log line when the write changed something,
// or the error's answer. A write that changed nothing (an edge move, a retire of a retired item) is the same 204
// and logs nothing, as it wrote no audit row.
func finishCatalogWrite(c *gin.Context, k catalog.Kind, id, action string, changed bool, err error) {
	if err != nil {
		writeCatalogError(c, k, action, err)
		return
	}
	if changed {
		logChanged(c, k, id, action)
	}
	c.Status(http.StatusNoContent)
}

// catalogNoun is what an item of kind k is called in a message; parentNoun and childNoun name what it sits under
// and what sits under it.
func catalogNoun(k catalog.Kind) string {
	switch k {
	case catalog.KindCategory:
		return "category"
	case catalog.KindSubcategory:
		return "sub-category"
	}
	return "activity"
}

func parentNoun(k catalog.Kind) string {
	switch k {
	case catalog.KindSubcategory:
		return "category"
	case catalog.KindActivity:
		return "sub-category"
	}
	return "parent"
}

func childNoun(k catalog.Kind) string {
	switch k {
	case catalog.KindCategory:
		return "sub-categories"
	case catalog.KindSubcategory:
		return "activities"
	}
	return "children"
}

// writeCatalogError answers a write the store refused, with the status, errorCode and fixed message of the refusal:
// a field a rule refuses is 400 with the rule's own code and message; an unknown item or parent is the ordinary 404;
// a stale version, a retired parent, an automatic activity, an activity a claim used and a category or
// sub-category with children are 409 with their codes; a write that could not get the category lock is
// 503 catalog_busy, to try again. Anything else is the fixed 500, logged by action (the error's status or number
// only). k is the kind of the item written, and the messages name it.
func writeCatalogError(c *gin.Context, k catalog.Kind, action string, err error) {
	var field *catalog.FieldError
	switch {
	case errors.As(err, &field):
		writeErrorCode(c, http.StatusBadRequest, field.Message, field.Code)
	case errors.Is(err, repository.ErrNotFound):
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
	case errors.Is(err, repository.ErrVersionConflict):
		writeErrorCode(c, http.StatusConflict, fmt.Sprintf(ErrMsgCatalogVersionConflict, catalogNoun(k)), CodeVersionConflict)
	case errors.Is(err, repository.ErrParentRetired):
		writeErrorCode(c, http.StatusConflict, fmt.Sprintf(ErrMsgCatalogParentRetired, catalogNoun(k), parentNoun(k)), CodeParentRetired)
	case errors.Is(err, repository.ErrAutomaticActivity):
		writeErrorCode(c, http.StatusConflict, ErrMsgCatalogAutomatic, CodeAutomaticActivity)
	case errors.Is(err, repository.ErrInUse):
		writeErrorCode(c, http.StatusConflict, ErrMsgCatalogInUse, CodeInUse)
	case errors.Is(err, repository.ErrHasChildren):
		writeErrorCode(c, http.StatusConflict, fmt.Sprintf(ErrMsgCatalogHasChildren, catalogNoun(k), childNoun(k)), CodeHasChildren)
	case errors.Is(err, repository.ErrHasActiveChildren):
		writeErrorCode(c, http.StatusConflict, fmt.Sprintf(ErrMsgCatalogHasActive, catalogNoun(k), childNoun(k)), CodeHasActiveChildren)
	case errors.Is(err, repository.ErrCategorySetBusy):
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgCatalogBusy, CodeCatalogBusy)
	default:
		writeInternal(c, "catalog: "+action+" failed", err)
	}
}
