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

package repository

import (
	"context"
	"time"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/store"
)

// paidStatuses are the orders that count as sales: paid, whether or not they have been collected yet. Orders still
// waiting for payment are left out, and so are failed ones. Most failed orders never moved coins, but one failed with
// payment_mismatch had a payment that did not match it, so its coins may have moved; it stays out of the reports until
// it is resolved by hand.
const paidStatuses = "'CONFIRMED','READY_FOR_PICKUP','COLLECTED'"

// The reports, as their admin action rows name them: action "report_<name>", entity type ReportEntityType, entity id
// "<name>".
const (
	ReportProductSales  = "product_sales"
	ReportUserPurchases = "user_purchases"
	ReportTopSpenders   = "top_spenders"
)

// ReportEntityType is the entity type of a report run's admin action row. AuditEvents shows those rows only to
// Fulfilment Ops (the queries ListAdminActionsWithoutReports and CountAdminActionsWithoutReports name it too).
const ReportEntityType = "report"

// ReportRun is what the admin action row of a report run records: the window and limit it asked for, and whose
// purchases. Fields a report doesn't take are left out.
type ReportRun struct {
	From  *time.Time `json:"from,omitempty"`
	To    *time.Time `json:"to,omitempty"`
	Limit int        `json:"limit,omitempty"`
	// Email is the person a user-purchases report is about, lower case.
	Email string `json:"email,omitempty"`
}

// RecordReportRun writes the admin action row for one run of report (a Report* name). The handler writes it before it
// reads the report and sends nothing when it fails, so no report goes out unrecorded.
func (s *Store) RecordReportRun(ctx context.Context, a Actor, report string, run ReportRun) error {
	return s.inTx(ctx, func(q *store.Queries) error {
		return audit(ctx, q, a, "report_"+report, ReportEntityType, report, run)
	})
}

// ProductSales is one product's sales in a time window.
type ProductSales struct {
	ProductID   string
	ProductName string
	// Slug tells apart products of the same name (a removed product and the one that replaced it).
	Slug string
	// Units is how many were sold, across every option.
	Units int64
	// Orders is how many orders had the product.
	Orders int64
	// Coins is what those units were paid for.
	Coins int64
}

// ProductSales lists every product sold in paid orders placed in [from, to), most units first.
func (s *Store) ProductSales(ctx context.Context, from, to time.Time) ([]ProductSales, error) {
	// #nosec G202 -- paidStatuses is a fixed fragment; every value is a parameter.
	rows, err := s.db.QueryContext(ctx, `SELECT p.id, p.name, p.slug, CAST(SUM(l.quantity) AS SIGNED) AS units,
    COUNT(DISTINCT l.order_id), CAST(SUM(l.quantity * l.unit_price_coins) AS SIGNED)
FROM swag_order_lines l JOIN swag_orders o ON o.id = l.order_id JOIN swag_products p ON p.id = l.product_id
WHERE o.status IN (`+paidStatuses+`) AND o.placed_at >= ? AND o.placed_at < ?
GROUP BY p.id, p.name, p.slug
ORDER BY units DESC, p.name, p.slug, p.id`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProductSales{}
	for rows.Next() {
		var r ProductSales
		if err := rows.Scan(&r.ProductID, &r.ProductName, &r.Slug, &r.Units, &r.Orders, &r.Coins); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PurchaseLine is one line of a person's paid order, as it was bought.
type PurchaseLine struct {
	OrderNo    string
	PlacedAt   time.Time
	Status     string
	OfficeName string
	// ProductName and Options are the names when it was bought.
	ProductName string
	Options     string
	SKU         string
	Quantity    int
	UnitPrice   int64
}

// UserPurchases lists the lines of email's paid orders, newest order first, at most limit lines and whole orders only:
// an order that doesn't fit in full is left out, so each order's lines add up to what it cost. truncated reports that
// lines were left out. email is matched as stored: lower case.
func (s *Store) UserPurchases(ctx context.Context, email string, limit int) (lines []PurchaseLine, truncated bool, err error) {
	lines, err = s.purchaseLines(ctx, email, limit+1) // one more line tells whether anything is left
	if err != nil || len(lines) <= limit {
		return lines, false, err
	}
	// lines[limit] is the first line left out. Its order's lines before it are left out with it.
	cut := limit
	for cut > 0 && lines[cut-1].OrderNo == lines[limit].OrderNo {
		cut--
	}
	return lines[:cut], true, nil
}

func (s *Store) purchaseLines(ctx context.Context, email string, limit int) ([]PurchaseLine, error) {
	// #nosec G202 -- paidStatuses is a fixed fragment; every value is a parameter.
	rows, err := s.db.QueryContext(ctx, `SELECT o.order_no, o.placed_at, o.status, o.office_name, l.name, l.options_label,
    l.sku, l.quantity, l.unit_price_coins
FROM swag_orders o JOIN swag_order_lines l ON l.order_id = o.id
WHERE o.user_email = ? AND o.status IN (`+paidStatuses+`)
ORDER BY o.placed_at DESC, o.id DESC, l.name, l.options_label, l.id
LIMIT ?`, email, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PurchaseLine{}
	for rows.Next() {
		var r PurchaseLine
		if err := rows.Scan(&r.OrderNo, &r.PlacedAt, &r.Status, &r.OfficeName, &r.ProductName, &r.Options, &r.SKU,
			&r.Quantity, &r.UnitPrice); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Spender is one person's spending in a time window.
type Spender struct {
	Email string
	// Name is the name on their orders: the latest one that isn't blank, if it changed, and "" when none has one.
	Name   string
	Orders int64
	Coins  int64
}

// TopSpenders lists the people who spent the most coins in paid orders placed in [from, to), at most limit people.
// Ties go to more orders, then by email.
func (s *Store) TopSpenders(ctx context.Context, from, to time.Time, limit int) ([]Spender, error) {
	// #nosec G202 -- paidStatuses is a fixed fragment; every value is a parameter.
	rows, err := s.db.QueryContext(ctx, `SELECT o.user_email,
    COALESCE(SUBSTRING_INDEX(GROUP_CONCAT(NULLIF(o.user_name, '') ORDER BY o.placed_at DESC SEPARATOR '\n'), '\n', 1), ''),
    COUNT(*) AS orders, CAST(SUM(o.total_coins) AS SIGNED) AS coins
FROM swag_orders o
WHERE o.status IN (`+paidStatuses+`) AND o.placed_at >= ? AND o.placed_at < ?
GROUP BY o.user_email
ORDER BY coins DESC, orders DESC, o.user_email
LIMIT ?`, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Spender{}
	for rows.Next() {
		var r Spender
		if err := rows.Scan(&r.Email, &r.Name, &r.Orders, &r.Coins); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
