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
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
)

type fakeReports struct {
	from, to  time.Time
	email     string
	limit     int
	sales     []repository.ProductSales
	purchases []repository.PurchaseLine
	truncated bool
	spenders  []repository.Spender
	err       error
	// calls lists the store calls in order: "audit:<report>", then the report read.
	calls    []string
	actor    repository.Actor
	run      repository.ReportRun
	auditErr error
}

func (f *fakeReports) RecordReportRun(_ context.Context, a repository.Actor, report string, run repository.ReportRun) error {
	f.calls = append(f.calls, "audit:"+report)
	f.actor, f.run = a, run
	return f.auditErr
}

func (f *fakeReports) ProductSales(_ context.Context, from, to time.Time) ([]repository.ProductSales, error) {
	f.calls = append(f.calls, "read")
	f.from, f.to = from, to
	return f.sales, f.err
}

func (f *fakeReports) UserPurchases(_ context.Context, email string, limit int) ([]repository.PurchaseLine, bool, error) {
	f.calls = append(f.calls, "read")
	f.email, f.limit = email, limit
	return f.purchases, f.truncated, f.err
}

func (f *fakeReports) TopSpenders(_ context.Context, from, to time.Time, limit int) ([]repository.Spender, error) {
	f.calls = append(f.calls, "read")
	f.from, f.to, f.limit = from, to, limit
	return f.spenders, f.err
}

// audited checks the report run was recorded, by the caller, before the report was read.
func (f *fakeReports) audited(t *testing.T, report string) {
	t.Helper()
	if len(f.calls) != 2 || f.calls[0] != "audit:"+report || f.calls[1] != "read" {
		t.Fatalf("calls = %v; want the %s audit row, then the read", f.calls, report)
	}
	if f.actor.Email != opsAdmin.Email || f.actor.UserID != opsAdmin.UserID {
		t.Fatalf("audit actor = %+v", f.actor)
	}
	f.calls = nil
}

// readCSV checks a report answer is a CSV download and returns its rows.
func readCSV(t *testing.T, code int, header http.Header, body string) [][]string {
	t.Helper()
	if code != http.StatusOK || !strings.HasPrefix(header.Get("Content-Type"), "text/csv") ||
		!strings.HasPrefix(header.Get("Content-Disposition"), "attachment;") || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("= %d %v %s", code, header, body)
	}
	rows, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestProductSalesReportTakesWholeDaysAndEscapes(t *testing.T) {
	f := &fakeReports{sales: []repository.ProductSales{
		{ProductName: "Hoodie", Slug: "wso2-hoodie", Units: 12, Orders: 9, Coins: 1080},
		{ProductName: "Hoodie", Slug: "wso2-hoodie-2026", Units: 3, Orders: 3, Coins: 270},
		{ProductName: "=cmd()", Slug: "cmd", Units: 1, Orders: 1, Coins: 40},
	}}
	r := testRouter(opsAdmin, http.MethodPost, "/admin/reports/product-sales", NewAdminReportsHandler(f).ProductSales)
	rec := do(r, http.MethodPost, "/admin/reports/product-sales", `{"from":"2026-11-01","to":"2026-11-30"}`)
	rows := readCSV(t, rec.Code, rec.Header(), rec.Body.String())
	want := [][]string{{"product", "slug", "unitsSold", "orders", "coins"}, {"Hoodie", "wso2-hoodie", "12", "9", "1080"},
		{"Hoodie", "wso2-hoodie-2026", "3", "3", "270"}, {"'=cmd()", "cmd", "1", "1", "40"}}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("rows = %q", rows)
	}
	if !f.from.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) || !f.to.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("window = %v to %v; want 1 Nov to the end of 30 Nov", f.from, f.to)
	}
	f.audited(t, repository.ReportProductSales)
	if f.run.From == nil || !f.run.From.Equal(f.from) || f.run.To == nil || !f.run.To.Equal(f.to) || f.run.Limit != 0 ||
		f.run.Email != "" {
		t.Fatalf("audit = %+v; want the window read", f.run)
	}
	rec = do(r, http.MethodPost, "/admin/reports/product-sales", `{"from":"2026-11-01T05:30:00+05:30","to":"2026-11-02T05:30:00+05:30"}`)
	readCSV(t, rec.Code, rec.Header(), rec.Body.String())
	if f.to.Sub(f.from) != 24*time.Hour {
		t.Fatalf("an RFC 3339 window = %v to %v; want it as sent", f.from, f.to)
	}
}

