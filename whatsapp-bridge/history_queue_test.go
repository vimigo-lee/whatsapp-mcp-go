package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// newHistoryQueueStore opens the bridge's real store: SQLite, or Postgres
// when WA_TEST_PG_HOST is set (see realStore).
func newHistoryQueueStore(t *testing.T) *MessageStore {
	t.Helper()
	s := realStore(t)
	if err := ensureHistoryNotificationTable(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func saveChunk(t *testing.T, s *MessageStore, id string, typ waE2E.HistorySyncType, chunk uint32) {
	t.Helper()
	n := &waE2E.HistorySyncNotification{SyncType: typ.Enum(), ChunkOrder: proto.Uint32(chunk), DirectPath: proto.String("/v/t62/" + id)}
	if err := storeHistoryNotification(s, id, n); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // distinct received_at
}

// testQueue is a queue whose downloads are recorded instead of performed.
func testQueue(s *MessageStore, fail func(id string) error) (*historyQueue, *[]string) {
	q := &historyQueue{store: s}
	q.ready = func() bool { return true }
	var order []string
	q.download = func(_ context.Context, c *queuedChunk) error {
		order = append(order, c.ID)
		if fail != nil {
			return fail(c.ID)
		}
		return nil
	}
	return q, &order
}

func pendingCount(t *testing.T, s *MessageStore) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM history_sync_notifications WHERE processed_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Rows saved before the queue existed were already stored by whatsmeow, so
// adding the columns must not queue them again; rows saved after must be.
func TestHistoryQueueMigrationMarksOldRowsDone(t *testing.T) {
	s := newHistoryQueueStore(t)
	saveChunk(t, s, "OLD", waE2E.HistorySyncType_FULL, 1)
	if err := ensureHistoryQueueColumns(s); err != nil {
		t.Fatal(err)
	}
	if err := ensureHistoryQueueColumns(s); err != nil { // idempotent
		t.Fatal(err)
	}
	saveChunk(t, s, "NEW", waE2E.HistorySyncType_FULL, 2)
	c, _, err := nextHistoryChunk(s, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	if c == nil || c.ID != "NEW" {
		t.Fatalf("next = %+v, want NEW", c)
	}
}

// A migration that fails part-way leaves no column behind, so the next boot
// runs it again in full (and marks the old rows done then).
func TestHistoryQueueMigrationIsAtomic(t *testing.T) {
	s := newHistoryQueueStore(t)
	saveChunk(t, s, "OLD", waE2E.HistorySyncType_FULL, 1)
	// Simulate a half-migrated table from an older build: only processed_at.
	if _, err := s.db.Exec(`ALTER TABLE history_sync_notifications ADD COLUMN processed_at TIMESTAMP`); err != nil {
		t.Fatal(err)
	}
	if err := ensureHistoryQueueColumns(s); err == nil {
		t.Fatal("migration over a half-migrated table should fail, not half-succeed")
	}
	if _, err := s.db.Exec(`SELECT attempts FROM history_sync_notifications LIMIT 0`); err == nil {
		t.Fatal("failed migration left the attempts column behind")
	}
}

// Setup chunks never wait; RECENT goes before FULL; paced chunks are
// historyChunkGap apart; an on-demand page is not held back by the gap.
func TestHistoryQueueOrderAndPacing(t *testing.T) {
	s := newHistoryQueueStore(t)
	if err := ensureHistoryQueueColumns(s); err != nil {
		t.Fatal(err)
	}
	saveChunk(t, s, "F1", waE2E.HistorySyncType_FULL, 1)
	saveChunk(t, s, "R1", waE2E.HistorySyncType_RECENT, 1)
	saveChunk(t, s, "R2", waE2E.HistorySyncType_RECENT, 2)
	saveChunk(t, s, "BOOT", waE2E.HistorySyncType_INITIAL_BOOTSTRAP, 0)
	q, order := testQueue(s, nil)

	now := time.Now()
	if w := q.step(now, true); w != 0 || len(*order) != 1 || (*order)[0] != "BOOT" {
		t.Fatalf("urgent step: wait %v order %v, want BOOT", w, *order)
	}
	if w := q.step(now, true); w != historyIdlePoll || len(*order) != 1 {
		t.Fatalf("urgent worker took a paced chunk: wait %v order %v", w, *order)
	}
	if w := q.step(now, false); w != historyChunkGap || (*order)[1] != "R1" {
		t.Fatalf("paced step: wait %v order %v, want R1 then a full gap", w, *order)
	}
	if w := q.step(now.Add(5*time.Second), false); w != 25*time.Second || len(*order) != 2 {
		t.Fatalf("inside gap: wait %v order %v, want 25s and nothing stored", w, *order)
	}
	saveChunk(t, s, "OD", waE2E.HistorySyncType_ON_DEMAND, 0)
	q.step(now.Add(6*time.Second), true)
	q.step(now.Add(historyChunkGap), false)
	q.step(now.Add(2*historyChunkGap), false)
	want := []string{"BOOT", "R1", "OD", "R2", "F1"}
	if len(*order) != len(want) {
		t.Fatalf("order %v, want %v", *order, want)
	}
	for i := range want {
		if (*order)[i] != want[i] {
			t.Fatalf("order %v, want %v", *order, want)
		}
	}
	if n := pendingCount(t, s); n != 0 {
		t.Fatalf("%d chunks still pending", n)
	}
}

// Nothing is downloaded (or charged an attempt) while disconnected.
func TestHistoryQueueWaitsWhileDisconnected(t *testing.T) {
	s := newHistoryQueueStore(t)
	if err := ensureHistoryQueueColumns(s); err != nil {
		t.Fatal(err)
	}
	saveChunk(t, s, "R1", waE2E.HistorySyncType_RECENT, 1)
	q, order := testQueue(s, nil)
	q.ready = func() bool { return false }
	q.step(time.Now(), false)
	q.step(time.Now(), true)
	if len(*order) != 0 || pendingCount(t, s) != 1 {
		t.Fatalf("downloaded while disconnected: %v", *order)
	}
}

// A failing chunk is retried with a growing delay and given up on after
// historyMaxAttempts; an expired upload (404/410) is given up on at once.
func TestHistoryQueueRetries(t *testing.T) {
	s := newHistoryQueueStore(t)
	if err := ensureHistoryQueueColumns(s); err != nil {
		t.Fatal(err)
	}
	saveChunk(t, s, "BAD", waE2E.HistorySyncType_INITIAL_BOOTSTRAP, 0)
	saveChunk(t, s, "GONE", waE2E.HistorySyncType_PUSH_NAME, 0)
	tries := map[string]int{}
	q, _ := testQueue(s, func(id string) error {
		tries[id]++
		if id == "GONE" {
			return whatsmeow.ErrMediaDownloadFailedWith410
		}
		return errors.New("timeout")
	})
	now := time.Now()
	q.step(now, true) // BAD, attempt 1
	q.step(now, true) // GONE, given up
	// The second try is not due before historyRetryDelay (retry_after is set
	// from the wall clock, so step relative to time.Now()).
	q.step(time.Now().Add(historyRetryDelay-10*time.Second), true)
	if tries["BAD"] != 1 {
		t.Fatalf("retried before the delay: %d tries", tries["BAD"])
	}
	for i := 0; i < 20; i++ {
		now = now.Add(2 * time.Hour)
		q.step(now, true)
	}
	if tries["GONE"] != 1 {
		t.Errorf("expired chunk tried %d times, want 1", tries["GONE"])
	}
	if tries["BAD"] != historyMaxAttempts {
		t.Errorf("failing chunk tried %d times, want %d", tries["BAD"], historyMaxAttempts)
	}
	if n := pendingCount(t, s); n != 0 {
		t.Fatalf("%d given-up chunks still pending", n)
	}
}

// After a logout nothing still queued is stored, and a replayed chunk is
// taken off the queue.
func TestHistoryQueueLogoutAndReplay(t *testing.T) {
	s := newHistoryQueueStore(t)
	if err := ensureHistoryQueueColumns(s); err != nil {
		t.Fatal(err)
	}
	saveChunk(t, s, "R1", waE2E.HistorySyncType_RECENT, 1)
	saveChunk(t, s, "F1", waE2E.HistorySyncType_FULL, 1)
	markHistoryChunksDone(s, []string{"R1"})
	if c, _, _ := nextHistoryChunk(s, time.Now(), false); c == nil || c.ID != "F1" {
		t.Fatalf("next after replay = %+v, want F1", c)
	}
	forgetPendingHistory(s)
	if n := pendingCount(t, s); n != 0 {
		t.Fatalf("%d chunks still pending after logout", n)
	}
}

// A chunk that panics while being stored is counted as a failed attempt
// instead of crashing the bridge, and is given up on in the end.
func TestHistoryQueueRecoversFromPanic(t *testing.T) {
	s := newHistoryQueueStore(t)
	if err := ensureHistoryQueueColumns(s); err != nil {
		t.Fatal(err)
	}
	saveChunk(t, s, "BOOM", waE2E.HistorySyncType_INITIAL_BOOTSTRAP, 0)
	q, _ := testQueue(s, func(string) error { panic("malformed chunk") })
	now := time.Now()
	for i := 0; i < historyMaxAttempts; i++ {
		q.step(now, true)
		now = now.Add(2 * time.Hour)
	}
	if n := pendingCount(t, s); n != 0 {
		t.Fatalf("panicking chunk still pending after %d attempts", historyMaxAttempts)
	}
	// storeNow must not crash either.
	q.storeNow("BOOM2", &waE2E.HistorySyncNotification{SyncType: waE2E.HistorySyncType_RECENT.Enum()})
}

// Chat chunks wait while a setup chunk (names, LID mappings) is pending, but
// not behind an on-demand page or a setup chunk held back after a failure.
func TestHistoryQueuePacedWaitsForSetup(t *testing.T) {
	s := newHistoryQueueStore(t)
	if err := ensureHistoryQueueColumns(s); err != nil {
		t.Fatal(err)
	}
	saveChunk(t, s, "R1", waE2E.HistorySyncType_RECENT, 1)
	saveChunk(t, s, "OD", waE2E.HistorySyncType_ON_DEMAND, 0)
	saveChunk(t, s, "PN", waE2E.HistorySyncType_PUSH_NAME, 0)
	now := time.Now()
	if c, _, _ := nextHistoryChunk(s, now, false); c != nil {
		t.Fatalf("paced chunk %s handed out while PUSH_NAME is pending", c.ID)
	}
	// The push-name chunk fails and is held back: chat chunks go ahead.
	if err := markHistoryChunkAttempt(s, "PN", "timeout", false, 0); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := nextHistoryChunk(s, now, false); c == nil || c.ID != "R1" {
		t.Fatalf("next = %+v, want R1 once setup is held back (ON_DEMAND must not block)", c)
	}
}
