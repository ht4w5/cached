// raceon_test.go reports the -race build at compile time so wall-clock
// timing assertions can be skipped under the detector (it distorts
// timing ratios and scheduling delays).

//go:build race

package app

const raceEnabled = true
