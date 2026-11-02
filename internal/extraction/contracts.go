// Package extraction defines the provider boundary without executing requests.
package extraction

import (
	"context"

	"github.com/korjavin/chekky/internal/contracts"
)

// Input refers to immutable originals or explicitly versioned local derivatives.
// The adapter enforces the approved model's image limits; PDF rendering is local.
type Input struct {
	DocumentID int64
	Sources    []contracts.AttemptSource
}

type Extractor interface {
	Extract(context.Context, Input) (contracts.ExtractionAttempt, error)
}

type ResultWriter interface {
	CommitAttempt(context.Context, contracts.ExtractionAttempt) (int64, error)
}
