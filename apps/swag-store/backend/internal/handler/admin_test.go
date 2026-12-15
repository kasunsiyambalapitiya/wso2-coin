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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/orders"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/reqctx"
)

const pid = "0192f3a4-0000-7000-8000-0000000000d1"

var catalogAdmin = &reqctx.User{Email: "cm@wso2.com", UserID: "u-cm", Groups: []string{"swag-catalog"}}
var opsAdmin = &reqctx.User{Email: "ops@example.com", UserID: "u-ops", Groups: []string{"swag-ops"}}

// --- offices ---

type fakeOffices struct {
	offices    []repository.Office
	lastOrder  string // the open office of the caller's last order, "" when none
	askedHR    bool
	hrOfficeID *int
	selected   *repository.HROffice
	saved      *repository.Office
	err        error
}

func (f *fakeOffices) Offices(context.Context, bool) ([]repository.Office, error) {
	return f.offices, nil
}

// DefaultOfficeID follows the store: the last order's office settles it, else the HR office picks one.
func (f *fakeOffices) DefaultOfficeID(_ context.Context, _ string, hrOfficeID func() *int) (string, error) {
	f.askedHR, f.hrOfficeID = false, nil
	if f.lastOrder != "" {
		return f.lastOrder, nil
	}
	f.askedHR, f.hrOfficeID = true, hrOfficeID()
	for _, o := range f.offices {
		if f.hrOfficeID != nil && o.HROfficeID != nil && *o.HROfficeID == *f.hrOfficeID {
			return o.ID, nil
		}
	}
	return "", nil
}
func (f *fakeOffices) SelectHROffice(_ context.Context, _ repository.Actor, h repository.HROffice) (*repository.Office, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.selected = &h
	o := repository.Office{ID: "new", HROfficeID: &h.ID, Name: h.Name, Address: h.Address, Country: h.Country,
		CollectionPoint: repository.DefaultCollectionPoint, LeadTimeDays: repository.DefaultLeadTimeDays, Active: true}
	return &o, nil
}
func (f *fakeOffices) PatchOffice(_ context.Context, _ repository.Actor, id string, patch func(*repository.Office) error) (*repository.Office, error) {
	for i := range f.offices {
		if f.offices[i].ID == id {
			o := f.offices[i]
			if err := patch(&o); err != nil {
				return nil, err
			}
			f.offices[i], f.saved = o, &o
			return &o, nil
		}
	}
	return nil, repository.ErrNotFound
}

type fakeHROffices struct {
	offices []hr.Office
	err     error
}

func (f *fakeHROffices) GetOffices(context.Context) ([]hr.Office, error) { return f.offices, f.err }

// fakeEmployeeOffice is the cached HR employee lookup as the office list uses it.
type fakeEmployeeOffice struct {
	officeID *int
	err      error
	wait     time.Duration
	calls    int
}

