package gitstore

import (
	"os"
	"path/filepath"
	"strings"

	"parametron/internal/pdm/refbarrier"
)

// gitNoGCEnv removes any inherited Git config override and disables automatic
// garbage collection/maintenance for every PDM Git command. Fetch can otherwise
// run `git gc --auto` and prune unreachable commits after a branch deletion.
func gitNoGCEnv(extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+10+len(extra))
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "GIT_CONFIG_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=gc.auto",
		"GIT_CONFIG_VALUE_0=0",
		"GIT_CONFIG_KEY_1=maintenance.auto",
		"GIT_CONFIG_VALUE_1=false",
	)
	env = append(env, extra...)
	return env
}

func gitNoGCArgs(args ...string) []string {
	out := make([]string, 0, len(args)+4)
	out = append(out, "-c", "gc.auto=0", "-c", "maintenance.auto=false")
	out = append(out, args...)
	return out
}

func lockRepoRefs(repoDir string) func() {
	return refbarrier.RLock(filepath.Dir(filepath.Clean(repoDir)))
}

func lockGitRootRefs(gitRoot string) func() {
	return refbarrier.RLock(filepath.Clean(gitRoot))
}
