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

package catalog

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// wantCode checks that err is a *FieldError with the given code and a message.
func wantCode(t *testing.T, name string, err error, code string) {
	t.Helper()
	var fe *FieldError
	if !errors.As(err, &fe) || fe.Code != code || fe.Message == "" {
		t.Errorf("%s: error = %v, want a *FieldError with code %s and a message", name, err, code)
	}
}

func okActivity() ActivityFields {
	return ActivityFields{Name: "Fire Marshal (for the year)", Coins: 5, Approver: ApproverPeopleOps}
}

func TestCheckActivity(t *testing.T) {
	sinhala := func(n int) string { return strings.Repeat("ශ", n) } // 3 bytes each: the limits count characters
	limit := func(n int) *int { return &n }

	for _, tc := range []struct {
		name   string
		change func(*ActivityFields)
		code   string // "" for accepted
	}{
		{"plain activity", func(f *ActivityFields) {}, ""},
		{"coins 1", func(f *ActivityFields) { f.Coins = 1 }, ""},
		{"coins 10000", func(f *ActivityFields) { f.Coins = 10000 }, ""},
		{"coins 0", func(f *ActivityFields) { f.Coins = 0 }, CodeCoinsOutOfRange},
		{"coins negative", func(f *ActivityFields) { f.Coins = -5 }, CodeCoinsOutOfRange},
		{"coins 10001", func(f *ActivityFields) { f.Coins = 10001 }, CodeCoinsOutOfRange},
		{"no yearly limit", func(f *ActivityFields) { f.MaxPerYear = nil }, ""},
		{"yearly limit 1", func(f *ActivityFields) { f.MaxPerYear = limit(1) }, ""},
		{"yearly limit 127", func(f *ActivityFields) { f.MaxPerYear = limit(127) }, ""},
		{"yearly limit 0", func(f *ActivityFields) { f.MaxPerYear = limit(0) }, CodeMaxPerYearOutOfRange},
		{"yearly limit negative", func(f *ActivityFields) { f.MaxPerYear = limit(-1) }, CodeMaxPerYearOutOfRange},
		{"yearly limit 128", func(f *ActivityFields) { f.MaxPerYear = limit(128) }, CodeMaxPerYearOutOfRange},
		{"name of 200 characters", func(f *ActivityFields) { f.Name = sinhala(200) }, ""},
		{"name of 200 characters between spaces", func(f *ActivityFields) { f.Name = " \t" + sinhala(200) + "\n " }, ""},
		{"name of 201 characters", func(f *ActivityFields) { f.Name = sinhala(201) }, CodeNameTooLong},
		{"name of 201 ASCII characters", func(f *ActivityFields) { f.Name = strings.Repeat("a", 201) }, CodeNameTooLong},
		{"empty name", func(f *ActivityFields) { f.Name = "" }, CodeNameRequired},
		{"blank name", func(f *ActivityFields) { f.Name = " \t\n　" }, CodeNameRequired},
		{"hint of 300 characters", func(f *ActivityFields) { f.Hint = sinhala(300) }, ""},
		{"hint of 301 characters", func(f *ActivityFields) { f.Hint = sinhala(301) }, CodeHintTooLong},
		{"limit wording of 60 characters", func(f *ActivityFields) { f.LimitText = sinhala(60) }, ""},
		{"limit wording of 61 characters", func(f *ActivityFields) { f.LimitText = sinhala(61) }, CodeLimitTextTooLong},
		{"lead", func(f *ActivityFields) { f.Approver = ApproverLead }, ""},
		{"house or people ops", func(f *ActivityFields) { f.Approver = ApproverHouseOrPeopleOps }, ""},
		{"organizer", func(f *ActivityFields) { f.Approver = ApproverOrganizer }, ""},
		{"organizer or people ops", func(f *ActivityFields) { f.Approver = ApproverOrganizerOrPeopleOps }, ""},
		{"automatic", func(f *ActivityFields) { f.Approver = ApproverAutomatic }, CodeApproverNotAllowed},
		{"unknown approver", func(f *ActivityFields) { f.Approver = Approver("BOGUS") }, CodeApproverNotAllowed},
		{"no approver", func(f *ActivityFields) { f.Approver = "" }, CodeApproverNotAllowed},
		{"lower-case approver", func(f *ActivityFields) { f.Approver = Approver("lead") }, CodeApproverNotAllowed},
	} {
		in := okActivity()
		tc.change(&in)
		got, err := CheckActivity(in)
		if tc.code == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", tc.name, err)
			}
			continue
		}
		wantCode(t, tc.name, err, tc.code)
		if got.Name != "" || got.Coins != 0 || got.Approver != "" {
			t.Errorf("%s: a refused activity returned %+v, want the zero value", tc.name, got)
		}
	}

	t.Run("trims every text and keeps the rest", func(t *testing.T) {
		in := ActivityFields{
			Name: "  Win a hackathon \n", Hint: "\t One claim per hackathon. \n", LimitText: " Once ",
			Coins: 10, MaxPerYear: limit(2), Approver: ApproverPeopleOps, Hackathon: true,
		}
		got, err := CheckActivity(in)
		if err != nil {
			t.Fatalf("CheckActivity: %v", err)
		}
		if got.Name != "Win a hackathon" || got.Hint != "One claim per hackathon." || got.LimitText != "Once" {
			t.Errorf("texts = %q, %q, %q; want them trimmed", got.Name, got.Hint, got.LimitText)
		}
		if got.Coins != 10 || got.MaxPerYear == nil || *got.MaxPerYear != 2 || got.Approver != ApproverPeopleOps || !got.Hackathon {
			t.Errorf("CheckActivity = %+v, want coins, limit, approver and hackathon kept", got)
		}
	})

	t.Run("a blank hint and limit wording stay empty", func(t *testing.T) {
		in := okActivity()
		in.Hint, in.LimitText = "   ", " \n"
		got, err := CheckActivity(in)
		if err != nil || got.Hint != "" || got.LimitText != "" {
			t.Errorf("CheckActivity = %+v, %v; want empty hint and limit wording, no error", got, err)
		}
	})

	t.Run("the first fault wins and is the name's", func(t *testing.T) {
		_, err := CheckActivity(ActivityFields{Name: "", Coins: 0, Approver: ApproverAutomatic})
		wantCode(t, "name first", err, CodeNameRequired)
	})
}