func TestReportWindowsAreChecked(t *testing.T) {
	f := &fakeReports{}
	h := NewAdminReportsHandler(f)
	for _, path := range []string{"/admin/reports/product-sales", "/admin/reports/top-spenders"} {
		handle := gin.HandlerFunc(h.ProductSales)
		if strings.HasSuffix(path, "top-spenders") {
			handle = h.TopSpenders
		}
		r := testRouter(opsAdmin, http.MethodPost, path, handle)
		for _, body := range []string{
			`{}`, `{"from":"2026-11-01"}`, `{"to":"2026-11-01"}`, `{"from":"yesterday","to":"2026-11-01"}`,
			`{"from":"2026-11-01","to":"30/11/2026"}`, `{"from":"2026-11-02","to":"2026-11-01"}`,
			`{"from":"2026-11-01T00:00:00Z","to":"2026-11-01T00:00:00Z"}`, `{"from":"2026-11-01","to":"2026-11-30","extra":1}`,
			// Before year 1 in UTC, which the MySQL driver cannot send; and a from past the clamped end of year 9999.
			`{"from":"0001-01-01T00:00:00+05:30","to":"2026-11-01"}`, `{"from":"9999-12-31T23:00:00-05:00","to":"9999-12-31"}`,
		} {
			if rec := do(r, http.MethodPost, path, body); rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s = %d, want 400", path, body, rec.Code)
			}
		}
		// The window is at most 366 days, counted after a date-only to takes in its whole day.
		for body, want := range map[string]int{
			`{"from":"2024-01-01","to":"2024-12-31"}`:                     200, // a leap year: exactly 366 days
			`{"from":"2025-01-01","to":"2026-01-01"}`:                     200, // 366 days
			`{"from":"2026-01-01T00:00:00Z","to":"2027-01-02T00:00:00Z"}`: 200, // 366 days
			`{"from":"2025-01-01","to":"2026-01-02"}`:                     400, // 367 days
			`{"from":"2026-01-01T00:00:00Z","to":"2027-01-02T00:00:01Z"}`: 400, // 366 days and a second
			`{"from":"2026-01-01T00:00:00+05:30","to":"2027-01-01"}`:      400, // from is 18:30 UTC the day before: 366 days and 5 1/2 hours
			`{"from":"0001-01-01","to":"9999-12-31"}`:                     400, // every order there is
		} {
			f.calls = nil
			rec := do(r, http.MethodPost, path, body)
			if rec.Code != want {
				t.Errorf("%s %s = %d %s, want %d", path, body, rec.Code, rec.Body, want)
			}
			if want == 400 && (decode[errorBody](t, rec).Message != "The window can be at most 366 days." || len(f.calls) != 0) {
				t.Errorf("%s %s = %s, calls %v; want the window message and no audit or read", path, body, rec.Body, f.calls)
			}
		}
	}
	// A one-day window is a date-only from and to on the same day.
	r := testRouter(opsAdmin, http.MethodPost, "/admin/reports/product-sales", h.ProductSales)
	if rec := do(r, http.MethodPost, "/admin/reports/product-sales", `{"from":"2026-11-01","to":"2026-11-01"}`); rec.Code != 200 {
		t.Fatalf("one day = %d", rec.Code)
	}
	// A to of the last day there is would end in year 10000; it is held at the last instant the driver can send.
	if rec := do(r, http.MethodPost, "/admin/reports/product-sales", `{"from":"9999-01-01","to":"9999-12-31"}`); rec.Code != 200 {
		t.Fatalf("last year = %d %s", rec.Code, rec.Body)
	}
	if !f.from.Equal(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)) || !f.to.Equal(sqlTimeMax) {
		t.Fatalf("last year asked for %v to %v, want 9999-01-01 to %v", f.from, f.to, sqlTimeMax)
	}
}

