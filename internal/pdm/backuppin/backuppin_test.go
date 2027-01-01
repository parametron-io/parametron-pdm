package backuppin

import (
	"path/filepath"
	"testing"
)

func TestRelativeAndAbsolutePathsSharePin(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	abs := filepath.Join(root, "data")
	release := Acquire("./data")
	if !Active(abs) || !Active("data") {
		t.Fatal("relative acquire must activate absolute and relative paths")
	}
	release()
	if Active(abs) || Active("./data") {
		t.Fatal("release must clear relative and absolute paths")
	}
}