func (f *fakeEmployeeOffice) Lookup(ctx context.Context, _ string) (*hr.Employee, error) {
	f.calls++
	if f.wait > 0 {
		select {
		case <-time.After(f.wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	return &hr.Employee{EmployeeStatus: "Active", OfficeID: f.officeID}, nil
}

func intPtr(v int) *int { return &v }

func TestPickupOfficesDefaultToTheHROfficeAndSurviveHRDown(t *testing.T) {
	f := &fakeOffices{offices: []repository.Office{{ID: "o1", HROfficeID: intPtr(7), Name: "Colombo office", Active: true}}}
	emp := &fakeEmployeeOffice{officeID: intPtr(7)}
	h := NewOfficesHandler(f, &fakeHROffices{}, emp)
	rec := do(testRouter(shopper, http.MethodGet, "/pickup-offices", h.List), http.MethodGet, "/pickup-offices", "")
	body := decode[map[string]any](t, rec)
	if rec.Code != 200 || body["defaultOfficeId"] != "o1" || f.hrOfficeID == nil || *f.hrOfficeID != 7 || emp.calls != 1 {
		t.Fatalf("offices = %d %v hrOfficeID=%v, %d HR lookups", rec.Code, body, f.hrOfficeID, emp.calls)
	}
	if strings.Contains(rec.Body.String(), "hrOfficeId") {
		t.Fatal("HR office id leaked to shoppers")
	}
	for name, hrDown := range map[string]*fakeEmployeeOffice{
		"error":     {err: errDown},
		"slow":      {officeID: intPtr(7), wait: time.Minute},
		"no office": {},
	} {
		employeeOfficeWait = 20 * time.Millisecond
		t.Cleanup(func() { employeeOfficeWait = 3 * time.Second })
		h = NewOfficesHandler(f, &fakeHROffices{}, hrDown)
		rec := do(testRouter(shopper, http.MethodGet, "/pickup-offices", h.List), http.MethodGet, "/pickup-offices", "")
		body := decode[map[string]any](t, rec)
		if rec.Code != 200 || !f.askedHR || f.hrOfficeID != nil || body["defaultOfficeId"] != nil {
			t.Fatalf("%s: = %d %v, hrOfficeID=%v; want 200 with no default", name, rec.Code, body, f.hrOfficeID)
		}
	}
}

// A returning buyer's last order settles the default, so the office list doesn't wait for HR.
func TestPickupOfficesAskHROnlyWithoutALastOrder(t *testing.T) {
	f := &fakeOffices{lastOrder: "o2", offices: []repository.Office{
		{ID: "o1", HROfficeID: intPtr(7), Name: "Colombo Office", Active: true},
		{ID: "o2", HROfficeID: intPtr(3), Name: "London Office", Active: true},
	}}
	emp := &fakeEmployeeOffice{officeID: intPtr(7)}
	h := NewOfficesHandler(f, &fakeHROffices{}, emp)
	rec := do(testRouter(shopper, http.MethodGet, "/pickup-offices", h.List), http.MethodGet, "/pickup-offices", "")
	if body := decode[map[string]any](t, rec); rec.Code != 200 || body["defaultOfficeId"] != "o2" || f.askedHR || emp.calls != 0 {
		t.Fatalf("last order = %d %v; asked HR %v (%d lookups)", rec.Code, body, f.askedHR, emp.calls)
	}
}

func TestAdminHROfficesMarkThePickedOnes(t *testing.T) {
	f := &fakeOffices{offices: []repository.Office{
		{ID: "o1", HROfficeID: intPtr(7), Name: "Colombo office", Active: true},
		{ID: "o2", HROfficeID: intPtr(3), Name: "London Office", Active: false},
		{ID: "o3", Name: "Typed by hand", Active: true},
	}}
	h := NewOfficesHandler(f, &fakeHROffices{offices: []hr.Office{
		{ID: 1, Name: "Austin Office", Country: "United States", Addresses: []string{"100 Example Avenue, Austin"}},
		{ID: 3, Name: "London Office", Country: "United Kingdom", Addresses: []string{}},
		{ID: 7, Name: "Colombo Office", Country: "Sri Lanka", Addresses: []string{"Colombo 3"}},
	}}, nil)
	rec := do(testRouter(opsAdmin, http.MethodGet, "/admin/hr-offices", h.HROfficeList), http.MethodGet, "/admin/hr-offices", "")
	body := decode[struct {
		Items []hrOfficeJSON `json:"items"`
	}](t, rec)
	if rec.Code != 200 || len(body.Items) != 3 {
		t.Fatalf("hr offices = %d %s", rec.Code, rec.Body)
	}
	austin, london, colombo := body.Items[0], body.Items[1], body.Items[2]
	if austin.PickupOfficeID != nil || austin.Active || austin.Addresses[0] != "100 Example Avenue, Austin" {
		t.Errorf("Austin = %+v, want not picked", austin)
	}
	if london.PickupOfficeID == nil || *london.PickupOfficeID != "o2" || london.Active {
		t.Errorf("London = %+v, want picked and closed", london)
	}
	if colombo.PickupOfficeID == nil || *colombo.PickupOfficeID != "o1" || !colombo.Active {
		t.Errorf("Colombo = %+v, want picked and open", colombo)
	}

	h = NewOfficesHandler(f, &fakeHROffices{err: errDown}, nil)
	rec = do(testRouter(opsAdmin, http.MethodGet, "/admin/hr-offices", h.HROfficeList), http.MethodGet, "/admin/hr-offices", "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), CodeHRUnavailable) {
		t.Fatalf("HR down = %d %s", rec.Code, rec.Body)
	}
}

func TestAdminOfficeCreateTakesOnlyHROffices(t *testing.T) {
	long := strings.Repeat("é", 130)
	f := &fakeOffices{}
	h := NewOfficesHandler(f, &fakeHROffices{offices: []hr.Office{
		{ID: 7, Name: " Colombo Office ", Country: "Sri Lanka", Addresses: []string{" Colombo 3 ", "", "Colombo 7"}},
		{ID: 9, Name: long, Country: "Spain"},
	}}, nil)
	r := testRouter(opsAdmin, http.MethodPost, "/admin/pickup-offices", h.Create)
	for body, want := range map[string]int{
		`{}`:                                 400,
		`{"hrOfficeId":0}`:                   400,
		`{"hrOfficeId":-7}`:                  400,
		`{"hrOfficeId":2147483648}`:          400, // past INT: would wrap onto another office's id
		`{"hrOfficeId":4294967303}`:          400, // 2^32 + 7 wraps to 7
		`{"hrOfficeId":9223372036854775808}`: 400,
		`{"hrOfficeId":2147483647}`:          404,
		`{"name":"Typed"}`:                   400,
		`{"hrOfficeId":"7"}`:                 400,
		`{"hrOfficeId":404}`:                 404,
		`{"hrOfficeId":7,"x":1}`:             400,
	} {
		if rec := do(r, http.MethodPost, "/admin/pickup-offices", body); rec.Code != want || f.selected != nil {
			t.Errorf("%s = %d, want %d (selected %v)", body, rec.Code, want, f.selected)
		}
	}
	rec := do(r, http.MethodPost, "/admin/pickup-offices", `{"hrOfficeId":7}`)
	if rec.Code != 200 || f.selected == nil {
		t.Fatalf("select = %d %s", rec.Code, rec.Body)
	}
	if got := *f.selected; got.ID != 7 || got.Name != "Colombo Office" || got.Country != "Sri Lanka" || got.Address != "Colombo 3; Colombo 7" {
		t.Errorf("selected = %+v", got)
	}
	if body := decode[repository.Office](t, rec); body.CollectionPoint != "Reception" {
		t.Errorf("collection point = %q, want Reception", body.CollectionPoint)
	}
	if rec := do(r, http.MethodPost, "/admin/pickup-offices", `{"hrOfficeId":9}`); rec.Code != 200 || len([]rune(f.selected.Name)) != 120 {
		t.Fatalf("long name = %d, %d characters", rec.Code, len([]rune(f.selected.Name)))
	}
	// Picking an office again is the refresh from HR: 200 with the office, like the first pick.
	if rec := do(r, http.MethodPost, "/admin/pickup-offices", `{"hrOfficeId":7}`); rec.Code != 200 || f.selected.ID != 7 {
		t.Fatalf("pick again = %d %s", rec.Code, rec.Body)
	}

	f.err = repository.ErrConflict
	if rec := do(r, http.MethodPost, "/admin/pickup-offices", `{"hrOfficeId":7}`); rec.Code != 409 ||
		decode[errorBody](t, rec).ErrorCode != CodeStateConflict {
		t.Errorf("conflict = %d %s", rec.Code, rec.Body)
	}
	h = NewOfficesHandler(&fakeOffices{}, &fakeHROffices{err: errDown}, nil)
	r = testRouter(opsAdmin, http.MethodPost, "/admin/pickup-offices", h.Create)
	if rec := do(r, http.MethodPost, "/admin/pickup-offices", `{"hrOfficeId":7}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("HR down = %d", rec.Code)
	}
}

func TestAdminOfficePatchEditsWhatHRDoesNotSupply(t *testing.T) {
	const id = "0192f3a4-5b6c-7d8e-9f01-23456789abcd"
	f := &fakeOffices{offices: []repository.Office{{ID: id, Name: "Colombo office", CollectionPoint: "Lobby", Hours: "9-5",
		LeadTimeDays: 2, Sort: 1, Active: true}}}
	h := NewOfficesHandler(f, &fakeHROffices{}, nil)
	r := testRouter(opsAdmin, http.MethodPatch, "/admin/pickup-offices/:id", h.Update)
	for _, body := range []string{
		`{"name":"Renamed"}`, `{"address":"1 Road"}`, `{"country":"Spain"}`, `{"hrOfficeId":3}`, `{"hrLocations":["Colombo"]}`,
		`{"collectionPoint":"` + strings.Repeat("x", 201) + `"}`,
		`{"hours":"` + strings.Repeat("é", 201) + `"}`,
		`{"leadTimeDays":-1}`, `{"leadTimeDays":61}`, `{"leadTimeDays":"2"}`,
		`{"sort":2147483648}`, `{"sort":-2147483649}`, `{"sort":1.5}`,
	} {
		if rec := do(r, http.MethodPatch, "/admin/pickup-offices/"+id, body); rec.Code != 400 || f.saved != nil {
			t.Fatalf("%.40s = %d, saved %v", body, rec.Code, f.saved)
		}
	}
	rec := do(r, http.MethodPatch, "/admin/pickup-offices/"+id, `{"collectionPoint":"  Security desk "}`)
	if rec.Code != 200 || f.saved == nil || f.saved.CollectionPoint != "Security desk" || !f.saved.Active || f.saved.Hours != "9-5" ||
		f.saved.LeadTimeDays != 2 || f.saved.Sort != 1 {
		t.Fatalf("patch = %d %s, saved %+v", rec.Code, rec.Body, f.saved)
	}
	rec = do(r, http.MethodPatch, "/admin/pickup-offices/"+id, `{"collectionPoint":"  "}`)
	if rec.Code != 200 || f.saved.CollectionPoint != "Reception" {
		t.Fatalf("empty collection point = %d, saved %q", rec.Code, f.saved.CollectionPoint)
	}
	rec = do(r, http.MethodPatch, "/admin/pickup-offices/"+id, `{"hours":" Mon–Fri 9:00–17:00 ","leadTimeDays":5,"sort":-3}`)
	if rec.Code != 200 || f.saved.Hours != "Mon–Fri 9:00–17:00" || f.saved.LeadTimeDays != 5 || f.saved.Sort != -3 ||
		f.saved.CollectionPoint != "Reception" || !f.saved.Active {
		t.Fatalf("hours, lead time and sort = %d %s, saved %+v", rec.Code, rec.Body, f.saved)
	}
	if body := decode[repository.Office](t, rec); body.Hours != "Mon–Fri 9:00–17:00" || body.LeadTimeDays != 5 || body.Sort != -3 {
		t.Fatalf("response = %+v", body)
	}
	for body, check := range map[string]func(repository.Office) bool{
		`{"hours":"` + strings.Repeat("é", 200) + `"}`: func(o repository.Office) bool { return len([]rune(o.Hours)) == 200 },
		`{"hours":"  "}`:       func(o repository.Office) bool { return o.Hours == "" },
		`{"leadTimeDays":0}`:   func(o repository.Office) bool { return o.LeadTimeDays == 0 },
		`{"leadTimeDays":60}`:  func(o repository.Office) bool { return o.LeadTimeDays == 60 },
		`{"sort":2147483647}`:  func(o repository.Office) bool { return o.Sort == 2147483647 },
		`{"sort":-2147483648}`: func(o repository.Office) bool { return o.Sort == -2147483648 },
	} {
		if rec := do(r, http.MethodPatch, "/admin/pickup-offices/"+id, body); rec.Code != 200 || !check(*f.saved) {
			t.Errorf("%.40s = %d, saved %+v", body, rec.Code, f.saved)
		}
	}
	rec = do(r, http.MethodPatch, "/admin/pickup-offices/"+id, `{"active":false}`)
	if rec.Code != 200 || f.saved.Active || f.saved.CollectionPoint != "Reception" {
		t.Fatalf("close = %d %s, saved %+v", rec.Code, rec.Body, f.saved)
	}
	missing := "0192f3a4-5b6c-7d8e-9f01-000000000000"
	if rec := do(r, http.MethodPatch, "/admin/pickup-offices/"+missing, `{"active":true}`); rec.Code != 404 {
		t.Fatalf("missing office = %d", rec.Code)
	}
}

// --- alerts ---

type fakeAlerts struct {
	err     error
	created string
}

func (f *fakeAlerts) Alerts(context.Context, string) ([]repository.Alert, error) { return nil, nil }
func (f *fakeAlerts) CreateAlert(_ context.Context, _, variantID string) (string, error) {
	f.created = variantID
	return "a1", f.err
}
func (f *fakeAlerts) CancelAlert(context.Context, string, string) error { return f.err }

func TestStockAlerts(t *testing.T) {
	h := NewAlertsHandler(&fakeAlerts{err: repository.ErrNotAvailable})
	rec := do(testRouter(shopper, http.MethodPost, "/stock-alerts", h.Create), http.MethodPost, "/stock-alerts", `{"variantId":"`+pid+`"}`)
	if rec.Code != 409 || decode[errorBody](t, rec).ErrorCode != CodeNotAvailable {
		t.Fatalf("limited product alert = %d %s", rec.Code, rec.Body)
	}
	h = NewAlertsHandler(&fakeAlerts{err: repository.ErrNotFound})
	if rec := do(testRouter(shopper, http.MethodDelete, "/stock-alerts/:id", h.Delete), http.MethodDelete, "/stock-alerts/"+pid, ""); rec.Code != 404 {
		t.Fatalf("another user's alert = %d", rec.Code)
	}
}

// --- admin catalog ---

type fakeAdminCatalog struct {
	detail       *repository.ProductDetail
	statusTo     string
	statusErr    error
	updated      *repository.ProductInput
	created      *repository.ProductInput
	moveErr      error
	updateErr    error                // UpdateProduct and UpdateVariant
	category     *repository.Category // the row as it is under the lock
	categoryRead *repository.Category // what an unlocked read returns
	uploads      []repository.PhotoUploadDetail
}

func (f *fakeAdminCatalog) RecordPhotoUpload(_ context.Context, _ repository.Actor, _ string, d repository.PhotoUploadDetail) error {
	f.uploads = append(f.uploads, d)
	return nil
}

func (f *fakeAdminCatalog) SearchProducts(context.Context, repository.ProductQuery) ([]repository.ProductCard, int, error) {
	return nil, 0, nil
}
func (f *fakeAdminCatalog) ProductByID(context.Context, string) (*repository.ProductDetail, error) {
	return f.detail, nil
}
func (f *fakeAdminCatalog) CreateProduct(_ context.Context, _ repository.Actor, in repository.ProductInput) (*repository.ProductDetail, error) {
	f.created = &in
	return &repository.ProductDetail{Product: repository.Product{ID: pid, Name: in.Name, Slug: in.Slug, Status: "DRAFT"}}, nil
}

// UpdateProduct patches the stored detail the way the repository does under
// its row lock: every field, the images and the curated alternatives.
func (f *fakeAdminCatalog) UpdateProduct(_ context.Context, _ repository.Actor, _ string, patch func(*repository.ProductInput) error) (*repository.ProductDetail, error) {
	if f.detail == nil {
		return nil, repository.ErrNotFound
	}
	p := f.detail.Product
	in := repository.ProductInput{Name: p.Name, Slug: p.Slug, Description: p.Description, CategoryID: p.CategoryID,
		Price: p.Price, RestockPolicy: p.RestockPolicy, MaxPerUser: p.MaxPerUser, LimitWindowDays: p.LimitWindowDays,
		Alternatives: append([]string(nil), f.detail.CuratedAlternativeIDs...)}
	for _, im := range f.detail.Images {
		in.Images = append(in.Images, repository.ImageInput{View: im.View, Path: im.Path, Alt: im.Alt})
	}
	if err := patch(&in); err != nil {
		return nil, err
	}
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	f.updated = &in
	return f.detail, nil
}
func (f *fakeAdminCatalog) SetProductStatus(_ context.Context, _ repository.Actor, _, to, _ string) error {
	f.statusTo = to
	return f.statusErr
}
func (f *fakeAdminCatalog) DeleteDraft(context.Context, repository.Actor, string) error { return nil }
func (f *fakeAdminCatalog) RemovalImpact(context.Context, string) (*repository.RemovalImpact, error) {
	return &repository.RemovalImpact{OpenUnits: 3}, nil
}
func (f *fakeAdminCatalog) SetOptions(context.Context, repository.Actor, string, []repository.OptionInput) (*repository.ProductDetail, error) {
	return f.detail, nil
}
func (f *fakeAdminCatalog) UpdateVariant(context.Context, repository.Actor, string, string, repository.VariantInput) error {
	return f.updateErr
}
func (f *fakeAdminCatalog) RecordStockMovement(context.Context, repository.Actor, string, string, int, string) (*repository.StockResult, error) {
	return &repository.StockResult{Free: 3}, f.moveErr
}
func (f *fakeAdminCatalog) Categories(context.Context) ([]repository.Category, error) {
	return nil, nil
}
func (f *fakeAdminCatalog) Category(context.Context, string) (*repository.Category, error) {
	if f.categoryRead == nil {
		return nil, repository.ErrNotFound
	}
	c := *f.categoryRead
	return &c, nil
}

// UpdateCategory patches the stored category the way the repository does
// under its row lock.
func (f *fakeAdminCatalog) UpdateCategory(_ context.Context, _ repository.Actor, _ string, patch func(*repository.Category) error) (*repository.Category, error) {
	if f.category == nil {
		return nil, repository.ErrNotFound
	}
	c := *f.category
	if err := patch(&c); err != nil {
		return nil, err
	}
	f.category = &c
	return &c, nil
}
func (f *fakeAdminCatalog) SaveCategory(_ context.Context, _ repository.Actor, c repository.Category) (*repository.Category, error) {
	return &c, nil
}
func (f *fakeAdminCatalog) DeleteCategory(context.Context, repository.Actor, string) error {
	return repository.ErrInUse
}
func (f *fakeAdminCatalog) Demand(context.Context) ([]repository.DemandRow, error) { return nil, nil }

func adminCatalog(f *fakeAdminCatalog, cache *ListCache) *AdminCatalogHandler {
	return NewAdminCatalogHandler(f, cache, &fakePhotos{}, 5<<20)
}

func activeDetail() *repository.ProductDetail {
	return &repository.ProductDetail{Product: repository.Product{ID: pid, Slug: "hoodie", Name: "WSO2 Hoodie", Price: 90,
		Status: "ACTIVE", RestockPolicy: "RESTOCKABLE"}, Images: []repository.Image{{View: "front", Path: "products/" + pid + "/front-3f9a2c1d.jpg", Alt: "Hoodie"}}}
}

func TestAdminProductStatusPatch(t *testing.T) {
	f := &fakeAdminCatalog{detail: activeDetail()}
	cache := NewListCache()
	cache.put("k", 0, "cached")
	h := adminCatalog(f, cache)
	r := testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", h.Patch)

	rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"status":"REMOVED","removalNote":"Supplier stopped"}`)
	if rec.Code != 200 || f.statusTo != "REMOVED" {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	if _, _, ok := cache.get("k"); ok {
		t.Fatal("removal did not clear the product-list cache")
	}
	if rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"status":"REMOVED","name":"x"}`); rec.Code != 400 {
		t.Fatalf("status mixed with fields = %d", rec.Code)
	}
	if rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"status":"SHIPPED"}`); rec.Code != 400 {
		t.Fatalf("unknown status = %d", rec.Code)
	}
	f.statusErr = repository.ErrStateConflict
	if rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"status":"ACTIVE"}`); rec.Code != 409 {
		t.Fatalf("stale status = %d", rec.Code)
	}
}

func TestAdminProductFieldPatchKeepsOtherFields(t *testing.T) {
	f := &fakeAdminCatalog{detail: activeDetail()}
	h := adminCatalog(f, NewListCache())
	r := testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", h.Patch)
	rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"price":95}`)
	if rec.Code != 200 || f.updated == nil || f.updated.Price != 95 || f.updated.Name != "WSO2 Hoodie" || len(f.updated.Images) != 1 {
		t.Fatalf("patch = %d %+v", rec.Code, f.updated)
	}
}