func TestCheckCategory(t *testing.T) {
	sinhala := func(n int) string { return strings.Repeat("ශ", n) }
	for _, tc := range []struct {
		name string
		in   CategoryFields
		want CategoryFields
		code string
	}{
		{"plain", CategoryFields{Name: "House", Caption: "Roles and wins"}, CategoryFields{Name: "House", Caption: "Roles and wins"}, ""},
		{"trimmed", CategoryFields{Name: "  House \n", Caption: "\t Roles \n"}, CategoryFields{Name: "House", Caption: "Roles"}, ""},
		{"no caption", CategoryFields{Name: "House"}, CategoryFields{Name: "House"}, ""},
		{"blank caption", CategoryFields{Name: "House", Caption: "  "}, CategoryFields{Name: "House"}, ""},
		{"name of 120 characters", CategoryFields{Name: sinhala(120)}, CategoryFields{Name: sinhala(120)}, ""},
		{"caption of 200 characters", CategoryFields{Name: "A", Caption: sinhala(200)}, CategoryFields{Name: "A", Caption: sinhala(200)}, ""},
		{"empty name", CategoryFields{Caption: "x"}, CategoryFields{}, CodeNameRequired},
		{"blank name", CategoryFields{Name: " \t "}, CategoryFields{}, CodeNameRequired},
		{"name of 121 characters", CategoryFields{Name: sinhala(121)}, CategoryFields{}, CodeNameTooLong},
		{"caption of 201 characters", CategoryFields{Name: "A", Caption: sinhala(201)}, CategoryFields{}, CodeCaptionTooLong},
		{"no icon", CategoryFields{Name: "A", Icon: nil}, CategoryFields{Name: "A"}, ""},
		{"an icon", CategoryFields{Name: "A", Icon: icon("graduation-cap")}, CategoryFields{Name: "A", Icon: icon("graduation-cap")}, ""},
		{"a name error comes before an icon error", CategoryFields{Name: " ", Icon: icon("Bad")}, CategoryFields{}, CodeNameRequired},
		{"a caption error comes before an icon error", CategoryFields{Name: "A", Caption: sinhala(201), Icon: icon("")}, CategoryFields{}, CodeCaptionTooLong},
		{"an icon error", CategoryFields{Name: "A", Icon: icon("Bad")}, CategoryFields{}, CodeIconInvalid},
		// An edit that leaves the icon out keeps the stored one: whatever Icon holds is not read, and comes back nil.
		{"icon kept", CategoryFields{Name: "A", KeepIcon: true}, CategoryFields{Name: "A", KeepIcon: true}, ""},
		{"icon kept, Icon not read", CategoryFields{Name: "A", Icon: icon("Not An Icon"), KeepIcon: true}, CategoryFields{Name: "A", KeepIcon: true}, ""},
	} {
		got, err := CheckCategory(tc.in)
		if tc.code != "" {
			wantCode(t, tc.name, err, tc.code)
		} else if err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: CheckCategory = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func icon(s string) *string { return &s }

// An icon is a Lucide icon name: 1 to 64 characters, lower-case ASCII letters and digits in runs split by single
// hyphens. It is checked for its form only, never against a list (the webapp holds the list), and never trimmed: a
// name with a blank in it is not a name.
func TestCheckCategoryIcon(t *testing.T) {
	for _, tc := range []struct {
		icon string
		ok   bool
	}{
		{"graduation-cap", true},
		{"a", true},
		{"heart", true},
		{"building-2", true},
		{"3d", true},
		{"arrow-up-0-1", true},
		{strings.Repeat("a", 64), true},
		{strings.Repeat("ab-", 21) + "a", true}, // 64 characters with hyphens
		{strings.Repeat("a", 65), false},
		{strings.Repeat("ab-", 21) + "ab", false}, // 65
		{"", false},
		{"Graduation-cap", false},
		{"GRADUATION-CAP", false},
		{"-graduation-cap", false},
		{"graduation-cap-", false},
		{"graduation--cap", false},
		{"-", false},
		{"graduation_cap", false},
		{"graduation cap", false},
		{" graduation-cap", false},
		{"graduation-cap ", false},
		{"graduation-cap\n", false},
		{"graduation.cap", false},
		{"café", false},
		{"ශ", false},
		{"<svg>", false},
	} {
		got, err := CheckCategory(CategoryFields{Name: "Learning", Icon: icon(tc.icon)})
		if !tc.ok {
			wantCode(t, fmt.Sprintf("icon %q", tc.icon), err, CodeIconInvalid)
			if got.Icon != nil || got.Name != "" {
				t.Errorf("icon %q: a refused category returned %+v, want the zero value", tc.icon, got)
			}
			continue
		}
		if err != nil || got.Icon == nil || *got.Icon != tc.icon {
			t.Errorf("icon %q: CheckCategory = %+v, %v; want the icon kept as it is", tc.icon, got, err)
		}
	}
	// The message is for the catalog manager and holds none of the input.
	_, err := CheckCategory(CategoryFields{Name: "Learning", Icon: icon("Secret-Icon")})
	if err == nil || strings.Contains(err.Error(), "Secret-Icon") {
		t.Errorf("error %v: want a fixed message without the input", err)
	}
}

func TestCheckSubcategory(t *testing.T) {
	sinhala := func(n int) string { return strings.Repeat("ශ", n) }
	for _, tc := range []struct {
		name string
		in   SubcategoryFields
		want SubcategoryFields
		code string
	}{
		{"plain", SubcategoryFields{Name: "Roles"}, SubcategoryFields{Name: "Roles"}, ""},
		{"trimmed", SubcategoryFields{Name: " \t Roles \n"}, SubcategoryFields{Name: "Roles"}, ""},
		{"name of 120 characters", SubcategoryFields{Name: sinhala(120)}, SubcategoryFields{Name: sinhala(120)}, ""},
		{"empty name", SubcategoryFields{}, SubcategoryFields{}, CodeNameRequired},
		{"blank name", SubcategoryFields{Name: "  "}, SubcategoryFields{}, CodeNameRequired},
		{"name of 121 characters", SubcategoryFields{Name: sinhala(121)}, SubcategoryFields{}, CodeNameTooLong},
	} {
		got, err := CheckSubcategory(tc.in)
		if tc.code != "" {
			wantCode(t, tc.name, err, tc.code)
		} else if err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: CheckSubcategory = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