// The orders search takes the same window ends, so it keeps them in the driver's years the same way.
func TestOrderSearchTimesStayInTheDriversYears(t *testing.T) {
	var b searchBody
	b.Filters.From, b.Filters.To = "0001-01-01T00:00:00+05:30", ""
	if _, err := b.filter(); err == nil {
		t.Fatal("a from before year 1 in UTC was taken")
	}
	b.Filters.From, b.Filters.To = "2026-11-01", "9999-12-31"
	f, err := b.filter()
	if err != nil || f.To == nil || !f.To.Equal(sqlTimeMax) {
		t.Fatalf("to = %v, %v; want %v", f.To, err, sqlTimeMax)
	}
}

func TestUserPurchasesReportMatchesTheAddressInLowerCase(t *testing.T) {
	f := &fakeReports{purchases: []repository.PurchaseLine{{OrderNo: "SS-10002", PlacedAt: time.Date(2026, 11, 3, 4, 5, 6, 0, time.UTC),
		Status: "COLLECTED", OfficeName: "Colombo", ProductName: "Hoodie", Options: "Black · M", SKU: "HOODIE-BLK-M", Quantity: 2, UnitPrice: 90}}}
	r := testRouter(opsAdmin, http.MethodPost, "/admin/reports/user-purchases", NewAdminReportsHandler(f).UserPurchases)
	rec := do(r, http.MethodPost, "/admin/reports/user-purchases", `{"email":"  You@Example.com "}`)
	rows := readCSV(t, rec.Code, rec.Header(), rec.Body.String())
	if f.email != "you@example.com" || f.limit != csvExportLimit {
		t.Fatalf("asked for %q, limit %d", f.email, f.limit)
	}
	want := "SS-10002,2026-11-03T04:05:06Z,COLLECTED,Colombo,Hoodie,Black · M,HOODIE-BLK-M,2,90,180"
	if len(rows) != 2 || rows[0][0] != "orderNo" || rows[0][9] != "lineTotal" || strings.Join(rows[1], ",") != want {
		t.Fatalf("rows = %q", rows)
	}
	if _, set := rec.Header()[ReportTruncatedHeader]; set {
		t.Fatalf("%s set on a complete report: %q", ReportTruncatedHeader, rec.Header().Get(ReportTruncatedHeader))
	}
	f.audited(t, repository.ReportUserPurchases)
	if f.run.Email != "you@example.com" || f.run.Limit != csvExportLimit || f.run.From != nil || f.run.To != nil {
		t.Fatalf("audit = %+v; want the address in lower case and the line limit", f.run)
	}

	// Orders left out to stay within the limit are flagged, so the webapp can say the file is not complete.
	f.truncated = true
	rec = do(r, http.MethodPost, "/admin/reports/user-purchases", `{"email":"you@example.com"}`)
	if rows := readCSV(t, rec.Code, rec.Header(), rec.Body.String()); len(rows) != 2 || rec.Header().Get(ReportTruncatedHeader) != "true" {
		t.Fatalf("truncated = %q, %s %q", rows, ReportTruncatedHeader, rec.Header().Get(ReportTruncatedHeader))
	}
	f.calls = nil
	for _, body := range []string{`{}`, `{"email":""}`, `{"email":"someone"}`, `{"email":"@example.com"}`, `{"email":"a@b@c"}`,
		`{"email":"` + strings.Repeat("a", 321) + `@example.com"}`} {
		if rec := do(r, http.MethodPost, "/admin/reports/user-purchases", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", body, rec.Code)
		}
	}
}

