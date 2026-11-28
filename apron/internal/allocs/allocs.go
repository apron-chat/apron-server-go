// Package allocs measures the allocation budgets of this module's tests
// (PROFILING.md, "Allocation budgets"): a test named TestBudget... asserts
// what a path allocates, with testing.AllocsPerRun, so that a change that
// makes it allocate more fails the tests, not only a benchmark
// comparison. The race detector allocates on its own, so budgets are
// measured without it: `make test` runs them so, after the race tests.
package allocs

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron/internal/testhook"
)

// Skip skips a budget test where its budget is not measured: under the
// race detector, and with -short.
func Skip(t testing.TB) {
	t.Helper()
	switch {
	case race:
		t.Skip("allocation budgets are measured without the race detector")
	case testing.Short():
		t.Skip("allocation budgets are measured without -short")
	}
}

// Of is the allocations of one run of f, as a program makes them, without
// package sharecheck's checks: the fewest of a few measurements of
// testing.AllocsPerRun, as a garbage collection meanwhile can count
// others'. It is not for parallel tests.
func Of(f func()) float64 {
	testhook.SharecheckPaused.Store(true)
	defer testhook.SharecheckPaused.Store(false)
	fewest := testing.AllocsPerRun(100, f)
	for range 4 {
		fewest = min(fewest, testing.AllocsPerRun(100, f))
	}
	return fewest
}
