// Package sync decides sync directions, describes comparison scope and runs
// the planned transfers and deletes.
package sync

// ScopeOptions controls which recursively discovered files enter a comparison.
type ScopeOptions struct {
	IncludeIgnored bool
	// Verify reads every pair, also those an earlier comparison found equal
	// and whose size and modification time have not changed since.
	Verify bool
}

// ScopeSummary explains how selections were reduced to comparable file pairs.
type ScopeSummary struct {
	Pairs                   int
	Hidden                  int
	IgnoredFilesSkipped     int
	IgnoredDirsSkipped      int
	HardExcludedSkipped     int
	ExplicitIgnoredIncluded int
	// Remembered counts the pairs taken as equal because both sides still
	// show the size and modification time of an earlier, equal comparison.
	Remembered int
}
