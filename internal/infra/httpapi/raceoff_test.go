// raceoff_test.go is raceon_test.go's complement: without the -race
// build the allocation-budget tests run.

//go:build !race

package httpapi

const raceEnabled = false
