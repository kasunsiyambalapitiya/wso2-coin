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
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// auditSummary is "action kind id" for each entry, to compare a page by eye.
func auditSummary(entries []repository.AuditEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Action+" "+string(e.Kind)+" "+e.EntityID)
	}
	return out
}

// CatalogAudit lists the audit rows newest first, of the whole catalog, of one kind or of one item, a page at a
// time, with the size of the list before paging. An id with no kind is that id of any kind (a category and a
// sub-category can share a slug).
func TestCatalogAudit(t *testing.T) {
	ctx := context.Background()
	_, s := openAdmin(t)
	clock := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { clock = clock.Add(time.Minute); return clock })
	bob := repository.Actor{Email: "Bob@EXAMPLE.com ", Name: ""} // a token with no name; the address is lower-cased

	// A category and a sub-category that share the slug "safety", then a few writes to one activity.
	cat, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Safety", Caption: "Be safe"})
	if err != nil || cat.ID != "safety" {
		t.Fatalf("create category: %+v, %v", cat, err)
	}
	act, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, catalog.ActivityFields{Name: "Fire Marshal (for the year)", Coins: 7, Approver: catalog.ApproverPeopleOps})
	if err != nil || act.Version != 1 {
		t.Fatalf("update activity: %+v, %v", act, err)
	}
	if _, err := s.RetireCatalogItem(ctx, bob, catalog.KindActivity, "fire-marshal", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MoveCatalogItem(ctx, ada, catalog.KindCategory, "safety", true); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, "safety", 2); err != nil {
		t.Fatal(err)
	}

	all, total, err := s.CatalogAudit(ctx, "", "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantAll := []string{
		"deleted CATEGORY safety", "moved_up CATEGORY safety", "retired ACTIVITY fire-marshal",
		"updated ACTIVITY fire-marshal", "created CATEGORY safety",
	}
	if total != 5 || !reflect.DeepEqual(auditSummary(all), wantAll) {
		t.Errorf("all: total %d, %q; want 5, %q", total, auditSummary(all), wantAll)
	}

	// The shape of an entry: who, when (the store's clock, UTC), and the fields before and after.
	created, deleted := all[4], all[0]
	if created.ID == 0 || created.ActorEmail != "ada@example.com" || created.ActorName != "Ada Admin" ||
		!created.At.Equal(time.Date(2027, 1, 5, 9, 1, 0, 0, time.UTC)) || created.At.Location() != time.UTC {
		t.Errorf("created entry %+v", created)
	}
	if created.Before != nil || fieldOf(t, created.After, "name") != "Safety" {
		t.Errorf("created before %q after %q: want none before, the fields after", created.Before, created.After)
	}
	if deleted.After != nil || fieldOf(t, deleted.Before, "caption") != "Be safe" {
		t.Errorf("deleted before %q after %q: want the fields before, none after", deleted.Before, deleted.After)
	}
	updated := all[3]
	if before, after := fieldOf(t, updated.Before, "coins"), fieldOf(t, updated.After, "coins"); before != float64(5) || after != float64(7) {
		t.Errorf("coins before %v after %v, want 5 and 7", before, after)
	}
	if retired := all[2]; retired.ActorEmail != "bob@example.com" || retired.ActorName != "" {
		t.Errorf("a nameless actor: %+v, want the address lower-cased and no name", retired)
	}

	for name, tc := range map[string]struct {
		kind  catalog.Kind
		id    string
		limit int
		off   int
		total int
		want  []string
	}{
		"one kind":                {catalog.KindCategory, "", 50, 0, 3, []string{"deleted CATEGORY safety", "moved_up CATEGORY safety", "created CATEGORY safety"}},
		"one item":                {catalog.KindActivity, "fire-marshal", 50, 0, 2, []string{"retired ACTIVITY fire-marshal", "updated ACTIVITY fire-marshal"}},
		"an item of another kind": {catalog.KindSubcategory, "safety", 50, 0, 0, []string{}},
		"an id of any kind":       {"", "fire-marshal", 50, 0, 2, []string{"retired ACTIVITY fire-marshal", "updated ACTIVITY fire-marshal"}},
		"a page":                  {"", "", 2, 1, 5, []string{"moved_up CATEGORY safety", "retired ACTIVITY fire-marshal"}},
		"past the end":            {"", "", 2, 5, 5, []string{}},
	} {
		got, total, err := s.CatalogAudit(ctx, tc.kind, tc.id, tc.limit, tc.off)
		if err != nil || total != tc.total || !reflect.DeepEqual(auditSummary(got), tc.want) {
			t.Errorf("%s: %q total %d, %v; want %q total %d", name, auditSummary(got), total, err, tc.want, tc.total)
		}
	}
	if _, _, err := s.CatalogAudit(ctx, "WIDGET", "", 50, 0); err == nil {
		t.Error("an unknown kind was accepted")
	}
}

// fieldOf is one top-level field of an audit row's JSON.
func fieldOf(t *testing.T, raw json.RawMessage, field string) any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("audit JSON %q: %v", raw, err)
	}
	return doc[field]
}

// A catalog with no change yet answers an empty page, not nil, and a total of 0.
func TestCatalogAuditEmpty(t *testing.T) {
	_, s := openAdmin(t)
	got, total, err := s.CatalogAudit(context.Background(), "", "", 50, 0)
	if err != nil || total != 0 || got == nil || len(got) != 0 {
		t.Errorf("an unchanged catalog: %#v total %d, %v; want an empty page", got, total, err)
	}
}
