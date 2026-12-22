package main

import (
	"encoding/json"
	"errors"
	"math/big"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/korjavin/chekky/internal/extraction/haiku"
)

var exactDecimal = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

func fmtItem(i int) string { return "items[" + strconv.Itoa(i) + "]" }
func number(s *string) string {
	if s == nil || !exactDecimal.MatchString(*s) {
		return ""
	}
	r, ok := new(big.Rat).SetString(*s)
	if !ok {
		return ""
	}
	return r.RatString()
}
func rowKey(name, amount *string) string {
	if name == nil || strings.TrimSpace(*name) == "" || number(amount) == "" {
		return ""
	}
	return strings.Join(strings.Fields(*name), " ") + "\x00" + number(amount)
}

// Agreement is a conservative ordered subsequence of name + exact line amount.
// Ambiguous repeated tuples are excluded, not independently zipped or deduped.
// Unknown/unresolved reference values are never counted as disagreements.
func accumulate(c *counts, s sample, r haiku.Result, err error) {
	c.Calls++
	if err != nil {
		c.Failed++
	} else {
		c.Successful++
	}
	switch r.Status {
	case "complete":
		c.Complete++
	case "partial":
		c.Partial++
	case "empty":
		c.Empty++
	case "useful":
		c.Useful++
	case "unsupported":
		c.Unsupported++
	}
	if r.Failure != nil {
		c.FailureCodes[r.Failure.Code]++
	}
	c.Candidates += r.CandidateRows
	c.Extracted += len(r.Rows)
	c.Rejected += len(r.Rejected)
	c.CategoryFallbacks += r.CategoryFallbacks
	c.Usage.InputTokens += r.Usage.InputTokens
	c.Usage.OutputTokens += r.Usage.OutputTokens
	c.Usage.CacheCreationInputTokens += r.Usage.CacheCreationInputTokens
	c.Usage.CacheReadInputTokens += r.Usage.CacheReadInputTokens
	for _, row := range r.Rows {
		if row.Quantity == nil {
			c.NullQuantity++
		}
		if row.UnitPrice == nil {
			c.NullUnitPrice++
		}
		if row.LineTotal == nil {
			c.NullLineTotal++
		}
		if row.ImageIndex == nil {
			c.NullEvidence++
		}
	}
	c.References += len(s.Expected.Items)
	c.UnresolvedFlags += len(s.Unresolved)
	refs := make([]string, len(s.Expected.Items))
	actual := make([]string, len(r.Rows))
	rf := map[string]int{}
	af := map[string]int{}
	for i, row := range s.Expected.Items {
		refs[i] = rowKey(row.Name, row.LineTotal)
		if unresolvedRow(s.Unresolved, i) {
			refs[i] = ""
		}
		if refs[i] != "" {
			rf[refs[i]]++
		}
	}
	for i, row := range r.Rows {
		actual[i] = rowKey(row.Name, row.LineTotal)
		if actual[i] != "" {
			af[actual[i]]++
		}
	}
	for i, k := range refs {
		if k == "" {
			c.UnknownReferences++
		} else if rf[k] > 1 || af[k] > 1 {
			c.AmbiguousReferences++
			refs[i] = ""
		} else {
			c.EligibleReferences++
		}
	}
	dp := make([][]int, len(refs)+1)
	for i := range dp {
		dp[i] = make([]int, len(actual)+1)
	}
	for i := len(refs) - 1; i >= 0; i-- {
		for j := len(actual) - 1; j >= 0; j-- {
			if refs[i] != "" && refs[i] == actual[j] {
				dp[i][j] = 1 + dp[i+1][j+1]
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	c.Associated += dp[0][0]
	c.UnmatchedPredictions += len(actual) - dp[0][0]
	eligible := 0
	for _, k := range refs {
		if k != "" {
			eligible++
		}
	}
	c.UnmatchedReferences += eligible - dp[0][0]
	for i, j := 0, 0; i < len(refs) && j < len(actual); {
		if refs[i] != "" && refs[i] == actual[j] {
			e, a := number(s.Expected.Items[i].Quantity), number(r.Rows[j].Quantity)
			if e != "" && !unresolvedQuantity(s.Unresolved, i) {
				c.QuantityCompared++
				if e == a {
					c.QuantityAgreed++
				}
			}
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			i++
		} else {
			j++
		}
	}
}

// docResult is PRIVATE (headers); only summarize's booleans and counts are printed.
type docResult struct {
	Index         int                  `json:"index"`
	Useful        bool                 `json:"useful"`
	Matched       int                  `json:"matched"`
	ReferenceRows int                  `json:"reference_rows"`
	Headers       haiku.ReceiptHeaders `json:"headers"`
}
type docSummary struct {
	Index         int    `json:"index"`
	Class         string `json:"class"` // empty (not Useful), at_least_upright, worse
	Matched       int    `json:"matched"`
	ReferenceRows int    `json:"reference_rows"`
	MerchantEqual bool   `json:"merchant_equals_upright"`
	DateEqual     bool   `json:"date_equals_upright"`
	TotalEqual    bool   `json:"total_equals_upright"`
}
type variantSummary struct {
	Empty          int          `json:"documents_empty"`
	AtLeastUpright int          `json:"documents_useful_at_least_upright"`
	Worse          int          `json:"documents_useful_worse"`
	Documents      []docSummary `json:"documents"`
}

func same(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// summarize compares each document with the upright current-prompt control;
// header equality with that control is the proxy, as there are no header labels.
func summarize(docs, control []docResult) variantSummary {
	v := variantSummary{Documents: []docSummary{}}
	byIndex := map[int]docResult{}
	for _, c := range control {
		byIndex[c.Index] = c
	}
	for _, d := range docs {
		c := byIndex[d.Index]
		s := docSummary{Index: d.Index, Matched: d.Matched, ReferenceRows: d.ReferenceRows, MerchantEqual: same(d.Headers.Merchant, c.Headers.Merchant), DateEqual: same(d.Headers.Date, c.Headers.Date), TotalEqual: same(d.Headers.Total, c.Headers.Total)}
		switch {
		case !d.Useful:
			s.Class = "empty"
			v.Empty++
		case d.Matched >= c.Matched:
			s.Class = "at_least_upright"
			v.AtLeastUpright++
		default:
			s.Class = "worse"
			v.Worse++
		}
		v.Documents = append(v.Documents, s)
	}
	return v
}

// loadControl accepts only a complete upright current-prompt receipt run on the
// same frozen manifest.
func loadControl(dir, manifestSHA string) ([]docResult, error) {
	b, e := readBounded(filepath.Join(dir, "report.json"), 64*1024*1024)
	if e != nil {
		return nil, errors.New("control_report_unavailable")
	}
	var c report
	if json.Unmarshal(b, &c) != nil || c.Mode != "receipt" || c.Rotate != 0 || c.RotationHint || c.ManifestSHA != manifestSHA || c.Counts.Calls != 10 || len(c.Documents) != 10 {
		return nil, errors.New("control_must_be_complete_upright_receipt_run")
	}
	return c.Documents, nil
}

func unresolvedRow(flags []string, i int) bool {
	prefix := fmtItem(i)
	for _, f := range flags {
		if f == "items" || f == prefix+".name" || f == prefix+".line_total" || f == prefix+".amount" {
			return true
		}
	}
	return false
}
func unresolvedQuantity(flags []string, i int) bool {
	for _, f := range flags {
		if f == fmtItem(i)+".qty" || f == fmtItem(i)+".quantity" {
			return true
		}
	}
	return false
}
