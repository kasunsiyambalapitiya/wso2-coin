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

// Command sqlscripts writes the SQL files for DevOps into resources/ (make sql): the creation script for a new
// database and one update script per migration after the first, generated from migrations/ and the starting
// catalog (internal/catalogseed). Run it, and commit the files, in the same change as a new migration or a
// catalog edit; a unit test fails while they differ. The output has no timestamps, so a second run changes nothing.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalogseed"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/sqlscripts"
	"github.com/wso2/wso2-coin/apps/rewards/backend/migrations"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "sqlscripts:", err)
		os.Exit(1)
	}
}

func run() error {
	out := flag.String("out", "resources", "directory to write the scripts to")
	flag.Parse()
	files, err := sqlscripts.Generate(migrations.FS, catalogseed.Catalog())
	if err != nil {
		return err
	}
	if err := sqlscripts.Write(*out, files); err != nil {
		return err
	}
	for _, f := range files {
		fmt.Println("wrote", *out+"/"+f.Name)
	}
	return nil
}
