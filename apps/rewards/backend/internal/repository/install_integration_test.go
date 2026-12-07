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
	"errors"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/migrate"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
	"github.com/wso2/wso2-coin/apps/rewards/backend/migrations"
)

// The migration gives each database one install id, made once by MySQL's UUID(): the prefix of its evidence
// blobs. A second Apply and a replay of the file keep it, another database gets its own, and the table holds one row only.
func TestInstallID(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)
	id, err := s.InstallID(ctx)
	if err != nil || !evidence.ValidInstallID(id) {
		t.Fatalf("install id = %q, %v; want a lower-case UUID", id, err)
	}

	if _, err := migrate.Apply(ctx, db, migrations.FS); err != nil {
		t.Fatalf("a second Apply: %v", err)
	}
	raw, err := migrations.FS.ReadFile("0001_rewards_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(raw)); err != nil {
		t.Fatalf("replaying 0001: %v", err)
	}
	if again, err := s.InstallID(ctx); err != nil || again != id {
		t.Fatalf("after a second Apply and a replay the install id = %q, %v; want %q", again, err, id)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_install`); n != 1 {
		t.Fatalf("%d rows in rw_install, want 1", n)
	}
	if _, err := db.Exec(`INSERT INTO rw_install (id, install_id) VALUES (2, UUID())`); err == nil {
		t.Fatal("a second install row was accepted")
	}

	other, err := repository.New(testdb.Open(t)).InstallID(ctx)
	if err != nil || other == id {
		t.Fatalf("another database's install id = %q, %v; want its own", other, err)
	}

	if _, err := db.Exec(`DELETE FROM rw_install`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InstallID(ctx); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("no row: err = %v, want ErrNotFound", err)
	}
}
