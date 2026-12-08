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
	"log/slog"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// Store is what the service reads and writes (repository.Store).
type Store interface {
	// ClaimForApproval returns anyone's claim by its number, with its links, files and history, or
	// repository.ErrNotFound.
	ClaimForApproval(ctx context.Context, claimNo string) (*repository.Claim, error)
	// RejectClaim rejects the waiting claim claimID, which the decider saw at version, with a reason that is
	// already checked, and returns it as it is afterwards. It refuses with repository.ErrAlreadyDecided,
	// repository.ErrClaimWithdrawn, repository.ErrStateConflict or repository.ErrNotFound.
	RejectClaim(ctx context.Context, claimID string, version int, d repository.Decider, reason string) (*repository.Claim, error)
	// ApproveClaim approves the waiting claim claimID, which the decider saw at version, and writes its payment, PENDING,
	// due at once and under reference, in one transaction. It returns the claim as it is afterwards, with its payment
	// (Payment), and refuses as RejectClaim does.
	ApproveClaim(ctx context.Context, claimID string, version int, d repository.Decider, reference string) (*repository.Claim, error)
}

// Service is the approver side: it applies the rules of this package to a stored claim and a viewer. It pays nothing:
// an approval writes the payment, and the retry job pays it (payout.Service.RunDue).
type Service struct {
	store Store
}

// NewService builds the service over store.
func NewService(store Store) *Service { return &Service{store: store} }

// Detail returns the claim claimNo for the viewer's approver detail. The viewer's own claim is ErrOwnClaim,
// whatever roles they hold (M8); a claim they may not view is repository.ErrNotFound, as an unknown number is,
// so nothing tells them whether a claim exists (never a 403). Any other store error is returned as it is.
func (s *Service) Detail(ctx context.Context, v Viewer, claimNo string) (*repository.Claim, error) {
	return s.reach(ctx, v, claimNo, MayView)
}

// decidable returns the claim claimNo for a viewer who is about to decide it: the viewer's own claim is
// ErrOwnClaim, whatever roles they hold (M8), and a claim they may not decide is repository.ErrNotFound, as an
// unknown number is. Someone who may only view it (the approver who decided it and has since left the group)
// gets the 404 too: nothing tells them whether the claim exists. Whether the claim is still waiting is the
// store's to say when it decides. Any other store error is returned as it is.
func (s *Service) decidable(ctx context.Context, v Viewer, claimNo string) (*repository.Claim, error) {
	return s.reach(ctx, v, claimNo, MayDecide)
}

// reach reads the claim claimNo and lets the viewer have it when may says so: their own claim is always
// ErrOwnClaim, and one they may not have is repository.ErrNotFound.
func (s *Service) reach(ctx context.Context, v Viewer, claimNo string, may func(Viewer, Route) bool) (*repository.Claim, error) {
	c, err := s.store.ClaimForApproval(ctx, claimNo)
	if err != nil {
		return nil, err
	}
	r := RouteOf(c)
	if IsOwn(v, r) {
		return nil, ErrOwnClaim
	}
	if !may(v, r) {
		return nil, repository.ErrNotFound
	}
	return c, nil
}

// Reject rejects the waiting claim claimNo for the viewer, who saw it at version, with rawReason, which is
// checked and trimmed first (an *Error with CodeReasonRequired or CodeReasonTooLong, before the claim is read).
// Then the claim must be one the viewer may decide (decidable: ErrOwnClaim, repository.ErrNotFound), and the
// store rejects it (RejectClaim), so the version, a decision somebody else made and a withdrawal are the
// store's refusals, passed on as they are. It returns the claim as it is afterwards.
func (s *Service) Reject(ctx context.Context, v Viewer, d repository.Decider, claimNo string, version int, rawReason string) (*repository.Claim, error) {
	reason, err := CheckReason(rawReason)
	if err != nil {
		return nil, err
	}
	c, err := s.decidable(ctx, v, claimNo)
	if err != nil {
		return nil, err
	}
	return s.store.RejectClaim(ctx, c.ID, version, d, reason)
}

// Approve approves the waiting claim claimNo for the viewer, who saw it at version. The claim must be one the viewer may
// decide (decidable: ErrOwnClaim, repository.ErrNotFound), and the store approves it and writes its payment
// (ApproveClaim, under payout.Reference), so the version, a decision somebody else made and a withdrawal are the
// store's refusals, passed on as they are, with nothing written.
//
// Nothing is paid in the request: the payment is written PENDING, due at once, and the retry job pays it within the
// minute (M4: the approval stands whatever the payout does, and a slow transaction-service no longer holds the
// approver's request). The claim is returned as the store left it, with that PENDING payment. One line records the
// approval, by claim number and activity.
func (s *Service) Approve(ctx context.Context, v Viewer, d repository.Decider, claimNo string, version int) (*repository.Claim, error) {
	c, err := s.decidable(ctx, v, claimNo)
	if err != nil {
		return nil, err
	}
	approved, err := s.store.ApproveClaim(ctx, c.ID, version, d, payout.Reference(c.ID))
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "claim_approved", "claimNo", approved.ClaimNo, "activityId", approved.ActivityID)
	return approved, nil
}
