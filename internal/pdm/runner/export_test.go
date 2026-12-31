package runner

import "time"

// SetNameNotFoundExitAfterForTest shortens the name-not-found exit limit in
// external runner tests.
func SetNameNotFoundExitAfterForTest(w *Worker, d time.Duration) {
	w.nameNotFoundExitAfter = d
}
