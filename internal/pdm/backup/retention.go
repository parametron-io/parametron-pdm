package backup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

const (
	// OnlineBackupFolderPrefix is the strict prefix of completed task backups.
	OnlineBackupFolderPrefix = "parametron-backup-"
	// OnlineBackupTimeLayout is the UTC timestamp embedded in backup folder names.
	OnlineBackupTimeLayout = "20060102T150405Z"
	onlineStagingPrefix    = ".parametron-backup-staging-"
)

var (
	onlineFinalFolderPattern   = regexp.MustCompile(`^parametron-backup-(\d{8}T\d{6}Z)$`)
	onlineStagingFolderPattern = regexp.MustCompile(`^\.parametron-backup-staging-(\d{8}T\d{6}Z)-([0-9a-f]{12})$`)
)

// OnlineBackupFolderName returns the strict folder name for a backup at at.
func OnlineBackupFolderName(at time.Time) string {
	return OnlineBackupFolderPrefix + at.UTC().Format(OnlineBackupTimeLayout)
}

// BackupRetentionResult reports cleanup counts after a verified backup.
type BackupRetentionResult struct {
	Kept                int
	Deleted             int
	StaleStagingDeleted int
}

// OwnedOnlineBackupDirectory reports whether path is a real directory (never a
// symlink) with an exact owned backup/staging name and a valid ownership marker.
func OwnedOnlineBackupDirectory(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	base := filepath.Base(path)
	if !onlineFinalFolderPattern.MatchString(base) && !onlineStagingFolderPattern.MatchString(base) {
		return false
	}
	return validBackupMarker(path)
}

func validBackupMarker(dir string) bool {
	markerPath := filepath.Join(dir, OnlineMarkerFile)
	info, err := os.Lstat(markerPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 256 {
		return false
	}
	data, err := os.ReadFile(markerPath)
	if err != nil {
		return false
	}
	return string(data) == onlineMarkerContent
}

// RemoveStaleOnlineStaging removes only owned half/staging folders (strict
// staging name, real directory not symlink, exact owned marker). It is meant
// to run before a new backup's free-space estimate so an old half backup cannot
// block later backups forever. Finished backups are never touched here.
func RemoveStaleOnlineStaging(root string) (int, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read backup root: %w", err)
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if !onlineStagingFolderPattern.MatchString(name) {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(root, name)
		if !OwnedOnlineBackupDirectory(path) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return removed, fmt.Errorf("remove stale staging backup: %w", err)
		}
		removed++
	}
	return removed, nil
}

// CleanupOnlineBackupRoot removes only owned stale staging folders and older
// owned completed backups beyond keep, protecting the just-created backup so
// it always stays and counts as one of keep. Folders are deleted only after the
// new backup has been verified by the caller.
func CleanupOnlineBackupRoot(root string, keep int, protectedName string) (BackupRetentionResult, error) {
	if keep < 1 {
		keep = 1
	}
	result := BackupRetentionResult{}
	entries, err := os.ReadDir(root)
	if err != nil {
		return result, fmt.Errorf("read backup root: %w", err)
	}
	type ownedFinal struct {
		name string
		at   time.Time
	}
	finals := make([]ownedFinal, 0)
	protectedPresent := false
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(root, name)
		if onlineStagingFolderPattern.MatchString(name) {
			if OwnedOnlineBackupDirectory(path) {
				if err := os.RemoveAll(path); err != nil {
					return result, fmt.Errorf("remove stale staging backup: %w", err)
				}
				result.StaleStagingDeleted++
			}
			continue
		}
		match := onlineFinalFolderPattern.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		if !OwnedOnlineBackupDirectory(path) {
			continue
		}
		if protectedName != "" && name == protectedName {
			protectedPresent = true
		}
		parsed, err := time.Parse(OnlineBackupTimeLayout, match[1])
		if err != nil {
			continue
		}
		finals = append(finals, ownedFinal{name: name, at: parsed})
	}
	sort.Slice(finals, func(i, j int) bool {
		if finals[i].at.Equal(finals[j].at) {
			return finals[i].name > finals[j].name
		}
		return finals[i].at.After(finals[j].at)
	})
	othersAllowed := keep
	if protectedPresent && protectedName != "" {
		othersAllowed = keep - 1
	}
	if othersAllowed < 0 {
		othersAllowed = 0
	}
	kept := map[string]bool{}
	if protectedPresent && protectedName != "" {
		kept[protectedName] = true
	}
	others := 0
	for _, final := range finals {
		if final.name == protectedName {
			continue
		}
		if others < othersAllowed {
			kept[final.name] = true
			others++
			continue
		}
		path := filepath.Join(root, final.name)
		info, lstatErr := os.Lstat(path)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		if !validBackupMarker(path) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return result, fmt.Errorf("remove old backup: %w", err)
		}
		result.Deleted++
	}
	result.Kept = len(kept)
	return result, nil
}

// OnlineBackupDirectorySize sums regular file sizes in an owned backup folder.
func OnlineBackupDirectorySize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// copyWithContext copies src to dst in bounded chunks and stops promptly when
// ctx is canceled (used by backup copies so server shutdown is responsive).
func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buffer := make([]byte, 64<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, readErr := src.Read(buffer)
		if n > 0 {
			written, writeErr := dst.Write(buffer[:n])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if written != n {
				return total, io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return total, nil
		}
		if readErr != nil {
			return total, readErr
		}
	}
}
