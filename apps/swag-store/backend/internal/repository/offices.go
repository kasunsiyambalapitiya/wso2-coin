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
	"errors"
	"fmt"
	"math"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/store"
)

func officeFrom(o store.PickupOffice) Office {
	var hrID *int
	if o.HrOfficeID.Valid {
		v := int(o.HrOfficeID.Int32)
		hrID = &v
	}
	return Office{ID: o.ID, HROfficeID: hrID, Name: o.Name, Address: o.Address, Country: o.Country,
		CollectionPoint: o.CollectionPoint, Hours: o.Hours, LeadTimeDays: int(o.LeadTimeDays), Active: o.Active,
		Sort: int(o.Sort)}
}

// errHROfficeIDRange is an HR office id that hr_office_id (INT) can't hold. The handler refuses one with a 400
// before it gets here; this keeps one from ever wrapping onto another office's id.
var errHROfficeIDRange = fmt.Errorf("HR office id must be between 1 and %d", math.MaxInt32)

func nullHROfficeID(id *int) (sql.NullInt32, error) {
	if id == nil {
		return sql.NullInt32{}, nil
	}
	v := *id
	if v < 1 || v > math.MaxInt32 {
		return sql.NullInt32{}, errHROfficeIDRange
	}
	return sql.NullInt32{Int32: int32(v), Valid: true}, nil
}

// errHROfficeTaken is a write that hit pickup_offices_hr_office_uq: another pick of the same HR office added or
// linked its row first. SelectHROffice runs again on it; to every other caller it is an ErrConflict.
var errHROfficeTaken = fmt.Errorf("%w: the HR office was picked in the meantime", ErrConflict)

