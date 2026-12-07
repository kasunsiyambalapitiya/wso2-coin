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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// Store is what the service reads (repository.Store).
type Store interface {
	// ClaimForApproval returns anyone's claim by its number, with its links, files and history, or
	// repository.ErrNotFound.
	ClaimForApproval(ctx context.Context, claimNo string) (*repository.Claim, error)
}

// Service is the approver side: it applies the rules of this package to a stored claim and a viewer.
type Service struct {
	store Store
}

// NewService builds the service over store.
func NewService(store Store) *Service { return &Service{store: store} }

// Detail returns the claim claimNo for the viewer's approver detail. The viewer's own claim is ErrOwnClaim,
// whatever roles they hold (M8); a claim they may not view is repository.ErrNotFound, as an unknown number is,
// so nothing tells them whether a claim exists (never a 403). Any other store error is returned as it is.
func (s *Service) Detail(ctx context.Context, v Viewer, claimNo string) (*repository.Claim, error) {
	c, err := s.store.ClaimForApproval(ctx, claimNo)
	if err != nil {
		return nil, err
	}
	r := RouteOf(c)
	if IsOwn(v, r) {
		return nil, ErrOwnClaim
	}
	if !MayView(v, r) {
		return nil, repository.ErrNotFound
	}
	return c, nil
}
