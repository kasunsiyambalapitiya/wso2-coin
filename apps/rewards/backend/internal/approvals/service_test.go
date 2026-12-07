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

package approvals

import (
	"context"
	"errors"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// fakeStore answers ClaimForApproval with one claim, or err. It records the numbers asked.
type fakeStore struct {
	claim *repository.Claim
	err   error
	asked []string
}

func (f *fakeStore) ClaimForApproval(_ context.Context, claimNo string) (*repository.Claim, error) {
	f.asked = append(f.asked, claimNo)
	return f.claim, f.err
}

func waitingClaim(kind catalog.Approver, approverEmail string, house *int) *repository.Claim {
	return &repository.Claim{
		ClaimNo: "RW-0012", UserEmail: claimant, Status: claims.StatusWaiting,
		ApproverKind: kind, ApproverEmail: approverEmail, HouseID: house, Version: 1,
	}
}

// The approver detail of a claim: the caller's own is refused as such, a claim the caller may not view is not
// found (never forbidden, so nothing tells whether the number exists), and the rest is returned as stored.
func TestDetailRules(t *testing.T) {
	grouped := []int{3}
	decided := waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3))
	decided.Status, decided.DecidedByEmail = claims.StatusApproved, "h3@wso2.com"

	for _, tc := range []struct {
		name  string
		v     Viewer
		claim *repository.Claim
		err   error // the error Detail returns; nil when it returns the claim
	}{
		{"routed lead", Viewer{Email: "lead@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"people ops, any claim", Viewer{Email: "po@wso2.com", PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"house organizer", Viewer{Email: "h3@wso2.com", Houses: []int{3}, GroupedHouses: grouped}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), nil},
		{"decider who left the group", Viewer{Email: "h3@wso2.com", GroupedHouses: grouped}, decided, nil},
		{"own claim", Viewer{Email: claimant, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), ErrOwnClaim},
		{"own claim, people ops", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverPeopleOps, "", nil), ErrOwnClaim},
		{"own claim, named as its approver too", Viewer{Email: claimant}, waitingClaim(catalog.ApproverLead, claimant, nil), ErrOwnClaim},
		{"own claim, decided", Viewer{Email: claimant}, decided, ErrOwnClaim},
		{"stranger", Viewer{Email: "nobody@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
		{"another house's organizer", Viewer{Email: "h4@wso2.com", Houses: []int{4}, GroupedHouses: []int{3, 4}}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), repository.ErrNotFound},
		{"someone else decided it", Viewer{Email: "nobody@wso2.com"}, decided, repository.ErrNotFound},
		{"no address", Viewer{}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
	} {
		st := &fakeStore{claim: tc.claim}
		got, err := NewService(st).Detail(context.Background(), tc.v, "RW-0012")
		if tc.err == nil {
			if err != nil || got != tc.claim {
				t.Errorf("%s: Detail = %+v, %v; want the claim", tc.name, got, err)
			}
		} else if !errors.Is(err, tc.err) || got != nil {
			t.Errorf("%s: Detail = %+v, %v; want %v", tc.name, got, err, tc.err)
		}
		if len(st.asked) != 1 || st.asked[0] != "RW-0012" {
			t.Errorf("%s: the store was asked for %v", tc.name, st.asked)
		}
	}
}

// What the store says is passed on: an unknown number is ErrNotFound as it is, and any other failure comes
// back for the handler to log, with no claim.
func TestDetailStoreErrors(t *testing.T) {
	v := Viewer{Email: "po@wso2.com", PeopleOps: true}
	if c, err := NewService(&fakeStore{err: repository.ErrNotFound}).Detail(context.Background(), v, "RW-0999"); !errors.Is(err, repository.ErrNotFound) || c != nil {
		t.Errorf("unknown claim: %+v, %v; want ErrNotFound", c, err)
	}
	boom := errors.New("connection refused")
	if c, err := NewService(&fakeStore{err: boom}).Detail(context.Background(), v, "RW-0012"); !errors.Is(err, boom) || c != nil {
		t.Errorf("store failure: %+v, %v; want %v", c, err, boom)
	}
}
