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
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
)

// Top spenders report: how many people by default, and at most.
const (
	defaultTopSpenders = 20
	maxTopSpenders     = 500
)

// maxEmailLen is the longest e-mail address a report takes, as the orders table stores.
const maxEmailLen = 320

// maxReportWindow is the longest window a report aggregates over, a leap year: enough for a yearly report, and it
// keeps one request from reading every order there is.
const (
	maxReportWindow    = 366 * 24 * time.Hour
	errMsgReportWindow = "The window can be at most 366 days."
)

// ReportTruncatedHeader is "true" on a user-purchases report that left orders out to stay within csvExportLimit
// lines. It is absent when the report is complete. CORS exposes it (middleware.CORS) so that the webapp can read it.
const ReportTruncatedHeader = "X-Report-Truncated"

// ReportStore is what Fulfilment Ops' reports read. Only paid orders count. Every run writes an admin action row
// first.
type ReportStore interface {
	RecordReportRun(ctx context.Context, a repository.Actor, report string, run repository.ReportRun) error
	ProductSales(ctx context.Context, from, to time.Time) ([]repository.ProductSales, error)
	UserPurchases(ctx context.Context, email string, limit int) ([]repository.PurchaseLine, bool, error)
	TopSpenders(ctx context.Context, from, to time.Time, limit int) ([]repository.Spender, error)
}

// AdminReportsHandler serves the order reports, each a CSV download. They are POSTs so that an e-mail address never
// goes into a URL. Each run is audited (swag_admin_actions) before the report is read: a report reads personal data,
// so one that can't be recorded is not sent (500).
type AdminReportsHandler struct{ store ReportStore }

// NewAdminReportsHandler builds the handler.
func NewAdminReportsHandler(s ReportStore) *AdminReportsHandler {
	return &AdminReportsHandler{store: s}
}

// windowBody is a report's time window over when orders were placed. A date-only "to" takes in that whole day. The
// window is at most 366 days.
type windowBody struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (b windowBody) window() (from, to time.Time, err error) {
	if strings.TrimSpace(b.From) == "" || strings.TrimSpace(b.To) == "" {
		return from, to, errors.New("from and to are required.")
	}
	f, err := parseTime(strings.TrimSpace(b.From))
	if err != nil {
		return from, to, errors.New("from must be a date or RFC 3339 time.")
	}
	t, err := parseTime(strings.TrimSpace(b.To))
	if err != nil {
		return from, to, errors.New("to must be a date or RFC 3339 time.")
	}
	from, to = *f, *t
	// The queries keep placed_at < to, so a date-only "to" ends at the next midnight.
	if len(strings.TrimSpace(b.To)) == len(time.DateOnly) {
		to = to.AddDate(0, 0, 1)
	}
	var okFrom, okTo bool
	from, okFrom = sqlTime(from)
	to, okTo = sqlTime(to)
	if !okFrom || !okTo {
		return from, to, errors.New("from and to must be in the years 1 to 9999.")
	}
	if !from.Before(to) {
		return from, to, errors.New("from must be before to.")
	}
	// After the date-only step, so a whole leap year (1 Jan to 31 Dec) fits. Sub saturates, so no span overflows.
	if to.Sub(from) > maxReportWindow {
		return from, to, errors.New(errMsgReportWindow)
	}
	return from, to, nil
}

// recordRun writes the report's admin action row. When it fails it answers 500 and returns false: the report is not
// read.
func (h *AdminReportsHandler) recordRun(c *gin.Context, report string, run repository.ReportRun) bool {
	if err := h.store.RecordReportRun(c.Request.Context(), actorOf(c), report, run); err != nil {
		writeInternal(c, "reports: audit failed", err)
		return false
	}
	return true
}

// utc is t in UTC, for an audit row.
func utc(t time.Time) *time.Time {
	t = t.UTC()
	return &t
}

