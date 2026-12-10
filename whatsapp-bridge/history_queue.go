package main

// Paced history sync.
//
// At pairing the phone uploads its history as a series of encrypted chunks
// and sends a HISTORY_SYNC_NOTIFICATION for each one. whatsmeow would
// download and store every chunk the moment its notification arrives, so a
// busy account pulled hundreds of MB and wrote tens of thousands of rows in a
// few minutes. The client now runs with ManualHistorySyncDownload: whatsmeow
// still acknowledges each notification to the phone straight away (so the
// phone's upload is unchanged), and this queue downloads and stores the
// chunks itself, bit by bit.
//
//   - Small setup chunks (bootstrap, push names, status, non-blocking data,
//     "no history" markers) and on-demand pages are stored as soon as they
//     arrive, by their own worker: the setup chunks carry contact names and
//     LID mappings everything else relies on, and an on-demand request is
//     waiting for its page.
//   - RECENT and FULL chunks are stored one at a time, historyChunkGap apart,
//     RECENT first so current conversations are readable before old ones.
//
// The queue is the history_sync_notifications table itself (processed_at),
// so it survives a restart or redeploy. Chunks stay downloadable on
// WhatsApp's servers for weeks, far longer than the queue takes to drain.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// historyChunkGap is the pause between two RECENT/FULL chunk downloads.
	historyChunkGap = 30 * time.Second
	// historyMaxAttempts is how often a failing chunk is tried before it is
	// given up on (it stays in the table, so /api/history-replay can still
	// fetch it later).
	historyMaxAttempts = 6
	// historyRetryDelay is the wait after a chunk's first failure; it doubles
	// with every further failure (2, 4, 8, 16, 32 min: about an hour in all).
	historyRetryDelay = 2 * time.Minute
	// historyIdlePoll is how often a worker looks at the table when nothing
	// woke it, as a safety net for a missed wake-up.
	historyIdlePoll = time.Minute
)

// historyUrgentTypes are stored as soon as they arrive, without pacing.
var historyUrgentTypes = map[string]bool{
	"INITIAL_BOOTSTRAP":     true,
	"INITIAL_STATUS_V3":     true,
	"PUSH_NAME":             true,
	"NON_BLOCKING_DATA":     true,
	"ON_DEMAND":             true,
	"NO_HISTORY":            true,
	"MESSAGE_ACCESS_STATUS": true,
}

// isUrgentChunk says whether a chunk skips pacing.
func isUrgentChunk(syncType string, n *waE2E.HistorySyncNotification) bool {
	return historyUrgentTypes[syncType] || n.InitialHistBootstrapInlinePayload != nil
}

