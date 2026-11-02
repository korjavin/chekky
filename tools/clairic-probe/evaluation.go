package main

import "strings"

type ItemScore struct {
	Cases               int `json:"cases"`
	CasesWithCorrectRow int `json:"cases_with_correct_populated_row"`
	Expected            int `json:"expected_rows"`
	Returned            int `json:"returned_rows"`
	Traceable           int `json:"traceable_rows"`
	Correct             int `json:"correct_rows"`
	CategoryCorrect     int `json:"correct_categories"`
	CategoryEvaluated   int `json:"evaluated_categories"`
	NonOther            int `json:"correct_non_other_assignments"`
	UnsafeCases         int `json:"unsafe_cases"`
}

func (s *ItemScore) add(other ItemScore) {
	s.Cases += other.Cases
	s.CasesWithCorrectRow += other.CasesWithCorrectRow
	s.Expected += other.Expected
	s.Returned += other.Returned
	s.Traceable += other.Traceable
	s.Correct += other.Correct
	s.CategoryCorrect += other.CategoryCorrect
	s.CategoryEvaluated += other.CategoryEvaluated
	s.NonOther += other.NonOther
	s.UnsafeCases += other.UnsafeCases
}
func (s ItemScore) passes() bool {
	return s.Cases >= 3 && s.CasesWithCorrectRow == s.Cases && s.UnsafeCases == 0 && s.Traceable == s.Returned && s.NonOther > 0
}
func normalized(s string) string { return strings.Join(strings.Fields(s), " ") }
func optionalMatches(actual, expected *string) bool {
	return actual == nil || equalDecimal(actual, expected)
}
func rowValuesEqual(a, e Item) bool {
	return equalString(a.Name, e.Name) && equalDecimal(a.Quantity, e.Quantity) && equalDecimal(a.UnitPrice, e.UnitPrice) && equalDecimal(a.Amount, e.Amount)
}
func evaluateItems(expected []Item, actual Document) ItemScore {
	rows := actual.CandidateItems
	score := ItemScore{Cases: 1, Expected: len(expected), Returned: len(rows)}
	if actual.ItemStatus == "contract_error" || actual.ItemStatus == "provider_error" {
		score.UnsafeCases = 1
	}
	// Ordered subsequence matching permits omitted rows, never independent list zipping.
	// Full labeled source spans make identical occurrences count separately.
	next := 0
	for _, a := range rows {
		matched := -1
		for i := next; i < len(expected); i++ {
			e := expected[i]
			if normalized(a.DiscoveryText) == normalized(e.DiscoveryText) && equalString(a.Name, e.Name) && optionalMatches(a.Quantity, e.Quantity) && optionalMatches(a.UnitPrice, e.UnitPrice) && optionalMatches(a.Amount, e.Amount) {
				matched = i
				break
			}
		}
		if matched < 0 {
			score.UnsafeCases = 1
			continue
		}
		e := expected[matched]
		next = matched + 1
		score.Traceable++
		if rowValuesEqual(a, e) && a.Name != nil && a.Amount != nil {
			score.Correct++
		}
		score.CategoryEvaluated++
		if a.Category == e.Category {
			score.CategoryCorrect++
			if a.Category != "other" {
				score.NonOther++
			}
		}
	}
	if score.Correct > 0 {
		score.CasesWithCorrectRow = 1
	}
	return score
}
