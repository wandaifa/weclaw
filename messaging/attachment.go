package messaging

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

var supportedAttachmentExts = []string{
	".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx",
	".zip", ".txt", ".csv",
	".png", ".jpg", ".jpeg", ".gif", ".webp",
	".mp4", ".mov",
}

func defaultAttachmentWorkspace() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Clean(os.TempDir())
	}
	return filepath.Join(home, ".weclaw", "workspace")
}

func defaultCodexGeneratedImagesRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Clean(os.TempDir())
	}
	return filepath.Join(home, ".codex", "generated_images")
}

func extractLocalAttachmentPaths(text string, checkExists bool) []string {
	var paths []string
	seen := make(map[string]struct{})

	for _, line := range strings.Split(text, "\n") {
		candidate := strings.TrimSpace(line)
		if candidate == "" || !filepath.IsAbs(candidate) {
			continue
		}
		if !isSupportedAttachmentPath(candidate) {
			continue
		}
		if checkExists {
			info, err := os.Stat(candidate)
			if err != nil || info.IsDir() {
				continue
			}
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		paths = append(paths, candidate)
	}

	return paths
}

// openPrivateRoot refuses redirected roots, including redirected ancestors
// below the user's home. Root operations then confine symlinks inside the root.
func openPrivateRoot(path string, create bool) (*os.Root, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(home, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return nil, os.ErrPermission
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(rel, string(os.PathSeparator)) {
		if create {
			if err := root.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
				root.Close()
				return nil, err
			}
		}
		child, err := childDirectory(root, name)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = child
	}
	return root, nil
}

// readSharedAttachment opens the file inside its authorized directory. A path
// check followed by an unrestricted ReadFile would allow a symlink race.
func readSharedAttachment(path string, roots []string) ([]byte, error) {
	for _, dir := range roots {
		rel, err := filepath.Rel(dir, path)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		root, err := openPrivateRoot(dir, false)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		file, err := openRegularAttachment(root, rel)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		return io.ReadAll(file)
	}
	return nil, os.ErrPermission
}

func openRegularAttachment(root *os.Root, name string) (*os.File, error) {
	// A FIFO in a writable workspace must not block the bridge's file open.
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("attachment is not a regular file")
	}
	return file, nil
}

const (
	sharedInboundDirectory  = ".weclaw-inbound"
	sharedInboundFilePrefix = "upload-"
)

// childDirectory only accepts the inspected directory inode itself. The user
// may rename entries in a writable workspace while the bridge opens them.
func childDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, os.ErrPermission
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := child.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		child.Close()
		return nil, os.ErrPermission
	}
	return child, nil
}

// Retain the existing archive and stage just this conversation's pending file.
// The exclusive destination cannot overwrite a user-provided file or symlink.
func stageSharedInbound(userID string, item pendingMedia) (string, error) {
	archiveDir := defaultInboundMediaDir(item.Kind)
	if filepath.Dir(item.Path) != archiveDir {
		return "", os.ErrPermission
	}
	archive, err := openPrivateRoot(archiveDir, false)
	if err != nil {
		return "", err
	}
	defer archive.Close()
	name := filepath.Base(item.Path)
	src, err := openRegularAttachment(archive, name)
	if err != nil {
		return "", err
	}
	defer src.Close()
	workspace := userSandboxDir(userID)
	root, err := openPrivateRoot(workspace, false)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.Mkdir(sharedInboundDirectory, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	inbox, err := childDirectory(root, sharedInboundDirectory)
	if err != nil {
		return "", err
	}
	defer inbox.Close()
	copyName := sharedInboundFilePrefix + name
	dest, err := inbox.OpenFile(copyName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(dest, src)
	if err := errors.Join(copyErr, dest.Close()); err != nil {
		inbox.Remove(copyName)
		return "", err
	}
	return filepath.Join(workspace, sharedInboundDirectory, copyName), nil
}

func isAllowedAttachmentPath(path string, allowedRoots []string) bool {
	cleanPath, err := canonicalizePath(path, true)
	if err != nil {
		return false
	}

	for _, root := range allowedRoots {
		if root == "" {
			continue
		}
		cleanRoot, err := canonicalizePath(root, false)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(cleanRoot, cleanPath)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
			return true
		}
	}

	return false
}

func rewriteReplyWithAttachmentResults(reply string, sentPaths, failedPaths []string) string {
	sentMap := make(map[string]string, len(sentPaths))
	for _, path := range sentPaths {
		sentMap[path] = "已发送附件：" + filepath.Base(path)
	}

	lines := strings.Split(reply, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if replacement, ok := sentMap[trimmed]; ok {
			lines[i] = replacement
		}
	}

	rewritten := strings.Join(lines, "\n")

	var failureLines []string
	seenFailures := make(map[string]struct{})
	for _, path := range failedPaths {
		if _, ok := seenFailures[path]; ok {
			continue
		}
		seenFailures[path] = struct{}{}
		failureLines = append(failureLines, "附件发送失败："+filepath.Base(path))
	}
	if len(failureLines) == 0 {
		return rewritten
	}
	if strings.TrimSpace(rewritten) == "" {
		return strings.Join(failureLines, "\n")
	}
	return rewritten + "\n" + strings.Join(failureLines, "\n")
}

func isSupportedAttachmentPath(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return slices.Contains(supportedAttachmentExts, ext)
}

func canonicalizePath(path string, mustExist bool) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if realPath, err := filepath.EvalSymlinks(absPath); err == nil {
		return filepath.Clean(realPath), nil
	} else if mustExist {
		return "", err
	}
	return filepath.Clean(absPath), nil
}