func TestAdminProductValidation(t *testing.T) {
	f := &fakeAdminCatalog{}
	h := adminCatalog(f, NewListCache())
	r := testRouter(catalogAdmin, http.MethodPost, "/admin/products", h.Create)
	bad := []string{
		`{"name":"","price":90}`,
		`{"name":"Hoodie","price":0}`,
		`{"name":"Hoodie","price":90,"images":[{"view":"front","path":"products/` + pid + `/front-3f9a2c1d.jpg","alt":""}]}`,
		`{"name":"Hoodie","price":90,"description":"` + strings.Repeat("x", 2001) + `"}`,
		`{"name":"Hoodie","price":90,"restockPolicy":"SOMETIMES"}`,
		`{"name":"Hoodie","price":90,"slug":"Bad Slug"}`,
		`{"name":"Hoodie","price":90,"maxPerUser":0}`,
	}
	for _, b := range bad {
		if rec := do(r, http.MethodPost, "/admin/products", b); rec.Code != 400 {
			t.Errorf("%.60s accepted: %d", b, rec.Code)
		}
	}
	rec := do(r, http.MethodPost, "/admin/products", `{"name":"WSO2 Hoodie","price":90,"images":[]}`)
	if rec.Code != 201 || f.created.Slug != "wso2-hoodie" || f.created.RestockPolicy != "RESTOCKABLE" {
		t.Fatalf("create = %d %+v", rec.Code, f.created)
	}
}

