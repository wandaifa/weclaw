package ilink

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInboundJournalLoadsLegacySyncFileAndRecoversPending(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bot.sync.json")
	if err := os.WriteFile(path, []byte(`{"get_updates_buf":"cursor-legacy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	j, err := NewInboundJournal(path)
	if err != nil {
		t.Fatalf("NewInboundJournal: %v", err)
	}
	if j.Cursor() != "cursor-legacy" || len(j.Pending()) != 0 {
		t.Fatalf("cursor=%q pending=%d", j.Cursor(), len(j.Pending()))
	}

	msg1 := WeixinMessage{MessageID: 101, FromUserID: "u1"}
	msg2 := WeixinMessage{MessageID: 102, FromUserID: "u2"}
	leases, err := j.RecordBatch("cursor-2", []WeixinMessage{msg1, msg2})
	if err != nil {
		t.Fatalf("RecordBatch: %v", err)
	}
	if j.Cursor() != "cursor-2" {
		t.Fatalf("cursor = %q, want cursor-2", j.Cursor())
	}

	// Simulate msg1 starting execution before crash; msg2 remained pending.
	leases[0].MarkStarted()

	reopened, err := NewInboundJournal(path)
	if err != nil {
		t.Fatalf("reopen journal: %v", err)
	}
	if reopened.InterruptedCount() != 1 {
		t.Fatalf("InterruptedCount = %d, want 1", reopened.InterruptedCount())
	}
	pending := reopened.Pending()
	if len(pending) != 1 || pending[0].Message.MessageID != 102 {
		t.Fatalf("pending after restart = %+v, want only message 102", pending)
	}

	pending[0].Lease.MarkStarted()
	pending[0].Lease.MarkFinished()

	reopened2, err := NewInboundJournal(path)
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	if len(reopened2.Pending()) != 0 {
		t.Fatalf("expected no pending entries after finish, got %d", len(reopened2.Pending()))
	}
	if reopened2.Cursor() != "cursor-2" {
		t.Fatalf("cursor lost: %q", reopened2.Cursor())
	}
}

func TestInboundJournalDoesNotAdvanceCursorOnPersistenceFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	j, err := NewInboundJournal(filepath.Join(blocker, "bot.sync.json"))
	if err != nil {
		t.Fatalf("NewInboundJournal: %v", err)
	}
	// Create a regular file at the parent directory path so atomic save fails.
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.RecordBatch("cursor-should-not-stick", []WeixinMessage{{MessageID: 1}}); err == nil {
		t.Fatal("expected persistence error")
	}
	if j.Cursor() != "" {
		t.Fatalf("cursor advanced despite save failure: %q", j.Cursor())
	}
}