func TestTopSpendersReportRanksAndLimits(t *testing.T) {
	f := &fakeReports{spenders: []repository.Spender{{Email: "a@example.com", Name: "Ann", Orders: 3, Coins: 300},
		{Email: "b@example.com", Name: "+Bob", Orders: 1, Coins: 150}}}
	r := testRouter(opsAdmin, http.MethodPost, "/admin/reports/top-spenders", NewAdminReportsHandler(f).TopSpenders)
	rec := do(r, http.MethodPost, "/admin/reports/top-spenders", `{"from":"2026-11-01","to":"2026-11-30"}`)
	rows := readCSV(t, rec.Code, rec.Header(), rec.Body.String())
	if f.limit != 20 || len(rows) != 3 || strings.Join(rows[0], ",") != "rank,email,name,orders,coins" ||
		strings.Join(rows[1], ",") != "1,a@example.com,Ann,3,300" || strings.Join(rows[2], ",") != "2,b@example.com,'+Bob,1,150" {
		t.Fatalf("limit %d, rows = %q", f.limit, rows)
	}
	f.audited(t, repository.ReportTopSpenders)
	if f.run.From == nil || !f.run.From.Equal(f.from) || f.run.To == nil || !f.run.To.Equal(f.to) || f.run.Limit != 20 {
		t.Fatalf("audit = %+v; want the window and the limit", f.run)
	}
	if rec := do(r, http.MethodPost, "/admin/reports/top-spenders", `{"from":"2026-11-01","to":"2026-11-30","limit":500}`); rec.Code != 200 || f.limit != 500 {
		t.Fatalf("limit 500 = %d, %d", rec.Code, f.limit)
	}
	for _, limit := range []string{"0", "-1", "501"} {
		if rec := do(r, http.MethodPost, "/admin/reports/top-spenders", `{"from":"2026-11-01","to":"2026-11-30","limit":`+limit+`}`); rec.Code != http.StatusBadRequest {
			t.Errorf("limit %s = %d, want 400", limit, rec.Code)
		}
	}
}

// A report reads personal data, so a run that can't be recorded is not sent: 500, and the report is never read.
func TestReportsFailClosedWhenTheAuditRowFails(t *testing.T) {
	f := &fakeReports{auditErr: errors.New("db down: secret detail"), sales: []repository.ProductSales{{ProductName: "Hoodie"}},
		purchases: []repository.PurchaseLine{{OrderNo: "SS-10002"}}, spenders: []repository.Spender{{Email: "a@example.com"}}}
	h := NewAdminReportsHandler(f)
	for _, c := range []struct {
		path, body, report string
		handle             gin.HandlerFunc
	}{
		{"/admin/reports/product-sales", `{"from":"2026-11-01","to":"2026-11-30"}`, repository.ReportProductSales, h.ProductSales},
		{"/admin/reports/user-purchases", `{"email":"you@example.com"}`, repository.ReportUserPurchases, h.UserPurchases},
		{"/admin/reports/top-spenders", `{"from":"2026-11-01","to":"2026-11-30"}`, repository.ReportTopSpenders, h.TopSpenders},
	} {
		f.calls = nil
		rec := do(testRouter(opsAdmin, http.MethodPost, c.path, c.handle), http.MethodPost, c.path, c.body)
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "secret") ||
			strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") || strings.Contains(rec.Body.String(), "Hoodie") {
			t.Errorf("%s = %d %s %s", c.path, rec.Code, rec.Header(), rec.Body.String())
		}
		if len(f.calls) != 1 || f.calls[0] != "audit:"+c.report {
			t.Errorf("%s: calls = %v; want the audit attempt and no read", c.path, f.calls)
		}
	}
}

func TestReportsHideStoreFailures(t *testing.T) {
	h := NewAdminReportsHandler(&fakeReports{err: errors.New("db down: secret detail")})
	for _, c := range []struct {
		path, body string
		handle     gin.HandlerFunc
	}{
		{"/admin/reports/product-sales", `{"from":"2026-11-01","to":"2026-11-30"}`, h.ProductSales},
		{"/admin/reports/user-purchases", `{"email":"you@example.com"}`, h.UserPurchases},
		{"/admin/reports/top-spenders", `{"from":"2026-11-01","to":"2026-11-30"}`, h.TopSpenders},
	} {
		path := c.path
		rec := do(testRouter(opsAdmin, http.MethodPost, path, c.handle), http.MethodPost, path, c.body)
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
}
