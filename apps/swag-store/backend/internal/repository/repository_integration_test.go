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

package repository_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/orders"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/store"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/testdb"
)

var admin = repository.Actor{Email: "admin@wso2.com", UserID: "u-admin"}

type fixture struct {
	s         *repository.Store
	productID string
	variantID string
	officeID  string
}

// newFixture makes an ACTIVE product with one variant holding stock units, and one office.
func newFixture(t *testing.T, stock int) *fixture {
	t.Helper()
	ctx := context.Background()
	s := repository.New(testdb.Open(t))
	cat, err := s.SaveCategory(ctx, admin, repository.Category{Slug: "apparel", Name: "Apparel"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.CreateProduct(ctx, admin, repository.ProductInput{Name: "WSO2 Hoodie", Slug: "wso2-hoodie",
		CategoryID: cat.ID, Price: 90, RestockPolicy: "RESTOCKABLE"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetProductStatus(ctx, admin, d.Product.ID, "ACTIVE", ""); err != nil {
		t.Fatal(err)
	}
	v := d.Variants[0].ID
	if stock > 0 {
		if _, err := s.RecordStockMovement(ctx, admin, v, repository.MoveReceive, stock, "first delivery"); err != nil {
			t.Fatal(err)
		}
	}
	o, err := s.SelectHROffice(ctx, admin, repository.HROffice{ID: 7, Name: "Colombo office", Country: "Sri Lanka", Address: "Colombo 3"})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{s: s, productID: d.Product.ID, variantID: v, officeID: o.ID}
}

func (f *fixture) pendingOrder(t *testing.T, email string, qty int) (*repository.Order, error) {
	t.Helper()
	return f.pendingOrderAs(t, email, "Test User", qty)
}

// pendingOrderAs is pendingOrder with the buyer's name on the order.
func (f *fixture) pendingOrderAs(t *testing.T, email, name string, qty int) (*repository.Order, error) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.s.AddToCart(ctx, email, f.variantID, qty); err != nil {
		t.Fatal(err)
	}
	return f.s.CreatePendingOrder(ctx, repository.NewOrder{
		ID: uuid.Must(uuid.NewV7()).String(), UserEmail: email, UserID: "u-" + email, UserName: name,
		OfficeID: f.officeID, OfficeName: "Colombo office", WalletAddress: "0xuser", IdempotencyKey: uuid.NewString(),
		Check: func(items []repository.CartItem) (int64, error) {
			var total int64
			for _, it := range items {
				total += it.UnitPrice * int64(it.Quantity)
			}
			return total, nil
		},
	})
}

func (f *fixture) stock(t *testing.T) (onHand, reserved int) {
	t.Helper()
	d, err := f.s.ProductByID(context.Background(), f.productID)
	if err != nil {
		t.Fatal(err)
	}
	return d.Variants[0].OnHand, d.Variants[0].Reserved
}

func TestOrderReportsCountOnlyPaidOrders(t *testing.T) {
	f := newFixture(t, 10)
	ctx := context.Background()
	paid := func(email string, qty int, to ...orders.Status) *repository.Order {
		t.Helper()
		o, err := f.pendingOrder(t, email, qty)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := f.s.ConfirmOrder(ctx, o.ID); !ok || err != nil {
			t.Fatalf("confirm = %v %v", ok, err)
		}
		for _, s := range to {
			if _, err := f.s.TransitionOrder(ctx, o.OrderNo, s, admin, ""); err != nil {
				t.Fatal(err)
			}
		}
		return o
	}
	ann := paid("ann@example.com", 2)
	bob := paid("bob@example.com", 3, orders.ReadyForPickup, orders.Collected)
	if _, err := f.pendingOrder(t, "ann@example.com", 1); err != nil { // never paid: not a sale
		t.Fatal(err)
	}
	refused, err := f.pendingOrder(t, "cy@example.com", 2) // payment refused: not a sale
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.s.FailOrder(ctx, refused.ID, repository.Failure{Code: "insufficient_funds"}); !ok || err != nil {
		t.Fatalf("fail = %v %v", ok, err)
	}
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)

	sales, err := f.s.ProductSales(ctx, from, to)
	if err != nil || len(sales) != 1 {
		t.Fatalf("product sales = %+v, %v; want one product", sales, err)
	}
	if s := sales[0]; s.ProductID != f.productID || s.Slug != "wso2-hoodie" || s.Units != 5 || s.Orders != 2 ||
		s.Coins != ann.Total+bob.Total {
		t.Fatalf("product sales = %+v; want 5 units in 2 orders for %d coins", s, ann.Total+bob.Total)
	}
	if past, err := f.s.ProductSales(ctx, from.Add(-48*time.Hour), from); err != nil || len(past) != 0 {
		t.Fatalf("an earlier window = %+v, %v; want none", past, err)
	}

	lines, truncated, err := f.s.UserPurchases(ctx, "ann@example.com", 100)
	if err != nil || len(lines) != 1 || truncated {
		t.Fatalf("ann's purchases = %+v, %v, %v; want the paid order only", lines, truncated, err)
	}
	if l := lines[0]; l.OrderNo != ann.OrderNo || l.Quantity != 2 || l.Status != "CONFIRMED" || l.SKU == "" ||
		l.OfficeName != "Colombo office" || l.UnitPrice*2 != ann.Total {
		t.Fatalf("ann's line = %+v", l)
	}
	if none, truncated, err := f.s.UserPurchases(ctx, "nobody@example.com", 100); err != nil || len(none) != 0 || truncated {
		t.Fatalf("nobody's purchases = %+v, %v, %v", none, truncated, err)
	}
	if none, _, err := f.s.UserPurchases(ctx, "cy@example.com", 100); err != nil || len(none) != 0 {
		t.Fatalf("cy's purchases = %+v, %v; want none: the order failed", none, err)
	}

	top, err := f.s.TopSpenders(ctx, from, to, 10)
	if err != nil || len(top) != 2 || top[0].Email != "bob@example.com" || top[0].Coins != bob.Total || top[0].Orders != 1 ||
		top[0].Name != "Test User" || top[1].Email != "ann@example.com" || top[1].Coins != ann.Total {
		t.Fatalf("top spenders = %+v, %v; want bob then ann, paid orders only", top, err)
	}
	if one, err := f.s.TopSpenders(ctx, from, to, 1); err != nil || len(one) != 1 || one[0].Email != "bob@example.com" {
		t.Fatalf("top 1 = %+v, %v", one, err)
	}
}

// A person's purchases stop at the line limit on an order boundary: an order that doesn't fit in full is left out,
// so its lines never come out without the rest, and the cut is reported.
func TestUserPurchasesKeepWholeOrdersAndReportTheCut(t *testing.T) {
	f := newFixture(t, 10)
	ctx := context.Background()
	cats, err := f.s.Categories(ctx)
	if err != nil || len(cats) == 0 {
		t.Fatalf("categories = %v, %v", cats, err)
	}
	mug, err := f.s.CreateProduct(ctx, admin, repository.ProductInput{Name: "WSO2 Mug", Slug: "wso2-mug",
		CategoryID: cats[0].ID, Price: 40, RestockPolicy: "RESTOCKABLE"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetProductStatus(ctx, admin, mug.Product.ID, "ACTIVE", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RecordStockMovement(ctx, admin, mug.Variants[0].ID, repository.MoveReceive, 5, ""); err != nil {
		t.Fatal(err)
	}
	const email = "ann@example.com"
	paid := func(withMug bool) string {
		t.Helper()
		if withMug {
			if _, err := f.s.AddToCart(ctx, email, mug.Variants[0].ID, 1); err != nil {
				t.Fatal(err)
			}
		}
		o, err := f.pendingOrder(t, email, 1)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := f.s.ConfirmOrder(ctx, o.ID); !ok || err != nil {
			t.Fatalf("confirm = %v %v", ok, err)
		}
		return o.OrderNo
	}
	// Newest first, the lines are: third (1 line), second (2 lines), first (1 line).
	first, second, third := paid(false), paid(true), paid(false)

	for _, c := range []struct {
		limit     int
		want      []string // order number of each line
		truncated bool
	}{
		{4, []string{third, second, second, first}, false},
		{10, []string{third, second, second, first}, false},
		{3, []string{third, second, second}, true}, // the cut falls between orders
		{2, []string{third}, true},                 // the cut falls inside second: all of it goes
		{1, []string{third}, true},
	} {
		lines, truncated, err := f.s.UserPurchases(ctx, email, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, l := range lines {
			got = append(got, l.OrderNo)
		}
		if !slices.Equal(got, c.want) || truncated != c.truncated {
			t.Errorf("limit %d = %v, truncated %v; want %v, %v", c.limit, got, truncated, c.want, c.truncated)
		}
	}
}

// A report run is an admin action, with what it asked for.
func TestReportRunsAreAudited(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	from, to := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := f.s.RecordReportRun(ctx, admin, repository.ReportTopSpenders, repository.ReportRun{From: &from, To: &to, Limit: 20}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RecordReportRun(ctx, admin, repository.ReportUserPurchases, repository.ReportRun{Limit: 5000, Email: "you@example.com"}); err != nil {
		t.Fatal(err)
	}
	events, _, err := f.s.AuditEvents(ctx, 2, 0, true)
	if err != nil || len(events) != 2 {
		t.Fatalf("audit = %+v, %v", events, err)
	}
	purchases, spenders := events[0], events[1]
	if purchases.Action != "report_user_purchases" || purchases.EntityType != "report" || purchases.EntityID != "user_purchases" ||
		purchases.ActorEmail != admin.Email {
		t.Fatalf("user purchases row = %+v", purchases)
	}
	var detail map[string]any
	if err := json.Unmarshal(purchases.Detail, &detail); err != nil || detail["email"] != "you@example.com" ||
		detail["limit"] != float64(5000) || detail["from"] != nil || len(detail) != 2 {
		t.Fatalf("user purchases detail = %s, %v", purchases.Detail, err)
	}
	if spenders.Action != "report_top_spenders" || spenders.EntityType != "report" || spenders.EntityID != "top_spenders" {
		t.Fatalf("top spenders row = %+v", spenders)
	}
	detail = nil
	if err := json.Unmarshal(spenders.Detail, &detail); err != nil || detail["from"] != "2026-11-01T00:00:00Z" ||
		detail["to"] != "2026-12-01T00:00:00Z" || detail["limit"] != float64(20) || detail["email"] != nil {
		t.Fatalf("top spenders detail = %s, %v", spenders.Detail, err)
	}
}

// Report runs are for Fulfilment Ops only (a user-purchases run names the person looked up): withReports false
// leaves them out of the page and the total, and keeps every other admin action.
func TestAuditEventsWithoutReportsLeaveOutReportRuns(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	if err := f.s.RecordReportRun(ctx, admin, repository.ReportUserPurchases, repository.ReportRun{Limit: 5000, Email: "you@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SaveCategory(ctx, admin, repository.Category{Slug: "drinkware", Name: "Drinkware"}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RecordReportRun(ctx, admin, repository.ReportTopSpenders, repository.ReportRun{Limit: 20}); err != nil {
		t.Fatal(err)
	}
	all, allTotal, err := f.s.AuditEvents(ctx, 50, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	reports := 0
	for _, e := range all {
		if e.EntityType == repository.ReportEntityType {
			reports++
		}
	}
	if reports != 2 || allTotal != len(all) {
		t.Fatalf("with reports = %d rows (%d reports), total %d", len(all), reports, allTotal)
	}

	rest, total, err := f.s.AuditEvents(ctx, 50, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if total != allTotal-2 || len(rest) != total {
		t.Fatalf("without reports = %d rows, total %d; want %d", len(rest), total, allTotal-2)
	}
	for _, e := range rest {
		if e.EntityType == repository.ReportEntityType || strings.Contains(string(e.Detail), "you@example.com") {
			t.Fatalf("report run shown without reports: %+v", e)
		}
	}
	if len(rest) == 0 || rest[0].EntityType != "category" {
		t.Fatalf("newest without reports = %+v, want the category write", rest)
	}

	// Paging counts only the rows shown: one row per page still walks every non-report row.
	page, _, err := f.s.AuditEvents(ctx, 1, 1, false)
	if err != nil || len(page) != 1 || page[0].ID != rest[1].ID {
		t.Fatalf("page 2 = %+v, %v; want %+v", page, err, rest[1])
	}
}

// An orders CSV export is an admin action with its filters and counts. It holds no shopper's e-mail, so it is not a
// report run: the audit log lists it to both admin roles.
func TestOrdersExportIsAudited(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	from, to := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := f.s.RecordOrdersExport(ctx, admin, repository.OrdersExport{Status: "CONFIRMED", OfficeID: f.officeID,
		SearchQuery: true, From: &from, To: &to, Rows: 3, Total: 3}); err != nil {
		t.Fatal(err)
	}
	events, _, err := f.s.AuditEvents(ctx, 1, 0, false)
	if err != nil || len(events) != 1 {
		t.Fatalf("audit = %+v, %v", events, err)
	}
	e := events[0]
	if e.Action != "orders_exported" || e.EntityType != repository.OrdersExportEntityType ||
		e.EntityID != "csv" || e.ActorEmail != admin.Email {
		t.Fatalf("export row = %+v", e)
	}
	var detail map[string]any
	if err := json.Unmarshal(e.Detail, &detail); err != nil || detail["status"] != "CONFIRMED" ||
		detail["pickupOfficeId"] != f.officeID || detail["searchQuery"] != true || detail["from"] != "2026-11-01T00:00:00Z" ||
		detail["to"] != "2026-12-01T00:00:00Z" || detail["rows"] != float64(3) || detail["total"] != float64(3) || len(detail) != 7 {
		t.Fatalf("export detail = %s, %v", e.Detail, err)
	}
}

// TopSpenders ranks equal coins by more orders first, then by email, and names each person by their latest order.
func TestTopSpendersBreaksTiesAndTakesTheLatestName(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()
	paid := func(email, name string, qty int) *repository.Order {
		t.Helper()
		o, err := f.pendingOrderAs(t, email, name, qty)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := f.s.ConfirmOrder(ctx, o.ID); !ok || err != nil {
			t.Fatalf("confirm = %v %v", ok, err)
		}
		return o
	}
	// zed spends two units' worth in two orders; yan, then wes, spend the same in one order each.
	unit := paid("zed@example.com", "Zed", 1).Total
	paid("yan@example.com", "Yan", 2)
	paid("wes@example.com", "Wes", 2)
	paid("zed@example.com", "Zed", 1)
	// kim's name changes between orders. The latest name is not the first order's, nor the first or last by name.
	for _, name := range []string{"Kim A", "Kim C", "Kim B"} {
		paid("kim@example.com", name, 1)
	}
	// lee's latest order has no name (the token had none): the latest name there is counts. nan never had one.
	for _, name := range []string{"Lee A", "Lee B", ""} {
		paid("lee@example.com", name, 1)
	}
	paid("nan@example.com", "", 1)
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)

	top, err := f.s.TopSpenders(ctx, from, to, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []repository.Spender{
		{Email: "kim@example.com", Name: "Kim B", Orders: 3, Coins: 3 * unit},
		{Email: "lee@example.com", Name: "Lee B", Orders: 3, Coins: 3 * unit},
		{Email: "zed@example.com", Name: "Zed", Orders: 2, Coins: 2 * unit},
		{Email: "wes@example.com", Name: "Wes", Orders: 1, Coins: 2 * unit},
		{Email: "yan@example.com", Name: "Yan", Orders: 1, Coins: 2 * unit},
		{Email: "nan@example.com", Name: "", Orders: 1, Coins: unit},
	}
	if !slices.Equal(top, want) {
		t.Fatalf("top spenders = %+v\nwant %+v", top, want)
	}
}

func TestRemovedProductOrdersStillFulfil(t *testing.T) {
	f := newFixture(t, 3)
	ctx := context.Background()
	o, err := f.pendingOrder(t, "you@wso2.com", 1)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.s.ConfirmOrder(ctx, o.ID); !ok || err != nil {
		t.Fatalf("confirm = %v %v", ok, err)
	}
	if err := f.s.SetProductStatus(ctx, admin, f.productID, "REMOVED", "supplier stopped"); err != nil {
		t.Fatal(err)
	}
	for _, to := range []orders.Status{orders.ReadyForPickup, orders.Collected} {
		if _, err := f.s.TransitionOrder(ctx, o.OrderNo, to, admin, ""); err != nil {
			t.Fatalf("%s after removal: %v", to, err)
		}
	}
	if onHand, reserved := f.stock(t); onHand != 2 || reserved != 0 {
		t.Fatalf("stock = %d/%d", onHand, reserved)
	}
}

func TestTransitionCASConflict(t *testing.T) {
	f := newFixture(t, 3)
	ctx := context.Background()
	o, _ := f.pendingOrder(t, "you@wso2.com", 1)
	_, _ = f.s.ConfirmOrder(ctx, o.ID)
	if _, err := f.s.TransitionOrder(ctx, o.OrderNo, orders.ReadyForPickup, admin, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.TransitionOrder(ctx, o.OrderNo, orders.Collected, admin, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.TransitionOrder(ctx, o.OrderNo, orders.Collected, admin, ""); !errors.Is(err, repository.ErrStateConflict) {
		t.Fatalf("second collect = %v", err)
	}
	d, err := f.s.OrderDetail(ctx, o.OrderNo, "")
	if err != nil {
		t.Fatal(err)
	}
	collected := 0
	for _, e := range d.Events {
		if e.To == string(orders.Collected) {
			collected++
		}
	}
	if collected != 1 {
		t.Fatalf("collected events = %d", collected)
	}
}

func TestFailReleasesStock(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	o, _ := f.pendingOrder(t, "you@wso2.com", 2)
	if _, reserved := f.stock(t); reserved != 2 {
		t.Fatalf("reserved = %d", reserved)
	}
	if ok, err := f.s.FailOrder(ctx, o.ID, repository.Failure{Code: "insufficient_funds", Notify: true}); !ok || err != nil {
		t.Fatalf("fail = %v %v", ok, err)
	}
	if onHand, reserved := f.stock(t); onHand != 2 || reserved != 0 {
		t.Fatalf("stock = %d/%d", onHand, reserved)
	}
	if ok, _ := f.s.ConfirmOrder(ctx, o.ID); ok {
		t.Fatal("a failed order confirmed through the pending path")
	}
}

func TestReconcilerConfirmsLatePayment(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	o, _ := f.pendingOrder(t, "you@wso2.com", 1)
	_, _ = f.s.FailOrder(ctx, o.ID, repository.Failure{Code: "payment_not_found"})
	if err := f.s.ConfirmLatePayment(ctx, o.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := f.s.OrderByID(ctx, o.ID)
	if got.Status != orders.Confirmed {
		t.Fatalf("status = %s", got.Status)
	}
	if onHand, reserved := f.stock(t); onHand != 1 || reserved != 0 {
		t.Fatalf("stock = %d/%d", onHand, reserved)
	}
}

func TestReconcilerConfirmsLatePaymentFlagsNoStock(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	o, _ := f.pendingOrder(t, "you@wso2.com", 1)
	_, _ = f.s.FailOrder(ctx, o.ID, repository.Failure{Code: "payment_not_found"})
	other, _ := f.pendingOrder(t, "other@wso2.com", 1)
	_, _ = f.s.ConfirmOrder(ctx, other.ID)
	if err := f.s.ConfirmLatePayment(ctx, o.ID); !errors.Is(err, repository.ErrNoStockForLatePayment) {
		t.Fatalf("late payment without stock = %v", err)
	}
	got, _ := f.s.OrderByID(ctx, o.ID)
	if got.Status != orders.Failed || got.AttentionReason != "late_payment_no_stock" {
		t.Fatalf("order = %+v", got)
	}
}

func TestLateConfirmationClearsOrderedCartLines(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	o, _ := f.pendingOrder(t, "you@wso2.com", 1)
	_, _ = f.s.FailOrder(ctx, o.ID, repository.Failure{Code: "payment_not_found"})
	if err := f.s.ConfirmLatePayment(ctx, o.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.s.CartItemCount(ctx, "you@wso2.com"); n != 0 {
		t.Fatalf("cart still holds %d paid units", n)
	}
}

func TestLateConfirmationKeepsLinesAddedAfterOrder(t *testing.T) {
	f := newFixture(t, 3)
	ctx := context.Background()
	o, _ := f.pendingOrder(t, "you@wso2.com", 1)
	_, _ = f.s.FailOrder(ctx, o.ID, repository.Failure{Code: "payment_not_found"})
	items, err := f.s.CartForQuote(ctx, "you@wso2.com")
	if err != nil || len(items) != 1 {
		t.Fatalf("cart = %v %v", items, err)
	}
	if err := f.s.RemoveCartLine(ctx, "you@wso2.com", items[0].LineID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AddToCart(ctx, "you@wso2.com", f.variantID, 2); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ConfirmLatePayment(ctx, o.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.s.CartItemCount(ctx, "you@wso2.com"); n != 2 {
		t.Fatalf("cart = %d units, want the 2 added after the order", n)
	}
}

func TestReminderClaimSkipsCollectedOrder(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()
	o, _ := f.pendingOrder(t, "you@wso2.com", 1)
	_, _ = f.s.ConfirmOrder(ctx, o.ID)
	for _, to := range []orders.Status{orders.ReadyForPickup, orders.Collected} {
		if _, err := f.s.TransitionOrder(ctx, o.OrderNo, to, admin, ""); err != nil {
			t.Fatal(err)
		}
	}
	// The order was listed as READY_FOR_PICKUP, then collected before the claim.
	n, err := store.New(f.s.DB()).MarkReminderSent(ctx, o.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("claimed a reminder for a collected order")
	}
}

func TestPatchOfficeAppliesToCurrentRow(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	holding, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := f.s.PatchOffice(ctx, admin, f.officeID, func(o *repository.Office) error {
			close(holding)
			<-release
			o.Active = false
			return nil
		})
		first <- err
	}()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	select {
	case <-holding:
	case err := <-first:
		t.Fatalf("first patch ended before its callback: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("first patch never started")
	}
	second := make(chan error, 1)
	go func() {
		_, err := f.s.PatchOffice(ctx, admin, f.officeID, func(o *repository.Office) error {
			o.Hours = "9:00-17:00"
			return nil
		})
		second <- err
	}()
	time.Sleep(200 * time.Millisecond) // the second patch now waits on the row lock
	close(release)
	for _, ch := range []chan error{first, second} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("patch did not finish")
		}
	}
	got, err := f.s.Office(ctx, f.officeID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Active || got.Hours != "9:00-17:00" {
		t.Fatalf("office = active %v, hours %q; want both patches kept", got.Active, got.Hours)
	}
}

func TestSelectHROfficeAddsOnceAndReopens(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	first, err := f.s.Office(ctx, f.officeID)
	if err != nil || first.HROfficeID == nil || *first.HROfficeID != 7 || first.CollectionPoint != "Reception" ||
		first.LeadTimeDays != repository.DefaultLeadTimeDays || !first.Active || first.Address != "Colombo 3" {
		t.Fatalf("picked office = %+v, %v", first, err)
	}
	if _, err := f.s.PatchOffice(ctx, admin, f.officeID, func(o *repository.Office) error {
		o.CollectionPoint, o.Active = "Security desk", false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	again, err := f.s.SelectHROffice(ctx, admin, repository.HROffice{ID: 7, Name: "Colombo Office", Country: "Sri Lanka", Address: "Colombo 7"})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != f.officeID || !again.Active || again.Name != "Colombo Office" || again.Address != "Colombo 7" ||
		again.CollectionPoint != "Security desk" {
		t.Fatalf("picked again = %+v; want the same office, open, with HR's name and address and its collection point", again)
	}
	all, err := f.s.Offices(ctx, false)
	if err != nil || len(all) != 1 {
		t.Fatalf("offices = %v, %v; want one", all, err)
	}
	// HR's id is the key, not the name: another HR office of the same name is its own pickup office, and an office
	// already picked from HR is never linked to a second one.
	other, err := f.s.SelectHROffice(ctx, admin, repository.HROffice{ID: 8, Name: "colombo office"})
	if err != nil || other.ID == f.officeID || other.HROfficeID == nil || *other.HROfficeID != 8 {
		t.Fatalf("a second HR office with the same name = %+v, %v; want a new office", other, err)
	}
}

// Picking an office that is open is the "Refresh from HR": it takes HR's current name, address and country and
// keeps everything Fulfilment Ops set.
func TestSelectHROfficeRefreshesAnOpenOffice(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	if _, err := f.s.PatchOffice(ctx, admin, f.officeID, func(o *repository.Office) error {
		o.CollectionPoint, o.Hours, o.LeadTimeDays, o.Sort = "Security desk", "Mon–Fri 9:00–17:00", 4, 3
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := f.s.SelectHROffice(ctx, admin, repository.HROffice{ID: 7, Name: "WSO2 Colombo", Country: "Sri Lanka (HQ)", Address: "Colombo 7"})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := f.s.Office(ctx, f.officeID)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []*repository.Office{got, stored} {
		if o.ID != f.officeID || o.HROfficeID == nil || *o.HROfficeID != 7 || !o.Active || o.Name != "WSO2 Colombo" ||
			o.Country != "Sri Lanka (HQ)" || o.Address != "Colombo 7" || o.CollectionPoint != "Security desk" ||
			o.Hours != "Mon–Fri 9:00–17:00" || o.LeadTimeDays != 4 || o.Sort != 3 {
			t.Fatalf("refreshed office = %+v; want HR's name, country and address and the rest kept", o)
		}
	}
}

// An office typed in before offices came from HR is linked when the HR office of the same name is picked: it keeps
// its id (its orders point at it) and what Fulfilment Ops set, takes HR's name, address and country, and opens.
func TestSelectHROfficeLinksAnOfficeAddedByHand(t *testing.T) {
	f := newFixture(t, 5)
	ctx := context.Background()
	kandy, err := f.s.SaveOffice(ctx, admin, repository.Office{Name: "Kandy office", Country: "LK", CollectionPoint: "Front desk",
		Hours: "9-5", LeadTimeDays: 4, Sort: 3, Active: false})
	if err != nil {
		t.Fatal(err)
	}
	typed, err := f.s.SaveOffice(ctx, admin, repository.Office{Name: "Typed by hand", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	f.officeID = kandy.ID
	o, err := f.pendingOrder(t, "buyer@example.com", 1)
	if err != nil {
		t.Fatal(err)
	}

	got, err := f.s.SelectHROffice(ctx, admin, repository.HROffice{ID: 9, Name: "KANDY Office", Country: "Sri Lanka", Address: "1 Example Road, Kandy"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != kandy.ID || got.HROfficeID == nil || *got.HROfficeID != 9 || !got.Active || got.Name != "KANDY Office" ||
		got.Country != "Sri Lanka" || got.Address != "1 Example Road, Kandy" || got.CollectionPoint != "Front desk" ||
		got.Hours != "9-5" || got.LeadTimeDays != 4 || got.Sort != 3 {
		t.Fatalf("linked office = %+v", got)
	}
	if stored, err := f.s.Office(ctx, kandy.ID); err != nil || stored.HROfficeID == nil || *stored.HROfficeID != 9 || !stored.Active {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	if order, err := f.s.OrderByNo(ctx, o.OrderNo); err != nil || order.OfficeID != kandy.ID {
		t.Fatalf("order = %+v, %v; want it still at the linked office", order, err)
	}
	nine := 9
	if def, err := f.s.DefaultOfficeID(ctx, "new@example.com", func() *int { return &nine }); err != nil || def != kandy.ID {
		t.Fatalf("HR office 9's default = %q, %v; want the linked office", def, err)
	}
	events, _, err := f.s.AuditEvents(ctx, 1, 0, true)
	if err != nil || len(events) != 1 || events[0].Action != "office_linked" || events[0].EntityID != kandy.ID {
		t.Fatalf("audit = %+v, %v; want office_linked", events, err)
	}
	var detail struct {
		HROfficeID *int `json:"hrOfficeId"`
	}
	if err := json.Unmarshal(events[0].Detail, &detail); err != nil || detail.HROfficeID == nil || *detail.HROfficeID != 9 {
		t.Fatalf("audit detail = %s, %v; want hrOfficeId 9", events[0].Detail, err)
	}
	if untouched, err := f.s.Office(ctx, typed.ID); err != nil || untouched.HROfficeID != nil || untouched.Name != "Typed by hand" {
		t.Fatalf("an office of another name = %+v, %v; want it left alone", untouched, err)
	}

	// Picking it again finds it by HR id; nothing else is linked.
	if again, err := f.s.SelectHROffice(ctx, admin, repository.HROffice{ID: 9, Name: "Kandy Office"}); err != nil || again.ID != kandy.ID {
		t.Fatalf("pick again = %+v, %v", again, err)
	}
	all, err := f.s.Offices(ctx, false)
	if err != nil || len(all) != 3 {
		t.Fatalf("offices = %+v, %v; want the fixture's, Kandy and the typed one", all, err)
	}
}

// With the name key gone, two offices typed in by hand may share a name. A pick links the oldest.
func TestSelectHROfficeLinksTheOldestOfSeveralByName(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	var ids []string
	for _, name := range []string{"Galle office", "GALLE OFFICE"} {
		o, err := f.s.SaveOffice(ctx, admin, repository.Office{Name: name, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, o.ID)
	}
	got, err := f.s.SelectHROffice(ctx, admin, repository.HROffice{ID: 11, Name: "Galle Office"})
	if err != nil || got.ID != ids[0] {
		t.Fatalf("linked = %+v, %v; want the oldest, %s", got, err, ids[0])
	}
	if newer, err := f.s.Office(ctx, ids[1]); err != nil || newer.HROfficeID != nil {
		t.Fatalf("newer = %+v, %v; want it left unlinked", newer, err)
	}
}

// Two picks of the same HR office at once both find nothing under READ COMMITTED; the second write hits the unique
// HR id. That pick must run again and return the office the first one saved, not fail. The test holds the lock on
// a same-name office typed in by hand, so the pick has passed its HR-id lookup and waits on that row while
// "another pick" saves HR office 42 and commits.
func TestSelectHROfficeSecondOfTwoPicksReturnsTheOffice(t *testing.T) {
	for name, moveTyped := range map[string]bool{
		"insert hits the HR id": true,  // the typed office no longer matches: the pick inserts
		"link hits the HR id":   false, // the typed office still matches: the pick links it
	} {
		t.Run(name, func(t *testing.T) {
			db := testdb.Open(t)
			s := repository.New(db)
			ctx := context.Background()
			typed, err := s.SaveOffice(ctx, admin, repository.Office{Name: "Matara Office", Active: true})
			if err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			// The same lookup the pick runs, so the test holds the locks the pick asks for first and the pick holds
			// none that the test's writes below need.
			if _, err := tx.ExecContext(ctx, `SELECT id FROM swag_pickup_offices WHERE hr_office_id IS NULL AND name = ? FOR UPDATE`,
				typed.Name); err != nil {
				t.Fatal(err)
			}
			type result struct {
				o   *repository.Office
				err error
			}
			done := make(chan result, 1)
			go func() {
				o, err := s.SelectHROffice(ctx, admin, repository.HROffice{ID: 42, Name: "Matara Office", Address: "Matara"})
				done <- result{o, err}
			}()
			waitForLockWait(t, db, "swag_pickup_offices")
			firstID := uuid.Must(uuid.NewV7()).String()
			if _, err := tx.ExecContext(ctx, `INSERT INTO swag_pickup_offices (id, hr_office_id, name) VALUES (?, 42, 'Matara')`, firstID); err != nil {
				t.Fatal(err)
			}
			if moveTyped {
				if _, err := tx.ExecContext(ctx, `UPDATE swag_pickup_offices SET hr_office_id = 43 WHERE id = ?`, typed.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case r := <-done:
				if r.err != nil || r.o.ID != firstID || r.o.Name != "Matara Office" || r.o.Address != "Matara" || !r.o.Active {
					t.Fatalf("second pick = %+v, %v; want the first pick's office, refreshed", r.o, r.err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("pick did not finish")
			}
			all, err := s.Offices(ctx, false)
			if err != nil || len(all) != 2 {
				t.Fatalf("offices = %+v, %v; want the typed one and HR office 42", all, err)
			}
			if got, err := s.Office(ctx, typed.ID); err != nil || (got.HROfficeID == nil) == moveTyped {
				t.Fatalf("typed office = %+v, %v", got, err)
			}
		})
	}
}

// waitForLockWait returns once a transaction waits on a row lock of table in the test's database. Without access
// to performance_schema.data_locks, it waits a fixed while instead.
func waitForLockWait(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		err := db.QueryRow(`SELECT COUNT(*) FROM performance_schema.data_locks
			WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME = ? AND LOCK_STATUS = 'WAITING'`, table).Scan(&n)
		if err != nil {
			t.Logf("data_locks unreadable (%v); waiting a fixed while", err)
			time.Sleep(300 * time.Millisecond)
			return
		}
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("nothing started waiting on a lock in %s", table)
}

func TestDefaultOfficeIsLastOrderThenHROffice(t *testing.T) {
	f := newFixture(t, 5)
	ctx := context.Background()
	london, err := f.s.SelectHROffice(ctx, admin, repository.HROffice{ID: 3, Name: "London Office", Country: "United Kingdom"})
	if err != nil {
		t.Fatal(err)
	}
	seven, three, nine := 7, 3, 9
	asked := 0
	hrOffice := func(id *int) func() *int { return func() *int { asked++; return id } }
	for _, c := range []struct {
		hrID *int
		want string
	}{{&seven, f.officeID}, {&three, london.ID}, {&nine, ""}, {nil, ""}} {
		if got, err := f.s.DefaultOfficeID(ctx, "new@example.com", hrOffice(c.hrID)); err != nil || got != c.want {
			t.Errorf("HR office %v: default = %q, %v; want %q", c.hrID, got, err, c.want)
		}
	}
	if _, err := f.pendingOrder(t, "buyer@example.com", 1); err != nil {
		t.Fatal(err)
	}
	asked = 0
	if got, err := f.s.DefaultOfficeID(ctx, "buyer@example.com", hrOffice(&three)); err != nil || got != f.officeID || asked != 0 {
		t.Errorf("after an order at Colombo: default = %q, %v, HR asked %d times; want the last order's office without HR", got, err, asked)
	}
	if _, err := f.s.PatchOffice(ctx, admin, f.officeID, func(o *repository.Office) error { o.Active = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.DefaultOfficeID(ctx, "buyer@example.com", hrOffice(&three)); err != nil || got != london.ID || asked != 1 {
		t.Errorf("last order's office closed: default = %q, %v, HR asked %d times; want the HR office", got, err, asked)
	}
}

func TestNotifyOnReceiveAndRemovalClosesAlerts(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	if _, err := f.s.CreateAlert(ctx, "a@wso2.com", f.variantID); err != nil {
		t.Fatal(err)
	}
	id2, _ := f.s.CreateAlert(ctx, "a@wso2.com", f.variantID)
	if alerts, _ := f.s.Alerts(ctx, "a@wso2.com"); len(alerts) != 1 || alerts[0].ID != id2 {
		t.Fatalf("duplicate pending alert: %+v", alerts)
	}
	res, err := f.s.RecordStockMovement(ctx, admin, f.variantID, repository.MoveReceive, 5, "restock")
	if err != nil || res.Notified != 1 {
		t.Fatalf("receive = %+v %v", res, err)
	}
	if alerts, _ := f.s.Alerts(ctx, "a@wso2.com"); alerts[0].Status != "NOTIFIED" {
		t.Fatalf("alert = %+v", alerts[0])
	}

	g := newFixture(t, 0)
	if _, err := g.s.CreateAlert(ctx, "b@wso2.com", g.variantID); err != nil {
		t.Fatal(err)
	}
	if err := g.s.SetProductStatus(ctx, admin, g.productID, "REMOVED", ""); err != nil {
		t.Fatal(err)
	}
	if alerts, _ := g.s.Alerts(ctx, "b@wso2.com"); alerts[0].Status != "CLOSED" {
		t.Fatalf("alert after removal = %+v", alerts[0])
	}
	emails, err := g.s.ClaimDueEmails(ctx)
	if err != nil {
		t.Fatal(err)
	}
	removed := 0
	for _, e := range emails {
		if e.Template == "product_removed" {
			removed++
		}
	}
	if removed != 1 {
		t.Fatalf("product_removed emails = %d", removed)
	}
}

func TestDeleteDraftOnlyWhenNeverOrdered(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	if err := f.s.DeleteDraft(ctx, admin, f.productID); !errors.Is(err, repository.ErrStateConflict) {
		t.Fatalf("delete ACTIVE = %v", err)
	}
	d, err := f.s.CreateProduct(ctx, admin, repository.ProductInput{Name: "Draft", Slug: "draft", Price: 10, RestockPolicy: "LIMITED"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.DeleteDraft(ctx, admin, d.Product.ID); err != nil {
		t.Fatal(err)
	}
}

func TestSetOptionsKeepsSKUs(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	size := func(vals ...string) []repository.OptionInput {
		in := repository.OptionInput{Name: "Size"}
		for _, v := range vals {
			in.Values = append(in.Values, repository.OptionValueInput{Value: v})
		}
		return []repository.OptionInput{in}
	}
	d, err := f.s.SetOptions(ctx, admin, f.productID, size("S", "M"))
	if err != nil {
		t.Fatal(err)
	}
	skus := map[string]string{}
	for _, v := range d.Variants {
		if v.Active {
			skus[v.Options] = v.SKU
		}
	}
	if len(skus) != 2 {
		t.Fatalf("variants = %+v", d.Variants)
	}
	d, err = f.s.SetOptions(ctx, admin, f.productID, size("M", "L"))
	if err != nil {
		t.Fatal(err)
	}
	active := map[string]string{}
	for _, v := range d.Variants {
		if v.Active {
			active[v.Options] = v.SKU
		}
	}
	if active["M"] != skus["M"] || active["L"] == "" || active["S"] != "" {
		t.Fatalf("after change: %+v (before %+v)", active, skus)
	}
}

// A replacement shows only the options and values it names; the variants of
// dropped values stay readable, inactive, with their labels.
func TestSetOptionsShowsOnlyTheCurrentDefinition(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	opt := func(name string, vals ...string) repository.OptionInput {
		in := repository.OptionInput{Name: name}
		for _, v := range vals {
			in.Values = append(in.Values, repository.OptionValueInput{Value: v})
		}
		return in
	}
	definition := func(d *repository.ProductDetail) string {
		var parts []string
		for _, o := range d.Options {
			var vals []string
			for _, v := range o.Values {
				vals = append(vals, v.Value)
			}
			parts = append(parts, o.Name+"="+strings.Join(vals, ","))
		}
		return strings.Join(parts, " ")
	}
	labels := func(d *repository.ProductDetail) (active, inactive []string) {
		for _, v := range d.Variants {
			if v.Active {
				active = append(active, v.Options)
			} else {
				inactive = append(inactive, v.Options)
			}
		}
		sort.Strings(active)
		sort.Strings(inactive)
		return active, inactive
	}

	if _, err := f.s.SetOptions(ctx, admin, f.productID, []repository.OptionInput{opt("Size", "M", "L")}); err != nil {
		t.Fatal(err)
	}
	d, err := f.s.SetOptions(ctx, admin, f.productID, []repository.OptionInput{opt("Size", "M")})
	if err != nil {
		t.Fatal(err)
	}
	if got := definition(d); got != "Size=M" {
		t.Errorf("after dropping L, options = %q, want Size=M", got)
	}
	if active, inactive := labels(d); strings.Join(active, ";") != "M" || !slices.Contains(inactive, "L") {
		t.Errorf("variants active %v inactive %v, want M active and L kept inactive", active, inactive)
	}
	read, err := f.s.ProductByID(ctx, f.productID)
	if err != nil {
		t.Fatal(err)
	}
	if got := definition(read); got != "Size=M" {
		t.Errorf("read back, options = %q, want Size=M", got)
	}

	d, err = f.s.SetOptions(ctx, admin, f.productID, []repository.OptionInput{opt("Colour", "Black"), opt("Size", "M")})
	if err != nil {
		t.Fatal(err)
	}
	if got := definition(d); got != "Colour=Black Size=M" {
		t.Errorf("after adding Colour, options = %q", got)
	}
	d, err = f.s.SetOptions(ctx, admin, f.productID, []repository.OptionInput{opt("Size", "M", "L")})
	if err != nil {
		t.Fatal(err)
	}
	if got := definition(d); got != "Size=M,L" {
		t.Errorf("after dropping Colour and adding L back, options = %q, want Size=M,L", got)
	}
	if active, _ := labels(d); strings.Join(active, ";") != "L;M" {
		t.Errorf("active variants = %v, want L and M", active)
	}
}

// An audit row without detail (category_deleted, order_note_added) must read
// back as detail null, not fail the whole audit page.
func TestAuditEventWithoutDetailReads(t *testing.T) {
	s := repository.New(testdb.Open(t))
	ctx := context.Background()
	c, err := s.SaveCategory(ctx, admin, repository.Category{Slug: "drinkware", Name: "Drinkware"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCategory(ctx, admin, c.ID); err != nil {
		t.Fatal(err)
	}
	events, _, err := s.AuditEvents(ctx, 50, 0, true)
	if err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	for _, e := range events {
		if e.Action == "category_deleted" {
			if string(e.Detail) != "null" {
				t.Fatalf("detail = %s, want null", e.Detail)
			}
			return
		}
	}
	t.Fatal("category_deleted event missing")
}

// Two edits of different fields must not undo each other: the second patch
// waits for the first one's row lock and sees its change.
func TestUpdateProductPatchesTheLockedRow(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	holding, release := make(chan struct{}), newGate(t)
	var once sync.Once
	first := make(chan error, 1)
	go func() {
		_, err := f.s.UpdateProduct(ctx, admin, f.productID, func(in *repository.ProductInput) error {
			in.Price = 95
			once.Do(func() { close(holding) })
			<-release.c
			return nil
		})
		first <- err
	}()
	waitForCallback(t, holding, first)
	second := make(chan error, 1)
	var seenPrice int64
	go func() {
		_, err := f.s.UpdateProduct(ctx, admin, f.productID, func(in *repository.ProductInput) error {
			seenPrice = in.Price
			in.Name = "WSO2 Hoodie v2"
			return nil
		})
		second <- err
	}()
	time.Sleep(200 * time.Millisecond) // the second edit is now waiting for the row lock
	release.open()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	d, err := f.s.ProductByID(ctx, f.productID)
	if err != nil {
		t.Fatal(err)
	}
	if seenPrice != 95 || d.Product.Price != 95 || d.Product.Name != "WSO2 Hoodie v2" {
		t.Fatalf("second patch saw price %d; product = %q at %d, want both edits", seenPrice, d.Product.Name, d.Product.Price)
	}
}

// gate holds a patch callback until open is called. The test's cleanup opens
// it too, so a failed test never leaves the callback blocked.
type gate struct {
	c    chan struct{}
	once sync.Once
}

func newGate(t *testing.T) *gate {
	g := &gate{c: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *gate) open() { g.once.Do(func() { close(g.c) }) }

// waitForCallback waits until the first edit's patch callback holds the row.
// It fails the test when the edit ends before its callback runs (a lock or
// read error) or nothing happens within 10 seconds.
func waitForCallback(t *testing.T, holding <-chan struct{}, first <-chan error) {
	t.Helper()
	select {
	case <-holding:
	case err := <-first:
		t.Fatalf("the first edit ended before its patch ran: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first edit's patch never ran")
	}
}

// Two edits of different category fields must not undo each other.
func TestUpdateCategoryPatchesTheLockedRow(t *testing.T) {
	s := repository.New(testdb.Open(t))
	ctx := context.Background()
	c, err := s.SaveCategory(ctx, admin, repository.Category{Slug: "drinkware", Name: "Drinkware", Sort: 1})
	if err != nil {
		t.Fatal(err)
	}
	holding, release := make(chan struct{}), newGate(t)
	var once sync.Once
	first := make(chan error, 1)
	go func() {
		_, err := s.UpdateCategory(ctx, admin, c.ID, func(cat *repository.Category) error {
			cat.Name = "Cups and bottles"
			once.Do(func() { close(holding) })
			<-release.c
			return nil
		})
		first <- err
	}()
	waitForCallback(t, holding, first)
	second := make(chan error, 1)
	var seenName string
	go func() {
		_, err := s.UpdateCategory(ctx, admin, c.ID, func(cat *repository.Category) error {
			seenName = cat.Name
			cat.Sort = 7
			return nil
		})
		second <- err
	}()
	time.Sleep(200 * time.Millisecond) // the second edit is now waiting for the row lock
	release.open()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	got, err := s.Category(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if seenName != "Cups and bottles" || got.Name != "Cups and bottles" || got.Sort != 7 {
		t.Fatalf("second patch saw %q; category = %+v, want both edits", seenName, got)
	}
}

func TestUpdateCategoryErrors(t *testing.T) {
	s := repository.New(testdb.Open(t))
	ctx := context.Background()
	invalid := errors.New("invalid")
	a, err := s.SaveCategory(ctx, admin, repository.Category{Slug: "apparel", Name: "Apparel"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveCategory(ctx, admin, repository.Category{Slug: "tech", Name: "Tech"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateCategory(ctx, admin, a.ID, func(c *repository.Category) error { c.Name = "X"; return invalid }); !errors.Is(err, invalid) {
		t.Errorf("patch error = %v, want it returned", err)
	}
	if _, err := s.UpdateCategory(ctx, admin, a.ID, func(c *repository.Category) error { c.Slug = "tech"; return nil }); !errors.Is(err, repository.ErrConflict) {
		t.Errorf("duplicate slug = %v, want ErrConflict", err)
	}
	if _, err := s.UpdateCategory(ctx, admin, uuid.NewString(), func(*repository.Category) error { return nil }); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("missing category = %v, want ErrNotFound", err)
	}
	if got, _ := s.Category(ctx, a.ID); got.Name != "Apparel" || got.Slug != "apparel" {
		t.Errorf("a failed patch wrote %+v", got)
	}
}

func TestUpdateProductPatchErrorWritesNothing(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	invalid := errors.New("invalid")
	_, err := f.s.UpdateProduct(ctx, admin, f.productID, func(in *repository.ProductInput) error {
		in.Price = 1
		return invalid
	})
	if !errors.Is(err, invalid) {
		t.Fatalf("err = %v, want the patch error", err)
	}
	if d, _ := f.s.ProductByID(ctx, f.productID); d.Product.Price != 90 {
		t.Fatalf("price = %d after a failed patch", d.Product.Price)
	}
	if _, err := f.s.UpdateProduct(ctx, admin, uuid.NewString(), func(*repository.ProductInput) error { return nil }); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("unknown product: err = %v", err)
	}
}

// A variant always costs at least 1 coin: price + priceDelta >= 1, whether the
// variant or the product price changes.
func TestVariantPriceStaysPositive(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	delta := func(d int64) repository.VariantInput { return repository.VariantInput{PriceDelta: &d} }
	if err := f.s.UpdateVariant(ctx, admin, f.productID, f.variantID, delta(-90)); !errors.Is(err, repository.ErrPriceTooLow) {
		t.Fatalf("delta -90 on a 90-coin product: err = %v, want ErrPriceTooLow", err)
	}
	if err := f.s.UpdateVariant(ctx, admin, f.productID, f.variantID, delta(-89)); err != nil {
		t.Fatalf("delta -89: %v", err)
	}
	_, err := f.s.UpdateProduct(ctx, admin, f.productID, func(in *repository.ProductInput) error { in.Price = 89; return nil })
	if !errors.Is(err, repository.ErrPriceTooLow) {
		t.Fatalf("price 89 with delta -89: err = %v, want ErrPriceTooLow", err)
	}
	if d, _ := f.s.ProductByID(ctx, f.productID); d.Product.Price != 90 || d.Variants[0].PriceDelta != -89 {
		t.Fatalf("product = %d, delta = %d after the refused edits", d.Product.Price, d.Variants[0].PriceDelta)
	}
}

// A job holds its lock connection while it runs and does its work on the
// main pool, so a one-connection main pool must not stall it.
func TestJobLockWorksWithAOneConnectionPool(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	db.SetMaxOpenConns(1)
	s.UseLockPool(testdb.SecondPool(t, db))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ran, err := s.WithJobLock(ctx, "stats", func(ctx context.Context) error {
		if _, err := s.GetJobState(ctx, "stats"); err != nil {
			return err
		}
		return s.SaveJobState(ctx, "stats", repository.JobState{Status: "ok"})
	})
	if !ran || err != nil {
		t.Fatalf("ran = %v, err = %v", ran, err)
	}
}

// The photo cleanup keeps every path a product uses, a removed product's too.
func TestPhotoPathsInUse(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	front := "products/" + f.productID + "/front-3f9a2c1d.jpg"
	if _, err := f.s.UpdateProduct(ctx, admin, f.productID, func(in *repository.ProductInput) error {
		in.Images = []repository.ImageInput{{View: "front", Path: front}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetProductStatus(ctx, admin, f.productID, "REMOVED", "gone"); err != nil {
		t.Fatal(err)
	}
	inUse, err := f.s.PhotoPathsInUse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(inUse) != 1 || !inUse[front] {
		t.Fatalf("in use = %v, want only %s", inUse, front)
	}
}

// Photos are stored one per view and read back in gallery order, and an
// upload is audited without touching the product.
func TestPhotosStoredInViewOrder(t *testing.T) {
	f := newFixture(t, 0)
	ctx := context.Background()
	back := "products/" + f.productID + "/back-0a1b2c3d.png"
	front := "products/" + f.productID + "/front-3f9a2c1d.jpg"
	if _, err := f.s.UpdateProduct(ctx, admin, f.productID, func(in *repository.ProductInput) error {
		in.Images = []repository.ImageInput{{View: "back", Path: back, Alt: "Logo"}, {View: "front", Path: front}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d, err := f.s.ProductByID(ctx, f.productID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Images) != 2 || d.Images[0].View != "front" || d.Images[1].Path != back || d.Images[1].Alt != "Logo" {
		t.Fatalf("images = %+v", d.Images)
	}
	cards, _, err := f.s.SearchProducts(ctx, repository.ProductQuery{Status: "ACTIVE", Sort: "name", Limit: 10})
	if err != nil || len(cards) != 1 || cards[0].ImagePath != front {
		t.Fatalf("card = %+v, %v", cards, err)
	}

	if err := f.s.RecordPhotoUpload(ctx, admin, f.productID, repository.PhotoUploadDetail{View: "top", Path: "p", Bytes: 9, ContentType: "image/png"}); err != nil {
		t.Fatal(err)
	}
	events, _, err := f.s.AuditEvents(ctx, 50, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, e := range events {
		if e.Action == "product_image_uploaded" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("product_image_uploaded events = %d", found)
	}
}

// Every stored user_email compares byte for byte with a NO PAD binary collation (utf8mb4_0900_bin; plain utf8mb4_bin
// is PAD SPACE, so 'a@x.com' = 'a@x.com '), see migration 0003. The query covers every column named user_email, so a
// column a later migration adds is held to the same rule, and it refuses a PAD SPACE binary column anywhere.
func TestUserEmailColumnsUseANoPadBinaryCollation(t *testing.T) {
	db := testdb.Open(t)
	rows, err := db.Query(`SELECT table_name, column_name, collation_name FROM information_schema.columns
		WHERE table_schema = DATABASE() AND collation_name IS NOT NULL AND (column_name = 'user_email' OR collation_name = 'utf8mb4_bin')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var table, column, collation string
		if err := rows.Scan(&table, &column, &collation); err != nil {
			t.Fatal(err)
		}
		if column == "user_email" {
			seen++
		}
		if collation != "utf8mb4_0900_bin" {
			t.Errorf("%s.%s has collation %q, want utf8mb4_0900_bin", table, column, collation)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen < 3 {
		t.Fatalf("found %d user_email columns, want at least cart lines, orders and stock alerts", seen)
	}
}

// The collation name is not the behaviour: against real columns, a trailing space and a different case are each a
// different value. A temporary copy of each table that holds a user_email (its columns and keys, no foreign key) on
// one pinned connection takes the probe rows; under PAD SPACE or a case-insensitive collation the second insert of a
// pair would collide with the first on the unique key.
func TestUserEmailDistinguishesTrailingSpaceAndCase(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	conn, err := db.Conn(ctx) // temporary tables belong to one connection
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	tables := []struct {
		table  string
		insert string // takes the email, then a unique id; every unique key apart from the email is the same on each row
	}{
		{"swag_cart_lines", `INSERT INTO probe (id, user_email, variant_id, quantity) VALUES (?, ?, 'variant-1', 1)`},
		{"swag_stock_alerts", `INSERT INTO probe (id, user_email, variant_id) VALUES (?, ?, 'variant-1')`},
		{"swag_orders", `INSERT INTO probe (id, order_no, payment_reference, user_email, user_id, status, pickup_office_id,
			office_name, wallet_address, total_coins, idempotency_key)
			VALUES (?, ?, ?, ?, 'u-1', 'CONFIRMED', 'office-1', 'Colombo', '0xuser', 10, 'idem-1')`},
	}
	emails := []string{"a@x.com", "a@x.com ", "A@x.com"}
	for _, tc := range tables {
		t.Run(tc.table, func(t *testing.T) {
			if _, err := conn.ExecContext(ctx, `CREATE TEMPORARY TABLE probe LIKE `+tc.table); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = conn.ExecContext(ctx, `DROP TEMPORARY TABLE probe`) }()
			for i, email := range emails {
				id := string(rune('a' + i))
				var args []any
				if tc.table == "swag_orders" {
					args = []any{id, "SW-" + id, "ref-" + id, email}
				} else {
					args = []any{id, email}
				}
				if _, err := conn.ExecContext(ctx, tc.insert, args...); err != nil {
					t.Fatalf("insert %q: %v; an email that differs only by a trailing space or case collided with another", email, err)
				}
			}
			for _, email := range emails {
				var n int
				if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM probe WHERE user_email = ?`, email).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 1 {
					t.Errorf("user_email = %q matched %d rows, want 1", email, n)
				}
			}
		})
	}
}
