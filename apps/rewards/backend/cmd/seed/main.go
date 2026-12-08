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

// Command seed loads the activity catalog of design §4 (make seed). It is idempotent: it upserts every
// category, sub-category and activity by slug, so a second run changes nothing and a changed name or coin
// value is picked up. It never deletes: a slug that is no longer listed is set inactive, so claims sent
// earlier still point at it. Run it after make migrate, with the same database settings. With a local Azurite
// (EVIDENCE_ACCOUNT_URL and EVIDENCE_ACCOUNT_KEY) it also creates the evidence container.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	_ "github.com/go-sql-driver/mysql" // registers the "mysql" driver

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalogseed"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/dbconn"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/httpsec"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

func dsn() (string, error) {
	mc, err := dbconn.ToolConfig(os.Getenv)
	if err != nil {
		return "", err
	}
	mc.ParseTime, mc.Loc = true, time.UTC
	// created_at and updated_at come from column defaults, so the session zone is UTC like the server's.
	if mc.Params == nil {
		mc.Params = map[string]string{}
	}
	mc.Params["time_zone"] = "'+00:00'"
	return mc.FormatDSN(), nil
}

func run() error {
	d, err := dsn()
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", d)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := seed(ctx, repository.New(db)); err != nil {
		return err
	}
	return evidenceContainer(ctx, os.Getenv)
}

// seed writes the catalog and prints what it holds.
func seed(ctx context.Context, s *repository.Store) error {
	if err := s.SyncCatalog(ctx, catalogseed.Catalog); err != nil {
		return err
	}
	fmt.Printf("catalog: %d categories, %d sub-categories, %d activities\n", len(catalogseed.Catalog.Categories), len(catalogseed.Catalog.Subcategories), len(catalogseed.Catalog.Activities))
	return nil
}

// evidenceContainer creates the evidence container in the local emulator. It runs only with
// EVIDENCE_ACCOUNT_KEY, which the server accepts only on loopback; in Azure, ops create the container.
func evidenceContainer(ctx context.Context, getenv func(string) string) error {
	accountURL, key := getenv("EVIDENCE_ACCOUNT_URL"), getenv("EVIDENCE_ACCOUNT_KEY")
	if accountURL == "" || key == "" {
		return nil
	}
	if !httpsec.IsLoopbackURL(accountURL) {
		return errors.New("EVIDENCE_ACCOUNT_KEY is only for the local emulator on a loopback EVIDENCE_ACCOUNT_URL")
	}
	name := getenv("EVIDENCE_CONTAINER")
	if name == "" {
		name = "rewards-evidence"
	}
	c, err := evidence.New(evidence.Config{AccountURL: accountURL, Container: name, AccountKey: key})
	if err != nil {
		return err
	}
	if err := c.EnsureContainer(ctx); err != nil {
		return err
	}
	fmt.Println("evidence container", name)
	return nil
}
