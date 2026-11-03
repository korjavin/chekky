// Package jobs composes launch capture, extraction, archival and output. Storage/.17
// solely owns the job, lease and notification schema and durable ledger; .7
// composes those APIs without adding migration006 or a second work schema.
package jobs
