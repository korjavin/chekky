// Package extraction reserves the future Workers AI boundary, without model calls.
package extraction

import (
	"context"

	"github.com/korjavin/chekky/internal/contracts"
)

// AttemptWriter retains raw provider output and fixed source reference date.
// Result parsing, exact amounts, separate header/item statuses and activation
// belong to .6; transport errors stay operator-only, never better-photo replies.
type AttemptWriter interface {
	RecordAttempt(context.Context, contracts.Attempt) (int64, error)
}
