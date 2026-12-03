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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// Limit is one limited activity and how many of its slots a user holds in a year: waiting and approved claims
// (design §5.3).
type Limit struct {
	ActivityID string
	MaxPerYear int
	Used       int
}

// Limits lists every active activity with a yearly limit, in shelf order, with email's count for year. An
// activity nothing was sent for has Used 0 (backend-spec §8.3).
func (s *Store) Limits(ctx context.Context, email string, year int) ([]Limit, error) {
	rows, err := s.q.ListLimits(ctx, store.ListLimitsParams{UserEmail: email, Year: int16(year)}) // #nosec G115 -- the handler allows 2000 to 2100
	if err != nil {
		return nil, err
	}
	out := make([]Limit, 0, len(rows))
	for _, r := range rows {
		out = append(out, Limit{ActivityID: r.ActivityID, MaxPerYear: int(r.MaxPerYear.Int16), Used: int(r.Used.Int16)})
	}
	return out, nil
}
