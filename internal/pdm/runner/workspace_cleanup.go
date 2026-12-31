package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// cleanJobsDirectory empties <work-dir>/jobs without touching anything else in
// the work directory. It is called once at runner startup before any job is
// picked so files from an interrupted/crashed previous run cannot fill the disk
// or be read by the next job.
func cleanJobsDirectory(workDir string) error {
	if strings.TrimSpace(workDir) == "" {
		return nil
	}
	jobsDir := filepath.Join(workDir, "jobs")
	info, err := os.Lstat(jobsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is not a directory", jobsDir)
	}
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(jobsDir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
