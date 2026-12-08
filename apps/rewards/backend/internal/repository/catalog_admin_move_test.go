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

package repository

import "testing"

// An active item passes over retired siblings to the nearest active one; a retired item takes its neighbour; with no
// sibling to swap with the answer is -1 (an edge, so the move changes nothing).
func TestMoveTarget(t *testing.T) {
	// "A" is active and "r" retired: the shelf is A r A r r A.
	shelf := func(marks string) []sibling {
		out := make([]sibling, len(marks))
		for i, m := range marks {
			out[i] = sibling{id: string(rune('a' + i)), sortOrder: int32(i + 1), active: m == 'A'}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		marks string
		at    int
		up    bool
		want  int
	}{
		{"active up, neighbour active", "AA", 1, true, 0},
		{"active down, neighbour active", "AA", 0, false, 1},
		{"active up, one retired between", "ArA", 2, true, 0},
		{"active down, one retired between", "ArA", 0, false, 2},
		{"active up, several retired between", "ArrrA", 4, true, 0},
		{"active up, only retired above", "rrA", 2, true, -1},
		{"active down, only retired below", "Arr", 0, false, -1},
		{"active up at the top", "ArA", 0, true, -1},
		{"active down at the bottom", "ArA", 2, false, -1},
		{"active up, retired then active then retired", "rArA", 3, true, 1},
		{"retired up takes its neighbour, active", "ArA", 1, true, 0},
		{"retired down takes its neighbour, active", "ArA", 1, false, 2},
		{"retired up takes its neighbour, retired", "Arr", 2, true, 1},
		{"retired up at the top", "rA", 0, true, -1},
		{"retired down at the bottom", "Ar", 1, false, -1},
		{"only child up", "A", 0, true, -1},
		{"only child down", "A", 0, false, -1},
	} {
		if got := moveTarget(shelf(tc.marks), tc.at, tc.up); got != tc.want {
			t.Errorf("%s: moveTarget(%s, %d, up=%v) = %d, want %d", tc.name, tc.marks, tc.at, tc.up, got, tc.want)
		}
	}
}
