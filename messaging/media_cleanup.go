package messaging

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CleanupExpiredMedia deletes inbound media files older than retentionDays
// (by modification time) from the archive and per-user staging directories. It is
// best-effort: a single file's stat/remove failure is logged and does not
// stop the rest of the scan. Missing directories (an account that has never
// received that media kind) are not an error.
func CleanupExpiredMedia(retentionDays int) (deleted int, err error) {
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	dirs := []string{defaultInboundImageDir(), defaultInboundVideoDir(), defaultInboundFileDir()}
	for _, dir := range dirs {
		n, dirErr := cleanupDir(dir, cutoff)
		deleted += n
		if dirErr != nil {
			err = dirErr
		}
	}
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		return deleted, errors.Join(err, homeErr)
	}
	workspaces, openErr := openPrivateRoot(filepath.Join(home, ".weclaw", "workspaces"), false)
	if os.IsNotExist(openErr) {
		return deleted, err
	}
	if openErr != nil {
		return deleted, errors.Join(err, openErr)
	}
	defer workspaces.Close()
	users, readErr := fs.ReadDir(workspaces.FS(), ".")
	if readErr != nil {
		return deleted, errors.Join(err, readErr)
	}
	for _, entry := range users {
		if !entry.IsDir() {
			continue
		}
		user, openErr := childDirectory(workspaces, entry.Name())
		if openErr != nil {
			err = errors.Join(err, openErr)
			continue
		}
		inbox, openErr := childDirectory(user, sharedInboundDirectory)
		user.Close()
		if os.IsNotExist(openErr) {
			continue
		}
		if openErr != nil {
			err = errors.Join(err, openErr)
			continue
		}
		n, cleanupErr := cleanupMediaRoot(inbox, cutoff, sharedInboundFilePrefix)
		inbox.Close()
		deleted += n
		err = errors.Join(err, cleanupErr)
	}
	return deleted, err
}

func cleanupDir(dir string, cutoff time.Time) (deleted int, err error) {
	root, err := os.OpenRoot(dir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	return cleanupMediaRoot(root, cutoff, "")
}

func cleanupMediaRoot(root *os.Root, cutoff time.Time, prefix string) (deleted int, err error) {
	entries, readErr := fs.ReadDir(root.FS(), ".")
	if readErr != nil {
		return 0, readErr
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		path := filepath.Join(root.Name(), entry.Name())
		info, statErr := entry.Info()
		if statErr != nil {
			log.Printf("[media-cleanup] stat %s failed: %v", path, statErr)
			err = statErr
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if rmErr := root.Remove(entry.Name()); rmErr != nil {
			log.Printf("[media-cleanup] remove %s failed: %v", path, rmErr)
			err = rmErr
			continue
		}
		deleted++
	}
	return deleted, err
}
