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

func nullHROfficeID(id *int) sql.NullInt32 {
	if id == nil {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: int32(*id), Valid: true} // #nosec G115 -- HR office ids are small
}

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
// else the active office picked from the caller's HR office (hrOfficeID, nil
// when HR has none or didn't answer), else "".
func (s *Store) DefaultOfficeID(ctx context.Context, email string, hrOfficeID *int) (string, error) {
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
	if hrOfficeID != nil {
		for _, o := range active {
			if o.HROfficeID != nil && *o.HROfficeID == *hrOfficeID {
				return o.ID, nil
			}
		}
	}
	return "", nil
}

// SelectHROffice makes an HR office a pickup office, with an admin action row.
// The first time it adds the office, collected at DefaultCollectionPoint. When
// the office was picked before, it opens it again and takes HR's current name,
// country and address, keeping the collection point Fulfilment Ops set.
func (s *Store) SelectHROffice(ctx context.Context, a Actor, h HROffice) (*Office, error) {
	hrID := h.ID
	var out Office
	err := s.inTx(ctx, func(q *store.Queries) error {
		row, err := q.LockOfficeByHROffice(ctx, nullHROfficeID(&hrID))
		if errors.Is(err, sql.ErrNoRows) {
			out = Office{ID: newID(), HROfficeID: &hrID, Name: h.Name, Address: h.Address, Country: h.Country,
				CollectionPoint: DefaultCollectionPoint, LeadTimeDays: DefaultLeadTimeDays, Active: true}
			return createOffice(ctx, q, a, out)
		}
		if err != nil {
			return err
		}
		out = officeFrom(row)
		out.Name, out.Address, out.Country, out.Active = h.Name, h.Address, h.Country, true
		return updateOffice(ctx, q, a, out)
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
		return updateOffice(ctx, q, a, out)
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
		return updateOffice(ctx, q, a, o)
	})
	if err != nil {
		return nil, err
	}
	return &o, nil
}

func createOffice(ctx context.Context, q *store.Queries, a Actor, o Office) error {
	err := q.CreateOffice(ctx, store.CreateOfficeParams{ID: o.ID, HrOfficeID: nullHROfficeID(o.HROfficeID), Name: o.Name,
		Address: o.Address, Country: o.Country, CollectionPoint: o.CollectionPoint, Hours: o.Hours,
		LeadTimeDays: int32(o.LeadTimeDays), Active: o.Active, Sort: int32(o.Sort)}) // #nosec G115
	if isDuplicate(err) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	return audit(ctx, q, a, "office_created", "pickup_office", o.ID, map[string]any{"name": o.Name, "hrOfficeId": o.HROfficeID})
}

func updateOffice(ctx context.Context, q *store.Queries, a Actor, o Office) error {
	n, err := q.UpdateOffice(ctx, store.UpdateOfficeParams{Name: o.Name, Address: o.Address, Country: o.Country,
		CollectionPoint: o.CollectionPoint, Hours: o.Hours, LeadTimeDays: int32(o.LeadTimeDays), // #nosec G115
		Active: o.Active, Sort: int32(o.Sort), ID: o.ID}) // #nosec G115
	if isDuplicate(err) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if n == 0 {
		if _, err := q.GetOffice(ctx, o.ID); err != nil {
			return notFound(err)
		}
	}
	return audit(ctx, q, a, "office_updated", "pickup_office", o.ID, map[string]any{"name": o.Name, "active": o.Active})
}
