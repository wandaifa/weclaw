package ilink

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	journalPending     = "pending"
	journalStarted     = "started"
	journalInterrupted = "interrupted"

	interruptedMaxAge   = 7 * 24 * time.Hour
	interruptedMaxCount = 50
	finishedMaxAge      = 7 * 24 * time.Hour
	finishedMaxCount    = 500
)

type journalEntry struct {
	ID         string        `json:"id"`
	Status     string        `json:"status"`
	ReceivedAt int64         `json:"received_at"`
	Message    WeixinMessage `json:"message"`
}

type finishedEntry struct {
	ID         string `json:"id"`
	FinishedAt int64  `json:"finished_at"`
}

type syncJournalData struct {
	GetUpdatesBuf string          `json:"get_updates_buf"`
	Entries       []journalEntry  `json:"entries,omitempty"`
	Finished      []finishedEntry `json:"finished,omitempty"`
}

// PendingMessage pairs a persisted pending inbound message with its journal lease.
type PendingMessage struct {
	Message WeixinMessage
	Lease   *MessageLease
}

// InboundJournal atomically persists the getupdates cursor alongside inbound
// messages so process restarts recover unstarted messages without re-running
// messages that had already begun executing.
type InboundJournal struct {
	path             string
	mu               sync.Mutex
	data             syncJournalData
	interruptedCount int
	seq              atomic.Uint64
}

// NewInboundJournal opens or initializes the sync journal at path.
// Existing {"get_updates_buf": ...} files load cleanly without migration.
// Any previously "started" entries are transitioned to "interrupted" and
// retained without automatic replay.
func NewInboundJournal(path string) (*InboundJournal, error) {
	j := &InboundJournal{path: path}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return j, nil
		}
		return nil, fmt.Errorf("read inbound journal %s: %w", path, err)
	}
	if len(raw) == 0 {
		return j, nil
	}
	if err := json.Unmarshal(raw, &j.data); err != nil {
		return nil, fmt.Errorf("parse inbound journal %s: %w", path, err)
	}

	dirty := false
	for i := range j.data.Entries {
		if j.data.Entries[i].Status == journalStarted {
			j.data.Entries[i].Status = journalInterrupted
			j.interruptedCount++
			dirty = true
		}
	}
	now := time.Now().Unix()
	if pruned := pruneInterruptedEntries(&j.data.Entries, now); pruned {
		dirty = true
	}
	if pruned := pruneFinishedEntries(&j.data.Finished, now); pruned {
		dirty = true
	}
	if dirty {
		if err := j.saveLocked(j.data); err != nil {
			return nil, fmt.Errorf("persist recovered journal %s: %w", path, err)
		}
	}
	return j, nil
}

// Cursor returns the current persisted get_updates_buf.
func (j *InboundJournal) Cursor() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.data.GetUpdatesBuf
}

// InterruptedCount returns how many in-flight messages were transitioned to
// interrupted when this journal was opened.
func (j *InboundJournal) InterruptedCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.interruptedCount
}

// Pending returns all pending entries that have not started execution yet.
func (j *InboundJournal) Pending() []PendingMessage {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []PendingMessage
	for _, entry := range j.data.Entries {
		if entry.Status == journalPending {
			out = append(out, PendingMessage{
				Message: entry.Message,
				Lease:   &MessageLease{journal: j, id: entry.ID},
			})
		}
	}
	return out
}

// RecordBatch atomically persists the updated cursor and new pending messages.
// If writing to disk fails, in-memory state (including cursor) stays unchanged.
func (j *InboundJournal) RecordBatch(newCursor string, msgs []WeixinMessage) ([]*MessageLease, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	now := time.Now().Unix()
	next := syncJournalData{
		GetUpdatesBuf: j.data.GetUpdatesBuf,
		Entries:       append([]journalEntry(nil), j.data.Entries...),
		Finished:      append([]finishedEntry(nil), j.data.Finished...),
	}
	changed := pruneFinishedEntries(&next.Finished, now)
	if newCursor != "" && newCursor != next.GetUpdatesBuf {
		next.GetUpdatesBuf = newCursor
		changed = true
	}

	existingIdx := make(map[string]int, len(next.Entries))
	for i, e := range next.Entries {
		existingIdx[e.ID] = i
	}
	finishedSet := make(map[string]struct{}, len(next.Finished))
	for _, f := range next.Finished {
		finishedSet[f.ID] = struct{}{}
	}
	batchLeaseIdx := make(map[string]int)

	leases := make([]*MessageLease, len(msgs))
	for i, msg := range msgs {
		id := j.entryID(msg, now)
		if _, done := finishedSet[id]; done {
			continue
		}
		if idx, exists := existingIdx[id]; exists {
			if next.Entries[idx].Status == journalPending &&
				next.Entries[idx].Message.MessageState != MessageStateFinish &&
				msg.MessageState == MessageStateFinish {
				next.Entries[idx].Message = msg
				next.Entries[idx].ReceivedAt = now
				if prevIdx, ok := batchLeaseIdx[id]; ok {
					leases[prevIdx] = nil
				}
				leases[i] = &MessageLease{journal: j, id: id}
				batchLeaseIdx[id] = i
				changed = true
			}
			continue
		}
		existingIdx[id] = len(next.Entries)
		next.Entries = append(next.Entries, journalEntry{
			ID:         id,
			Status:     journalPending,
			ReceivedAt: now,
			Message:    msg,
		})
		leases[i] = &MessageLease{journal: j, id: id}
		batchLeaseIdx[id] = i
		changed = true
	}

	if !changed {
		return leases, nil
	}
	if err := j.saveLocked(next); err != nil {
		return nil, err
	}
	j.data = next
	return leases, nil
}