func TestProductImagesValidation(t *testing.T) {
	photo := func(view, path, alt string) string {
		return `{"view":"` + view + `","path":"` + path + `","alt":"` + alt + `"}`
	}
	own := func(view string) string { return "products/" + pid + "/" + view + "-3f9a2c1d.jpg" }
	front := photo("front", own("front"), "")
	eleven := make([]string, 0, 11)
	for range 11 {
		eleven = append(eleven, front)
	}
	cases := map[string]struct {
		body string
		want int
	}{
		"ok, url ignored": {`{"images":[{"view":"front","path":"` + own("front") + `","url":"https://x","alt":""}]}`, 200},
		"another product": {`{"images":[` + photo("front", "products/0192f3c4-7d1e-7a40-9b2c-000000000000/front-3f9a2c1d.jpg", "") + `]}`, 400},
		"view mismatch":   {`{"images":[` + photo("back", own("front"), "") + `]}`, 400},
		"repeated view":   {`{"images":[` + front + `,` + front + `]}`, 400},
		"unknown view":    {`{"images":[` + photo("side", own("side"), "") + `]}`, 400},
		"alt over 300":    {`{"images":[` + photo("front", own("front"), strings.Repeat("a", 301)) + `]}`, 400},
		"eleven photos":   {`{"images":[` + strings.Join(eleven, ",") + `]}`, 400},
	}
	for name, tc := range cases {
		f := &fakeAdminCatalog{detail: activeDetail()}
		r := testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", adminCatalog(f, NewListCache()).Patch)
		if rec := do(r, http.MethodPatch, "/admin/products/"+pid, tc.body); rec.Code != tc.want {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}

	// Saved photos come back in view order whatever order they were sent in.
	f := &fakeAdminCatalog{detail: activeDetail()}
	r := testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", adminCatalog(f, NewListCache()).Patch)
	rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"images":[`+photo("back", own("back"), " Logo ")+`,`+front+`]}`)
	if rec.Code != 200 || len(f.updated.Images) != 2 || f.updated.Images[0].View != "front" || f.updated.Images[1].Alt != "Logo" {
		t.Fatalf("ordered = %d %+v", rec.Code, f.updated)
	}

	c := testRouter(catalogAdmin, http.MethodPost, "/admin/products", adminCatalog(&fakeAdminCatalog{}, NewListCache()).Create)
	rec = do(c, http.MethodPost, "/admin/products", `{"name":"Hoodie","price":90,"images":[`+front+`]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "Save the product before adding photos.") {
		t.Fatalf("create with photos = %d %s", rec.Code, rec.Body)
	}
}

