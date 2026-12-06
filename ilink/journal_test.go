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

func TestInboundJournalDeduplicatesAcrossLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bot.sync.json")
	j, err := NewInboundJournal(path)
	if err != nil {
		t.Fatalf("NewInboundJournal: %v", err)
	}

	mPending := WeixinMessage{MessageID: 201, FromUserID: "u1", MessageType: MessageTypeUser, MessageState: MessageStateFinish}
	mStarted := WeixinMessage{MessageID: 202, FromUserID: "u1", MessageType: MessageTypeUser, MessageState: MessageStateFinish}
	mFinished := WeixinMessage{MessageID: 203, FromUserID: "u1", MessageType: MessageTypeUser, MessageState: MessageStateFinish}

	leases, err := j.RecordBatch("c1", []WeixinMessage{mPending, mStarted, mFinished})
	if err != nil {
		t.Fatalf("RecordBatch initial: %v", err)
	}
	if leases[0] == nil || leases[1] == nil || leases[2] == nil {
		t.Fatalf("expected non-nil initial leases, got %+v", leases)
	}

	leases[1].MarkStarted()
	leases[2].MarkStarted()
	leases[2].MarkFinished()

	// Re-delivering pending, started, and finished IDs must yield nil leases while still advancing cursor.
	dupLeases, err := j.RecordBatch("c2", []WeixinMessage{mPending, mStarted, mFinished})
	if err != nil {
		t.Fatalf("RecordBatch duplicate active/finished: %v", err)
	}
	for i, l := range dupLeases {
		if l != nil {
			t.Fatalf("dupLeases[%d] = %+v, want nil", i, l)
		}
	}
	if j.Cursor() != "c2" {
		t.Fatalf("cursor = %q, want c2", j.Cursor())
	}

	// Reopen journal so mStarted transitions to interrupted; re-delivery must still yield nil.
	reopened, err := NewInboundJournal(path)
	if err != nil {
		t.Fatalf("reopen journal: %v", err)
	}
	if reopened.InterruptedCount() != 1 {
		t.Fatalf("InterruptedCount = %d, want 1", reopened.InterruptedCount())
	}
	dupAfterRestart, err := reopened.RecordBatch("c3", []WeixinMessage{mPending, mStarted, mFinished})
	if err != nil {
		t.Fatalf("RecordBatch after restart: %v", err)
	}
	for i, l := range dupAfterRestart {
		if l != nil {
			t.Fatalf("dupAfterRestart[%d] = %+v, want nil", i, l)
		}
	}
	if reopened.Cursor() != "c3" {
		t.Fatalf("cursor = %q, want c3", reopened.Cursor())
	}

	// MarkIgnored must not block a subsequent terminal message with the same MessageID.
	gen := WeixinMessage{MessageID: 204, FromUserID: "u1", MessageType: MessageTypeUser, MessageState: MessageStateGenerating}
	lGen, err := reopened.RecordBatch("c4", []WeixinMessage{gen})
	if err != nil || lGen[0] == nil {
		t.Fatalf("RecordBatch generating: leases=%+v err=%v", lGen, err)
	}
	lGen[0].MarkIgnored()

	fin := WeixinMessage{MessageID: 204, FromUserID: "u1", MessageType: MessageTypeUser, MessageState: MessageStateFinish}
	lFin, err := reopened.RecordBatch("c5", []WeixinMessage{fin})
	if err != nil || lFin[0] == nil {
		t.Fatalf("RecordBatch finish after ignored: leases=%+v err=%v", lFin, err)
	}

	// Same-batch [Generating, Finish] upgrade must invalidate the intermediate lease and keep only Finish.
	m205Gen := WeixinMessage{MessageID: 205, FromUserID: "u1", MessageType: MessageTypeUser, MessageState: MessageStateGenerating}
	m205Fin := WeixinMessage{MessageID: 205, FromUserID: "u1", MessageType: MessageTypeUser, MessageState: MessageStateFinish}
	upgradeLeases, err := reopened.RecordBatch("c6", []WeixinMessage{m205Gen, m205Fin})
	if err != nil {
		t.Fatalf("RecordBatch upgrade: %v", err)
	}
	if upgradeLeases[0] != nil || upgradeLeases[1] == nil {
		t.Fatalf("upgradeLeases = %+v, want [nil, non-nil]", upgradeLeases)
	}
	var found205 *WeixinMessage
	for _, p := range reopened.Pending() {
		if p.Message.MessageID == 205 {
			msgCopy := p.Message
			found205 = &msgCopy
		}
	}
	if found205 == nil || found205.MessageState != MessageStateFinish {
		t.Fatalf("pending 205 = %+v, want MessageStateFinish", found205)
	}
}