// ProductSales is the units, orders and coins of every product sold in the window, with its slug, since two products
// may share a name.
func (h *AdminReportsHandler) ProductSales(c *gin.Context) {
	var b windowBody
	if !readJSON(c, &b) {
		return
	}
	from, to, err := b.window()
	if err != nil {
		writeError(c, http.StatusBadRequest, err.Error())
		return
	}
	if !h.recordRun(c, repository.ReportProductSales, repository.ReportRun{From: utc(from), To: utc(to)}) {
		return
	}
	rows, err := h.store.ProductSales(c.Request.Context(), from, to)
	if err != nil {
		writeInternal(c, "reports: product sales failed", err)
		return
	}
	out := [][]string{{"product", "slug", "unitsSold", "orders", "coins"}}
	for _, r := range rows {
		out = append(out, []string{csvCell(r.ProductName), csvCell(r.Slug), i64(r.Units), i64(r.Orders), i64(r.Coins)})
	}
	writeCSV(c, "swag-product-sales.csv", out)
}

type userPurchasesBody struct {
	Email string `json:"email"`
}

// UserPurchases is every line of one person's paid orders, newest first, up to csvExportLimit (5,000) lines of whole
// orders. When orders were left out, ReportTruncatedHeader says so.
func (h *AdminReportsHandler) UserPurchases(c *gin.Context) {
	var b userPurchasesBody
	if !readJSON(c, &b) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(b.Email))
	if email == "" || len(email) > maxEmailLen || strings.Count(email, "@") != 1 || strings.HasPrefix(email, "@") ||
		strings.HasSuffix(email, "@") {
		writeError(c, http.StatusBadRequest, "email must be an e-mail address.")
		return
	}
	if !h.recordRun(c, repository.ReportUserPurchases, repository.ReportRun{Limit: csvExportLimit, Email: email}) {
		return
	}
	rows, truncated, err := h.store.UserPurchases(c.Request.Context(), email, csvExportLimit)
	if err != nil {
		writeInternal(c, "reports: user purchases failed", err)
		return
	}
	if truncated {
		c.Header(ReportTruncatedHeader, "true")
	}
	out := [][]string{{"orderNo", "placedAt", "status", "office", "product", "option", "sku", "quantity", "unitPrice", "lineTotal"}}
	for _, r := range rows {
		out = append(out, []string{csvCell(r.OrderNo), r.PlacedAt.UTC().Format(time.RFC3339), r.Status, csvCell(r.OfficeName),
			csvCell(r.ProductName), csvCell(r.Options), csvCell(r.SKU), strconv.Itoa(r.Quantity), i64(r.UnitPrice),
			i64(r.UnitPrice * int64(r.Quantity))})
	}
	writeCSV(c, "swag-user-purchases.csv", out)
}

type topSpendersBody struct {
	windowBody
	Limit *int `json:"limit"`
}

// TopSpenders is the people who spent the most in the window: 20 by default, at most 500.
func (h *AdminReportsHandler) TopSpenders(c *gin.Context) {
	var b topSpendersBody
	if !readJSON(c, &b) {
		return
	}
	from, to, err := b.window()
	if err != nil {
		writeError(c, http.StatusBadRequest, err.Error())
		return
	}
	limit := defaultTopSpenders
	if b.Limit != nil {
		limit = *b.Limit
	}
	if limit < 1 || limit > maxTopSpenders {
		writeError(c, http.StatusBadRequest, "limit must be 1 to 500.")
		return
	}
	if !h.recordRun(c, repository.ReportTopSpenders, repository.ReportRun{From: utc(from), To: utc(to), Limit: limit}) {
		return
	}
	rows, err := h.store.TopSpenders(c.Request.Context(), from, to, limit)
	if err != nil {
		writeInternal(c, "reports: top spenders failed", err)
		return
	}
	out := [][]string{{"rank", "email", "name", "orders", "coins"}}
	for i, r := range rows {
		out = append(out, []string{strconv.Itoa(i + 1), csvCell(r.Email), csvCell(r.Name), i64(r.Orders), i64(r.Coins)})
	}
	writeCSV(c, "swag-top-spenders.csv", out)
}

func i64(n int64) string { return strconv.FormatInt(n, 10) }

// writeCSV sends rows as a CSV download that no cache keeps.
func writeCSV(c *gin.Context, fileName string, rows [][]string) {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", `attachment; filename="`+fileName+`"`)
	c.Header("Cache-Control", "no-store")
	c.Status(http.StatusOK)
	w := csv.NewWriter(c.Writer)
	_ = w.WriteAll(rows)
}
