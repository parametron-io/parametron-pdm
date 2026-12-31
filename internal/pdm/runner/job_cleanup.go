package runner

// jobProcessCleanupFunc is a seam for tests to exercise cleanup failure
// propagation without an unkillable process. Production uses
// cleanupJobProcesses directly.
var jobProcessCleanupFunc = cleanupJobProcesses
