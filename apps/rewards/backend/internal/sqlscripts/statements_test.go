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

package sqlscripts

import (
	"reflect"
	"strings"
	"testing"
)

// Statements reads a script as the mysql client does with its defaults: comments are dropped, a semicolon inside
// a string, a quoted name or a comment ends nothing, and a semicolon outside them ends a statement.
func TestStatementsSplitLikeTheMySQLClient(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"two statements", "SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"nothing", "  \n", nil},
		{"empty statements", "SELECT 1;;\n;SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"line comments", "-- a;b\nSELECT 1; # c;d\nSELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"block comment", "SELECT /* x;y */ 1; /* z */ SELECT 2;", []string{"SELECT   1", "SELECT 2"}},
		{"a comment after the terminator", "SELECT 1; -- note\n", []string{"SELECT 1"}},
		{"a comment marker with no text", "SELECT 1; --\nSELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"two dashes with no space are arithmetic", "SELECT 1--1;", []string{"SELECT 1--1"}},
		{"semicolon in a string", "INSERT INTO t VALUES ('a;b', \"c;d\");", []string{"INSERT INTO t VALUES ('a;b', \"c;d\")"}},
		{"doubled quote", "SELECT 'it''s; here';", []string{"SELECT 'it''s; here'"}},
		{"backslash escapes the quote", `SELECT 'x\';y';`, []string{`SELECT 'x\';y'`}},
		{"semicolon in a quoted name", "SELECT `a;b`;", []string{"SELECT `a;b`"}},
		{"comment marker in a string", "SELECT '-- not a comment; # nor this';", []string{"SELECT '-- not a comment; # nor this'"}},
		{"an executable comment is kept", "/*!40101 SET x = 1 */;", []string{"/*!40101 SET x = 1 */"}},
		{"a table named like a stored program", "CREATE TABLE trigger_log (id INT);", []string{"CREATE TABLE trigger_log (id INT)"}},
		{"a comment that talks about one", "-- create trigger later\nSELECT 1;", []string{"SELECT 1"}},
		{"prepared ddl", "SET @s = IF(@n = 0, 'ALTER TABLE t ADD COLUMN c INT', 'DO 0');\nPREPARE p FROM @s;\nEXECUTE p;\nDEALLOCATE PREPARE p;",
			[]string{"SET @s = IF(@n = 0, 'ALTER TABLE t ADD COLUMN c INT', 'DO 0')", "PREPARE p FROM @s", "EXECUTE p", "DEALLOCATE PREPARE p"}},
	} {
		got, err := Statements(tc.in)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// What the client reads but the server does not, or what a split on semicolons would cut in the wrong place, is
// refused, so a script never does something other than its migration.
func TestStatementsRefuseWhatAScriptCannotCarry(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"no final semicolon", "SELECT 1", "semicolon"},
		{"only a comment after the last statement", "SELECT 1\n-- done;\n", "semicolon"},
		{"an open string", "SELECT 'a;", "string"},
		{"an open quoted name", "SELECT `a;", "quoted name"},
		{"an open comment", "SELECT 1; /* a", "comment"},
		{"delimiter", "DELIMITER //\nSELECT 1//\nDELIMITER ;\n", "DELIMITER"},
		{"delimiter in lower case", "delimiter $$\n", "DELIMITER"},
		{"a trigger", "CREATE TRIGGER t BEFORE INSERT ON a FOR EACH ROW SET NEW.x = 1;", "stored program"},
		{"a trigger with a definer", "CREATE DEFINER = `root`@`%` TRIGGER t BEFORE INSERT ON a FOR EACH ROW SET NEW.x = 1;", "stored program"},
		{"a procedure", "create procedure p() BEGIN SELECT 1; END;", "stored program"},
		{"a function", "CREATE FUNCTION f() RETURNS INT RETURN 1;", "stored program"},
		{"an event", "CREATE EVENT e ON SCHEDULE EVERY 1 DAY DO SELECT 1;", "stored program"},
	} {
		if _, err := Statements(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", tc.name, err, tc.want)
		}
	}
}
