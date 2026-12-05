package messaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
)

func TestExtractLocalAttachmentPaths(t *testing.T) {
	dir := t.TempDir()
	pdfPath := filepath.Join(dir, "report.pdf")
	txtPath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(pdfPath, []byte("pdf"), 0o644); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	if err := os.WriteFile(txtPath, []byte("txt"), 0o644); err != nil {
		t.Fatalf("write txt: %v", err)
	}

	reply := strings.Join([]string{
		"这里是内联路径，不应该命中 " + pdfPath,
		pdfPath,
		"1. " + txtPath,
		txtPath,
		"file://" + pdfPath,
		filepath.Join(dir, "missing.pdf"),
		filepath.Join(dir, "folder"),
	}, "\n")

	got := extractLocalAttachmentPaths(reply, true)
	if len(got) != 2 {
		t.Fatalf("expected 2 paths, got %d (%v)", len(got), got)
	}
	if got[0] != pdfPath {
		t.Fatalf("got[0] = %q, want %q", got[0], pdfPath)
	}
	if got[1] != txtPath {
		t.Fatalf("got[1] = %q, want %q", got[1], txtPath)
	}
}

func TestIsAllowedAttachmentPath(t *testing.T) {
	workspaceRoot := filepath.Join(t.TempDir(), "workspace")
	otherRoot := filepath.Join(t.TempDir(), "other")
	if err := os.MkdirAll(workspaceRoot, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	if err := os.MkdirAll(otherRoot, 0o755); err != nil {
		t.Fatalf("mkdir other: %v", err)
	}

	allowedPath := filepath.Join(workspaceRoot, "artifacts", "report.pdf")
	deniedPath := filepath.Join(otherRoot, "report.pdf")
	if err := os.MkdirAll(filepath.Dir(allowedPath), 0o755); err != nil {
		t.Fatalf("mkdir allowed dir: %v", err)
	}
	if err := os.WriteFile(allowedPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write allowed file: %v", err)
	}
	if err := os.WriteFile(deniedPath, []byte("no"), 0o644); err != nil {
		t.Fatalf("write denied file: %v", err)
	}

	if !isAllowedAttachmentPath(allowedPath, []string{workspaceRoot}) {
		t.Fatalf("expected %q to be allowed", allowedPath)
	}
	if isAllowedAttachmentPath(deniedPath, []string{workspaceRoot}) {
		t.Fatalf("expected %q to be denied", deniedPath)
	}
}

func TestDefaultCodexGeneratedImagesRootIsAllowed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	imagePath := filepath.Join(home, ".codex", "generated_images", "thread-1", "image.png")
	if err := os.MkdirAll(filepath.Dir(imagePath), 0o755); err != nil {
		t.Fatalf("mkdir generated image dir: %v", err)
	}
	if err := os.WriteFile(imagePath, []byte("png"), 0o644); err != nil {
		t.Fatalf("write generated image: %v", err)
	}

	if !isAllowedAttachmentPath(imagePath, []string{defaultCodexGeneratedImagesRoot()}) {
		t.Fatalf("expected generated image path to be allowed")
	}
}

func TestRewriteReplyWithAttachmentResults(t *testing.T) {
	sentPath := "/tmp/report.pdf"
	failedPath := "/tmp/archive.zip"
	reply := strings.Join([]string{
		"已生成文件：",
		sentPath,
		"这里再次内联提到 " + sentPath + "，不应该被替换。",
		failedPath,
	}, "\n")

	got := rewriteReplyWithAttachmentResults(reply, []string{sentPath}, []string{failedPath})

	if strings.Contains(got, "\n"+sentPath+"\n") {
		t.Fatalf("expected sent path line to be replaced, got %q", got)
	}
	if !strings.Contains(got, "已发送附件：report.pdf") {
		t.Fatalf("expected sent replacement, got %q", got)
	}
	if !strings.Contains(got, "这里再次内联提到 "+sentPath+"，不应该被替换。") {
		t.Fatalf("expected inline path to remain, got %q", got)
	}
	if !strings.Contains(got, failedPath) {
		t.Fatalf("expected failed path to remain, got %q", got)
	}
	if !strings.Contains(got, "附件发送失败：archive.zip") {
		t.Fatalf("expected failure note, got %q", got)
	}
}

func TestSharedInboundUsesConversationAndConfinedDestination(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestHandler()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "one@im.bot"})
	peerBot := ilink.NewClient(&ilink.Credentials{ILinkBotID: "two@im.bot"})
	user := "sender"
	path, err := saveInboundMedia(defaultInboundMediaDir("file"), user, "file", "note.txt", []byte("private test"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	input := pendingMedia{Kind: "file", Name: "note.txt", Path: path}
	h.addPendingMedia(client, user, input)
	if got := h.withPendingMediaContext(peerBot, user, "plain", true); got != "plain" {
		t.Fatal("another bot consumed the pending file")
	}
	if got := h.withPendingMediaContext(client, "peer", "plain", true); got != "plain" {
		t.Fatal("another sender consumed the pending file")
	}
	got := h.withPendingMediaContext(client, user, "summarize", true)
	workspace := userSandboxDir(user)
	dst := filepath.Join(workspace, sharedInboundDirectory, sharedInboundFilePrefix+filepath.Base(path))
	if !strings.Contains(got, dst) || strings.Contains(got, path) {
		t.Fatalf("staged input did not point only into the user workspace: %q", got)
	}
	data, err := readSharedAttachment(dst, []string{workspace})
	if err != nil || string(data) != "private test" {
		t.Fatalf("staged bytes = %q, err %v", data, err)
	}
	if _, err := stageSharedInbound(user, input); err == nil {
		t.Fatal("staging must not overwrite an existing private file")
	}
	other := userSandboxDir("other")
	if err := os.Symlink(workspace, filepath.Join(other, sharedInboundDirectory)); err != nil {
		t.Fatal(err)
	}
	if _, err := stageSharedInbound("other", input); err == nil {
		t.Fatal("accepted a redirected staging directory")
	}
}

func TestCleanupStagedMediaKeepsOtherWorkspaceFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := userSandboxDir("test")
	inbox := filepath.Join(ws, sharedInboundDirectory)
	writeAgedFile(t, inbox, sharedInboundFilePrefix+"old.pdf", 200*24*time.Hour)
	writeAgedFile(t, inbox, sharedInboundFilePrefix+"recent.pdf", time.Hour)
	writeAgedFile(t, inbox, "personal.txt", 200*24*time.Hour)
	writeAgedFile(t, ws, sharedInboundFilePrefix+"elsewhere.pdf", 200*24*time.Hour)
	count, err := CleanupExpiredMedia(180)
	if err != nil || count != 1 {
		t.Fatalf("cleaned %d private files: %v", count, err)
	}
	for _, path := range []string{filepath.Join(inbox, "personal.txt"), filepath.Join(inbox, sharedInboundFilePrefix+"recent.pdf"), filepath.Join(ws, sharedInboundFilePrefix+"elsewhere.pdf")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
