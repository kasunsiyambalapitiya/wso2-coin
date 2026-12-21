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
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func readDoc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// envNames is every variable config.go reads, by its helper call: e.str("X"), e.must("X"), e.duration("X", …).
func envNames(t *testing.T) []string {
	t.Helper()
	re := regexp.MustCompile(`\be\.(?:str|or|must|duration|count|countBetween|boolOn|date|port)\("([A-Z][A-Z0-9_]+)"`)
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(readDoc(t, "config.go"), -1) {
		seen[m[1]] = true
	}
	if len(seen) < 30 {
		t.Fatalf("found only %d variables in config.go; the pattern is out of date", len(seen))
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Every variable the service reads is in the README's configuration reference, spelled in full so a search
// for it finds the row, and in .env.example with a line of its own (a commented one is enough), so a new
// setting cannot ship undocumented (backend-spec §4).
func TestEveryConfigVariableIsDocumented(t *testing.T) {
	readme, example := readDoc(t, "../../README.md"), readDoc(t, "../../.env.example")
	_, reference, found := strings.Cut(readme, "## Configuration reference")
	if !found {
		t.Fatal("README.md has no \"Configuration reference\" section")
	}
	reference, _, _ = strings.Cut(reference, "\n## ")
	for _, name := range envNames(t) {
		if !strings.Contains(reference, "`"+name+"`") {
			t.Errorf("README.md configuration reference does not list `%s`", name)
		}
		if !regexp.MustCompile(`(?m)^#?\s*` + name + `=`).MatchString(example) {
			t.Errorf(".env.example has no line for %s, active or commented out", name)
		}
	}
}

// The README's API surface lists every route, health checks included, as `METHOD /path` in the openapi.yaml
// spelling.
func TestReadmeListsEveryRoute(t *testing.T) {
	_, surface, found := strings.Cut(readDoc(t, "../../README.md"), "## API surface")
	if !found {
		t.Fatal("README.md has no \"API surface\" section")
	}
	surface, _, _ = strings.Cut(surface, "\n## ")
	routes := []string{"GET /health", "GET /health/dependencies"}
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		routes = append(routes, r.Method+" "+gin2openapi(r.Path))
	}
	for _, route := range routes {
		if !strings.Contains(surface, "| `"+route+"` |") {
			t.Errorf("README.md API surface has no table row for `%s`", route)
		}
	}
}
