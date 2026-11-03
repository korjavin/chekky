// Package jobs reserves the runtime scheduling boundary for .7. Storage/.17
// solely owns the job, lease and notification schema and durable ledger; .7
// composes those APIs without adding migration006 or a second work schema.
package jobs
