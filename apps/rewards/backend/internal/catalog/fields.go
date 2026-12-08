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
	"fmt"
	"strings"
	"unicode/utf8"
)

// HackathonGroup is the event group of the two hackathon activities: a claim for either one counts as the
// same hackathon, so there is one claim per hackathon (design §5.9). The seed and the catalog writes use this
// name, never the string.
const HackathonGroup = "hackathon"

// The limits of the catalog fields (plan call 18), in characters (runes), not bytes.
const (
	MaxCategoryNameLength = 120 // a category's or a sub-category's name
	MaxActivityNameLength = 200
	MaxCaptionLength      = 200
	MaxHintLength         = 300
	MaxLimitTextLength    = 60
	MinCoins              = 1
	MaxCoins              = 10000
	MinYearlyLimit        = 1
	MaxYearlyLimit        = 127 // the width of the TINYINT column
)

// The errorCode values the Check functions return.
const (
	CodeNameRequired         = "name_required"
	CodeNameTooLong          = "name_too_long"
	CodeCaptionTooLong       = "caption_too_long"
	CodeHintTooLong          = "hint_too_long"
	CodeLimitTextTooLong     = "limit_text_too_long"
	CodeCoinsOutOfRange      = "coins_out_of_range"
	CodeMaxPerYearOutOfRange = "max_per_year_out_of_range"
	CodeApproverNotAllowed   = "approver_not_allowed"
)

// FieldError is a catalog field refused by a rule. The handler answers 400 with {message, errorCode} built
// from it, so Message is written for the catalog manager and holds none of their input.
type FieldError struct {
	Code    string
	Message string
}

func (e *FieldError) Error() string { return e.Message }

// CategoryFields are the editable fields of a category.
type CategoryFields struct{ Name, Caption string }

// SubcategoryFields are the editable fields of a sub-category.
type SubcategoryFields struct{ Name string }

// ActivityFields are the editable fields of an activity. MaxPerYear is nil for no yearly limit; Hackathon
// puts the activity in HackathonGroup.
type ActivityFields struct {
	Name, Hint, LimitText string
	Coins                 int
	MaxPerYear            *int
	Approver              Approver
	Hackathon             bool
}

// CheckCategory trims the fields and checks them against the limits. On a fault it returns the zero value and
// a *FieldError.
func CheckCategory(f CategoryFields) (CategoryFields, error) {
	f.Name, f.Caption = strings.TrimSpace(f.Name), strings.TrimSpace(f.Caption)
	if err := checkName(f.Name, MaxCategoryNameLength); err != nil {
		return CategoryFields{}, err
	}
	if utf8.RuneCountInString(f.Caption) > MaxCaptionLength {
		return CategoryFields{}, tooLong(CodeCaptionTooLong, "The caption", MaxCaptionLength)
	}
	return f, nil
}

// CheckSubcategory trims the name and checks it against the limit. On a fault it returns the zero value and a
// *FieldError.
func CheckSubcategory(f SubcategoryFields) (SubcategoryFields, error) {
	f.Name = strings.TrimSpace(f.Name)
	if err := checkName(f.Name, MaxCategoryNameLength); err != nil {
		return SubcategoryFields{}, err
	}
	return f, nil
}

// CheckActivity trims the texts and checks every field against the limits. AUTOMATIC activities are never
// written through the catalog (tenure is added by the system), so AUTOMATIC and any unknown approver are
// refused as approver_not_allowed. On a fault it returns the zero value and a *FieldError; the first fault in
// the order name, hint, limit wording, coins, yearly limit, approver is the one reported.
func CheckActivity(f ActivityFields) (ActivityFields, error) {
	f.Name, f.Hint, f.LimitText = strings.TrimSpace(f.Name), strings.TrimSpace(f.Hint), strings.TrimSpace(f.LimitText)
	if err := checkName(f.Name, MaxActivityNameLength); err != nil {
		return ActivityFields{}, err
	}
	if utf8.RuneCountInString(f.Hint) > MaxHintLength {
		return ActivityFields{}, tooLong(CodeHintTooLong, "The hint", MaxHintLength)
	}
	if utf8.RuneCountInString(f.LimitText) > MaxLimitTextLength {
		return ActivityFields{}, tooLong(CodeLimitTextTooLong, "The limit wording", MaxLimitTextLength)
	}
	if f.Coins < MinCoins || f.Coins > MaxCoins {
		return ActivityFields{}, &FieldError{CodeCoinsOutOfRange,
			fmt.Sprintf("Coins must be between %d and %d.", MinCoins, MaxCoins)}
	}
	if f.MaxPerYear != nil && (*f.MaxPerYear < MinYearlyLimit || *f.MaxPerYear > MaxYearlyLimit) {
		return ActivityFields{}, &FieldError{CodeMaxPerYearOutOfRange,
			fmt.Sprintf("The yearly limit must be between %d and %d, or none.", MinYearlyLimit, MaxYearlyLimit)}
	}
	if !f.Approver.Valid() || f.Approver == ApproverAutomatic {
		return ActivityFields{}, &FieldError{CodeApproverNotAllowed, "Choose who approves claims for this activity."}
	}
	return f, nil
}

// checkName checks a trimmed name: present, and at most max characters.
func checkName(name string, max int) error {
	if name == "" {
		return &FieldError{CodeNameRequired, "Add a name."}
	}
	if utf8.RuneCountInString(name) > max {
		return tooLong(CodeNameTooLong, "The name", max)
	}
	return nil
}

func tooLong(code, what string, max int) *FieldError {
	return &FieldError{code, fmt.Sprintf("%s must be %d characters or fewer.", what, max)}
}