// ResetCursor clears the persisted sync cursor (e.g., on -14 stale token).
func (j *InboundJournal) ResetCursor() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.data.GetUpdatesBuf == "" {
		return nil
	}
	next := syncJournalData{
		GetUpdatesBuf: "",
		Entries:       append([]journalEntry(nil), j.data.Entries...),
		Finished:      append([]finishedEntry(nil), j.data.Finished...),
	}
	if err := j.saveLocked(next); err != nil {
		return err
	}
	j.data = next
	return nil
}

// MarkStarted marks a pending entry as actively executing.
func (j *InboundJournal) MarkStarted(id string) error {
	if id == "" {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	nextEntries := append([]journalEntry(nil), j.data.Entries...)
	changed := false
	for i := range nextEntries {
		if nextEntries[i].ID == id && nextEntries[i].Status == journalPending {
			nextEntries[i].Status = journalStarted
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	next := syncJournalData{
		GetUpdatesBuf: j.data.GetUpdatesBuf,
		Entries:       nextEntries,
		Finished:      append([]finishedEntry(nil), j.data.Finished...),
	}
	if err := j.saveLocked(next); err != nil {
		return err
	}
	j.data = next
	return nil
}

// MarkFinished removes a completed or overloaded entry from active entries
// and records msg:<id> entries in the persistent finished dedup set.
func (j *InboundJournal) MarkFinished(id string) error {
	if id == "" {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	nextEntries := make([]journalEntry, 0, len(j.data.Entries))
	removed := false
	for _, entry := range j.data.Entries {
		if entry.ID == id {
			removed = true
			continue
		}
		nextEntries = append(nextEntries, entry)
	}
	if !removed {
		return nil
	}

	nextFinished := append([]finishedEntry(nil), j.data.Finished...)
	now := time.Now().Unix()
	if strings.HasPrefix(id, "msg:") {
		exists := false
		for _, f := range nextFinished {
			if f.ID == id {
				exists = true
				break
			}
		}
		if !exists {
			nextFinished = append(nextFinished, finishedEntry{ID: id, FinishedAt: now})
		}
	}
	pruneFinishedEntries(&nextFinished, now)

	next := syncJournalData{
		GetUpdatesBuf: j.data.GetUpdatesBuf,
		Entries:       nextEntries,
		Finished:      nextFinished,
	}
	if err := j.saveLocked(next); err != nil {
		return err
	}
	j.data = next
	return nil
}

// MarkIgnored removes an ignored entry (non-user or non-finish state) from
// active entries without recording it in the finished dedup set so a later
// terminal message with the same MessageID can still be accepted.
func (j *InboundJournal) MarkIgnored(id string) error {
	if id == "" {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	nextEntries := make([]journalEntry, 0, len(j.data.Entries))
	removed := false
	for _, entry := range j.data.Entries {
		if entry.ID == id {
			removed = true
			continue
		}
		nextEntries = append(nextEntries, entry)
	}
	if !removed {
		return nil
	}
	next := syncJournalData{
		GetUpdatesBuf: j.data.GetUpdatesBuf,
		Entries:       nextEntries,
		Finished:      append([]finishedEntry(nil), j.data.Finished...),
	}
	if err := j.saveLocked(next); err != nil {
		return err
	}
	j.data = next
	return nil
}

// MarkInterrupted transitions an entry to interrupted so it will not be replayed.
func (j *InboundJournal) MarkInterrupted(id string) error {
	if id == "" {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	nextEntries := append([]journalEntry(nil), j.data.Entries...)
	changed := false
	for i := range nextEntries {
		if nextEntries[i].ID == id && nextEntries[i].Status != journalInterrupted {
			nextEntries[i].Status = journalInterrupted
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	pruneInterruptedEntries(&nextEntries, time.Now().Unix())
	next := syncJournalData{
		GetUpdatesBuf: j.data.GetUpdatesBuf,
		Entries:       nextEntries,
		Finished:      append([]finishedEntry(nil), j.data.Finished...),
	}
	if err := j.saveLocked(next); err != nil {
		return err
	}
	j.data = next
	return nil
}

func (j *InboundJournal) entryID(msg WeixinMessage, now int64) string {
	if msg.MessageID != 0 {
		return "msg:" + msg.MessageID.String()
	}
	n := j.seq.Add(1)
	if msg.Seq != 0 {
		return fmt.Sprintf("seq:%s:%d:%d", msg.FromUserID, msg.Seq, n)
	}
	return fmt.Sprintf("anon:%d:%d", now, n)
}

func pruneInterruptedEntries(entries *[]journalEntry, nowSec int64) bool {
	cutoff := nowSec - int64(interruptedMaxAge.Seconds())
	var kept []journalEntry
	var interruptedIdx []int
	changed := false

	for _, e := range *entries {
		if e.Status == journalInterrupted && e.ReceivedAt > 0 && e.ReceivedAt < cutoff {
			changed = true
			continue
		}
		if e.Status == journalInterrupted {
			interruptedIdx = append(interruptedIdx, len(kept))
		}
		kept = append(kept, e)
	}

	if len(interruptedIdx) > interruptedMaxCount {
		excess := len(interruptedIdx) - interruptedMaxCount
		drop := make(map[int]bool, excess)
		for _, idx := range interruptedIdx[:excess] {
			drop[idx] = true
		}
		trimmed := make([]journalEntry, 0, len(kept)-excess)
		for i, e := range kept {
			if drop[i] {
				changed = true
				continue
			}
			trimmed = append(trimmed, e)
		}
		kept = trimmed
	}

	if changed {
		*entries = kept
	}
	return changed
}

func pruneFinishedEntries(entries *[]finishedEntry, nowSec int64) bool {
	cutoff := nowSec - int64(finishedMaxAge.Seconds())
	kept := make([]finishedEntry, 0, len(*entries))
	changed := false

	for _, e := range *entries {
		if e.FinishedAt > 0 && e.FinishedAt < cutoff {
			changed = true
			continue
		}
		kept = append(kept, e)
	}

	if len(kept) > finishedMaxCount {
		kept = append([]finishedEntry(nil), kept[len(kept)-finishedMaxCount:]...)
		changed = true
	}

	if changed {
		*entries = kept
	}
	return changed
}

func (j *InboundJournal) saveLocked(data syncJournalData) error {
	dir := filepath.Dir(j.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create journal dir: %w", err)
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal journal: %w", err)
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", j.path, os.Getpid())
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open journal temp file: %w", err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write journal temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync journal temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close journal temp file: %w", err)
	}
	if err := os.Rename(tmpPath, j.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename journal file: %w", err)
	}
	return nil
}

// MessageLease tracks the execution lifecycle of one persisted inbound message.
// All methods are nil-safe and idempotent.
type MessageLease struct {
	journal *InboundJournal
	id      string
	mu      sync.Mutex
	state   string
}

// MarkStarted records that execution of this message has begun.
func (l *MessageLease) MarkStarted() {
	if l == nil || l.journal == nil {
		return
	}
	l.mu.Lock()
	if l.state != "" {
		l.mu.Unlock()
		return
	}
	l.state = journalStarted
	l.mu.Unlock()

	if err := l.journal.MarkStarted(l.id); err != nil {
		log.Printf("[journal] failed to mark %s started: %v", l.id, err)
	}
}

// MarkFinished removes the message from the pending/started journal and
// records its completion for cross-restart deduplication.
func (l *MessageLease) MarkFinished() {
	if l == nil || l.journal == nil {
		return
	}
	l.mu.Lock()
	if l.state == "finished" || l.state == "ignored" || l.state == journalInterrupted {
		l.mu.Unlock()
		return
	}
	l.state = "finished"
	l.mu.Unlock()

	if err := l.journal.MarkFinished(l.id); err != nil {
		log.Printf("[journal] failed to mark %s finished: %v", l.id, err)
	}
}

// MarkIgnored removes an ignored message from active entries without blocking
// subsequent terminal messages that share the same MessageID.
func (l *MessageLease) MarkIgnored() {
	if l == nil || l.journal == nil {
		return
	}
	l.mu.Lock()
	if l.state == "finished" || l.state == "ignored" || l.state == journalInterrupted {
		l.mu.Unlock()
		return
	}
	l.state = "ignored"
	l.mu.Unlock()

	if err := l.journal.MarkIgnored(l.id); err != nil {
		log.Printf("[journal] failed to mark %s ignored: %v", l.id, err)
	}
}

// MarkInterrupted records that an actively executing message was aborted on shutdown.
func (l *MessageLease) MarkInterrupted() {
	if l == nil || l.journal == nil {
		return
	}
	l.mu.Lock()
	if l.state == "finished" || l.state == "ignored" || l.state == journalInterrupted {
		l.mu.Unlock()
		return
	}
	l.state = journalInterrupted
	l.mu.Unlock()

	if err := l.journal.MarkInterrupted(l.id); err != nil {
		log.Printf("[journal] failed to mark %s interrupted: %v", l.id, err)
	}
}

type messageLeaseKey struct{}

// WithMessageLease attaches a MessageLease to ctx.
func WithMessageLease(ctx context.Context, lease *MessageLease) context.Context {
	if lease == nil {
		return ctx
	}
	return context.WithValue(ctx, messageLeaseKey{}, lease)
}

// LeaseFromContext extracts the MessageLease attached to ctx, if any.
func LeaseFromContext(ctx context.Context) *MessageLease {
	if ctx == nil {
		return nil
	}
	lease, _ := ctx.Value(messageLeaseKey{}).(*MessageLease)
	return lease
}