// Office returns one office, or (nil, nil) when there is none.
func (s *Store) Office(ctx context.Context, id string) (*Office, error) {
	o, err := s.q.GetOffice(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v := officeFrom(o)
	return &v, nil
}

// Offices lists offices; activeOnly is what shoppers see.
func (s *Store) Offices(ctx context.Context, activeOnly bool) ([]Office, error) {
	var rows []store.PickupOffice
	var err error
	if activeOnly {
		rows, err = s.q.ListActiveOffices(ctx)
	} else {
		rows, err = s.q.ListOffices(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]Office, 0, len(rows))
	for _, r := range rows {
		out = append(out, officeFrom(r))
	}
	return out, nil
}

// DefaultOfficeID is the office of the caller's last order if still active,
// else the active office picked from the caller's HR office, else "".
// hrOfficeID returns the caller's HR office id (nil when HR has none or
// didn't answer). It is called only when the last order doesn't settle the
// default, so a returning buyer costs no HR call.
func (s *Store) DefaultOfficeID(ctx context.Context, email string, hrOfficeID func() *int) (string, error) {
	active, err := s.Offices(ctx, true)
	if err != nil {
		return "", err
	}
	last, err := s.q.LastOrderOffice(ctx, email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	for _, o := range active {
		if o.ID == last {
			return o.ID, nil
		}
	}
	if id := hrOfficeID(); id != nil {
		for _, o := range active {
			if o.HROfficeID != nil && *o.HROfficeID == *id {
				return o.ID, nil
			}
		}
	}
	return "", nil
}

// SelectHROffice makes an HR office a pickup office, with an admin action row,
// and returns it open. A pick is idempotent:
//   - An office picked from h before, open or closed, is opened and takes HR's
//     current name, address and country.
//   - Otherwise an office added by hand before offices came from HR (no HR id)
//     whose name is h's, compared case- and accent-insensitively, is linked
//     to h and refreshed the same way. When several match, the oldest
//     (created_at, then id) is linked.
//   - Otherwise a new office is added, collected at DefaultCollectionPoint.
//
// The first two keep the office's id, which its orders point at, and the
// collection point, hours, lead time and sort Fulfilment Ops set. Two picks of
// the same new office at once (a double click, two admins) both find nothing
// under READ COMMITTED, and the second write hits the unique HR id. That pick
// runs again, finds the first one's row and returns it, so it isn't an error.
func (s *Store) SelectHROffice(ctx context.Context, a Actor, h HROffice) (*Office, error) {
	out, err := s.selectHROffice(ctx, a, h)
	if errors.Is(err, errHROfficeTaken) {
		out, err = s.selectHROffice(ctx, a, h)
	}
	return out, err
}

func (s *Store) selectHROffice(ctx context.Context, a Actor, h HROffice) (*Office, error) {
	hrID := h.ID
	key, err := nullHROfficeID(&hrID)
	if err != nil {
		return nil, err
	}
	var out Office
	err = s.inTx(ctx, func(q *store.Queries) error {
		action := "office_updated"
		row, err := q.LockOfficeByHROffice(ctx, key)
		if errors.Is(err, sql.ErrNoRows) {
			action = "office_linked"
			row, err = q.LockUnlinkedOfficeByName(ctx, h.Name)
		}
		if errors.Is(err, sql.ErrNoRows) {
			out = Office{ID: newID(), HROfficeID: &hrID, Name: h.Name, Address: h.Address, Country: h.Country,
				CollectionPoint: DefaultCollectionPoint, LeadTimeDays: DefaultLeadTimeDays, Active: true}
			return createOffice(ctx, q, a, out)
		}
		if err != nil {
			return err
		}
		out = officeFrom(row)
		out.HROfficeID = &hrID
		out.Name, out.Address, out.Country, out.Active = h.Name, h.Address, h.Country, true
		return updateOffice(ctx, q, a, action, out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PatchOffice locks the office, applies patch to the stored row and saves it,
// so two concurrent edits of different fields both survive. An error from
// patch is returned as is and nothing is written.
func (s *Store) PatchOffice(ctx context.Context, a Actor, id string, patch func(*Office) error) (*Office, error) {
	var out Office
	err := s.inTx(ctx, func(q *store.Queries) error {
		row, err := q.LockOffice(ctx, id)
		if err != nil {
			return notFound(err)
		}
		out = officeFrom(row)
		if err := patch(&out); err != nil {
			return err
		}
		return updateOffice(ctx, q, a, "office_updated", out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SaveOffice creates (empty ID) or updates an office, with an admin action row.
// The seed uses it; admins add offices with SelectHROffice.
func (s *Store) SaveOffice(ctx context.Context, a Actor, o Office) (*Office, error) {
	creating := o.ID == ""
	if creating {
		o.ID = newID()
	}
	err := s.inTx(ctx, func(q *store.Queries) error {
		if creating {
			return createOffice(ctx, q, a, o)
		}
		return updateOffice(ctx, q, a, "office_updated", o)
	})
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// officeWriteErr is a failed office write as callers see it.
func officeWriteErr(err error) error {
	switch {
	case isDuplicateOn(err, "pickup_offices_hr_office_uq"):
		return errHROfficeTaken
	case isDuplicate(err):
		return ErrConflict
	}
	return err
}

func createOffice(ctx context.Context, q *store.Queries, a Actor, o Office) error {
	hrID, err := nullHROfficeID(o.HROfficeID)
	if err != nil {
		return err
	}
	err = q.CreateOffice(ctx, store.CreateOfficeParams{ID: o.ID, HrOfficeID: hrID, Name: o.Name,
		Address: o.Address, Country: o.Country, CollectionPoint: o.CollectionPoint, Hours: o.Hours,
		LeadTimeDays: int32(o.LeadTimeDays), Active: o.Active, Sort: int32(o.Sort)}) // #nosec G115
	if err != nil {
		return officeWriteErr(err)
	}
	return audit(ctx, q, a, "office_created", "pickup_office", o.ID, map[string]any{"name": o.Name, "hrOfficeId": o.HROfficeID})
}

// updateOffice saves o whole, its HR id included, under the audit action given: office_linked when a pick links
// an office added by hand, else office_updated.
func updateOffice(ctx context.Context, q *store.Queries, a Actor, action string, o Office) error {
	hrID, err := nullHROfficeID(o.HROfficeID)
	if err != nil {
		return err
	}
	n, err := q.UpdateOffice(ctx, store.UpdateOfficeParams{HrOfficeID: hrID, Name: o.Name, Address: o.Address,
		Country: o.Country, CollectionPoint: o.CollectionPoint, Hours: o.Hours, LeadTimeDays: int32(o.LeadTimeDays), // #nosec G115
		Active: o.Active, Sort: int32(o.Sort), ID: o.ID}) // #nosec G115
	if err != nil {
		return officeWriteErr(err)
	}
	if n == 0 {
		if _, err := q.GetOffice(ctx, o.ID); err != nil {
			return notFound(err)
		}
	}
	return audit(ctx, q, a, action, "pickup_office", o.ID,
		map[string]any{"name": o.Name, "active": o.Active, "hrOfficeId": o.HROfficeID})
}
