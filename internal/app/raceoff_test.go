// raceoff_test.go is raceon_test.go's complement: without the -race
// build the wall-clock timing assertions run.

//go:build !race

package app

const raceEnabled = false
