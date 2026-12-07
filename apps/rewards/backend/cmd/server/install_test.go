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

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

type fakeInstall struct {
	id  string
	err error
}

func (f fakeInstall) InstallID(context.Context) (string, error) { return f.id, f.err }

// The server reads the install id once at startup and refuses to start without a usable one: every evidence
// blob path starts with it, and the cleanup job deletes only under it.
func TestLoadInstallID(t *testing.T) {
	const id = "6ccd780c-baba-1026-9564-5b8c656024db"
	got, err := loadInstallID(context.Background(), fakeInstall{id: id})
	if err != nil || got != id {
		t.Fatalf("loadInstallID = %q, %v; want %q", got, err, id)
	}
	for name, tc := range map[string]struct {
		src  fakeInstall
		want string
	}{
		"no row":          {fakeInstall{err: repository.ErrNotFound}, "rw_install has no row"},
		"database error":  {fakeInstall{err: errors.New("db down")}, "db down"},
		"not a UUID":      {fakeInstall{id: "not-an-id"}, "not a lower-case UUID"},
		"upper-case UUID": {fakeInstall{id: strings.ToUpper(id)}, "not a lower-case UUID"},
	} {
		got, err := loadInstallID(context.Background(), tc.src)
		if err == nil || got != "" || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: loadInstallID = %q, %v; want an error saying %q", name, got, err, tc.want)
		}
	}
}
