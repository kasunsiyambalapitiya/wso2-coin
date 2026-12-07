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
	"database/sql"
	"math"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// IsNamedApprover reports whether any claim names email as its approver: its lead, or the organizer the
// employee picked. The column compares exactly, so email is the trimmed, lower-case address the token carries.
// An empty email names nobody.
func (s *Store) IsNamedApprover(ctx context.Context, email string) (bool, error) {
	return s.q.IsNamedApprover(ctx, nullStr(email))
}

// noHouse is the id put in a query's list of grouped Houses so the list is never empty: NOT IN an empty list is
// NOT IN (NULL), which is never true, and People Operations would lose the Houses that have no group. No House
// has this id (a House id is 1 or more).
const noHouse = -1

// QueueFilter is who asks for a queue and what they narrow it to. Email, PeopleOps, Houses and GroupedHouses are
// the caller as the token says it (approvals.Viewer): the address, whether they hold People Operations, the
// Houses whose group they are in, and every House that has a group. ActivityID and CategoryID are "" for no
// filter. Limit and Offset are the page; the caller has checked them.
type QueueFilter struct {
	Email                  string
	PeopleOps              bool
	Houses, GroupedHouses  []int
	ActivityID, CategoryID string
	Limit, Offset          int
}

// RoutedQueue returns the waiting claims routed to the caller, oldest first, and how many there are before
// paging. It is approvals.RoutedTo in SQL (queries/approvals.sql): never the caller's own claim, a claim named
// for them by address (lead, organizer), a House claim of a House they organize and, for People Operations,
// People Operations' own claims and the House claims of a House with no group. A claim is listed once.
// An item has no links, files or history: ClaimForApproval has those.
func (s *Store) RoutedQueue(ctx context.Context, f QueueFilter) ([]Claim, int, error) {
	count := store.CountRoutedQueueParams{
		Caller: f.Email, ActivityID: nullStr(f.ActivityID), CategoryID: nullStr(f.CategoryID),
		ApproverEmail: nullStr(f.Email), MyHouses: houseIDs(f.Houses), PeopleOps: f.PeopleOps,
		GroupedHouses: append(houseIDs(f.GroupedHouses), sql.NullInt32{Int32: noHouse, Valid: true}),
	}
	total, err := s.q.CountRoutedQueue(ctx, count)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q.RoutedQueue(ctx, store.RoutedQueueParams{
		Caller: count.Caller, ActivityID: count.ActivityID, CategoryID: count.CategoryID, ApproverEmail: count.ApproverEmail,
		MyHouses: count.MyHouses, PeopleOps: count.PeopleOps, GroupedHouses: count.GroupedHouses,
		Limit: capInt32(f.Limit), Offset: capInt32(f.Offset),
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]Claim, 0, len(rows))
	for _, r := range rows {
		items = append(items, *claimFromRow(r.Claim, r.UserName))
	}
	return items, int(total), nil
}

// WaitingQueue returns every waiting claim but the caller's own, whoever it is routed to, oldest first, and how
// many there are before paging. Only Email, ActivityID, CategoryID, Limit and Offset of f are read; who may ask
// is the route's permission, not this method's.
func (s *Store) WaitingQueue(ctx context.Context, f QueueFilter) ([]Claim, int, error) {
	count := store.CountWaitingQueueParams{Caller: f.Email, ActivityID: nullStr(f.ActivityID), CategoryID: nullStr(f.CategoryID)}
	total, err := s.q.CountWaitingQueue(ctx, count)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q.WaitingQueue(ctx, store.WaitingQueueParams{
		Caller: count.Caller, ActivityID: count.ActivityID, CategoryID: count.CategoryID,
		Limit: capInt32(f.Limit), Offset: capInt32(f.Offset),
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]Claim, 0, len(rows))
	for _, r := range rows {
		items = append(items, *claimFromRow(r.Claim, r.UserName))
	}
	return items, int(total), nil
}

// DecidedBy returns the claims email decided, approved or rejected, the newest decision first, and how many
// there are before paging. email is the trimmed, lower-case address the token carries; an empty one decided
// nothing.
func (s *Store) DecidedBy(ctx context.Context, email string, limit, offset int) ([]Claim, int, error) {
	by := nullStr(email)
	total, err := s.q.CountDecidedBy(ctx, by)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q.DecidedByList(ctx, store.DecidedByListParams{DecidedByEmail: by, Limit: capInt32(limit), Offset: capInt32(offset)})
	if err != nil {
		return nil, 0, err
	}
	items := make([]Claim, 0, len(rows))
	for _, r := range rows {
		items = append(items, *claimFromRow(r.Claim, r.UserName))
	}
	return items, int(total), nil
}

// ClaimForApproval returns anyone's claim by its number, with its links, files and history, or ErrNotFound for
// an unknown number. Whether the caller may see it is the approvals service's to decide.
func (s *Store) ClaimForApproval(ctx context.Context, claimNo string) (*Claim, error) {
	row, err := s.q.GetClaimForApproval(ctx, nullStr(claimNo))
	if err != nil {
		return nil, notFound(err)
	}
	return withParts(ctx, s.q, claimFromRow(row.Claim, row.UserName))
}

// houseIDs is ids as a query's list of Houses. An id that is not an INT cannot be a claim's House, so it is
// left out.
func houseIDs(ids []int) []sql.NullInt32 {
	out := make([]sql.NullInt32, 0, len(ids)+1) // room for noHouse
	for _, id := range ids {
		if id >= math.MinInt32 && id <= math.MaxInt32 {
			out = append(out, sql.NullInt32{Int32: int32(id), Valid: true}) // #nosec G115 -- range checked above
		}
	}
	return out
}