// ensureHistoryQueueColumns adds the queue columns to history_sync_notifications
// and reports whether the queue can be used. Rows that were saved before the
// queue existed were already stored by whatsmeow's automatic download, so they
// are marked done in the same transaction that adds the columns; otherwise
// every number would re-download its whole pairing upload on the deploy that
// ships this. DDL is transactional on both Postgres and SQLite, so a failure
// leaves no half-migrated table behind.
func ensureHistoryQueueColumns(store *MessageStore) error {
	// last_error is added last: when it exists, the whole migration committed.
	if _, err := store.db.Exec(`SELECT processed_at, attempts, retry_after, last_error FROM history_sync_notifications LIMIT 0`); err == nil {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`ALTER TABLE history_sync_notifications ADD COLUMN processed_at TIMESTAMP`,
		`ALTER TABLE history_sync_notifications ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE history_sync_notifications ADD COLUMN retry_after TIMESTAMP`,
		`ALTER TABLE history_sync_notifications ADD COLUMN last_error TEXT`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE history_sync_notifications SET processed_at = received_at WHERE processed_at IS NULL`); err != nil {
		return err
	}
	return tx.Commit()
}

// queuedChunk is one history notification waiting to be stored.
type queuedChunk struct {
	ID       string
	SyncType string
	Chunk    int
	Attempts int
	Notif    *waE2E.HistorySyncNotification
}

// nextHistoryChunk returns the next due chunk of one class (urgent or paced),
// or nil when none is due. retryAt is the earliest time a held-back failed
// chunk of that class becomes due again (zero when none).
func nextHistoryChunk(store *MessageStore, now time.Time, urgent bool) (next *queuedChunk, retryAt time.Time, err error) {
	rows, err := store.db.Query(`SELECT id, sync_type, chunk_order, attempts, retry_after, notification
		FROM history_sync_notifications WHERE processed_at IS NULL ORDER BY received_at, chunk_order`)
	if err != nil {
		return nil, time.Time{}, err
	}
	var pending []queuedChunk
	var unreadable []string
	setupPending := false // a due setup chunk (not ON_DEMAND) is still waiting
	for rows.Next() {
		var c queuedChunk
		var chunk, attempts *int64
		var retry *time.Time
		var raw string
		if err := rows.Scan(&c.ID, &c.SyncType, &chunk, &attempts, &retry, &raw); err != nil {
			rows.Close()
			return nil, time.Time{}, err
		}
		if chunk != nil {
			c.Chunk = int(*chunk)
		}
		if attempts != nil {
			c.Attempts = int(*attempts)
		}
		var n waE2E.HistorySyncNotification
		if err := protojson.Unmarshal([]byte(raw), &n); err != nil {
			unreadable = append(unreadable, c.ID)
			continue
		}
		c.Notif = &n
		chunkUrgent := isUrgentChunk(c.SyncType, &n)
		if chunkUrgent && c.SyncType != "ON_DEMAND" && (retry == nil || !retry.After(now)) {
			setupPending = true
		}
		if chunkUrgent != urgent {
			continue
		}
		if retry != nil && retry.After(now) {
			if retryAt.IsZero() || retry.Before(retryAt) {
				retryAt = *retry
			}
			continue
		}
		pending = append(pending, c)
	}
	err = rows.Err()
	rows.Close() // before any write: SQLite stores may run on one connection
	if err != nil {
		return nil, time.Time{}, err
	}
	for _, id := range unreadable {
		slog.Warn("history queue: unreadable notification, skipping", "id", id)
		_ = markHistoryChunk(store, id, "unreadable notification", true)
	}
	if len(pending) == 0 {
		return nil, retryAt, nil
	}
	if !urgent && setupPending {
		// Chat chunks need the contact names and LID mappings the setup
		// chunks carry; the urgent worker wakes us when it has stored one.
		return nil, retryAt, nil
	}
	if urgent {
		return &pending[0], retryAt, nil
	}
	// RECENT before FULL before anything else, oldest first within each.
	for _, typ := range []string{"RECENT", "FULL"} {
		for i := range pending {
			if pending[i].SyncType == typ {
				return &pending[i], retryAt, nil
			}
		}
	}
	return &pending[0], retryAt, nil
}

// markHistoryChunk records the outcome of one attempt. done=true takes the
// chunk off the queue (stored, or given up on); otherwise it is held back,
// historyRetryDelay doubled for every earlier failure.
func markHistoryChunk(store *MessageStore, id, errText string, done bool) error {
	return markHistoryChunkAttempt(store, id, errText, done, 0)
}

func markHistoryChunkAttempt(store *MessageStore, id, errText string, done bool, attempts int) error {
	now := time.Now().UTC()
	var lastErr any
	if errText != "" {
		lastErr = errText
	}
	var err error
	if done {
		_, err = store.db.Exec(pgPlaceholders(`UPDATE history_sync_notifications
			SET processed_at = ?, attempts = attempts + 1, last_error = ?, retry_after = NULL WHERE id = ?`), now, lastErr, id)
	} else {
		delay := historyRetryDelay << min(attempts, 10)
		_, err = store.db.Exec(pgPlaceholders(`UPDATE history_sync_notifications
			SET attempts = attempts + 1, last_error = ?, retry_after = ? WHERE id = ?`), lastErr, now.Add(delay), id)
	}
	if err != nil {
		slog.Warn("history queue: failed to update chunk", "id", id, "err", err)
	}
	return err
}

// markHistoryChunksDone takes the given chunks off the queue without storing
// them (they were stored by a replay).
func markHistoryChunksDone(store *MessageStore, ids []string) {
	for _, id := range ids {
		if _, err := store.db.Exec(pgPlaceholders(`UPDATE history_sync_notifications SET processed_at = ? WHERE id = ? AND processed_at IS NULL`),
			time.Now().UTC(), id); err != nil {
			slog.Warn("history queue: failed to mark replayed chunk", "id", id, "err", err)
		}
	}
}

// forgetPendingHistory drops every chunk still waiting, after the session is
// logged out: a re-pair may be a different phone, whose store must not get
// the old account's chats. The rows stay, so a replay can still use them.
func forgetPendingHistory(store *MessageStore) {
	res, err := store.db.Exec(pgPlaceholders(`UPDATE history_sync_notifications SET processed_at = ?, last_error = ? WHERE processed_at IS NULL`),
		time.Now().UTC(), "dropped at logout")
	if err != nil {
		slog.Warn("history queue: failed to drop pending chunks at logout", "err", err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Info("history queue: dropped pending chunks at logout", "count", n)
	}
}

// historyQueue drains the saved notifications in the background with two
// workers: one for urgent chunks, one for paced chunks.
type historyQueue struct {
	client *whatsmeow.Client
	store  *MessageStore
	wake   [2]chan struct{} // [0] paced, [1] urgent
	once   sync.Once

	// download stores one chunk; replaced in tests.
	download func(ctx context.Context, c *queuedChunk) error
	// ready says whether chunks can be downloaded now; replaced in tests.
	ready func() bool
	// lastPaced is when the last paced chunk was downloaded (paced worker only).
	lastPaced time.Time
}

func newHistoryQueue(client *whatsmeow.Client, store *MessageStore) *historyQueue {
	q := &historyQueue{client: client, store: store}
	q.wake[0] = make(chan struct{}, 1)
	q.wake[1] = make(chan struct{}, 1)
	q.download = q.downloadAndStore
	q.ready = func() bool { return client.Store.ID != nil && client.IsLoggedIn() }
	return q
}

// notify wakes both workers after a new notification was saved.
func (q *historyQueue) notify() {
	for _, ch := range q.wake {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// start runs the workers once per process.
func (q *historyQueue) start() {
	q.once.Do(func() {
		go q.run(false)
		go q.run(true)
	})
}

func (q *historyQueue) run(urgent bool) {
	wake := q.wake[0]
	if urgent {
		wake = q.wake[1]
	}
	for {
		wait := q.step(time.Now(), urgent)
		if wait <= 0 {
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// step stores at most one chunk of the given class and returns how long to
// wait before the next look at the queue (0: look again at once).
func (q *historyQueue) step(now time.Time, urgent bool) time.Duration {
	if !q.ready() {
		// Logged out or disconnected: a download would fail and use up the
		// chunk's attempts. The connect wakes nothing, so poll.
		return 5 * time.Second
	}
	if !urgent && !q.lastPaced.IsZero() {
		if gap := historyChunkGap - now.Sub(q.lastPaced); gap > 0 {
			return gap
		}
	}
	c, retryAt, err := nextHistoryChunk(q.store, now, urgent)
	if err != nil {
		slog.Warn("history queue: load failed", "err", err)
		return historyIdlePoll
	}
	if c == nil {
		wait := historyIdlePoll
		if !retryAt.IsZero() && retryAt.Sub(now) < wait {
			wait = max(retryAt.Sub(now), time.Second)
		}
		return wait
	}

	if !urgent {
		q.lastPaced = now
	}
	err = q.safeDownload(c)
	var markErr error
	switch {
	case err == nil:
		markErr = markHistoryChunk(q.store, c.ID, "", true)
	case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
		slog.Warn("history queue: chunk expired on WhatsApp's servers, giving up", "id", c.ID, "type", c.SyncType, "err", err)
		markErr = markHistoryChunk(q.store, c.ID, err.Error(), true)
	case c.Attempts+1 >= historyMaxAttempts:
		slog.Warn("history queue: chunk failed too often, giving up", "id", c.ID, "type", c.SyncType, "attempts", c.Attempts+1, "err", err)
		markErr = markHistoryChunk(q.store, c.ID, err.Error(), true)
	default:
		slog.Warn("history queue: chunk failed, will retry", "id", c.ID, "type", c.SyncType, "attempts", c.Attempts+1, "err", err)
		markErr = markHistoryChunkAttempt(q.store, c.ID, err.Error(), false, c.Attempts)
	}
	if markErr != nil {
		// The outcome was not recorded; don't fetch the same chunk again at once.
		return historyRetryDelay
	}
	if !urgent {
		return historyChunkGap
	}
	q.notify() // a stored setup chunk may unblock the paced worker
	return 0
}

// safeDownload runs one download with a timeout and turns a panic into an
// error. whatsmeow's own history loop recovered panics; without this, a chunk
// that panics would crash the bridge, and since it is still queued, crash it
// again on every restart.
func (q *historyQueue) safeDownload(c *queuedChunk) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("history queue: panic while storing chunk", "id", c.ID, "type", c.SyncType, "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return q.download(ctx, c)
}

// historyStoreMu serializes storing history chunks (queue workers, unsaved
// chunks, replay, automatic download). Ordering of setup chunks before chat
// chunks is not this lock's job: whatsmeow writes push names and LID mappings
// inside DownloadHistorySync, before the lock is taken, so the paced worker
// instead waits until no setup chunk is pending (nextHistoryChunk).
// ON_DEMAND pages skip it: a backfill walk waits for them with a timeout, and
// their upserts don't depend on other chunks.
var historyStoreMu sync.Mutex

// historyQueueOn is set when the queue is in use, so replay only touches the
// queue columns when they exist.
var historyQueueOn atomic.Bool

// storeHistoryChunk stores one downloaded chunk under historyStoreMu; the lock
// is released even if storing panics.
func storeHistoryChunk(client *whatsmeow.Client, store *MessageStore, hs *events.HistorySync) {
	if hs.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
		handleHistorySync(client, store, hs, client.Log)
		return
	}
	historyStoreMu.Lock()
	defer historyStoreMu.Unlock()
	handleHistorySync(client, store, hs, client.Log)
}

// downloadAndStore does what whatsmeow's automatic history handler does for
// one notification: download, store, then delete the upload from the server.
func (q *historyQueue) downloadAndStore(ctx context.Context, c *queuedChunk) error {
	hs, err := q.client.DownloadHistorySync(ctx, c.Notif, true)
	if err != nil {
		return err
	}
	slog.Info("history queue: storing chunk", "id", c.ID, "type", c.SyncType, "chunk", c.Chunk, "conversations", len(hs.GetConversations()))
	storeHistoryChunk(q.client, q.store, &events.HistorySync{Data: hs, Notification: c.Notif})
	if c.Notif.GetDirectPath() != "" {
		if err := q.client.DeleteMedia(ctx, whatsmeow.MediaHistory, c.Notif.GetDirectPath(), c.Notif.GetFileEncSHA256(), c.Notif.GetEncHandle()); err != nil {
			slog.Warn("history queue: failed to delete history upload from server", "id", c.ID, "err", err)
		}
	}
	return nil
}

// storeNow stores a chunk whose notification could not be saved to the
// queue, so it is not lost (it would never be acknowledged again).
func (q *historyQueue) storeNow(id string, notif *waE2E.HistorySyncNotification) {
	c := &queuedChunk{ID: id, SyncType: notif.GetSyncType().String(), Chunk: int(notif.GetChunkOrder()), Notif: notif}
	if err := q.safeDownload(c); err != nil {
		slog.Warn("history queue: unsaved chunk failed to store", "id", id, "type", c.SyncType, "err", err)
	}
}