func TestAdminProductPhotoURLs(t *testing.T) {
	d := activeDetail()
	d.Images = []repository.Image{
		{View: "back", Path: "products/" + pid + "/back-0a1b2c3d.png"},
		{View: "front", Path: "products/" + pid + "/front-3f9a2c1d.jpg", Alt: "Hoodie"},
	}
	h := NewAdminCatalogHandler(&fakeAdminCatalog{detail: d}, NewListCache(), &fakePhotos{}, 5<<20)
	rec := do(testRouter(catalogAdmin, http.MethodGet, "/admin/products/:id", h.Get), http.MethodGet, "/admin/products/"+pid, "")
	body := decode[struct {
		Images []struct {
			View, Path, Alt string
			URL             *string
		} `json:"images"`
	}](t, rec)
	if rec.Code != 200 || len(body.Images) != 2 || body.Images[0].View != "front" || body.Images[0].URL == nil ||
		*body.Images[0].URL != "https://acc.blob.core.windows.net/c/products/"+pid+"/front-3f9a2c1d.jpg?sig=x" {
		t.Fatalf("admin photos = %d %s", rec.Code, rec.Body)
	}

	off := NewAdminCatalogHandler(&fakeAdminCatalog{detail: d}, NewListCache(), &fakePhotos{off: true}, 5<<20)
	rec = do(testRouter(catalogAdmin, http.MethodGet, "/admin/products/:id", off.Get), http.MethodGet, "/admin/products/"+pid, "")
	if !strings.Contains(rec.Body.String(), `"url":null`) || !strings.Contains(rec.Body.String(), `"path":"products/`+pid+`/front-3f9a2c1d.jpg"`) {
		t.Fatalf("photos off = %s", rec.Body)
	}
}

func TestStockMovementRules(t *testing.T) {
	f := &fakeAdminCatalog{}
	h := adminCatalog(f, NewListCache())
	r := testRouter(catalogAdmin, http.MethodPost, "/admin/variants/:id/stock-movements", h.StockMovement)
	path := "/admin/variants/" + pid + "/stock-movements"
	for _, b := range []string{`{"delta":-1,"reason":"RECEIVE"}`, `{"delta":0,"reason":"ADJUST"}`, `{"delta":5,"reason":"RESERVE"}`} {
		if rec := do(r, http.MethodPost, path, b); rec.Code != 400 {
			t.Errorf("%s = %d", b, rec.Code)
		}
	}
	if rec := do(r, http.MethodPost, path, `{"delta":5,"reason":"RECEIVE","note":"Delivery"}`); rec.Code != 200 {
		t.Fatalf("receive = %d %s", rec.Code, rec.Body)
	}
	f.moveErr = repository.ErrStateConflict
	if rec := do(r, http.MethodPost, path, `{"delta":-50,"reason":"ADJUST"}`); rec.Code != 409 {
		t.Fatalf("below reserved = %d", rec.Code)
	}
}

