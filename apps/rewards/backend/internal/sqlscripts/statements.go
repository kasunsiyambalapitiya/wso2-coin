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
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	delimiterRe     = regexp.MustCompile(`(?i)^delimiter\b`)
	storedProgramRe = regexp.MustCompile("(?is)^create\\s+(?:definer\\s*=\\s*(?:`[^`]*`|'[^']*'|\\S+)(?:\\s*@\\s*(?:`[^`]*`|'[^']*'|\\S+))?\\s+)?(?:trigger|procedure|function|event)\\b")
)

// Statements splits SQL as the mysql client does with its defaults, so a script can be checked, and run one
// statement at a time, the way a DevOps engineer's `mysql < file` runs it: comments are dropped (except
// executable ones, /*! and /*+), a semicolon inside a string, a quoted name or a comment ends nothing, and a
// semicolon outside them ends a statement, which is returned without it. A trailing statement with no semicolon
// is an error, because the generator puts the next statement right after a migration's last one.
//
// It refuses what the client reads differently from the server, or what a split on semicolons would cut in the
// wrong place: the client's DELIMITER command, and a stored program (a trigger, procedure, function or event),
// whose body has semicolons of its own and needs DELIMITER in a script.
func Statements(sql string) ([]string, error) {
	var out []string
	var cur strings.Builder
	finish := func() error {
		stmt := strings.TrimSpace(cur.String())
		cur.Reset()
		switch {
		case stmt == "":
			return nil
		case delimiterRe.MatchString(stmt):
			return errors.New("DELIMITER is a mysql client command; a script cannot use it, so it cannot hold a stored program or a trigger body")
		case storedProgramRe.MatchString(stmt):
			return fmt.Errorf("a stored program (%.40q) has semicolons of its own and needs DELIMITER, which a script cannot use", stmt)
		}
		out = append(out, stmt)
		return nil
	}
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			end, err := quoted(sql, i)
			if err != nil {
				return nil, err
			}
			cur.WriteString(sql[i:end])
			i = end
		case c == '#' || (c == '-' && strings.HasPrefix(sql[i:], "--") && (i+2 == len(sql) || strings.ContainsRune(" \t\r\n", rune(sql[i+2])))):
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			cur.WriteByte(' ')
		case c == '/' && strings.HasPrefix(sql[i:], "/*"):
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				return nil, errors.New("a comment is not closed")
			}
			end += i + 4
			if strings.HasPrefix(sql[i:], "/*!") || strings.HasPrefix(sql[i:], "/*+") {
				cur.WriteString(sql[i:end])
			} else {
				cur.WriteByte(' ')
			}
			i = end
		case c == ';':
			if err := finish(); err != nil {
				return nil, err
			}
			i++
		default:
			cur.WriteByte(c)
			i++
		}
	}
	if rest := strings.TrimSpace(cur.String()); rest != "" {
		if err := finish(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("the statement %.40q has no terminating semicolon", rest)
	}
	return out, nil
}

// quoted returns the index just after the string or quoted name that starts at sql[start]. A quote is doubled
// to appear inside; in a string a backslash escapes the next character (the default sql_mode).
func quoted(sql string, start int) (int, error) {
	q := sql[start]
	for i := start + 1; i < len(sql); i++ {
		switch {
		case sql[i] == '\\' && q != '`':
			i++
		case sql[i] == q && i+1 < len(sql) && sql[i+1] == q:
			i++
		case sql[i] == q:
			return i + 1, nil
		}
	}
	if q == '`' {
		return 0, errors.New("a quoted name is not closed")
	}
	return 0, errors.New("a string is not closed")
}
