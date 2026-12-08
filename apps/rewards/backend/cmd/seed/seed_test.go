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
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// TestSeedIsIdempotent loads the real seed twice into a migrated database: the second run changes nothing.
func TestSeedIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := repository.New(testdb.Open(t))
	for run := 1; run <= 2; run++ {
		if err := seed(ctx, s); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		tree, err := s.Catalog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, c := range tree {
			for _, sc := range c.Subcategories {
				n += len(sc.Activities)
			}
		}
		if len(tree) != 6 || n != 16 {
			t.Fatalf("run %d: catalog has %d categories and %d activities, want 6 and 16", run, len(tree), n)
		}
	}
}

// The seed writes created_at and updated_at through column defaults, so its session must be UTC like the
// server's, whatever the MySQL server's own zone is.
func TestSeedSessionIsUTC(t *testing.T) {
	t.Setenv("DATABASE_URL", "u:p@tcp(127.0.0.1:3306)/db")
	d, err := dsn()
	if err != nil {
		t.Fatal(err)
	}
	mc, err := mysql.ParseDSN(d)
	if err != nil {
		t.Fatal(err)
	}
	if mc.Loc != time.UTC || !mc.ParseTime {
		t.Errorf("loc = %v, parseTime = %v, want UTC and true", mc.Loc, mc.ParseTime)
	}
	if got := mc.Params["time_zone"]; got != "'+00:00'" {
		t.Errorf("time_zone = %q, want '+00:00'", got)
	}
}