// A PATCH changes only the fields it names, on the row as it is under the
// lock: a name saved by another admin after an earlier read survives.
func TestCategoryPatchAppliesToTheLockedRow(t *testing.T) {
	f := &fakeAdminCatalog{
		categoryRead: &repository.Category{ID: pid, Slug: "drinkware", Name: "Drinkware", Sort: 1},
		category:     &repository.Category{ID: pid, Slug: "drinkware", Name: "Cups and bottles", Sort: 1},
	}
	h := adminCatalog(f, NewListCache())
	r := testRouter(catalogAdmin, http.MethodPatch, "/admin/categories/:id", h.PatchCategory)
	if rec := do(r, http.MethodPatch, "/admin/categories/"+pid, `{"sort":5}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}
	if f.category.Name != "Cups and bottles" || f.category.Sort != 5 {
		t.Fatalf("category = %+v, want the other edit kept and sort 5", f.category)
	}
	if rec := do(r, http.MethodPatch, "/admin/categories/"+pid, `{"name":""}`); rec.Code != http.StatusBadRequest {
		t.Errorf("empty name = %d, want 400", rec.Code)
	}
	if f.category.Name != "Cups and bottles" {
		t.Errorf("a refused patch wrote %+v", f.category)
	}
}

func TestCategoryDeleteInUse(t *testing.T) {
	h := adminCatalog(&fakeAdminCatalog{}, NewListCache())
	rec := do(testRouter(catalogAdmin, http.MethodDelete, "/admin/categories/:id", h.DeleteCategory), http.MethodDelete, "/admin/categories/"+pid, "")
	if rec.Code != 409 || decode[errorBody](t, rec).ErrorCode != CodeStateConflict {
		t.Fatalf("in-use delete = %d %s", rec.Code, rec.Body)
	}
}

// --- admin orders ---

type fakeAdminOrders struct {
	list       []repository.Order
	total      int // what SearchOrders reports as matched; len(list) when 0
	transition orders.Status
	err        error
	// calls lists the search and export audit calls in order: "search", then "audit".
	calls    []string
	filter   repository.OrderFilter
	actor    repository.Actor
	export   repository.OrdersExport
	auditErr error
}

func (f *fakeAdminOrders) SearchOrders(_ context.Context, filter repository.OrderFilter) ([]repository.Order, int, error) {
	f.calls = append(f.calls, "search")
	f.filter = filter
	if f.total == 0 {
		return f.list, len(f.list), nil
	}
	return f.list, f.total, nil
}
func (f *fakeAdminOrders) RecordOrdersExport(_ context.Context, a repository.Actor, e repository.OrdersExport) error {
	f.calls = append(f.calls, "audit")
	f.actor, f.export = a, e
	return f.auditErr
}
func (f *fakeAdminOrders) OrderDetail(_ context.Context, no, email string) (*repository.OrderDetail, error) {
	if email != "" {
		panic("admin read scoped to a user")
	}
	return &repository.OrderDetail{Order: repository.Order{OrderNo: no, Status: orders.Confirmed}}, nil
}
func (f *fakeAdminOrders) TransitionOrder(_ context.Context, no string, to orders.Status, _ repository.Actor, _ string) (*repository.Order, error) {
	f.transition = to
	return &repository.Order{OrderNo: no, Status: to}, f.err
}
func (f *fakeAdminOrders) AddOrderNote(context.Context, string, repository.Actor, string) error {
	return nil
}

func TestCollectedNeedsIDCheck(t *testing.T) {
	f := &fakeAdminOrders{}
	h := NewAdminOrdersHandler(f)
	r := testRouter(opsAdmin, http.MethodPatch, "/admin/orders/:orderNo", h.Patch)
	if rec := do(r, http.MethodPatch, "/admin/orders/SS-10001", `{"status":"COLLECTED"}`); rec.Code != 400 || f.transition != "" {
		t.Fatalf("collected without id check = %d", rec.Code)
	}
	if rec := do(r, http.MethodPatch, "/admin/orders/SS-10001", `{"status":"COLLECTED","idChecked":true}`); rec.Code != 200 || f.transition != orders.Collected {
		t.Fatalf("collected = %d", rec.Code)
	}
	if rec := do(r, http.MethodPatch, "/admin/orders/SS-10001", `{"status":"CONFIRMED"}`); rec.Code != 400 {
		t.Fatalf("admin may only set ready/collected: %d", rec.Code)
	}
	f.err = repository.ErrStateConflict
	if rec := do(r, http.MethodPatch, "/admin/orders/SS-10001", `{"status":"READY_FOR_PICKUP"}`); rec.Code != 409 {
		t.Fatalf("stale CAS = %d", rec.Code)
	}
}

func TestOrderSearchCSVEscapesFormulas(t *testing.T) {
	f := &fakeAdminOrders{list: []repository.Order{{OrderNo: "SS-10001", Status: orders.Confirmed, UserEmail: "you@wso2.com",
		UserName: "=HYPERLINK(\"x\")", OfficeName: "Colombo", Total: 90, PlacedAt: time.Unix(1_800_000_000, 0)}}}
	h := NewAdminOrdersHandler(f)
	r := testRouter(opsAdmin, http.MethodPost, "/admin/orders/search", h.Search)
	rec := do(r, http.MethodPost, "/admin/orders/search", `{"filters":{"status":"CONFIRMED"},"pagination":{"limit":10}}`, "Accept", "text/csv")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv = %d %v", rec.Code, rec.Header())
	}
	if !strings.Contains(rec.Body.String(), `'=HYPERLINK`) || !strings.Contains(rec.Body.String(), "SS-10001") {
		t.Fatalf("csv body = %s", rec.Body)
	}
	rec = do(r, http.MethodPost, "/admin/orders/search", `{"filters":{"status":"SHIPPED"}}`)
	if rec.Code != 400 {
		t.Fatalf("bad status filter = %d", rec.Code)
	}
	rec = do(r, http.MethodPost, "/admin/orders/search", `{"filters":{},"pagination":{"limit":10}}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"userEmail":"you@wso2.com"`) {
		t.Fatalf("json search = %d %s", rec.Code, rec.Body)
	}
}

