// raceon_test.go reports the -race build at compile time, so the
// allocation-budget tests can skip under the race detector (it
// inflates allocation counts, and the budgets would fail for the
// wrong reason). Mirrors internal/infra/httpapi's pair and the Go
// standard library's own pattern.

//go:build race

package rules

const raceEnabled = true