// A CSV export is an admin action, recorded by the caller after the search and before it is sent, with the filters
// and the counts but no shopper's e-mail or name: the search query only as used. A JSON search is not recorded.
func TestOrderSearchCSVExportIsAudited(t *testing.T) {
	f := &fakeAdminOrders{total: 7000, list: []repository.Order{
		{OrderNo: "SS-10001", Status: orders.Confirmed, UserEmail: "you@example.com", UserName: "You", PlacedAt: time.Unix(1_800_000_000, 0)},
		{OrderNo: "SS-10002", Status: orders.Confirmed, UserEmail: "you@example.com", UserName: "You", PlacedAt: time.Unix(1_800_000_000, 0)},
	}}
	r := testRouter(opsAdmin, http.MethodPost, "/admin/orders/search", NewAdminOrdersHandler(f).Search)
	body := `{"filters":{"status":"CONFIRMED","pickupOfficeId":"` + strings.ToUpper(pid) + `","searchQuery":" you@example.com ",` +
		`"from":"2026-11-01T05:30:00+05:30","to":"2026-11-30"},"pagination":{"limit":10,"offset":40}}`
	rec := do(r, http.MethodPost, "/admin/orders/search", body, "Accept", "text/csv")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") || !strings.Contains(rec.Body.String(), "SS-10002") {
		t.Fatalf("csv = %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if len(f.calls) != 2 || f.calls[0] != "search" || f.calls[1] != "audit" {
		t.Fatalf("calls = %v; want the search, then the audit row", f.calls)
	}
	if f.filter.Limit != csvExportLimit || f.filter.Offset != 0 {
		t.Fatalf("export filter = %+v; want the CSV cap and no offset", f.filter)
	}
	if f.actor.Email != opsAdmin.Email || f.actor.UserID != opsAdmin.UserID {
		t.Fatalf("audit actor = %+v", f.actor)
	}
	detail, err := json.Marshal(f.export)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"status":"CONFIRMED","pickupOfficeId":"` + pid + `","searchQuery":true,"from":"2026-11-01T00:00:00Z",` +
		`"to":"2026-12-01T00:00:00Z","rows":2,"total":7000}`
	if string(detail) != want {
		t.Fatalf("audit detail = %s; want %s", detail, want)
	}

	f.calls, f.list, f.total = nil, nil, 0
	rec = do(r, http.MethodPost, "/admin/orders/search", `{"filters":{}}`, "Accept", "text/csv")
	if detail, _ := json.Marshal(f.export); rec.Code != 200 || len(f.calls) != 2 || string(detail) != `{"rows":0,"total":0}` {
		t.Fatalf("empty export = %d, calls %v, detail %s; want it recorded with no filters", rec.Code, f.calls, detail)
	}

	f.calls = nil
	if rec := do(r, http.MethodPost, "/admin/orders/search", `{"filters":{}}`); rec.Code != 200 || len(f.calls) != 1 || f.calls[0] != "search" {
		t.Fatalf("json search = %d, calls %v; want no audit row", rec.Code, f.calls)
	}
}

// The CSV holds shoppers' e-mails and names, so an export that can't be recorded is not sent: 500, with nothing of the
// rows or the store's error.
func TestOrderSearchCSVFailsClosedWhenTheAuditRowFails(t *testing.T) {
	f := &fakeAdminOrders{auditErr: errors.New("db down: secret detail"), list: []repository.Order{
		{OrderNo: "SS-10001", Status: orders.Confirmed, UserEmail: "you@example.com", UserName: "You", PlacedAt: time.Unix(1_800_000_000, 0)}}}
	r := testRouter(opsAdmin, http.MethodPost, "/admin/orders/search", NewAdminOrdersHandler(f).Search)
	rec := do(r, http.MethodPost, "/admin/orders/search", `{"filters":{"status":"CONFIRMED"}}`, "Accept", "text/csv")
	if rec.Code != http.StatusInternalServerError || strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") ||
		rec.Header().Get("Content-Disposition") != "" {
		t.Fatalf("= %d %v; want 500 and no CSV", rec.Code, rec.Header())
	}
	for _, leak := range []string{"secret", "SS-10001", "you@example.com"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("body = %s; holds %q", rec.Body, leak)
		}
	}
	if len(f.calls) != 2 || f.calls[1] != "audit" {
		t.Fatalf("calls = %v; want the search and the audit attempt", f.calls)
	}
}

// --- dashboard ---

type fakeDashboard struct {
	catalog, ops bool
	withReports  *bool // what AuditEvents was asked for
	events       []repository.AuditEvent
}

func (f *fakeDashboard) Dashboard(_ context.Context, c, o bool, _ int, _ time.Time) (*repository.Dashboard, error) {
	f.catalog, f.ops = c, o
	d := &repository.Dashboard{}
	if c {
		d.Catalog = &repository.CatalogCounts{Active: 7}
	}
	if o {
		d.Orders = &repository.OrderCounts{ToPrepare: 2}
	}
	return d, nil
}

// AuditEvents follows the store: report runs only when withReports.
func (f *fakeDashboard) AuditEvents(_ context.Context, _, _ int, withReports bool) ([]repository.AuditEvent, int, error) {
	f.withReports = &withReports
	out := []repository.AuditEvent{}
	for _, e := range f.events {
		if withReports || e.EntityType != repository.ReportEntityType {
			out = append(out, e)
		}
	}
	return out, len(out), nil
}

// A report run's row names whose purchases Fulfilment Ops looked up, so only Fulfilment Ops see report runs in the
// audit log. A Catalog Manager gets the log without them.
func TestAuditEventsShowReportRunsToFulfilmentOpsOnly(t *testing.T) {
	both := &reqctx.User{Email: "both@wso2.com", UserID: "u-both", Groups: []string{"swag-catalog", "swag-ops"}}
	for _, c := range []struct {
		name        string
		user        *reqctx.User
		withReports bool
	}{{"catalog manager", catalogAdmin, false}, {"fulfilment ops", opsAdmin, true}, {"both roles", both, true}} {
		f := &fakeDashboard{events: []repository.AuditEvent{
			{ID: 2, Action: "report_user_purchases", EntityType: repository.ReportEntityType, EntityID: repository.ReportUserPurchases,
				Detail: json.RawMessage(`{"email":"looked.up@example.com","limit":5000}`)},
			{ID: 1, Action: "product_updated", EntityType: "product", EntityID: pid, Detail: json.RawMessage(`null`)},
		}}
		h := NewAdminHandler(NewAccessGuard(testAccess()), f, 5, time.UTC)
		rec := do(testRouter(c.user, http.MethodGet, "/admin/audit-events", h.AuditEvents), http.MethodGet, "/admin/audit-events", "")
		body := decode[struct {
			Items []repository.AuditEvent `json:"items"`
			Total int                     `json:"total"`
		}](t, rec)
		if rec.Code != 200 || f.withReports == nil || *f.withReports != c.withReports {
			t.Fatalf("%s: = %d %s; store not asked for withReports %v", c.name, rec.Code, rec.Body, c.withReports)
		}
		sawReport := strings.Contains(rec.Body.String(), "looked.up@example.com")
		if sawReport != c.withReports || (c.withReports && body.Total != 2) || (!c.withReports && (body.Total != 1 ||
			len(body.Items) != 1 || body.Items[0].Action != "product_updated")) {
			t.Fatalf("%s: = %s", c.name, rec.Body)
		}
	}
}

func TestDashboardFilteredByRole(t *testing.T) {
	f := &fakeDashboard{}
	h := NewAdminHandler(NewAccessGuard(testAccess()), f, 5, time.UTC)
	rec := do(testRouter(opsAdmin, http.MethodGet, "/admin/dashboard", h.Dashboard), http.MethodGet, "/admin/dashboard", "")
	if rec.Code != 200 || f.catalog || !f.ops || strings.Contains(rec.Body.String(), `"catalog"`) {
		t.Fatalf("ops dashboard = %d %s (catalog=%v ops=%v)", rec.Code, rec.Body, f.catalog, f.ops)
	}
}

func TestFieldPatchKeepsCuratedAlternativesOnly(t *testing.T) {
	d := activeDetail()
	d.Alternatives = []repository.ProductCard{{ID: "0192f3a4-0000-7000-8000-0000000000e1"}} // same-category fallback
	d.CuratedAlternativeIDs = []string{"0192f3a4-0000-7000-8000-0000000000e2"}              // curated, maybe not ACTIVE
	f := &fakeAdminCatalog{detail: d}
	h := adminCatalog(f, NewListCache())
	rec := do(testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", h.Patch), http.MethodPatch, "/admin/products/"+pid, `{"price":95}`)
	if rec.Code != 200 || len(f.updated.Alternatives) != 1 || f.updated.Alternatives[0] != "0192f3a4-0000-7000-8000-0000000000e2" {
		t.Fatalf("alternatives = %v", f.updated.Alternatives)
	}
}

func TestFieldPatchNullCategoryClearsIt(t *testing.T) {
	d := activeDetail()
	d.Product.CategoryID = "0192f3a4-0000-7000-8000-0000000000c1"
	f := &fakeAdminCatalog{detail: d}
	r := testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", adminCatalog(f, NewListCache()).Patch)
	if rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"price":95}`); rec.Code != 200 || f.updated.CategoryID != d.Product.CategoryID {
		t.Fatalf("absent categoryId = %d, category %q, want it kept", rec.Code, f.updated.CategoryID)
	}
	if rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"categoryId":null}`); rec.Code != 200 || f.updated.CategoryID != "" {
		t.Fatalf("categoryId null = %d, category %q, want it cleared", rec.Code, f.updated.CategoryID)
	}
	if rec := do(r, http.MethodPatch, "/admin/products/"+pid, `{"status":"ACTIVE","categoryId":null}`); rec.Code != 400 {
		t.Fatalf("status with categoryId null = %d, want 400", rec.Code)
	}
}

func TestPriceTooLowIsABadRequest(t *testing.T) {
	f := &fakeAdminCatalog{detail: activeDetail(), updateErr: repository.ErrPriceTooLow}
	h := adminCatalog(f, NewListCache())
	if rec := do(testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", h.Patch), http.MethodPatch, "/admin/products/"+pid, `{"price":1}`); rec.Code != 400 {
		t.Fatalf("product patch = %d %s, want 400", rec.Code, rec.Body)
	}
	vid := "0192f3a4-0000-7000-8000-0000000000d1"
	rec := do(testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id/variants/:variantId", h.PatchVariant),
		http.MethodPatch, "/admin/products/"+pid+"/variants/"+vid, `{"priceDelta":-90}`)
	if rec.Code != 400 {
		t.Fatalf("variant patch = %d %s, want 400", rec.Code, rec.Body)
	}
}

func TestFieldPatchOfUnknownProductIs404(t *testing.T) {
	f := &fakeAdminCatalog{}
	rec := do(testRouter(catalogAdmin, http.MethodPatch, "/admin/products/:id", adminCatalog(f, NewListCache()).Patch), http.MethodPatch, "/admin/products/"+pid, `{"price":95}`)
	if rec.Code != 404 {
		t.Fatalf("= %d, want 404", rec.Code)
	}
}

// A date-only "to" is the whole day: the bound moves to the next midnight,
// because the query keeps placed_at < to.
func TestOrderSearchDateOnlyToIncludesThatDay(t *testing.T) {
	var b searchBody
	b.Filters.From, b.Filters.To = "2026-11-10", "2026-11-10"
	f, err := b.filter()
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC); !f.From.Equal(want) {
		t.Errorf("from = %v, want %v", f.From, want)
	}
	if want := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC); !f.To.Equal(want) {
		t.Errorf("date-only to = %v, want %v", f.To, want)
	}
	b.Filters.To = "2026-11-10T15:04:05Z"
	if f, err = b.filter(); err != nil || !f.To.Equal(time.Date(2026, 11, 10, 15, 4, 5, 0, time.UTC)) {
		t.Errorf("instant to = %v %v, want it unchanged", f.To, err)
	}
}
