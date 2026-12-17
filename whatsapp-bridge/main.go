package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"log/slog"
	"math"
	"math/rand"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // embed the IANA zoneinfo DB so BRIDGE_TZ works on bare alpine
	"unicode"
	"whatsapp-bridge/auth"
	"whatsapp-bridge/config"
	bridgelogger "whatsapp-bridge/logger"
	"whatsapp-bridge/wastate"

	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/socket"

	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"
	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"bytes"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type MessageInteraction struct {
	Timestamp time.Time `json:"timestamp"`
	Sender    string    `json:"sender"`
	Content   string    `json:"content"`
	IsFromMe  bool      `json:"is_from_me"`
	ChatJID   string    `json:"chat_jid"`
	ID        string    `json:"id"`
	ChatName  string    `json:"chat_name,omitempty"`
	MediaType string    `json:"media_type,omitempty"`
	// Set when the message is a reply: the quoted message's ID, its author
	// JID, and the short preview stored when the reply arrived.
	QuotedMessageID string `json:"quoted_message_id,omitempty"`
	QuotedSender    string `json:"quoted_sender,omitempty"`
	QuotedContent   string `json:"quoted_content,omitempty"`
	// The received file's verdict (filescan.go); empty for text and unchecked media.
	ScanStatus string `json:"scan_status,omitempty"`
	ScanReason string `json:"scan_reason,omitempty"`
}

// setQuote fills the reply fields from a row's nullable quoted_* columns.
func (m *MessageInteraction) setQuote(id, sender, content sql.NullString) {
	m.QuotedMessageID, m.QuotedSender, m.QuotedContent = id.String, sender.String, content.String
}

// setScan fills the file verdict from a row's nullable scan_* columns.
func (m *MessageInteraction) setScan(status, reason sql.NullString) {
	m.ScanStatus, m.ScanReason = status.String, reason.String
}

type Chat struct {
	JID             string    `json:"jid"`
	Name            string    `json:"name,omitempty"`
	LastMessageTime time.Time `json:"last_message_time,omitempty"`
	LastMessage     string    `json:"last_message,omitempty"`
	LastSender      string    `json:"last_sender,omitempty"`
	LastIsFromMe    bool      `json:"last_is_from_me,omitempty"`
	UnreadCount     int       `json:"unread_count"`
}

func (c *Chat) IsGroup() bool {
	return strings.HasSuffix(c.JID, "@g.us")
}

type Contact struct {
	PhoneNumber string `json:"phone_number"`
	Name        string `json:"name,omitempty"`
	Username    string `json:"username,omitempty"`
	JID         string `json:"jid"`
}

type MessageContext struct {
	Message MessageInteraction   `json:"message"`
	Before  []MessageInteraction `json:"before"`
	After   []MessageInteraction `json:"after"`
}

type ListMessagesParams struct {
	After, Before     string
	SenderPhoneNumber *string
	ChatJid           *string
	Query             *string
	Limit, Page       int
	IncludeContext    bool
	ContextBefore     int
	ContextAfter      int
}

type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

type MessageStore struct {
	db *sql.DB
	// contactsDB holds whatsmeow's own tables (whatsmeow_contacts etc.).
	// With Postgres it is the same database as db; with SQLite whatsmeow
	// keeps them in a separate file, store/whatsapp.db, opened read-only.
	contactsDB *sql.DB
}

var isPostgres = false

// passkeyState holds the in-flight WhatsApp "Shortcake" passkey linking handshake
// for this bridge's single client. The challenge arrives via events.PairPasskeyRequest,
// is relayed to a browser (which runs navigator.credentials.get on a whatsapp.com
// origin), and the resulting assertion is posted back to /auth/passkey-response.
var passkeyState = struct {
	mu      sync.Mutex
	request *types.WebAuthnPublicKey
	code    string
	skipUX  bool
	errMsg  string
}{}

// displayLoc is the timezone used when rendering timestamps in API responses
// (chat last-message times, message timestamps). DB rows are stored UTC-labeled,
// so MCP/HTTP clients would otherwise see UTC; we convert to this zone so the
// wall-clock and the RFC3339 offset reflect local time. Override with BRIDGE_TZ
// (IANA name, e.g. "Asia/Singapore"); defaults to Asia/Kuala_Lumpur. Falls back
// to UTC if the name can't be loaded. The zoneinfo DB is embedded via the
// time/tzdata import, so this works without OS tzdata on alpine.
var displayLoc = func() *time.Location {
	name := os.Getenv("BRIDGE_TZ")
	if name == "" {
		name = "Asia/Kuala_Lumpur"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		slog.Warn("invalid BRIDGE_TZ, falling back to UTC", "tz", name, "err", err)
		return time.UTC
	}
	return loc
}()

// trimIdlePool keeps a quiet bridge from pinning Postgres connections. Every
// number runs its own bridge with two pools (message store + session store), and
// database/sql's default of two idle connections each held ~3.3 server
// connections per line even when nothing was happening, which is what caps how
// many lines one Postgres can serve. Busy lines are unaffected: the number of
// OPEN connections stays unlimited, because whatsmeow can query outside a
// transaction it is holding and a hard cap could deadlock it.
func trimIdlePool(db *sql.DB) {
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)
}

func openDatabase(dbName string) (*sql.DB, error) {
	if val, ok := os.LookupEnv("IS_POSTGRES"); ok && strings.ToLower(val) == "true" {
		cfg, err := config.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("missing environment variable")
		}
		isPostgres = cfg.DB.IsPostgres

		connStr := fmt.Sprintf("postgresql://%s:%s@%s:%s/%s?sslmode=disable",
			cfg.DB.User, cfg.DB.Pass, cfg.DB.Host, cfg.DB.Port, dbName)
		log.Println("Connecting to postgres")
		db, err := sql.Open("postgres", connStr)
		if err != nil {
			return nil, err
		}
		trimIdlePool(db)
		return db, nil
	}

	// Fallback to SQLite
	log.Println("Connecting to sqlite3")
	// mattn/go-sqlite3 reads _busy_timeout and _journal_mode; the _pragma=...
	// form belongs to another driver and was silently ignored.
	return sql.Open("sqlite3",
		"file:store/messages.db?_foreign_keys=on&_busy_timeout=5000&_journal_mode=WAL")
}

// validateMediaPath sanitize media path
// documentMimeTypes pins the MIME of the document formats people actually send,
// keyed by lowercase extension. The Go registry is thin on Office formats and
// varies by machine, so the common ones are spelled out here.
var documentMimeTypes = map[string]string{
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".xlsm": "application/vnd.ms-excel.sheet.macroEnabled.12",
	".xls":  "application/vnd.ms-excel",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".doc":  "application/msword",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".ppt":  "application/vnd.ms-powerpoint",
	".pdf":  "application/pdf",
	".csv":  "text/csv",
	".txt":  "text/plain",
	".json": "application/json",
	".zip":  "application/zip",
}

func validateMediaPath(mediaPath string) (string, error) {
	if mediaPath == "" {
		return "", fmt.Errorf("empty media path")
	}

	// Allowed media directory
	baseDir := "./media"

	absBaseDir, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}

	// Reject absolute paths
	if filepath.IsAbs(mediaPath) {
		return "", fmt.Errorf("absolute paths are not allowed")
	}

	// Clean traversal sequences
	cleanPath := filepath.Clean(mediaPath)

	fullPath := filepath.Join(absBaseDir, cleanPath)

	absPath, err := filepath.Abs(fullPath)
	if err != nil {
		return "", err
	}

	// Ensure resolved path stays inside media directory
	if !strings.HasPrefix(absPath, absBaseDir+string(os.PathSeparator)) &&
		absPath != absBaseDir {
		return "", fmt.Errorf("path traversal detected")
	}

	return absPath, nil
}

// openContactsDB returns the database that holds whatsmeow's tables.
func openContactsDB(db *sql.DB) (*sql.DB, error) {
	if isPostgres {
		return db, nil
	}
	return sql.Open("sqlite3", "file:store/whatsapp.db?mode=ro&_busy_timeout=5000")
}

// NewMessageStore Initialize message store
func NewMessageStore() (*MessageStore, error) {
	if err := os.MkdirAll("store", 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	db, err := openDatabase("whatsapp")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	val, ok := os.LookupEnv("IS_POSTGRES")

	var blobType string
	if ok && strings.ToLower(val) == "true" {
		blobType = "BYTEA"
	} else {
		blobType = "BLOB"
	}

	_, err = db.Exec(fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP,
			unread_count INTEGER NOT NULL DEFAULT 0
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key %s,
			file_sha256 %s,
			file_enc_sha256 %s,
			file_length INTEGER,
			quoted_message_id TEXT,
			quoted_sender TEXT,
			quoted_content TEXT,
			is_forwarded BOOLEAN NOT NULL DEFAULT FALSE,
			delivered_at TIMESTAMP,
			read_at TIMESTAMP,
			failed_at TIMESTAMP,
			failure_reason TEXT,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);

		-- Reactions attach to a target message (one per sender per message; an
		-- empty reaction text means the sender removed theirs). Kept in the
		-- bridge's own store so the MCP /messages output can show them — the
		-- manager's Postgres reactions table is a separate store the MCP can't read.
		CREATE TABLE IF NOT EXISTS reactions (
			chat_jid TEXT,
			msg_id TEXT,
			sender TEXT,
			emoji TEXT,
			timestamp TIMESTAMP,
			PRIMARY KEY (msg_id, sender)
		);

		-- RSVPs to WhatsApp events (see events.go): one answer per person per
		-- event, the latest replacing earlier ones. msg_id is the event's ID.
		CREATE TABLE IF NOT EXISTS event_responses (
			chat_jid TEXT,
			msg_id TEXT,
			sender TEXT,
			response TEXT,
			extra_guests INTEGER NOT NULL DEFAULT 0,
			timestamp TIMESTAMP,
			PRIMARY KEY (msg_id, sender)
		);

		-- Each event's last known details (base64 EventMessage protobuf), so an
		-- edit or cancellation from this line can resend the whole event (see
		-- event_edit.go).
		CREATE TABLE IF NOT EXISTS event_messages (
			msg_id TEXT PRIMARY KEY,
			chat_jid TEXT,
			data TEXT NOT NULL,
			-- invite: sent from a phone as an EventInviteMessage (cover picture,
			-- hosted event) rather than a plain EventMessage.
			invite BOOLEAN NOT NULL DEFAULT FALSE,
			cover TEXT
		);

		-- WhatsApp Business chat labels (app-state LabelEdit / LabelAssociationChat).
		-- Read-only mirror for the manager UI; applied on the phone, synced here.
		CREATE TABLE IF NOT EXISTS wa_labels (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			color INTEGER NOT NULL DEFAULT 0,
			deleted BOOLEAN NOT NULL DEFAULT FALSE
		);
		CREATE TABLE IF NOT EXISTS wa_chat_labels (
			chat_jid TEXT NOT NULL,
			label_id TEXT NOT NULL,
			PRIMARY KEY (chat_jid, label_id)
		);

		-- WhatsApp @usernames. whatsmeow receives them (contact app-state, history
		-- sync) but its whatsmeow_contacts table has no column for them.
		CREATE TABLE IF NOT EXISTS contact_usernames (
			jid TEXT PRIMARY KEY,
			username TEXT NOT NULL
		);

		-- A revoke can arrive before the message it deletes (pairing history is
		-- still downloading). It is kept here, with its author, and applied when
		-- that message is stored.
		CREATE TABLE IF NOT EXISTS pending_revokes (
			id TEXT,
			chat_jid TEXT,
			is_from_me BOOLEAN NOT NULL,
			senders TEXT NOT NULL,
			revoked_at TIMESTAMP NOT NULL,
			PRIMARY KEY (id, chat_jid, is_from_me, senders)
		);
		CREATE INDEX IF NOT EXISTS pending_revokes_revoked_at_idx ON pending_revokes (revoked_at);
	`, blobType, blobType, blobType))
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}
	if err := ensureScheduledTable(db, blobType); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create scheduled_messages table: %v", err)
	}

	// Migrate pre-existing stores whose chats table predates unread_count.
	// CREATE TABLE IF NOT EXISTS above is a no-op on an existing table, so add
	// the column explicitly; ignore the error when it already exists (SQLite
	// has no ADD COLUMN IF NOT EXISTS).
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE chats ADD COLUMN IF NOT EXISTS unread_count INTEGER NOT NULL DEFAULT 0`)
	} else {
		_, _ = db.Exec(`ALTER TABLE chats ADD COLUMN unread_count INTEGER NOT NULL DEFAULT 0`)
	}

	// event_messages gained invite/cover after it first shipped in test builds.
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE event_messages ADD COLUMN IF NOT EXISTS invite BOOLEAN NOT NULL DEFAULT FALSE`)
		_, _ = db.Exec(`ALTER TABLE event_messages ADD COLUMN IF NOT EXISTS cover TEXT`)
	} else {
		_, _ = db.Exec(`ALTER TABLE event_messages ADD COLUMN invite BOOLEAN NOT NULL DEFAULT FALSE`)
		_, _ = db.Exec(`ALTER TABLE event_messages ADD COLUMN cover TEXT`)
	}

	// Soft-delete (revoke) and edit-timestamp columns so revokes/edits leave a
	// tombstone instead of dropping the row — keeps history a complete feed.
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMP`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS edited_at TIMESTAMP`)
	} else {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN deleted_at TIMESTAMP`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN edited_at TIMESTAMP`)
	}

	// Reply/quote context columns so a quoted message can be shown above the
	// reply (StanzaID + participant + a text preview of the quoted message).
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS quoted_message_id TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS quoted_sender TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS quoted_content TEXT`)
	} else {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN quoted_message_id TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN quoted_sender TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN quoted_content TEXT`)
	}

	// Forwarded marker so a "Forwarded" label can be shown above a message that
	// was forwarded (incoming or sent by us) — mirrors WhatsApp's chain-forward
	// indicator. Defaults FALSE for pre-existing rows.
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS is_forwarded BOOLEAN NOT NULL DEFAULT FALSE`)
	} else {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN is_forwarded BOOLEAN NOT NULL DEFAULT 0`)
	}

	// Delivery-receipt stamps: set as the recipient's receipts arrive for our
	// outgoing messages (see the *events.Receipt handler), so the board can render
	// WhatsApp's tick states (delivered_at = double grey, read_at = double blue).
	// NULL for pre-existing rows and for incoming messages.
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS delivered_at TIMESTAMP`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS read_at TIMESTAMP`)
	} else {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN delivered_at TIMESTAMP`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN read_at TIMESTAMP`)
	}

	// Failed-delivery columns so the manager's MSG_COLS read path (which selects
	// failed_at/failure_reason) never errors on a bridge schema. Only Cloud API
	// numbers ever stamp these; on bridge numbers they simply stay NULL.
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS failed_at TIMESTAMP`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS failure_reason TEXT`)
	} else {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN failed_at TIMESTAMP`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN failure_reason TEXT`)
	}

	// The media's own CDN path from the message (or a media retry's re-upload
	// path once it has been verified to decrypt). Downloads use it before a path
	// derived from url, which can carry an earlier upload's expired token.
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS direct_path TEXT`)
	} else {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN direct_path TEXT`)
	}

	// Received-file verdict (see filescan.go). scan_status/scan_reason start
	// from the name and hash when the message arrives; scanned_at is stamped
	// once the downloaded bytes have been checked.
	if isPostgres {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS scan_status TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS scan_reason TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN IF NOT EXISTS scanned_at TIMESTAMP`)
	} else {
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN scan_status TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN scan_reason TEXT`)
		_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN scanned_at TIMESTAMP`)
	}

	// Copies of one file share its verdict by file_sha256 (recordPreScan,
	// SaveFileScan). On Postgres the index is built CONCURRENTLY in the
	// background so a big store never holds up startup or blocks inserts.
	if isPostgres {
		go func() {
			if _, err := db.Exec(`CREATE INDEX CONCURRENTLY IF NOT EXISTS messages_file_sha256_idx ON messages (file_sha256) WHERE file_sha256 IS NOT NULL`); err != nil {
				slog.Warn("could not create file_sha256 index", "error", err)
			}
		}()
	} else {
		_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS messages_file_sha256_idx ON messages (file_sha256)`)
	}

	contactsDB, err := openContactsDB(db)
	if err != nil {
		return nil, fmt.Errorf("failed to open contacts database: %v", err)
	}

	return &MessageStore{db: db, contactsDB: contactsDB}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	if store.contactsDB != nil && store.contactsDB != store.db {
		_ = store.contactsDB.Close()
	}
	return store.db.Close()
}

// StoreReaction upserts a sender's reaction emoji on a target message.
func (store *MessageStore) StoreReaction(chatJID, msgID, sender, emoji string, ts time.Time) error {
	if isPostgres {
		_, err := store.db.Exec(
			`INSERT INTO reactions (chat_jid, msg_id, sender, emoji, timestamp)
             VALUES ($1, $2, $3, $4, $5)
             ON CONFLICT (msg_id, sender) DO UPDATE SET
                emoji = EXCLUDED.emoji,
                timestamp = EXCLUDED.timestamp`,
			chatJID, msgID, sender, emoji, ts,
		)
		return err
	}
	_, err := store.db.Exec(
		`INSERT INTO reactions (chat_jid, msg_id, sender, emoji, timestamp) VALUES (?, ?, ?, ?, ?)
         ON CONFLICT(msg_id, sender) DO UPDATE SET
            emoji = excluded.emoji,
            timestamp = excluded.timestamp`,
		chatJID, msgID, sender, emoji, ts,
	)
	return err
}

// DeleteReaction removes a sender's reaction from a message (reaction cleared).
func (store *MessageStore) DeleteReaction(msgID, sender string) error {
	q := "DELETE FROM reactions WHERE msg_id = ? AND sender = ?"
	if isPostgres {
		q = "DELETE FROM reactions WHERE msg_id = $1 AND sender = $2"
	}
	_, err := store.db.Exec(q, msgID, sender)
	return err
}

// UpdateMessageContent rewrites a stored message's text — used when an edit
// (protocol MESSAGE_EDIT) arrives for an earlier message.
func (store *MessageStore) UpdateMessageContent(chatJID, msgID, content string) error {
	q := "UPDATE messages SET content = ?, edited_at = CURRENT_TIMESTAMP WHERE id = ? AND chat_jid = ?"
	if isPostgres {
		q = "UPDATE messages SET content = $1, edited_at = now() WHERE id = $2 AND chat_jid = $3"
	}
	_, err := store.db.Exec(q, content, msgID, chatJID)
	return err
}

// DeleteMessage soft-deletes a stored message on revoke — the row is kept with
// deleted_at set so history stays a complete change feed (readers may hide it).
func (store *MessageStore) DeleteMessage(chatJID, msgID string) error {
	q := "UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ? AND chat_jid = ?"
	if isPostgres {
		q = "UPDATE messages SET deleted_at = now() WHERE id = $1 AND chat_jid = $2"
	}
	_, err := store.db.Exec(q, msgID, chatJID)
	return err
}

// The message ID in an edit or revoke is chosen by whoever sends it, and the
// payload is end-to-end encrypted, so the server cannot check it. Received
// edits and revokes therefore only touch a row its author sent: the account's
// own rows for its own devices (fromMe), otherwise rows whose sender is one of
// senders (the normalized and raw forms, so a LID/phone mapping learned in
// between still matches). They report whether a row changed.

// UpdateOwnMessageContent applies a received edit to the author's own row.
func (store *MessageStore) UpdateOwnMessageContent(chatJID, msgID string, fromMe bool, senders []string, content string) (bool, error) {
	q, args := authorScopedUpdate("content = ?, edited_at = CURRENT_TIMESTAMP", "content = $1, edited_at = now()", chatJID, msgID, fromMe, senders)
	return store.execChanged(q, append([]any{content}, args...)...)
}

// DeleteOwnMessage applies a received revoke to the author's own row.
func (store *MessageStore) DeleteOwnMessage(chatJID, msgID string, fromMe bool, senders []string) (bool, error) {
	q, args := authorScopedUpdate("deleted_at = CURRENT_TIMESTAMP", "deleted_at = now()", chatJID, msgID, fromMe, senders)
	return store.execChanged(q, args...)
}

// authorScopedUpdate builds "UPDATE messages SET <set> WHERE id AND chat_jid
// AND <author>"; the Postgres SET clause takes $1 when the caller prepends a
// value, and the WHERE placeholders are numbered after it.
func authorScopedUpdate(setSQLite, setPG, chatJID, msgID string, fromMe bool, senders []string) (string, []any) {
	args := []any{msgID, chatJID, fromMe}
	where := "id = ? AND chat_jid = ? AND is_from_me = ?"
	if !fromMe && len(senders) == 0 {
		where += " AND 1 = 0"
	} else if !fromMe {
		where += " AND sender IN (" + strings.TrimSuffix(strings.Repeat("?,", len(senders)), ",") + ")"
		for _, s := range senders {
			args = append(args, s)
		}
	}
	if !isPostgres {
		return "UPDATE messages SET " + setSQLite + " WHERE " + where, args
	}
	n := strings.Count(setPG, "$")
	for i := range args {
		where = strings.Replace(where, "?", fmt.Sprintf("$%d", n+i+1), 1)
	}
	return "UPDATE messages SET " + setPG + " WHERE " + where, args
}

func (store *MessageStore) execChanged(q string, args ...any) (bool, error) {
	res, err := store.db.Exec(q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// GetReactions returns "emoji (sender)" entries for a message, for display.
func (store *MessageStore) GetReactions(msgID string) []string {
	q := "SELECT emoji, sender FROM reactions WHERE msg_id = ? ORDER BY timestamp"
	if isPostgres {
		q = "SELECT emoji, sender FROM reactions WHERE msg_id = $1 ORDER BY timestamp"
	}
	rows, err := store.db.Query(q, msgID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var emoji, sender string
		if err := rows.Scan(&emoji, &sender); err != nil {
			continue
		}
		name := store.GetSenderName(sender)
		out = append(out, fmt.Sprintf("%s (%s)", emoji, name))
	}
	return out
}

// senderCache remembers the exact JID each recent group message arrived under
// (its key's participant, @lid in a LID-addressed group), bounded FIFO.
type senderCache struct {
	mu    sync.Mutex
	byID  map[string]types.JID
	order []string
	max   int
}

func (c *senderCache) remember(msgID string, sender types.JID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byID[msgID]; !ok {
		c.order = append(c.order, msgID)
		if len(c.order) > c.max {
			delete(c.byID, c.order[0])
			c.order = c.order[1:]
		}
	}
	c.byID[msgID] = sender
}

func (c *senderCache) lookup(msgID string) (types.JID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	j, ok := c.byID[msgID]
	return j, ok
}

var groupSenders = &senderCache{byID: map[string]types.JID{}, max: 50000}

// groupAddressing caches each group's addressing mode (phone number or LID).
// It practically never changes, and a reaction burst during a live vote must
// not cost a group-info round trip per reaction.
var groupAddressing sync.Map // types.JID -> types.AddressingMode

// reactionParticipant returns the participant a group reaction's key must
// carry. Phones match a reaction against the target's whole key, and a
// LID-addressed group keys its messages by the author's @lid — a reaction keyed
// by their phone JID is delivered but never shown. Callers (the webhook, the
// bots) only ever see the phone, so the bridge maps it back to the LID here.
// Phone-addressed groups, unknown mappings and lookup failures keep the
// sender as given.
func reactionParticipant(client *whatsmeow.Client, group types.JID, msgID string, sender types.JID) types.JID {
	// Best source: the participant the target message actually arrived under.
	// Mapping phone -> LID below can miss (mode reported as pn, or no mapping
	// in the store), and a miss is an invisible reaction.
	if raw, ok := groupSenders.lookup(msgID); ok {
		return raw
	}
	if sender.Server == types.HiddenUserServer {
		return sender
	}
	mode, ok := groupAddressing.Load(group)
	if !ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		info, err := client.GetGroupInfo(ctx, group)
		cancel()
		if err != nil || info == nil {
			slog.Warn("react: group info lookup failed; keeping phone participant", "group", group, "error", err)
			return sender
		}
		mode = info.AddressingMode
		groupAddressing.Store(group, mode)
	}
	if mode != types.AddressingModeLID || client.Store == nil || client.Store.LIDs == nil {
		slog.Info("react: group not LID-addressed; phone participant", "group", group, "mode", mode)
		return sender
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lid, err := client.Store.LIDs.GetLIDForPN(ctx, sender.ToNonAD())
	if err != nil || lid.IsEmpty() {
		slog.Warn("react: no LID mapping for sender; keeping phone participant", "group", group, "sender", sender, "error", err)
		return sender
	}
	return lid
}

// normalizeUserJID converts a LID JID (xxxx@lid) into a phone-number JID (xxxx@s.whatsapp.net)
// using the whatsmeow LID mapping store. Non-LID JIDs are returned unchanged.
func normalizeUserJID(client *whatsmeow.Client, jid types.JID) types.JID {
	if client == nil || client.Store == nil || client.Store.LIDs == nil {
		return jid
	}

	// Only normalize hidden-user server (@lid)
	if jid.Server != types.HiddenUserServer {
		return jid
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	pn, err := client.Store.LIDs.GetPNForLID(ctx, jid)
	if err != nil || pn.IsEmpty() {
		return jid
	}

	return pn
}

// groupInfoParticipant renders one member for /group-info. In LID-addressed
// groups WhatsApp often leaves PhoneNumber empty, so the number comes from our
// own LID mapping store instead; it stays "" only when that is unknown too.
func groupInfoParticipant(client *whatsmeow.Client, pp types.GroupParticipant) map[string]interface{} {
	phone := pp.PhoneNumber.User
	if phone == "" {
		for _, j := range []types.JID{pp.LID, pp.JID} {
			if j.Server != types.HiddenUserServer {
				continue
			}
			if pn := normalizeUserJID(client, j); pn.Server == types.DefaultUserServer {
				phone = pn.User
				break
			}
		}
	}
	if phone == "" && pp.JID.Server == types.DefaultUserServer {
		phone = pp.JID.User
	}
	return map[string]interface{}{
		"jid":          pp.JID.String(),
		"phone_number": phone,
		"lid":          pp.LID.String(),
		"is_admin":     pp.IsAdmin || pp.IsSuperAdmin,
		"display_name": pp.DisplayName,
	}
}

// moveLIDChatRows moves everything stored under a contact's @lid chat to their
// phone-number chat, inside the caller's transaction.
//
// The same message is often stored in both chats (history sync under one
// address, live delivery under the other), and rows are keyed by (id,
// chat_jid), so a plain UPDATE of chat_jid hits the primary key and the whole
// merge fails, on every start, leaving the contact split in two. Instead:
// the copy kept is the phone-number one, but it takes over the @lid copy's
// revoke and a newer edit, so a deleted or corrected message stays that way;
// messages only in the @lid chat move; the @lid copies left are duplicates
// and go. Business labels and reactions follow the chat.
func moveLIDChatRows(tx *sql.Tx, isPostgresDB bool, lidJID, pnJID string) error {
	// Message IDs are chosen by the sender, so a row in one chat and a row with
	// the same ID in the other are the same message only when they have the same
	// author: both ours, or both from this contact under either spelling. Only
	// such copies hand over a revoke or an edit, or are dropped as duplicates.
	users := []any{strings.TrimSuffix(lidJID, "@lid"), strings.Split(pnJID, "@")[0]}
	same := func(a, b string) string {
		return a + ".is_from_me = " + b + ".is_from_me AND (" + b + ".is_from_me OR (" +
			a + ".sender IN (?, ?) AND " + b + ".sender IN (?, ?)))"
	}
	sameArgs := append(append([]any{}, users...), users...)
	with := func(args ...any) []any {
		var out []any
		for _, a := range args {
			if a == nil {
				out = append(out, sameArgs...)
			} else {
				out = append(out, a)
			}
		}
		return out
	}
	steps := []struct {
		q    string
		args []any
	}{
		// A revoke on either copy wins.
		{`UPDATE messages SET deleted_at = (SELECT l.deleted_at FROM messages l WHERE l.chat_jid = ? AND l.id = messages.id AND ` + same("l", "messages") + `)
			WHERE chat_jid = ? AND deleted_at IS NULL
			AND EXISTS (SELECT 1 FROM messages l WHERE l.chat_jid = ? AND l.id = messages.id AND l.deleted_at IS NOT NULL AND ` + same("l", "messages") + `)`,
			with(lidJID, nil, pnJID, lidJID, nil)},
		// The later edit wins.
		{`UPDATE messages SET
				content = (SELECT l.content FROM messages l WHERE l.chat_jid = ? AND l.id = messages.id AND ` + same("l", "messages") + `),
				edited_at = (SELECT l.edited_at FROM messages l WHERE l.chat_jid = ? AND l.id = messages.id AND ` + same("l", "messages") + `)
			WHERE chat_jid = ? AND EXISTS (
				SELECT 1 FROM messages l WHERE l.chat_jid = ? AND l.id = messages.id AND l.edited_at IS NOT NULL
				AND (messages.edited_at IS NULL OR l.edited_at > messages.edited_at) AND ` + same("l", "messages") + `)`,
			with(lidJID, nil, lidJID, nil, pnJID, lidJID, nil)},
		{`UPDATE messages SET chat_jid = ? WHERE chat_jid = ? AND id NOT IN (SELECT id FROM messages WHERE chat_jid = ?)`,
			[]any{pnJID, lidJID, pnJID}},
		// A row whose ID belongs to another author's message in the phone chat
		// stays where it is (with its chat), rather than being lost or merged.
		{`DELETE FROM messages WHERE chat_jid = ? AND EXISTS (
				SELECT 1 FROM messages p WHERE p.chat_jid = ? AND p.id = messages.id AND ` + same("messages", "p") + `)`,
			with(lidJID, pnJID, nil)},
		{`UPDATE reactions SET chat_jid = ? WHERE chat_jid = ?`, []any{pnJID, lidJID}},
		{`UPDATE event_responses SET chat_jid = ? WHERE chat_jid = ?`, []any{pnJID, lidJID}},
		{`UPDATE event_messages SET chat_jid = ? WHERE chat_jid = ?`, []any{pnJID, lidJID}},
		{`UPDATE wa_chat_labels SET chat_jid = ? WHERE chat_jid = ? AND label_id NOT IN (SELECT label_id FROM wa_chat_labels WHERE chat_jid = ?)`,
			[]any{pnJID, lidJID, pnJID}},
		{`DELETE FROM wa_chat_labels WHERE chat_jid = ?`, []any{lidJID}},
	}
	for _, s := range steps {
		q := s.q
		if isPostgresDB {
			for n := 1; strings.Contains(q, "?"); n++ {
				q = strings.Replace(q, "?", "$"+strconv.Itoa(n), 1)
			}
		}
		if _, err := tx.Exec(q, s.args...); err != nil {
			return err
		}
	}
	return nil
}

// migrateLIDChatsToPhoneJIDs merges chats stored under @lid
// into their corresponding @s.whatsapp.net chats.
//
// This is idempotent and safe to run on every startup.
//
// Migration order:
//
// 1. Create/upsert PN chat
// 2. Move messages to PN chat
// 3. Delete leftover duplicate messages
// 4. Delete old LID chat
func migrateLIDChatsToPhoneJIDs(
	client *whatsmeow.Client,
	store *MessageStore,
	logger waLog.Logger,
	isPostgresDB bool,
) {
	if client == nil || store == nil || store.db == nil {
		return
	}

	db := store.db

	var query string
	arg := "%@" + types.HiddenUserServer

	if isPostgresDB {
		query = `
			SELECT jid, name, last_message_time
			FROM chats
			WHERE jid LIKE $1
		`
	} else {
		query = `
			SELECT jid, name, last_message_time
			FROM chats
			WHERE jid LIKE ?
		`
	}

	rows, err := db.Query(query, arg)
	if err != nil {
		logger.Errorf("LID migration: failed listing chats: %v", err)
		return
	}
	defer rows.Close()

	type lidChat struct {
		JID             string
		Name            string
		LastMessageTime time.Time
	}

	var chats []lidChat

	for rows.Next() {
		var c lidChat

		if err := rows.Scan(&c.JID, &c.Name, &c.LastMessageTime); err != nil {
			logger.Warnf("LID migration: scan failed: %v", err)
			continue
		}

		chats = append(chats, c)
	}

	if len(chats) == 0 {
		return
	}

	logger.Infof("LID migration: found %d @lid chats", len(chats))

	merged := 0
	skipped := 0

	for _, c := range chats {

		tx, err := db.Begin()
		if err != nil {
			logger.Warnf("LID migration: tx begin failed for %s: %v", c.JID, err)
			skipped++
			continue
		}

		lidJID, parseErr := types.ParseJID(c.JID)
		if parseErr != nil {
			logger.Warnf("LID migration: invalid jid %s: %v", c.JID, parseErr)
			_ = tx.Rollback()
			skipped++
			continue
		}

		pnJID := normalizeUserJID(client, lidJID)

		if pnJID.Server != types.DefaultUserServer {
			_ = tx.Rollback()
			skipped++
			continue
		}

		pnStr := pnJID.String()

		var upsertQuery string

		if isPostgresDB {
			upsertQuery = `
				INSERT INTO chats (jid, name, last_message_time)
				VALUES ($1, $2, $3)
				ON CONFLICT (jid)
				DO UPDATE SET
					name = COALESCE(NULLIF(chats.name, ''), EXCLUDED.name),
					last_message_time = GREATEST(
						chats.last_message_time,
						EXCLUDED.last_message_time
					)
			`
		} else {
			upsertQuery = `
				INSERT INTO chats (jid, name, last_message_time)
				VALUES (?, ?, ?)
				ON CONFLICT(jid)
				DO UPDATE SET
					name = COALESCE(NULLIF(chats.name, ''), excluded.name),
					last_message_time = MAX(
						chats.last_message_time,
						excluded.last_message_time
					)
			`
		}

		if _, err = tx.Exec(upsertQuery, pnStr, c.Name, c.LastMessageTime); err != nil {
			logger.Warnf("LID migration: upsert failed %s -> %s: %v", c.JID, pnStr, err)
			_ = tx.Rollback()
			skipped++
			continue
		}

		if err = moveLIDChatRows(tx, isPostgresDB, c.JID, pnStr); err != nil {
			logger.Warnf("LID migration: move messages failed %s -> %s: %v", c.JID, pnStr, err)
			_ = tx.Rollback()
			skipped++
			continue
		}

		var deleteChatQuery string

		// The @lid chat goes only once it is empty: moveLIDChatRows leaves rows
		// whose IDs another author used in the phone chat.
		if isPostgresDB {
			deleteChatQuery = `DELETE FROM chats WHERE jid = $1 AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = $1)`
		} else {
			deleteChatQuery = `DELETE FROM chats WHERE jid = ?1 AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = ?1)`
		}

		res, err := tx.Exec(deleteChatQuery, c.JID)
		if err != nil {
			logger.Warnf("LID migration: delete old chat failed %s: %v", c.JID, err)
			_ = tx.Rollback()
			skipped++
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			logger.Warnf("LID migration: kept %s: it holds messages whose IDs another author used in %s", c.JID, pnStr)
		}

		if err = tx.Commit(); err != nil {
			logger.Warnf("LID migration: commit failed %s: %v", c.JID, err)
			_ = tx.Rollback()
			skipped++
			continue
		}

		logger.Infof("LID migration: merged %s -> %s", c.JID, pnStr)
		merged++
	}

	logger.Infof(
		"LID migration complete: %d merged, %d skipped",
		merged,
		skipped,
	)
}

// maxFutureSkew is how far ahead of our own clock a WhatsApp-supplied timestamp
// may sit before we stop believing it. Generous enough to absorb real clock drift
// between us, the sender's phone and WhatsApp's servers; far tighter than the
// decades-off values WhatsApp occasionally emits.
const maxFutureSkew = 24 * time.Hour

// sanitizeTimestamp guards the store against nonsense timestamps from WhatsApp.
// History sync in particular has been observed handing us a fixed sentinel date
// (e.g. 2101-05-16) instead of the real send time. Such a row sorts to the top of
// every chat forever AND never ages out of retention (which prunes rows OLDER than
// the cutoff), so it is effectively immortal.
//
// We fall back to arrival time — not a guess at the true send time, just a bounded
// upper bound we actually know: the message cannot have been sent after we received
// it. A zero time gets the same treatment. `what` names the caller for the log line.
func sanitizeTimestamp(ts time.Time, what, ref string) time.Time {
	now := time.Now()
	if ts.IsZero() || ts.After(now.Add(maxFutureSkew)) {
		fmt.Printf("[store] implausible %s timestamp %s for %s — using arrival time %s\n",
			what, ts.Format(time.RFC3339), ref, now.Format(time.RFC3339))
		return now
	}
	return ts
}

// StoreChat Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	lastMessageTime = sanitizeTimestamp(lastMessageTime, "chat", jid)
	if isPostgres {
		_, err := store.db.Exec(
			`INSERT INTO chats (jid, name, last_message_time) 
         VALUES ($1, $2, $3)
         ON CONFLICT (jid) DO UPDATE SET 
            name = EXCLUDED.name,
            last_message_time = GREATEST(chats.last_message_time, EXCLUDED.last_message_time)`,
			jid, name, lastMessageTime,
		)
		return err
	}
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
         ON CONFLICT(jid) DO UPDATE SET
            name = excluded.name,
            last_message_time = MAX(chats.last_message_time, excluded.last_message_time)`,
		jid, name, lastMessageTime,
	)
	return err
}

// ChatLastMessageTime returns the chat's last_message_time, or zero when the
// chat is unknown or the lookup fails.
func (store *MessageStore) ChatLastMessageTime(jid string) time.Time {
	var t *time.Time
	if err := store.db.QueryRow(pgPlaceholders(`SELECT last_message_time FROM chats WHERE jid = ?`), jid).Scan(&t); err != nil || t == nil {
		return time.Time{}
	}
	return *t
}

// SetUnreadCount overwrites a chat's unread counter with an authoritative value
// (WhatsApp's own per-chat count from history sync, or 0 when a read receipt
// clears it).
func (store *MessageStore) SetUnreadCount(jid string, count int) error {
	q := "UPDATE chats SET unread_count = ? WHERE jid = ?"
	if isPostgres {
		q = "UPDATE chats SET unread_count = $1 WHERE jid = $2"
	}
	_, err := store.db.Exec(q, count, jid)
	return err
}

// ClearUnread zeroes a chat's unread counter and reports whether it was above
// zero. One conditional UPDATE, so of two concurrent clears only one sees true.
func (store *MessageStore) ClearUnread(jid string) (bool, error) {
	q := "UPDATE chats SET unread_count = 0 WHERE jid = ? AND unread_count > 0"
	if isPostgres {
		q = "UPDATE chats SET unread_count = 0 WHERE jid = $1 AND unread_count > 0"
	}
	res, err := store.db.Exec(q, jid)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// markReceipt stamps a receipt column (delivered_at | read_at) on our OUTGOING
// messages once the recipient's receipt arrives, so the chat UI can render the
// grey→blue tick. Scoped to is_from_me rows so an incoming message never gets a
// spurious stamp, and only stamps once (col IS NULL) — receipts are at-least-once,
// so a replay must not move the timestamp. A receipt can carry several IDs at once.
// col is a fixed caller-supplied constant, never user input, so the format is safe.
func (store *MessageStore) markReceipt(col, chatJID string, msgIDs []string, ts time.Time) error {
	q := fmt.Sprintf("UPDATE messages SET %s = ? WHERE id = ? AND chat_jid = ? AND is_from_me = ? AND %s IS NULL", col, col)
	if isPostgres {
		q = fmt.Sprintf("UPDATE messages SET %s = $1 WHERE id = $2 AND chat_jid = $3 AND is_from_me = $4 AND %s IS NULL", col, col)
	}
	for _, id := range msgIDs {
		if _, err := store.db.Exec(q, ts, id, chatJID, true); err != nil {
			return err
		}
	}
	return nil
}

// MarkDelivered stamps delivered_at (double grey tick) for our outgoing messages.
func (store *MessageStore) MarkDelivered(chatJID string, msgIDs []string, ts time.Time) error {
	return store.markReceipt("delivered_at", chatJID, msgIDs, ts)
}

// MarkRead stamps read_at (double blue "seen" tick) for our outgoing messages.
func (store *MessageStore) MarkRead(chatJID string, msgIDs []string, ts time.Time) error {
	return store.markReceipt("read_at", chatJID, msgIDs, ts)
}

// MarkUnread flags a chat as unread (at least 1) without clobbering a larger
// live count — used when the phone marks a chat as unread via app state.
func (store *MessageStore) MarkUnread(jid string) error {
	q := "UPDATE chats SET unread_count = MAX(unread_count, 1) WHERE jid = ?"
	if isPostgres {
		q = "UPDATE chats SET unread_count = GREATEST(unread_count, 1) WHERE jid = $1"
	}
	_, err := store.db.Exec(q, jid)
	return err
}

// UpsertWaLabel creates or updates a WhatsApp Business label definition.
func (store *MessageStore) UpsertWaLabel(id, name string, color int32, deleted bool) error {
	if isPostgres {
		_, err := store.db.Exec(
			`INSERT INTO wa_labels (id, name, color, deleted)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (id) DO UPDATE SET
			   name = EXCLUDED.name,
			   color = EXCLUDED.color,
			   deleted = EXCLUDED.deleted`,
			id, name, color, deleted,
		)
		return err
	}
	_, err := store.db.Exec(
		`INSERT INTO wa_labels (id, name, color, deleted) VALUES (?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   name = excluded.name,
		   color = excluded.color,
		   deleted = excluded.deleted`,
		id, name, color, deleted,
	)
	return err
}

// DeleteWaLabel soft-deletes a label and clears its chat associations.
func (store *MessageStore) DeleteWaLabel(id string) error {
	if isPostgres {
		if _, err := store.db.Exec(`UPDATE wa_labels SET deleted = TRUE WHERE id = $1`, id); err != nil {
			return err
		}
		_, err := store.db.Exec(`DELETE FROM wa_chat_labels WHERE label_id = $1`, id)
		return err
	}
	if _, err := store.db.Exec(`UPDATE wa_labels SET deleted = 1 WHERE id = ?`, id); err != nil {
		return err
	}
	_, err := store.db.Exec(`DELETE FROM wa_chat_labels WHERE label_id = ?`, id)
	return err
}

// GetWaLabel returns the current name/colour of a label (deleted ones included:
// WhatsApp expects the last known values on a delete mutation).
func (store *MessageStore) GetWaLabel(id string) (name string, color int32, deleted bool, found bool, err error) {
	q := "SELECT name, color, deleted FROM wa_labels WHERE id = ?"
	if isPostgres {
		q = "SELECT name, color, deleted FROM wa_labels WHERE id = $1"
	}
	err = store.db.QueryRow(q, id).Scan(&name, &color, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, false, nil
	}
	if err != nil {
		return "", 0, false, false, err
	}
	return name, color, deleted, true, nil
}

// NextWaLabelID picks the next free label id. WhatsApp labels use small integer
// ids; deleted rows still count so an id is never reused (reusing one would
// resurrect that label's old chat associations on other devices).
func (store *MessageStore) NextWaLabelID() (string, error) {
	rows, err := store.db.Query("SELECT id FROM wa_labels")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	max := int64(0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64); err == nil && n > max {
			max = n
		}
	}
	return strconv.FormatInt(max+1, 10), rows.Err()
}

// CountWaChatLabel reports how many chats currently carry a label.
func (store *MessageStore) CountWaChatLabel(labelID string) (int, error) {
	q := "SELECT COUNT(*) FROM wa_chat_labels WHERE label_id = ?"
	if isPostgres {
		q = "SELECT COUNT(*) FROM wa_chat_labels WHERE label_id = $1"
	}
	var n int
	err := store.db.QueryRow(q, labelID).Scan(&n)
	return n, err
}

// SetWaChatLabel adds or removes a label association on a chat.
func (store *MessageStore) SetWaChatLabel(chatJID, labelID string, labeled bool) error {
	if !labeled {
		q := "DELETE FROM wa_chat_labels WHERE chat_jid = ? AND label_id = ?"
		if isPostgres {
			q = "DELETE FROM wa_chat_labels WHERE chat_jid = $1 AND label_id = $2"
		}
		_, err := store.db.Exec(q, chatJID, labelID)
		return err
	}
	if isPostgres {
		_, err := store.db.Exec(
			`INSERT INTO wa_chat_labels (chat_jid, label_id) VALUES ($1, $2)
			 ON CONFLICT (chat_jid, label_id) DO NOTHING`,
			chatJID, labelID,
		)
		return err
	}
	_, err := store.db.Exec(
		`INSERT INTO wa_chat_labels (chat_jid, label_id) VALUES (?, ?)
		 ON CONFLICT(chat_jid, label_id) DO NOTHING`,
		chatJID, labelID,
	)
	return err
}

// IncrementUnread bumps a chat's unread counter by one for a freshly arrived
// incoming message.
func (store *MessageStore) IncrementUnread(jid string) error {
	q := "UPDATE chats SET unread_count = unread_count + 1 WHERE jid = ?"
	if isPostgres {
		q = "UPDATE chats SET unread_count = unread_count + 1 WHERE jid = $1"
	}
	_, err := store.db.Exec(q, jid)
	return err
}

// LatestIncoming returns the id and sender (normalized user part) of the most
// recent incoming message in a chat — the message to send a read receipt for so
// WhatsApp clears the chat's unread state. ok is false when the chat has no
// incoming message (nothing to mark read).
func (store *MessageStore) LatestIncoming(chatJID string) (id string, sender string, ts time.Time, ok bool) {
	q := "SELECT id, sender, timestamp FROM messages WHERE chat_jid = ? AND is_from_me = 0 ORDER BY timestamp DESC LIMIT 1"
	if isPostgres {
		q = "SELECT id, sender, timestamp FROM messages WHERE chat_jid = $1 AND is_from_me = false ORDER BY timestamp DESC LIMIT 1"
	}
	if err := store.db.QueryRow(q, chatJID).Scan(&id, &sender, &ts); err != nil {
		return "", "", time.Time{}, false
	}
	return id, sender, ts, id != ""
}


// LatestAnywhere returns the most recent stored message across all chats —
// the anchor whatsmeow now requires for on-demand history sync requests.
func (store *MessageStore) LatestAnywhere() (id, chatJID string, isFromMe bool, ts time.Time, ok bool) {
	q := "SELECT id, chat_jid, is_from_me, timestamp FROM messages ORDER BY timestamp DESC LIMIT 1"
	if err := store.db.QueryRow(q).Scan(&id, &chatJID, &isFromMe, &ts); err != nil {
		return "", "", false, time.Time{}, false
	}
	return id, chatJID, isFromMe, ts, id != ""
}

// OldestMessage returns the earliest stored message in one chat — the anchor a
// per-chat backfill hands to BuildHistorySyncRequest so the phone sends the
// page that precedes what we already hold.
func (store *MessageStore) OldestMessage(chatJID string) (id string, isFromMe bool, ts time.Time, ok bool) {
	q := "SELECT id, is_from_me, timestamp FROM messages WHERE chat_jid = ? ORDER BY timestamp ASC LIMIT 1"
	if isPostgres {
		q = "SELECT id, is_from_me, timestamp FROM messages WHERE chat_jid = $1 ORDER BY timestamp ASC LIMIT 1"
	}
	if err := store.db.QueryRow(q, chatJID).Scan(&id, &isFromMe, &ts); err != nil {
		return "", false, time.Time{}, false
	}
	return id, isFromMe, ts, id != ""
}

// StoreMessage Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64,
	quotedID, quotedSender, quotedContent string, isForwarded bool) error {
	if content == "" && mediaType == "" {
		return nil
	}

	timestamp = sanitizeTimestamp(timestamp, "message", id)

	// Rows are keyed by (id, chat_jid) only, but WhatsApp's message key also
	// carries the sender and direction, and a client chooses its own message
	// IDs. Re-storing the same message (history sync, the echo of our own send)
	// is normal; another sender reusing the ID must not replace the original.
	if prevSender, prevFromMe, ok := store.messageAuthor(id, chatJID); ok && !sameAuthor(prevSender, prevFromMe, sender, isFromMe) {
		slog.Info("ignored a message reusing another sender's message ID", "id", id, "chat", chatJID)
		return nil
	}

	// A re-store (history sync, a history replay, the echo of our own send) can
	// carry an older snapshot of the message, so it never undoes a revoke or an
	// edit already applied: deleted_at, edited_at and the receipts are left as
	// they are, and an edited or revoked row keeps its text. direct_path keeps
	// the stored value: it is either the same path from the same message, or a
	// retry re-upload path that was verified to decrypt and is fresher than the
	// message's original.
	_, err := store.db.Exec(pgPlaceholders(
		`INSERT INTO messages
    (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, quoted_message_id, quoted_sender, quoted_content, is_forwarded, direct_path)
    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    ON CONFLICT(id, chat_jid) DO UPDATE SET
    direct_path = COALESCE(messages.direct_path, EXCLUDED.direct_path),
    sender = EXCLUDED.sender,
    content = CASE WHEN messages.edited_at IS NOT NULL OR messages.deleted_at IS NOT NULL THEN messages.content ELSE EXCLUDED.content END,
    timestamp = EXCLUDED.timestamp,
    is_from_me = EXCLUDED.is_from_me,
    media_type = EXCLUDED.media_type,
    filename = EXCLUDED.filename,
    url = EXCLUDED.url,
    media_key = EXCLUDED.media_key,
    file_sha256 = EXCLUDED.file_sha256,
    file_enc_sha256 = EXCLUDED.file_enc_sha256,
    file_length = EXCLUDED.file_length,
    quoted_message_id = COALESCE(EXCLUDED.quoted_message_id, messages.quoted_message_id),
    quoted_sender = COALESCE(EXCLUDED.quoted_sender, messages.quoted_sender),
    quoted_content = COALESCE(EXCLUDED.quoted_content, messages.quoted_content),
    is_forwarded = messages.is_forwarded OR EXCLUDED.is_forwarded,
    scan_status = CASE WHEN messages.file_sha256 IS DISTINCT FROM EXCLUDED.file_sha256 THEN NULL ELSE messages.scan_status END,
    scan_reason = CASE WHEN messages.file_sha256 IS DISTINCT FROM EXCLUDED.file_sha256 THEN NULL ELSE messages.scan_reason END,
    scanned_at = CASE WHEN messages.file_sha256 IS DISTINCT FROM EXCLUDED.file_sha256 THEN NULL ELSE messages.scanned_at END`),
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, nullable(quotedID), nullable(quotedSender), nullable(quotedContent), isForwarded, nullable(directPath),
	)
	if err != nil {
		return err
	}
	if mediaType != "" {
		store.recordPreScan(id, chatJID, fileSHA256, preScanFile(mediaType, filename, fileSHA256))
	}
	store.applyPendingRevoke(id, chatJID, sender, isFromMe)
	return nil
}

// pgPlaceholders numbers a query's ? placeholders ($1, $2, ...) on Postgres.
// The query must not contain a literal '?'.
func pgPlaceholders(q string) string {
	if !isPostgres {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// savePendingRevoke keeps an author's revoke of a message not stored yet, so
// storing it later (pairing history arriving after the revoke) still hides it.
func (store *MessageStore) savePendingRevoke(chatJID, msgID string, fromMe bool, senders []string) {
	// Each revoker gets its own row, so a revoke from someone else (a member, a
	// forged one) cannot take the place of the author's.
	q := `INSERT INTO pending_revokes (id, chat_jid, is_from_me, senders, revoked_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`
	if _, err := store.db.Exec(pgPlaceholders(q), msgID, chatJID, fromMe, strings.Join(senders, ","), time.Now()); err != nil {
		slog.Warn("failed to keep a revoke for a message not stored yet", "id", msgID, "chat", chatJID, "error", err)
	}
	// Anyone can send revokes of made-up IDs; only the recent ones can still
	// meet their message, so old rows are dropped, at most once a minute.
	if now := time.Now(); now.Sub(time.Unix(pendingRevokePruned.Load(), 0)) > time.Minute {
		pendingRevokePruned.Store(now.Unix())
		_, _ = store.db.Exec(pgPlaceholders(`DELETE FROM pending_revokes WHERE revoked_at < ?`), now.Add(-pendingRevokeTTL))
	}
}

const pendingRevokeTTL = 7 * 24 * time.Hour

var pendingRevokePruned atomic.Int64

// applyPendingRevoke tombstones a just-stored message when its author revoked
// it before it arrived. Once the message is stored, live revokes find it, so
// every pending row for it is dropped.
func (store *MessageStore) applyPendingRevoke(id, chatJID, sender string, fromMe bool) {
	q := `SELECT is_from_me, senders, revoked_at FROM pending_revokes WHERE id = ? AND chat_jid = ?`
	rows, err := store.db.Query(pgPlaceholders(q), id, chatJID)
	if err != nil {
		return
	}
	var at time.Time
	found, byAuthor := false, false
	for rows.Next() {
		var pendingFromMe bool
		var senders string
		var t time.Time
		if rows.Scan(&pendingFromMe, &senders, &t) != nil {
			continue
		}
		found = true
		if pendingFromMe == fromMe && (fromMe || slices.Contains(strings.Split(senders, ","), senderUser(sender))) {
			byAuthor, at = true, t
		}
	}
	rows.Close()
	if !found {
		return
	}
	if byAuthor {
		u := `UPDATE messages SET deleted_at = ? WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL`
		if _, err := store.db.Exec(pgPlaceholders(u), at, id, chatJID); err != nil {
			slog.Warn("failed to apply an earlier revoke", "id", id, "chat", chatJID, "error", err)
			return
		}
	}
	_, _ = store.db.Exec(pgPlaceholders(`DELETE FROM pending_revokes WHERE id = ? AND chat_jid = ?`), id, chatJID)
}

// messageAuthor returns the stored sender and direction of a message, if any.
func (store *MessageStore) messageAuthor(id, chatJID string) (string, bool, bool) {
	q := `SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?`
	if isPostgres {
		q = `SELECT sender, is_from_me FROM messages WHERE id = $1 AND chat_jid = $2`
	}
	var sender sql.NullString
	var fromMe bool
	if store.db.QueryRow(q, id, chatJID).Scan(&sender, &fromMe) != nil {
		return "", false, false
	}
	return sender.String, fromMe, true
}

// sameAuthor reports whether a re-stored message comes from the author of the
// stored row. Our own messages are stored with different sender spellings
// (the API send, the phone's echo, history sync), and only our own devices
// can produce is_from_me, so direction alone decides those; for anyone else
// the bare user part must match.
func sameAuthor(prevSender string, prevFromMe bool, sender string, fromMe bool) bool {
	if prevFromMe != fromMe {
		return false
	}
	return fromMe || senderUser(prevSender) == senderUser(sender)
}

// recordPreScan stores the verdict a message arrives with. A copy of a file
// whose bytes were already checked (same file_sha256, e.g. a forwarded zip)
// takes that verdict outright; otherwise the name/hash verdict is kept. It
// never overwrites a verdict from the downloaded bytes (scanned_at set).
// A verdict also covers the file's name and media type (a script named
// invoice.pdf.js), so it is only taken from a copy with the same name and type.
func (store *MessageStore) recordPreScan(id, chatJID string, fileSHA256 []byte, s FileScan) {
	if len(fileSHA256) > 0 {
		q := pgPlaceholders(`SELECT p.scan_status, p.scan_reason, p.scanned_at FROM messages p, messages m
			WHERE m.id = ? AND m.chat_jid = ? AND p.file_sha256 = ? AND p.scanned_at IS NOT NULL
			AND p.filename IS NOT DISTINCT FROM m.filename AND p.media_type IS NOT DISTINCT FROM m.media_type
			AND NOT (p.id = m.id AND p.chat_jid = m.chat_jid) LIMIT 1`)
		var status, reason sql.NullString
		var at time.Time
		if store.db.QueryRow(q, id, chatJID, fileSHA256).Scan(&status, &reason, &at) == nil {
			u := `UPDATE messages SET scan_status = ?, scan_reason = ?, scanned_at = ? WHERE id = ? AND chat_jid = ? AND scanned_at IS NULL`
			if isPostgres {
				u = `UPDATE messages SET scan_status = $1, scan_reason = $2, scanned_at = $3 WHERE id = $4 AND chat_jid = $5 AND scanned_at IS NULL`
			}
			if _, err := store.db.Exec(u, status, reason, at, id, chatJID); err != nil {
				slog.Warn("failed to copy file verdict", "message_id", id, "error", err)
			}
			return
		}
	}
	if s.Status == "" {
		return
	}
	q := `UPDATE messages SET scan_status = ?, scan_reason = ? WHERE id = ? AND chat_jid = ? AND scanned_at IS NULL`
	if isPostgres {
		q = `UPDATE messages SET scan_status = $1, scan_reason = $2 WHERE id = $3 AND chat_jid = $4 AND scanned_at IS NULL`
	}
	if _, err := store.db.Exec(q, s.Status, nullable(s.Reason), id, chatJID); err != nil {
		slog.Warn("failed to record file pre-scan", "message_id", id, "error", err)
	}
}

// SaveFileScan stores the verdict from a downloaded file's bytes, and gives
// it to every other copy of the same file (same file_sha256, name and media
// type) not yet checked, so a zip forwarded into five chats is flagged in all
// five, while a copy under another name keeps its own name warnings.
func (store *MessageStore) SaveFileScan(id, chatJID string, s FileScan) error {
	now := time.Now()
	q := `UPDATE messages SET scan_status = ?, scan_reason = ?, scanned_at = ? WHERE id = ? AND chat_jid = ?`
	if isPostgres {
		q = `UPDATE messages SET scan_status = $1, scan_reason = $2, scanned_at = $3 WHERE id = $4 AND chat_jid = $5`
	}
	if _, err := store.db.Exec(q, s.Status, nullable(s.Reason), now, id, chatJID); err != nil {
		return err
	}
	sha, err := hex.DecodeString(s.SHA256)
	if err != nil || len(sha) == 0 {
		return nil
	}
	q = pgPlaceholders(`UPDATE messages SET scan_status = ?, scan_reason = ?, scanned_at = ?
		WHERE file_sha256 = ? AND scanned_at IS NULL
		AND filename IS NOT DISTINCT FROM (SELECT filename FROM messages WHERE id = ? AND chat_jid = ?)
		AND media_type IS NOT DISTINCT FROM (SELECT media_type FROM messages WHERE id = ? AND chat_jid = ?)`)
	if _, err := store.db.Exec(q, s.Status, nullable(s.Reason), now, sha, id, chatJID, id, chatJID); err != nil {
		slog.Warn("failed to share file verdict with copies", "message_id", id, "error", err)
	}
	return nil
}

// GetFileScan returns a message's stored verdict and whether it came from the
// downloaded bytes rather than just the name and hash.
func (store *MessageStore) GetFileScan(id, chatJID string) (s FileScan, fromBytes bool) {
	q := `SELECT scan_status, scan_reason, file_sha256, scanned_at IS NOT NULL FROM messages WHERE id = ? AND chat_jid = ?`
	if isPostgres {
		q = `SELECT scan_status, scan_reason, file_sha256, scanned_at IS NOT NULL FROM messages WHERE id = $1 AND chat_jid = $2`
	}
	var status, reason sql.NullString
	var sha []byte
	if err := store.db.QueryRow(q, id, chatJID).Scan(&status, &reason, &sha, &fromBytes); err != nil {
		return FileScan{}, false
	}
	return FileScan{Status: status.String, Reason: reason.String, SHA256: hex.EncodeToString(sha)}, fromBytes
}

// nullable converts an empty string to a SQL NULL so optional columns (e.g. the
// quoted_* reply fields) stay NULL rather than empty string — keeps COALESCE
// upserts and readers that test for NULL working as intended.
func nullable(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// GetMessages Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	var rows *sql.Rows
	var err error

	if isPostgres {
		rows, err = store.db.Query(
			`SELECT sender, content, timestamp, is_from_me, media_type, filename 
					 FROM messages 
					 WHERE chat_jid = $1 
					 ORDER BY timestamp DESC 
					 LIMIT $2`,
			chatJID, limit,
		)
	} else {
		rows, err = store.db.Query(
			"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
			chatJID, limit,
		)
	}

	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp.In(displayLoc)
		messages = append(messages, msg)
	}

	return messages, nil
}

// GetChats Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success   bool   `json:"success"`
	Message   string `json:"message"`
	MessageID string `json:"message_id,omitempty"`
	// Reason is a stable machine code for a known send failure (empty on success
	// or an unrecognized error), so callers can branch without parsing Message.
	Reason string `json:"reason,omitempty"`
}

// classifySendError maps a raw whatsmeow send error to a stable machine reason
// plus a human-readable explanation. WhatsApp only returns a numeric nack code
// (whatsmeow surfaces it as "server returned error <code>"), so we key off the
// code. Returns ("", "") when nothing matches, leaving the original message as-is.
func classifySendError(errMsg string) (reason, friendly string) {
	switch {
	case strings.Contains(errMsg, "error 463"):
		// NackCallerReachoutTimelocked: this number is time-locked from starting
		// chats with NEW contacts (a cold-outreach throttle). The tcToken
		// lifecycle already covers contactable recipients; this is the genuine
		// reachout lock and clears on its own after a cooldown.
		return "caller_reachout_timelocked",
			"WhatsApp reachout time-lock (463): this number can't start chats with new contacts right now. Stop cold sends and let it cool down (hours–days)."
	case strings.Contains(errMsg, "error 479"):
		// SmaxInvalid: a stale/invalid tcToken was attached. Usually transient —
		// whatsmeow re-issues the token, so a later retry typically succeeds.
		return "invalid_tctoken",
			"WhatsApp rejected the privacy token (479): stale tcToken, retry shortly."
	}
	return "", ""
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
	// MediaBase64 carries the media bytes inline (raw base64, no data: prefix).
	// Preferred over MediaPath: the manager web tier and the bridge run in
	// separate containers with separate filesystems, so a temp-file handoff
	// requires a shared volume. Inline bytes need none. When set, MediaPath is
	// ignored and the extension/type are derived from MediaFilename/MediaMimetype.
	MediaBase64 string `json:"media_base64,omitempty"`
	// Original upload filename — used as the document FileName/Title so the
	// recipient sees a real name (not the temp path) and can open it.
	MediaFilename string `json:"media_filename,omitempty"`
	// Optional MIME override from the manager. Without it the bridge guesses
	// "application/octet-stream" for anything outside its small extension switch,
	// which makes documents show as "untitled" and fail to open.
	MediaMimetype string `json:"media_mimetype,omitempty"`
	// MentionedJIDs tags participants. Each entry must be a full JID; the caller
	// also places the matching "@<number>" tokens in Message.
	MentionedJIDs []string `json:"mentioned_jids,omitempty"`
	// Reply: quote an earlier message. QuotedID is its message ID; QuotedText a
	// short preview shown in the quote bar; QuotedParticipant the original
	// sender's JID (required for the reply to bind correctly in groups).
	QuotedID          string `json:"quoted_id,omitempty"`
	QuotedText        string `json:"quoted_text,omitempty"`
	QuotedParticipant string `json:"quoted_participant,omitempty"`
	// Forward: mark the outgoing message as forwarded.
	IsForwarded bool `json:"is_forwarded,omitempty"`
	// SendAs picks a special presentation for media: "gif" sends an MP4 as a
	// looping, muted WhatsApp GIF (GifPlayback); "sticker" sends a WebP (static
	// or animated) as a sticker. Empty or "media" keeps the normal send.
	SendAs string `json:"send_as,omitempty"`
	// ViewOnce sends a photo, video or voice note as view-once (the recipient
	// can open it once). Rejected for documents, stickers, GIFs and text.
	ViewOnce bool `json:"view_once,omitempty"`
	// NoDelay skips the humanized pre-send typing delay for this message. Set by
	// interactive callers (the admin composer, where a human already spent time
	// typing) so the operator isn't made to wait again. Automated/API sends leave
	// it false so they pick up the anti-restriction pacing.
	NoDelay bool `json:"no_delay,omitempty"`
	// ScheduleAt (EXPERIMENTAL) sends a text message as a native WhatsApp
	// scheduled message, revealed by WhatsApp's server at that time: RFC3339,
	// "YYYY-MM-DD HH:MM" in the bridge's timezone, or unix seconds. 10 minutes
	// to 14 days ahead; see scheduled.go.
	ScheduleAt string `json:"schedule_at,omitempty"`
}

// SendContactRequest shares a contact card. Phones are numbers with country
// code (a leading + and spaces are fine); each becomes a TEL line whose waid
// gives the card its "Message" button on the recipient's phone.
type SendContactRequest struct {
	Recipient string   `json:"recipient"`
	Name      string   `json:"name"`
	Phones    []string `json:"phones"`
	QuotedID  string   `json:"quoted_id,omitempty"`
	NoDelay   bool     `json:"no_delay,omitempty"`
}

var clientVersionRegex = regexp.MustCompile(`"client_revision":(\d+),`)

func CustomGetLatestVersion(ctx context.Context, httpClient *http.Client) (*store.WAVersionContainer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, socket.Origin, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	} else if resp.StatusCode != 200 {
		return nil, fmt.Errorf("unexpected response with status %d: %s", resp.StatusCode, data)
	} else if match := clientVersionRegex.FindSubmatch(data); len(match) == 0 {
		return nil, fmt.Errorf("version number not found")
	} else if parsedVer, err := strconv.ParseInt(string(match[1]), 10, 64); err != nil {
		return nil, fmt.Errorf("failed to parse version number: %w", err)
	} else {
		return &store.WAVersionContainer{2, 3000, uint32(parsedVer)}, nil
	}
}

// envIntDefault reads a non-negative integer env var, falling back to def when
// unset or unparseable. Zero is a valid value (e.g. SEND_DELAY_MIN_MS=0).
func envIntDefault(key string, def int) int {
	s := os.Getenv(key)
	if s == "" {
		return def
	}
	if v, err := strconv.Atoi(s); err == nil && v >= 0 {
		return v
	}
	return def
}

// humanSendDelay returns a randomized pre-send delay so automated traffic does
// not fire on a robotic fixed cadence — the pattern WhatsApp flags and that gets
// numbers restricted. Bounds come from SEND_DELAY_MIN_MS / SEND_DELAY_MAX_MS
// (defaults 3s / 30s). Returns 0 (disabled) when the band is non-positive.
func humanSendDelay() time.Duration {
	minMs := envIntDefault("SEND_DELAY_MIN_MS", 3000)
	maxMs := envIntDefault("SEND_DELAY_MAX_MS", 30000)
	if maxMs <= 0 || maxMs < minMs {
		return 0
	}
	pick := minMs
	if maxMs > minMs {
		pick = minMs + rand.Intn(maxMs-minMs+1)
	}
	return time.Duration(pick) * time.Millisecond
}

// sendChatPresence streams a typing state to one recipient. WhatsApp only
// accepts chat presence after the client has broadcast availability, so we send
// Available first (idempotent). Best-effort and purely cosmetic — never fail a
// send because presence did not go through.
func sendChatPresence(client *whatsmeow.Client, jid types.JID, state types.ChatPresence) {
	if client == nil || !client.IsConnected() {
		return
	}
	if err := client.SendPresence(context.Background(), types.PresenceAvailable); err != nil {
		slog.Debug("send available presence failed", "err", err)
	} else {
		// Go back offline 1–3 minutes after the last send instead of staying
		// online (and muting the owner's phone) until the next reconnect.
		presence.extend(client)
	}
	if err := client.SendChatPresence(context.Background(), jid, state, types.ChatPresenceMediaText); err != nil {
		slog.Debug("send chat presence failed", "jid", jid.String(), "state", string(state), "err", err)
	}
}

// holdWithTyping shows a typing indicator for the given duration before a send.
// Composing presence auto-expires on the recipient after ~10s, so it is
// refreshed every 8s across the wait so the "typing…" never flickers off. It
// deliberately does NOT send Paused at the end: the message that follows clears
// the indicator itself, so the typing stays visible continuously right up to the
// moment the message lands (a trailing Paused would blink it off first). This is
// the humanized pacing that spaces out otherwise-bursty automated sends.
func holdWithTyping(client *whatsmeow.Client, jid types.JID, d time.Duration) {
	if d <= 0 {
		return
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		sendChatPresence(client, jid, types.ChatPresenceComposing)
		remaining := time.Until(deadline)
		if remaining > 8*time.Second {
			remaining = 8 * time.Second
		}
		time.Sleep(remaining)
	}
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient string, message string, mediaPath string, mediaBase64 string, mediaFilename string, mediaMimetype string, mentionedJIDs []string, quotedID string, quotedText string, quotedParticipant string, isForwarded bool, noDelay bool, sendAs string, viewOnce bool, scheduleAt time.Time) (bool, string, string) {
	if viewOnce && mediaPath == "" && mediaBase64 == "" {
		return false, "view_once needs a photo, video or voice note", ""
	}
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", ""
	}

	var recipientJID types.JID
	var err error

	isJID := strings.Contains(recipient, "@")

	if isJID {
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err), ""
		}
	} else {
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	// Resolve @lid JIDs to @s.whatsapp.net before sending — normalizeUserJID
	// is a no-op for already-resolved JIDs, so warm contacts are unaffected.
	recipientJID = normalizeUserJID(client, recipientJID)

	scheduled := !scheduleAt.IsZero()
	if scheduled {
		at, serr := checkScheduledSend(messageStore, recipientJID, scheduleAt, mediaPath != "" || mediaBase64 != "", viewOnce, sendAs)
		if serr != nil {
			return false, serr.Error(), ""
		}
		scheduleAt = at
	}

	// Mentions / reply / forward all ride in ContextInfo. Built once and attached
	// to whichever message variant we send below. Nil when none requested.
	var ctxInfo *waE2E.ContextInfo
	if len(mentionedJIDs) > 0 || quotedID != "" || isForwarded {
		ctxInfo = &waE2E.ContextInfo{}
		if len(mentionedJIDs) > 0 {
			ctxInfo.MentionedJID = mentionedJIDs
		}
		if quotedID != "" {
			ctxInfo.StanzaID = proto.String(quotedID)
			if quotedParticipant != "" {
				ctxInfo.Participant = proto.String(quotedParticipant)
			}
			// A minimal quoted message (text preview) is enough for the reply bar
			// to render on the recipient and bind to the original by StanzaID.
			ctxInfo.QuotedMessage = &waE2E.Message{Conversation: proto.String(quotedText)}
		}
		if isForwarded {
			ctxInfo.IsForwarded = proto.Bool(true)
			ctxInfo.ForwardingScore = proto.Uint32(1)
		}
	}

	// Captured from the media upload below so the sent message can be persisted
	// to our own store (WhatsApp never echoes a message back to the device that
	// sent it, so without this the send vanishes from the chat view on reload).
	var stMediaType, stFilename, stURL, stDirectPath string
	var stMediaKey, stFileSHA, stFileEncSHA []byte
	var stFileLen uint64

	msg := &waE2E.Message{}

	if mediaPath != "" || mediaBase64 != "" {
		// Inline bytes (MediaBase64) take precedence over a temp-file path, so a
		// split web/worker deployment needs no shared volume. Fall back to the
		// on-disk path for legacy callers.
		var mediaData []byte
		if mediaBase64 != "" {
			decoded, derr := base64.StdEncoding.DecodeString(mediaBase64)
			if derr != nil {
				return false, fmt.Sprintf("Error decoding media base64: %v", derr), ""
			}
			if len(decoded) == 0 {
				return false, "media_base64 decoded to empty", ""
			}
			mediaData = decoded
		} else {
			validatedPath, verr := validateMediaPath(mediaPath)
			if verr != nil {
				return false, fmt.Sprintf("Invalid media path: %v", verr), ""
			}
			data, rerr := os.ReadFile(validatedPath)
			if rerr != nil {
				return false, fmt.Sprintf("Error reading media file: %v", rerr), ""
			}
			mediaData = data
		}

		// Derive the extension from whichever name we have — the temp path for
		// file sends, the original filename for inline sends.
		nameForExt := mediaPath
		if nameForExt == "" {
			nameForExt = mediaFilename
		}
		fileExt := strings.ToLower(nameForExt[strings.LastIndex(nameForExt, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		switch fileExt {
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		case "ogg", "opus":
			mediaType = whatsmeow.MediaAudio
			mimeType = voiceNoteMimetype

		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		default:
			mediaType = whatsmeow.MediaDocument
			// octet-stream makes WhatsApp render every attachment with the same
			// generic document preview — an .xlsx then looks like a PDF and the
			// receiving phone won't hand it to Excel. Name the real type.
			if mt, ok := documentMimeTypes["."+fileExt]; ok {
				mimeType = mt
			} else if mt := mime.TypeByExtension("." + fileExt); mt != "" {
				mimeType = strings.TrimSpace(strings.Split(mt, ";")[0])
			} else {
				mimeType = "application/octet-stream"
			}
		}

		// Manager-provided MIME beats the extension guess — critical for
		// documents, which otherwise default to octet-stream and won't open.
		if mediaMimetype != "" {
			mimeType = mediaMimetype
		}
		if mediaType == whatsmeow.MediaAudio {
			mimeType = normalizeVoiceNoteMimetype(mimeType)
		}
		if errMsg := checkSendAs(sendAs, mediaType, mimeType, mediaData, message); errMsg != "" {
			return false, errMsg, ""
		}
		if viewOnce {
			if errMsg := checkViewOnce(sendAs, mediaType, mimeType); errMsg != "" {
				return false, errMsg, ""
			}
		}

		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err), ""
		}

		slog.Info("media uploaded", "response", resp)

		switch {
		case sendAs == "sticker":
			w, h, animated := webpInfo(mediaData)
			msg.StickerMessage = &waE2E.StickerMessage{
				Mimetype:      proto.String("image/webp"),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				IsAnimated:    proto.Bool(animated),
			}
			if w > 0 && h > 0 {
				msg.StickerMessage.Width = proto.Uint32(w)
				msg.StickerMessage.Height = proto.Uint32(h)
			}
		case mediaType == whatsmeow.MediaImage:
			msg.ImageMessage = &waE2E.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case mediaType == whatsmeow.MediaAudio:
			var seconds uint32 = 30
			var waveform []byte = nil

			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err), ""
				}
			} else {
				slog.Warn("not an Ogg Opus file", "mime_type", mimeType)
			}

			msg.AudioMessage = &waE2E.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case mediaType == whatsmeow.MediaVideo:
			msg.VideoMessage = &waE2E.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
			if sendAs == "gif" {
				msg.VideoMessage.GifPlayback = proto.Bool(true)
			}
		case mediaType == whatsmeow.MediaDocument:
			// filepath.Base handles Windows separators too; slicing on "/" left
			// the whole path as the document name for callers on Windows.
			docName := filepath.Base(mediaPath)
			if mediaFilename != "" {
				docName = filepath.Base(mediaFilename)
			}
			msg.DocumentMessage = &waE2E.DocumentMessage{
				Title:         proto.String(docName),
				FileName:      proto.String(docName),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}

		stFilename = mediaFilename
		stURL = resp.URL
		stDirectPath = resp.DirectPath
		stMediaKey = resp.MediaKey
		stFileSHA = resp.FileSHA256
		stFileEncSHA = resp.FileEncSHA256
		stFileLen = resp.FileLength
		switch mediaType {
		case whatsmeow.MediaImage:
			stMediaType = "image"
			if sendAs == "sticker" {
				stMediaType = "sticker"
			}
		case whatsmeow.MediaVideo:
			stMediaType = "video"
		case whatsmeow.MediaAudio:
			stMediaType = "audio"
		case whatsmeow.MediaDocument:
			stMediaType = "document"
		}
	} else if ctxInfo != nil {
		msg.ExtendedTextMessage = &waE2E.ExtendedTextMessage{
			Text:        proto.String(message),
			ContextInfo: ctxInfo,
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Attach mentions to whichever captioned media message was built above.
	if ctxInfo != nil {
		switch {
		case msg.ImageMessage != nil:
			msg.ImageMessage.ContextInfo = ctxInfo
		case msg.VideoMessage != nil:
			msg.VideoMessage.ContextInfo = ctxInfo
		case msg.DocumentMessage != nil:
			msg.DocumentMessage.ContextInfo = ctxInfo
		case msg.AudioMessage != nil:
			msg.AudioMessage.ContextInfo = ctxInfo
		case msg.StickerMessage != nil:
			msg.StickerMessage.ContextInfo = ctxInfo
		}
	}

	// Links get the title/thumbnail card the phone app would build; the
	// recipient never fetches it, so without this every link arrives bare.
	if mediaPath == "" && mediaBase64 == "" {
		attachLinkPreview(client, msg, message)
	}

	// Humanize delivery: show a typing indicator and wait a randomized delay
	// before sending, so automated traffic does not fire as an instant burst on a
	// fixed cadence (the fingerprint that gets numbers restricted). Skipped for
	// interactive sends (noDelay) and when the delay band is disabled.
	// View-once: wrap the finished media message (context info included) the
	// way WhatsApp's clients do and add the <meta view_once="true"/> stanza
	// child, which whatsmeow does not derive from the protobuf.
	var sendExtra []whatsmeow.SendRequestExtra
	storedContent := message
	if viewOnce {
		wrapped := wrapViewOnce(msg)
		if wrapped == nil {
			return false, "view_once works only for photos, videos and voice notes", ""
		}
		msg = wrapped
		sendExtra = append(sendExtra, whatsmeow.SendRequestExtra{AdditionalNodes: &[]waBinary.Node{viewOnceMetaNode()}})
		storedContent = viewOnceContent(message)
	}

	if scheduled {
		// Nobody sees it now, so no typing delay.
		return sendScheduledText(client, messageStore, recipient, recipientJID, msg, message, scheduleAt)
	}

	if !noDelay {
		holdWithTyping(client, recipientJID, humanSendDelay())
	}

	sendResp, err := client.SendMessage(context.Background(), recipientJID, msg, sendExtra...)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err), ""
	}
	// Every send keeps the linked device "active", with or without the delay.
	presence.active(client)

	// Persist our own outgoing message — WhatsApp does not echo it back to the
	// sending device, so this is the only way it lands in the chat view/store.
	// Keyed by message ID, so a later sync from another device just upserts.
	if messageStore != nil && client.Store.ID != nil {
		sender := client.Store.ID.ToNonAD().String()
		chatJID := recipientJID.String()
		sentAt := time.Now()
		// messages.chat_jid references chats(jid), so the chat row must exist
		// before the message row. The inbound handler and history sync both
		// upsert it first; a send to a contact we have never stored a chat for
		// (new contact, or a chat history sync never delivered) otherwise fails
		// the FK and the sent message is lost from history for good.
		if storeErr := messageStore.StoreChat(
			chatJID, GetChatName(client, messageStore, recipientJID, chatJID, nil, sender, waLog.Noop), sentAt,
		); storeErr != nil {
			slog.Warn("failed to store chat for sent message", "error", storeErr)
		}
		if storeErr := messageStore.StoreMessage(
			sendResp.ID, chatJID, sender, storedContent, sentAt, true,
			stMediaType, stFilename, stURL, stDirectPath, stMediaKey, stFileSHA, stFileEncSHA, stFileLen,
			quotedID, quotedParticipant, quotedText, isForwarded,
		); storeErr != nil {
			slog.Warn("failed to store sent message", "error", storeErr)
		}
	}

	// After the store, so a webhook consumer never sees a message our own
	// store lacks (same ordering as received messages).
	webhookSelfSend(client, sendResp.ID, recipientJID, msg, sendResp.Timestamp)

	return true, fmt.Sprintf("Message sent to %s", recipient), sendResp.ID
}

// vcardEscape escapes a vCard 3.0 text value.
func vcardEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, ",", `\,`, ";", `\;`, "\r\n", `\n`, "\n", `\n`).Replace(s)
}

// buildContactVCard renders the vCard WhatsApp expects in a ContactMessage.
// phones must already be bare digits with country code.
func buildContactVCard(name string, phones []string) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCARD\nVERSION:3.0\n")
	b.WriteString("N:;" + vcardEscape(name) + ";;;\n")
	b.WriteString("FN:" + vcardEscape(name) + "\n")
	for _, p := range phones {
		b.WriteString("TEL;type=CELL;type=VOICE;waid=" + p + ":+" + p + "\n")
	}
	b.WriteString("END:VCARD")
	return b.String()
}

// sendContactMessage sends one contact card. Mirrors sendWhatsAppMessage's
// recipient resolution, pacing and own-store persistence.
func sendContactMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient, name string, phones []string, quotedID, quotedText, quotedParticipant string, noDelay bool) (bool, string, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", ""
	}

	var recipientJID types.JID
	if strings.Contains(recipient, "@") {
		jid, err := types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err), ""
		}
		recipientJID = jid
	} else {
		recipientJID = types.JID{User: recipient, Server: types.DefaultUserServer}
	}
	recipientJID = normalizeUserJID(client, recipientJID)

	vcard := buildContactVCard(name, phones)
	card := &waE2E.ContactMessage{
		DisplayName: proto.String(name),
		Vcard:       proto.String(vcard),
	}
	if quotedID != "" {
		card.ContextInfo = &waE2E.ContextInfo{
			StanzaID:      proto.String(quotedID),
			QuotedMessage: &waE2E.Message{Conversation: proto.String(quotedText)},
		}
		if quotedParticipant != "" {
			card.ContextInfo.Participant = proto.String(quotedParticipant)
		}
	}

	if !noDelay {
		holdWithTyping(client, recipientJID, humanSendDelay())
	}

	sendResp, err := client.SendMessage(context.Background(), recipientJID, &waE2E.Message{ContactMessage: card})
	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err), ""
	}
	presence.active(client)

	// Same reason as sendWhatsAppMessage: WhatsApp never echoes our own send.
	if messageStore != nil && client.Store.ID != nil {
		sender := client.Store.ID.ToNonAD().String()
		chatJID := recipientJID.String()
		sentAt := time.Now()
		if storeErr := messageStore.StoreChat(
			chatJID, GetChatName(client, messageStore, recipientJID, chatJID, nil, sender, waLog.Noop), sentAt,
		); storeErr != nil {
			slog.Warn("failed to store chat for sent contact", "error", storeErr)
		}
		// Stored as the vCard, like a received card, so the manager renders it.
		if storeErr := messageStore.StoreMessage(
			sendResp.ID, chatJID, sender, vcard, sentAt, true,
			"", "", "", "", nil, nil, nil, 0,
			quotedID, quotedParticipant, quotedText, false,
		); storeErr != nil {
			slog.Warn("failed to store sent contact", "error", storeErr)
		}
	}

	webhookSelfSend(client, sendResp.ID, recipientJID, &waE2E.Message{ContactMessage: card}, sendResp.Timestamp)

	return true, fmt.Sprintf("Contact sent to %s", recipient), sendResp.ID
}

// Extract media info from a message
// captionOf returns the caption of a media message (image/video/document).
// extractTextContent only reads plain text, so without this captioned media
// would be stored with empty content.
func captionOf(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetCaption()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}
	return ""
}

// mediaStem builds a stable, collision-free filename stem for media that carries
// no name of its own (image / video / audio / sticker). Keying off the file's
// SHA-256 makes the name deterministic — the webhook handler and the later
// /download call derive the identical path — and unique per distinct file. This
// replaces the old time.Now() scheme, whose 1-second resolution overwrote any
// two media arriving in the same second onto a single file, so every colliding
// message rendered the same image. Falls back to a timestamp when no hash exists.
func mediaStem(prefix string, sha []byte) string {
	if len(sha) >= 8 {
		return prefix + "_" + fmt.Sprintf("%x", sha[:8])
	}
	return prefix + "_" + time.Now().Format("20060102_150405")
}

func extractMediaInfo(msg *waE2E.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	if img := msg.GetImageMessage(); img != nil {
		return "image", mediaStem("image", img.GetFileSHA256()) + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", mediaStem("video", vid.GetFileSHA256()) + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", mediaStem("audio", aud.GetFileSHA256()) + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	if doc := msg.GetDocumentMessage(); doc != nil {
		// The sender picks this name; it becomes a path under the chat's media
		// folder, so strip anything that could point elsewhere.
		filename := safeMediaFilename(doc.GetFileName(), mediaStem("document", doc.GetFileSHA256()))
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	if stk := msg.GetStickerMessage(); stk != nil {
		return "sticker", mediaStem("sticker", stk.GetFileSHA256()) + ".webp",
			stk.GetURL(), stk.GetMediaKey(), stk.GetFileSHA256(), stk.GetFileEncSHA256(), stk.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// mediaDirectPath returns the media's own CDN path from the message. Downloads
// prefer it over a path derived from the URL: for forwarded or re-sent media the
// URL can still carry an earlier upload's expired token (403) while the direct
// path is current. Same message shapes as extractMediaInfo.
func mediaDirectPath(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	switch {
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetDirectPath()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetDirectPath()
	case msg.GetAudioMessage() != nil:
		return msg.GetAudioMessage().GetDirectPath()
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage().GetDirectPath()
	case msg.GetStickerMessage() != nil:
		return msg.GetStickerMessage().GetDirectPath()
	}
	return ""
}

// unwrapMessage peels ephemeral / view-once / device-sent wrappers to reach the
// real message — without this, messages in disappearing chats look empty.
func unwrapMessage(m *waE2E.Message) *waE2E.Message {
	for m != nil {
		switch {
		case m.GetEphemeralMessage().GetMessage() != nil:
			m = m.GetEphemeralMessage().GetMessage()
		case m.GetViewOnceMessage().GetMessage() != nil:
			m = m.GetViewOnceMessage().GetMessage()
		case m.GetViewOnceMessageV2().GetMessage() != nil:
			m = m.GetViewOnceMessageV2().GetMessage()
		case m.GetViewOnceMessageV2Extension().GetMessage() != nil:
			m = m.GetViewOnceMessageV2Extension().GetMessage()
		case m.GetDocumentWithCaptionMessage().GetMessage() != nil:
			m = m.GetDocumentWithCaptionMessage().GetMessage()
		case m.GetDeviceSentMessage().GetMessage() != nil:
			m = m.GetDeviceSentMessage().GetMessage()
		case m.GetEditedMessage().GetMessage() != nil:
			// Edits arrive wrapped in a top-level EditedMessage; peel it so the
			// inner ProtocolMessage(MESSAGE_EDIT) is reachable (revokes aren't
			// wrapped, which is why they worked but edits didn't).
			m = m.GetEditedMessage().GetMessage()
		default:
			return m
		}
	}
	return m
}

// describeMessage gives a short human label for non-text, non-basic-media
// messages (location, contact, poll) so they are stored and visible in the MCP
// instead of being silently dropped by the empty-content guard. Returns "" for
// types kept out of the timeline (reactions have their own table; protocol
// revoke/edit events aren't real messages).
func describeMessage(m *waE2E.Message) string {
	if m == nil {
		return ""
	}
	switch {
	case m.GetLocationMessage() != nil, m.GetLiveLocationMessage() != nil:
		return "[location]"
	case m.GetContactMessage() != nil, m.GetContactsArrayMessage() != nil:
		return "[contact]"
	case m.GetPollCreationMessage() != nil, m.GetPollCreationMessageV2() != nil, m.GetPollCreationMessageV3() != nil:
		return "[poll]"
	case m.GetPollUpdateMessage() != nil:
		return "[poll vote]"
	case m.GetEventMessage() != nil:
		return eventContent(m)
	case m.GetEventInviteMessage() != nil:
		return eventInviteContent(m.GetEventInviteMessage())
	}
	return ""
}

// contactCardContent returns the vCard of a shared contact so the card is
// stored whole — the manager renders it (name, number, Message button) instead
// of a bare "[contact]". A multi-contact share is stored as its vCards one
// after another. Returns "" for any other message, and for a card that carries
// no vCard, so the caller can fall back to describeMessage.
func contactCardContent(m *waE2E.Message) string {
	if m == nil {
		return ""
	}
	if c := m.GetContactMessage(); c != nil {
		return strings.TrimSpace(c.GetVcard())
	}
	if a := m.GetContactsArrayMessage(); a != nil {
		var cards []string
		for _, c := range a.GetContacts() {
			if v := strings.TrimSpace(c.GetVcard()); v != "" {
				cards = append(cards, v)
			}
		}
		return strings.Join(cards, "\n")
	}
	return ""
}

var (
	// An optional "item1." group prefix is how iOS writes TEL/FN lines.
	vcardFNRe   = regexp.MustCompile(`(?im)^(?:[\w-]+\.)?FN[^:\r\n]*:(.*)$`)
	vcardTELRe  = regexp.MustCompile(`(?im)^(?:[\w-]+\.)?TEL([^:\r\n]*):(.*)$`)
	vcardWaidRe = regexp.MustCompile(`(?i)waid=(\d+)`)
	vcardEndRe  = regexp.MustCompile(`(?i)END:VCARD`)
)

// vcardUnescape reverses vcardEscape for display.
func vcardUnescape(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\,`, ",", `\;`, ";", `\n`, " ", `\N`, " ").Replace(s)
}

// contactCardSummary renders stored vCard content as one readable line per
// card — "[contact] Name (+60123456789)", the shape send_contact used to store —
// for list_messages and reply quotes, which would otherwise carry the raw
// multi-line vCard. Anything that is not a vCard is returned unchanged.
func contactCardSummary(content string) string {
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(content)), "BEGIN:VCARD") {
		return content
	}
	var out []string
	for _, card := range vcardEndRe.Split(content, -1) {
		if strings.TrimSpace(card) == "" {
			continue
		}
		name := ""
		if fn := vcardFNRe.FindStringSubmatch(card); fn != nil {
			name = vcardUnescape(strings.TrimSpace(fn[1]))
		}
		var phones []string
		for _, tel := range vcardTELRe.FindAllStringSubmatch(card, -1) {
			// waid is the WhatsApp number; the value is whatever the sender's
			// address book holds ("+60 12-345 6789", sometimes a local form).
			if w := vcardWaidRe.FindStringSubmatch(tel[1]); w != nil {
				phones = append(phones, "+"+w[1])
			} else if v := strings.TrimSpace(tel[2]); v != "" {
				phones = append(phones, v)
			}
		}
		line := "[contact]"
		if name != "" {
			line += " " + name
		}
		if len(phones) > 0 {
			line += " (" + strings.Join(phones, ", ") + ")"
		}
		out = append(out, line)
	}
	return strings.Join(out, " ")
}

// contextInfoOf returns the ContextInfo attached to whichever message variant
// carries it (text/media/etc). The ContextInfo holds the reply/quote metadata
// and mentioned JIDs. Returns nil when the message has no context.
func contextInfoOf(m *waE2E.Message) *waE2E.ContextInfo {
	if m == nil {
		return nil
	}
	switch {
	case m.GetExtendedTextMessage() != nil:
		return m.GetExtendedTextMessage().GetContextInfo()
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetContextInfo()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage().GetContextInfo()
	case m.GetPtvMessage() != nil:
		return m.GetPtvMessage().GetContextInfo()
	case m.GetAudioMessage() != nil:
		return m.GetAudioMessage().GetContextInfo()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage().GetContextInfo()
	case m.GetStickerMessage() != nil:
		return m.GetStickerMessage().GetContextInfo()
	case m.GetLocationMessage() != nil:
		return m.GetLocationMessage().GetContextInfo()
	case m.GetLiveLocationMessage() != nil:
		return m.GetLiveLocationMessage().GetContextInfo()
	case m.GetContactMessage() != nil:
		return m.GetContactMessage().GetContextInfo()
	case m.GetContactsArrayMessage() != nil:
		return m.GetContactsArrayMessage().GetContextInfo()
	case m.GetPollCreationMessage() != nil:
		return m.GetPollCreationMessage().GetContextInfo()
	}
	return nil
}

// quotedPreview produces a short text preview of a quoted message for the reply
// box — plain text, else a caption, else a media-type / type label.
func quotedPreview(qm *waE2E.Message) string {
	if qm == nil {
		return ""
	}
	if t := extractTextContent(qm); t != "" {
		return t
	}
	if c := captionOf(qm); c != "" {
		return c
	}
	if mt, _, _, _, _, _, _ := extractMediaInfo(qm); mt != "" {
		return mt
	}
	return describeMessage(qm)
}

// quotedFromMessage pulls the reply/quote fields (quoted message id, the quoted
// message's author JID, and a short content preview) out of a message's
// ContextInfo. All three are empty when the message is not a reply.
func quotedFromMessage(m *waE2E.Message) (quotedID, quotedSender, quotedContent string) {
	ctx := contextInfoOf(m)
	if ctx == nil {
		return "", "", ""
	}
	quotedID = ctx.GetStanzaID()
	if quotedID == "" {
		return "", "", ""
	}
	quotedSender = ctx.GetParticipant()
	quotedContent = quotedPreview(ctx.GetQuotedMessage())
	return quotedID, quotedSender, quotedContent
}

// buildWebhookPayload produces a full-fidelity payload for an incoming message.
// Friendly fields cover the common types; "raw" carries the complete decoded
// message so nothing is ever lost, including types not mapped explicitly.
//
// storedChatJID is the chat the message was stored under (handleMessage
// normalizes a 1:1 LID chat to its phone JID). chat_jid must be that key, not
// evt.Info.Chat: a consumer that looks the message up again — media download,
// history export — has to name the same chat the store does. Sending the raw
// LID instead split ~50k messages in whatsapp-manager-go across two chat keys
// and made every media download for them miss (Oct 2026). The raw LID still
// rides along as chat_lid for consumers that keyed on it.
func buildWebhookPayload(client *whatsmeow.Client, evt *events.Message, storedChatJID string) map[string]interface{} {
	p := map[string]interface{}{
		"chat_jid":   storedChatJID,
		"sender":     normalizeUserJID(client, evt.Info.Sender).User,
		"is_from_me": evt.Info.IsFromMe,
		"timestamp":  evt.Info.Timestamp.String(),
		"push_name":  evt.Info.PushName,
		"is_group":   evt.Info.IsGroup,
		"message_id": evt.Info.ID,
	}
	if raw := evt.Info.Chat.String(); raw != storedChatJID {
		p["chat_lid"] = raw
	}

	m := unwrapMessage(evt.Message)
	if m == nil {
		p["message_type"] = "unknown"
		return p
	}

	if raw, err := protojson.Marshal(m); err == nil {
		p["raw"] = json.RawMessage(raw)
	}

	msgType := "unknown"
	content := ""
	var ctx *waE2E.ContextInfo

	switch {
	case m.GetConversation() != "":
		msgType, content = "text", m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		msgType, content = "text", m.GetExtendedTextMessage().GetText()
		ctx = m.GetExtendedTextMessage().GetContextInfo()
	case m.GetImageMessage() != nil:
		msgType, content = "image", m.GetImageMessage().GetCaption()
		ctx = m.GetImageMessage().GetContextInfo()
	case m.GetVideoMessage() != nil:
		if m.GetVideoMessage().GetGifPlayback() {
			msgType = "gif"
		} else {
			msgType = "video"
		}
		content = m.GetVideoMessage().GetCaption()
		ctx = m.GetVideoMessage().GetContextInfo()
	case m.GetPtvMessage() != nil:
		msgType = "video_note"
		ctx = m.GetPtvMessage().GetContextInfo()
	case m.GetAudioMessage() != nil:
		if m.GetAudioMessage().GetPTT() {
			msgType = "voice"
		} else {
			msgType = "audio"
		}
		ctx = m.GetAudioMessage().GetContextInfo()
	case m.GetDocumentMessage() != nil:
		msgType, content = "document", m.GetDocumentMessage().GetCaption()
		ctx = m.GetDocumentMessage().GetContextInfo()
	case m.GetStickerMessage() != nil:
		msgType = "sticker"
		ctx = m.GetStickerMessage().GetContextInfo()
	case m.GetLocationMessage() != nil:
		msgType, content = "location", m.GetLocationMessage().GetName()
		ctx = m.GetLocationMessage().GetContextInfo()
	case m.GetLiveLocationMessage() != nil:
		msgType = "live_location"
		ctx = m.GetLiveLocationMessage().GetContextInfo()
	case m.GetContactMessage() != nil:
		msgType, content = "contact", m.GetContactMessage().GetDisplayName()
		ctx = m.GetContactMessage().GetContextInfo()
	case m.GetContactsArrayMessage() != nil:
		msgType, content = "contacts_array", m.GetContactsArrayMessage().GetDisplayName()
		ctx = m.GetContactsArrayMessage().GetContextInfo()
	case m.GetPollCreationMessage() != nil:
		msgType, content = "poll", m.GetPollCreationMessage().GetName()
		ctx = m.GetPollCreationMessage().GetContextInfo()
	case m.GetPollCreationMessageV2() != nil:
		msgType, content = "poll", m.GetPollCreationMessageV2().GetName()
	case m.GetPollCreationMessageV3() != nil:
		msgType, content = "poll", m.GetPollCreationMessageV3().GetName()
	case m.GetPollUpdateMessage() != nil:
		msgType = "poll_vote"
		if k := m.GetPollUpdateMessage().GetPollCreationMessageKey(); k != nil {
			p["target_message_id"] = k.GetID()
		}
	case m.GetReactionMessage() != nil:
		msgType, content = "reaction", m.GetReactionMessage().GetText()
		p["reaction"] = m.GetReactionMessage().GetText()
		if k := m.GetReactionMessage().GetKey(); k != nil {
			p["target_message_id"] = k.GetID()
		}
	case m.GetProtocolMessage() != nil:
		pm := m.GetProtocolMessage()
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			msgType = "revoked"
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			msgType = "edited"
			content = extractTextContent(pm.GetEditedMessage())
			if content == "" {
				content = captionOf(pm.GetEditedMessage())
			}
		default:
			msgType = "protocol"
		}
		if k := pm.GetKey(); k != nil {
			p["target_message_id"] = k.GetID()
		}
	}

	p["message_type"] = msgType
	p["content"] = content

	if mediaType, filename, mediaURL, mediaKey, fileSHA256, _, fileLength := extractMediaInfo(m); mediaType != "" {
		p["media_type"] = mediaType
		p["filename"] = filename
		p["media_url"] = mediaURL
		p["media_key"] = base64.StdEncoding.EncodeToString(mediaKey)
		p["file_length"] = fileLength
		// The name/hash verdict; the full one comes back from /download.
		scan := preScanFile(mediaType, filename, fileSHA256)
		if scan.SHA256 != "" {
			p["file_sha256"] = scan.SHA256
		}
		if scan.Status != "" {
			p["scan_status"] = scan.Status
			p["scan_reason"] = scan.Reason
		}
	}

	if ctx != nil {
		if q := ctx.GetStanzaID(); q != "" {
			p["quoted_message_id"] = q
			p["quoted_sender"] = ctx.GetParticipant()
			if qm := ctx.GetQuotedMessage(); qm != nil {
				p["quoted_content"] = extractTextContent(qm)
			}
		}
		if len(ctx.GetMentionedJID()) > 0 {
			p["mentioned_jids"] = ctx.GetMentionedJID()
		}
		if ctx.GetIsForwarded() {
			p["is_forwarded"] = true
		}
	}

	return p
}

// handleGroupInfoEvent posts a group participant/role change to the number's
// configured webhook. The payload carries an "event" discriminator ("group_*")
// so consumers can branch on it — ordinary message webhooks have no "event"
// key. JIDs are normalized to bare phone numbers where possible, matching the
// rest of the webhook surface.
func handleGroupInfoEvent(client *whatsmeow.Client, evt *events.GroupInfo, logger waLog.Logger) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Println("Recovered in group-info webhook goroutine:", r)
			}
		}()
		cfg, err := config.LoadConfig()
		if err != nil || cfg.WebhookUrl == "" {
			return
		}

		nums := func(jids []types.JID) []string {
			out := make([]string, 0, len(jids))
			for _, j := range jids {
				out = append(out, normalizeUserJID(client, j).User)
			}
			return out
		}

		// Pick the most specific change for the "event" label; the arrays are
		// always included so a consumer can read every change in one payload.
		event := "group_update"
		switch {
		case len(evt.Join) > 0:
			event = "group_join"
		case len(evt.Leave) > 0:
			event = "group_leave"
		case len(evt.Promote) > 0:
			event = "group_promote"
		case len(evt.Demote) > 0:
			event = "group_demote"
		}

		payload := map[string]interface{}{
			"event":       event,
			"chat_jid":    evt.JID.String(),
			"is_group":    true,
			"timestamp":   evt.Timestamp.String(),
			"join":        nums(evt.Join),
			"leave":       nums(evt.Leave),
			"promote":     nums(evt.Promote),
			"demote":      nums(evt.Demote),
			"join_reason": evt.JoinReason,
		}
		if len(evt.Join) > 0 {
			payload["join_participants"] = joinParticipants(client, evt.Join)
		}
		if evt.Sender != nil {
			payload["sender"] = normalizeUserJID(client, *evt.Sender).User
		}

		jsonData, err := json.Marshal(payload)
		if err != nil {
			log.Println("Group webhook marshal error:", err)
			return
		}
		if err := postWebhook(cfg.WebhookUrl, jsonData); err != nil {
			slog.Warn("group webhook delivery failed after retries", "group", evt.JID.String(), "error", err)
		}
	}()
}

// joinParticipants gives both addresses of each member who just joined a group,
// in the shape of the group-info roster: "phone_number" is the bare number and
// "lid" the full @lid JID. The join event names a member by one address only,
// so the other comes from the stored LID mapping and is "" when WhatsApp has
// not told us it (a hidden number, or a contact never seen before).
func joinParticipants(client *whatsmeow.Client, jids []types.JID) []map[string]string {
	out := make([]map[string]string, 0, len(jids))
	for _, j := range jids {
		j = j.ToNonAD()
		var pn, lid types.JID
		if j.Server == types.HiddenUserServer {
			lid = j
		} else {
			pn = j
		}
		if client != nil && client.Store != nil && client.Store.LIDs != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if pn.IsEmpty() {
				if found, err := client.Store.LIDs.GetPNForLID(ctx, lid); err == nil {
					pn = found
				}
			} else if found, err := client.Store.LIDs.GetLIDForPN(ctx, pn); err == nil {
				lid = found
			}
			cancel()
		}
		p := map[string]string{"phone_number": pn.User, "lid": ""}
		if !lid.IsEmpty() {
			p["lid"] = lid.String()
		}
		out = append(out, p)
	}
	return out
}

// Webhook deliveries are started by whoever messages the number, so each one
// is time-bounded and only webhookSlots run at once: a receiver that accepts
// connections but never answers cannot make the bridge pile up goroutines,
// sockets and payloads until it runs out of memory.
var (
	webhookClient = &http.Client{Timeout: 30 * time.Second}
	webhookSlots  = make(chan struct{}, 256)
)

const webhookQueueWait = 2 * time.Minute

// webhookBackoff is the wait before each retry of a failed delivery, so a
// receiver that is briefly down or slow still gets the message.
var webhookBackoff = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute}

// postWebhook POSTs a JSON payload to the webhook receiver, retrying a failed
// or 5xx delivery after each webhookBackoff wait. The error is the last
// attempt's; the caller logs the message it carried.
func postWebhook(url string, body []byte) error {
	err := postWebhookOnce(url, body)
	for _, wait := range webhookBackoff {
		if err == nil {
			return nil
		}
		time.Sleep(wait)
		err = postWebhookOnce(url, body)
	}
	return err
}

// postWebhookOnce makes one delivery. It gives up when no slot frees within
// webhookQueueWait.
func postWebhookOnce(url string, body []byte) error {
	select {
	case webhookSlots <- struct{}{}:
		defer func() { <-webhookSlots }()
	case <-time.After(webhookQueueWait):
		return fmt.Errorf("webhook receiver is backed up (%d deliveries in flight)", cap(webhookSlots))
	}
	resp, err := webhookClient.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	// Draining lets the connection be reused for the next delivery.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("webhook receiver answered %s", resp.Status)
	}
	return nil
}

// isGroupAdmin reports whether user is an admin of group, asking the server.
// It runs only for a revoke of someone else's message, so the round trip is
// rare; any error counts as "not an admin" and the revoke is ignored.
// A variable so tests can answer without a server.
var isGroupAdmin = func(client *whatsmeow.Client, group, user types.JID) bool {
	if client == nil {
		return false
	}
	info, err := client.GetGroupInfo(context.Background(), group)
	if err != nil || info == nil {
		return false
	}
	u := user.ToNonAD()
	for _, p := range info.Participants {
		if (p.IsAdmin || p.IsSuperAdmin) && (p.JID.ToNonAD() == u || p.LID.ToNonAD() == u || p.PhoneNumber.ToNonAD() == u) {
			return true
		}
	}
	return false
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	chatJID := normalizeUserJID(client, msg.Info.Chat).String()
	sender := normalizeUserJID(client, msg.Info.Sender).User

	// A live event with no timestamp is a re-delivery WhatsApp could not date
	// (seen for old own messages replayed at reconnect). Storing it would stamp
	// it with the arrival time and float it to the top of the chat, and the
	// upsert would overwrite a correct timestamp if the row already exists —
	// history sync skips these too, so do the same here.
	if msg.Info.Timestamp.IsZero() {
		logger.Warnf("Skipping message %s in %s: no timestamp", msg.Info.ID, chatJID)
		return
	}

	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// NOTE: the chat row's last_message_time is bumped only once a message row
	// is actually about to be stored (see below). Bumping it up front let every
	// content-less event — reactions, edits/revokes, undecryptable secrets,
	// empty protocol messages — advance the chat's "last activity" with no
	// message behind it, so the manager's chat list showed a newer date than
	// the newest bubble in the conversation.

	if debugRawMessages {
		logger.Infof("MSG-DEBUG id=%s chat=%s type=%s cat=%s raw=%s", msg.Info.ID, chatJID, msg.Info.Type, msg.Info.Category, redactedMessageJSON(msg.Message))
	}

	// Modern clients deliver OTHER parties' message edits (and poll/event edits)
	// as an encrypted SecretEncryptedMessage — the plaintext is a BuildEdit-shaped
	// message (EditedMessage → ProtocolMessage MESSAGE_EDIT). Decrypt in place so
	// the protocol-message handler below applies it like a plain edit. Without
	// this the event has no text/media and is silently dropped. Own-device edits
	// still arrive as plain ProtocolMessage and skip this path. Decryption needs
	// the target's MessageSecret, which whatsmeow stores on receipt — edits of
	// messages received before this bridge existed can't decrypt (logged, skipped).
	if sem := msg.Message.GetSecretEncryptedMessage(); sem != nil {
		decrypted, decErr := client.DecryptSecretEncryptedMessage(context.Background(), msg)
		if decErr != nil {
			logger.Warnf("Failed to decrypt secret-encrypted message %s (type %s, target %s): %v",
				msg.Info.ID, sem.GetSecretEncType().String(), sem.GetTargetMessageKey().GetID(), decErr)
			return
		}
		msg.Message = decrypted
	}

	// Keep each event's details for edits/cancellations sent from this line.
	noteEventMessage(messageStore, msg, chatJID)

	// An RSVP to an event is stored against the event, like a reaction, and
	// never becomes a message of its own.
	if handleEventResponse(client, messageStore, msg, chatJID, sender, logger) {
		return
	}

	// Scheduled messages (scheduled.go): a notice row for our own, and a
	// cancel turns it into a cancelled one; others' wait for their reveal.
	if handleScheduledIncoming(client, messageStore, msg, chatJID, sender, logger) {
		return
	}

	// Reactions carry no text/media, so the empty-content guard below would drop
	// them. Persist them against their target message instead so the MCP's
	// /messages output can surface them (empty text = the sender cleared theirs).
	if reaction := unwrapMessage(msg.Message).GetReactionMessage(); reaction != nil {
		target := ""
		if k := reaction.GetKey(); k != nil {
			target = k.GetID()
		}
		if target != "" {
			if reaction.GetText() == "" {
				if err := messageStore.DeleteReaction(target, sender); err != nil {
					logger.Warnf("Failed to delete reaction: %v", err)
				}
			} else if err := messageStore.StoreReaction(chatJID, target, sender, reaction.GetText(), msg.Info.Timestamp); err != nil {
				logger.Warnf("Failed to store reaction: %v", err)
				return
			}
			sendMessageWebhook(client, msg, chatJID)
		}
		return
	}

	// Edits and deletes arrive as protocol messages targeting an earlier
	// message. Apply them to the stored row so the MCP reflects the change
	// instead of showing stale (or deleted) content.
	if pm := unwrapMessage(msg.Message).GetProtocolMessage(); pm != nil {
		target := ""
		if k := pm.GetKey(); k != nil {
			target = k.GetID()
		}
		if target != "" {
			// Only the author may change a row (see UpdateOwnMessageContent);
			// in a group an admin may also delete someone else's message.
			senders := []string{sender}
			// A row may have been stored under the author's LID or phone number,
			// whichever was known then, so both spellings count as the author.
			for _, alt := range []string{msg.Info.Sender.User, msg.Info.SenderAlt.User} {
				if alt != "" && !slices.Contains(senders, alt) {
					senders = append(senders, alt)
				}
			}
			switch pm.GetType() {
			case waE2E.ProtocolMessage_REVOKE:
				changed, err := messageStore.DeleteOwnMessage(chatJID, target, msg.Info.IsFromMe, senders)
				// The admin check asks WhatsApp for the group's members, so it only
				// runs for a message we actually hold: revokes of made-up IDs must
				// not turn into a stream of server calls.
				_, _, exists := messageStore.messageAuthor(target, chatJID)
				if err == nil && !changed && exists && msg.Info.IsGroup && isGroupAdmin(client, msg.Info.Chat, msg.Info.Sender) {
					err = messageStore.DeleteMessage(chatJID, target)
					changed = err == nil
				}
				if err != nil {
					logger.Warnf("Failed to delete revoked message: %v", err)
				} else if !changed && !exists {
					messageStore.savePendingRevoke(chatJID, target, msg.Info.IsFromMe, senders)
				} else if !changed {
					logger.Infof("Ignored revoke of %s in %s from %s: not the author or a group admin", target, chatJID, msg.Info.Sender)
				} else {
					// Only a delete the store accepted (author or group admin) goes out,
					// so a forged revoke never reaches the webhook either.
					sendMessageWebhook(client, msg, chatJID)
				}
			case waE2E.ProtocolMessage_MESSAGE_EDIT:
				edited := extractTextContent(pm.GetEditedMessage())
				if edited == "" {
					edited = captionOf(pm.GetEditedMessage())
				}
				if edited == "" {
					// An edited or cancelled event.
					edited = eventContent(unwrapMessage(pm.GetEditedMessage()))
				}
				if edited != "" {
					changed, err := messageStore.UpdateOwnMessageContent(chatJID, target, msg.Info.IsFromMe, senders, edited+" (edited)")
					if err != nil {
						logger.Warnf("Failed to apply message edit: %v", err)
					} else if !changed {
						logger.Infof("Ignored edit of %s in %s from %s: not the author", target, chatJID, msg.Info.Sender)
					} else {
						if ev := unwrapMessage(pm.GetEditedMessage()).GetEventMessage(); ev != nil {
							// WhatsApp shows an event edit in the chat ("Lee updated …").
							storeEventNotice(client, messageStore, chatJID, msg.Info.ID, target, sender, msg.Info.IsFromMe, msg.Info.Timestamp, ev)
						}
						// Like revokes: only an edit the author made is forwarded.
						sendMessageWebhook(client, msg, chatJID)
					}
				}
			}
		}
		return
	}

	content := extractTextContent(msg.Message)

	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	if content == "" {
		content = captionOf(msg.Message)
	}

	// View-once media is marked the way our own view-once sends are, so
	// readers (the MCP, the manager) show a placeholder instead of the media.
	if mediaType != "" && isViewOnceEvent(msg) {
		content = viewOnceContent(content)
	}

	if content == "" && mediaType == "" {
		// A shared contact keeps its vCard; other non-text / non-basic-media
		// messages (location, poll) get a label so they're stored and visible
		// in the MCP instead of being dropped.
		content = contactCardContent(unwrapMessage(msg.Message))
		if content == "" {
			content = describeMessage(unwrapMessage(msg.Message))
		}
	}

	if content == "" && mediaType == "" {
		return
	}

	// Reply context: if this message quotes another, capture the quoted id,
	// author and a short text preview so the store can render a quote box above
	// the reply (mirrors the same fields the webhook payload carries).
	quotedID, quotedSender, quotedContent := quotedFromMessage(unwrapMessage(msg.Message))

	// Forwarded marker rides in the same ContextInfo; persist it so the manager
	// can show a "Forwarded" label above the message.
	isForwarded := contextInfoOf(unwrapMessage(msg.Message)).GetIsForwarded()

	// The chat row is upserted with the same timestamp the message row gets, so
	// chats.last_message_time can never run ahead of the newest stored message.
	if err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp); err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	err := messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaDirectPath(msg.Message),
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
		quotedID,
		quotedSender,
		quotedContent,
		isForwarded,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
		return
	}

	// Count genuinely-unread incoming messages so the manager's unread board
	// mirrors the phone. Skip status broadcasts (not a real chat). An outgoing
	// message (sent from any of our devices) means we've seen the chat, so
	// WhatsApp treats it as read — clear the badge to match, otherwise a chat
	// you replied to on your phone lingers as unread on the board.
	if chatJID != "status@broadcast" {
		if !msg.Info.IsFromMe {
			if err := messageStore.IncrementUnread(chatJID); err != nil {
				logger.Warnf("Failed to increment unread: %v", err)
			}
		} else if err := messageStore.SetUnreadCount(chatJID, 0); err != nil {
			logger.Warnf("Failed to clear unread on outgoing: %v", err)
		}
	}
	timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
	direction := "←"
	if msg.Info.IsFromMe {
		direction = "→"
	}

	if mediaType != "" {
		slog.Info("message", "ts", timestamp, "direction", direction, "sender", sender, "media_type", mediaType, "filename", filename, "content", content)
	} else if content != "" {
		slog.Info("message", "ts", timestamp, "direction", direction, "sender", sender, "content", content)
	}

	// Fire the webhook only after the message is durably stored, so a webhook
	// consumer never observes a message that the MCP's own message store lacks.
	sendMessageWebhook(client, msg, chatJID)
}

// sendMessageWebhook posts msg to WEBHOOK_URL in the background. It serves new
// messages and the changes made to earlier ones (reactions, edits, revokes),
// which buildWebhookPayload labels by message_type with target_message_id.
func sendMessageWebhook(client *whatsmeow.Client, msg *events.Message, chatJID string) {
	postMessageWebhook(client, msg, chatJID, false)
}

// postMessageWebhook does the work of sendMessageWebhook. sentFromAPI marks a
// message this bridge sent itself: it is posted only when WEBHOOK_SENT_MESSAGES
// is on, and carries "sent_from_api": true so a receiver can tell it apart from
// one typed on the phone.
func postMessageWebhook(client *whatsmeow.Client, msg *events.Message, chatJID string, sentFromAPI bool) {
	go func() {
		cfg, err := config.LoadConfig()
		if err != nil {
			return
		}
		defer func() {
			if r := recover(); r != nil {
				log.Println("Recovered in webhook goroutine:", r)
			}
		}()
		if cfg.WebhookUrl == "" || (sentFromAPI && !cfg.WebhookSentMessages) {
			return
		}

		payload := buildWebhookPayload(client, msg, chatJID)
		if sentFromAPI {
			payload["sent_from_api"] = true
		}

		jsonData, err := json.Marshal(payload)
		if err != nil {
			log.Println("Webhook marshal error:", err)
			return
		}

		if err := postWebhook(cfg.WebhookUrl, jsonData); err != nil {
			slog.Warn("webhook delivery failed after retries; the receiver did not get this message",
				"message_id", msg.Info.ID, "chat_jid", chatJID, "error", err)
			return
		}

		slog.Info("Webhook sent",
			"message_id", msg.Info.ID,
			"chat_jid", chatJID,
		)
	}()
}

// webhookSelfSend reports a message this client just sent to the webhook, in
// the same shape as a received message, when WEBHOOK_SENT_MESSAGES is on.
// WhatsApp never echoes a send back to the device that sent it, so without this
// a message sent through the REST API or the MCP tools is invisible to webhook
// consumers: they see only the customer's replies, and a conversation already
// answered through the API looks unanswered. is_from_me=true with the real
// stanza ID lets a consumer tie the event to the send it made.
func webhookSelfSend(client *whatsmeow.Client, id string, chat types.JID, msg *waE2E.Message, sentAt time.Time) {
	if client.Store.ID == nil {
		return
	}
	evt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   client.Store.ID.ToNonAD(),
				IsFromMe: true,
				IsGroup:  chat.Server == types.GroupServer,
			},
			ID:        id,
			Timestamp: sentAt,
		},
		Message: msg,
	}
	postMessageWebhook(client, evt, chat.String(), true)
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
	FileScan
}

// StoreMediaInfo Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	if isPostgres {
		_, err := store.db.Exec(
			`UPDATE messages 
					 SET url = $1, 
						 media_key = $2, 
						 file_sha256 = $3, 
						 file_enc_sha256 = $4, 
						 file_length = $5 
					 WHERE id = $6 AND chat_jid = $7`,
			url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
		)
		return err
	}

	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// GetMediaInfo Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	if isPostgres {
		err = store.db.QueryRow(
			`SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length 
					 FROM messages
					 WHERE id = $1 AND chat_jid = $2 AND deleted_at IS NULL`,
			id, chatJID,
		).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)
	} else {
		err = store.db.QueryRow(
			"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL",
			id, chatJID,
		).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)
	}

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// GetMessageSourceInfo returns the sender (phone user part) and direction of a
// stored message — the bits needed to address a media retry receipt.
func (store *MessageStore) GetMessageSourceInfo(id, chatJID string) (string, bool, error) {
	var sender string
	var isFromMe bool
	var err error
	if isPostgres {
		err = store.db.QueryRow(
			`SELECT sender, is_from_me FROM messages WHERE id = $1 AND chat_jid = $2`,
			id, chatJID,
		).Scan(&sender, &isFromMe)
	} else {
		err = store.db.QueryRow(
			"SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?",
			id, chatJID,
		).Scan(&sender, &isFromMe)
	}
	return sender, isFromMe, err
}

// GetMediaDirectPath returns the stored direct path, or "" when the message
// predates the column or carried none.
func (store *MessageStore) GetMediaDirectPath(id, chatJID string) string {
	q := "SELECT COALESCE(direct_path, '') FROM messages WHERE id = ? AND chat_jid = ?"
	if isPostgres {
		q = "SELECT COALESCE(direct_path, '') FROM messages WHERE id = $1 AND chat_jid = $2"
	}
	var path string
	_ = store.db.QueryRow(q, id, chatJID).Scan(&path)
	return path
}

// SetMediaDirectPath stores a media retry's re-upload path. Callers must have
// downloaded and decrypted the media from it first: a re-upload that does not
// match the message's media key would otherwise replace a working path with
// one that fails every download. url is left untouched.
func (store *MessageStore) SetMediaDirectPath(id, chatJID, path string) error {
	q := "UPDATE messages SET direct_path = ? WHERE id = ? AND chat_jid = ?"
	if isPostgres {
		q = "UPDATE messages SET direct_path = $1 WHERE id = $2 AND chat_jid = $3"
	}
	_, err := store.db.Exec(q, path, id, chatJID)
	return err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, FileScan, error) {
	ok, mediaType, filename, path, data, err := fetchMedia(client, messageStore, messageID, chatJID)
	if !ok || err != nil {
		return ok, mediaType, filename, path, FileScan{}, err
	}
	// Check the bytes once; later calls reuse the stored verdict. The file is
	// only read, never opened or unpacked, and is delivered either way.
	scan, fromBytes := messageStore.GetFileScan(messageID, chatJID)
	if !fromBytes {
		if data == nil {
			if data, err = os.ReadFile(path); err != nil {
				return false, "", "", "", FileScan{}, fmt.Errorf("failed to read media for scanning: %v", err)
			}
		}
		scan = scanFile(mediaType, filename, data)
		if err := messageStore.SaveFileScan(messageID, chatJID, scan); err != nil {
			slog.Warn("failed to save file scan", "message_id", messageID, "error", err)
		}
		if scan.Status != scanClean {
			slog.Warn("flagged received file", "message_id", messageID, "chat_jid", chatJID, "status", scan.Status, "reason", scan.Reason, "sha256", scan.SHA256)
		}
	}
	return true, mediaType, filename, path, scan, nil
}

// storableChatJID reports whether a chat JID from history sync is one WhatsApp
// actually uses. The chat JID later names the chat's media folder, so a value
// like "x@/../../elsewhere" must never reach the store.
func storableChatJID(jid types.JID) bool {
	switch jid.Server {
	case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer, types.NewsletterServer, types.BroadcastServer,
		types.BotServer, types.HostedServer, types.HostedLIDServer, types.MessengerServer, types.InteropServer:
	default:
		return false
	}
	return jid.User != "" && !strings.ContainsAny(jid.User, `/\`) && !strings.Contains(jid.User, "..")
}

// fileMatchesSHA256 reports whether data is the file a message's
// WhatsApp-verified hash names. The hash comes from the sender's message, so a
// missing or malformed one names no file: the store has kept file_sha256 since
// its first schema, and a valid download always has a 32-byte hash.
func fileMatchesSHA256(data, want []byte) bool {
	if len(want) != sha256.Size {
		return false
	}
	sum := sha256.Sum256(data)
	return bytes.Equal(sum[:], want)
}

// fileAtPathMatchesSHA256 is fileMatchesSHA256 for a file on disk, hashed as
// a stream so a large video is not read into memory just to be compared. The
// error is the open error: a missing file is a free name.
func fileAtPathMatchesSHA256(path string, want []byte) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if len(want) != sha256.Size {
		return false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, nil
	}
	return bytes.Equal(h.Sum(nil), want), nil
}

// fetchMedia downloads a message's media to the chat's media folder (or finds
// it already there). data holds the bytes when they were just downloaded or
// read back from disk.
func fetchMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, []byte, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	chatDir := fmt.Sprintf("store/%s", strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// GetMediaInfo skips revoked rows: once the sender deleted a message
		// for everyone, its media is no longer served.
		var deleted bool
		err = messageStore.db.QueryRow(
			pgPlaceholders("SELECT media_type, filename, deleted_at IS NOT NULL FROM messages WHERE id = ? AND chat_jid = ?"),
			messageID, chatJID,
		).Scan(&mediaType, &filename, &deleted)
		if err != nil {
			return false, "", "", "", nil, fmt.Errorf("failed to find message: %v", err)
		}
		if deleted {
			return false, "", "", "", nil, fmt.Errorf("message deleted")
		}
	}

	if mediaType == "" {
		return false, "", "", "", nil, fmt.Errorf("not a media message")
	}

	// The chat JID names the folder, so it must stay a direct child of store/.
	absStore, err := filepath.Abs("store")
	if err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to get absolute path: %v", err)
	}
	absChatDir, err := filepath.Abs(chatDir)
	if err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to get absolute path: %v", err)
	}
	if filepath.Dir(absChatDir) != absStore {
		return false, "", "", "", nil, fmt.Errorf("chat folder escapes the store: %q", chatJID)
	}
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to create chat directory: %v", err)
	}
	// The file name comes from the sender (or a hash prefix a sender can copy),
	// so a file already at that path may be another message's. Reuse it only
	// when it is this message's file; otherwise this message gets its own
	// hash-qualified name. Rows stored before names were sanitized on arrival
	// can still hold a sender's "../" path, so every name is cleaned again and
	// refused if it would land outside the chat folder.
	stem := mediaStem(mediaType, fileSHA256)
	var absPath string
	for _, candidate := range []string{filename, stem + "_" + filename} {
		filename = safeMediaFilename(candidate, stem)
		localPath = fmt.Sprintf("%s/%s", chatDir, filename)
		if absPath, err = filepath.Abs(localPath); err != nil {
			return false, "", "", "", nil, fmt.Errorf("failed to get absolute path: %v", err)
		}
		if filepath.Dir(absPath) != absChatDir {
			return false, "", "", "", nil, fmt.Errorf("media filename escapes the chat folder: %q", filename)
		}
		matches, err := fileAtPathMatchesSHA256(localPath, fileSHA256)
		if err != nil {
			break // free name: download to it
		}
		if matches {
			// nil data: the caller reads the file only if it still needs scanning.
			return true, mediaType, filename, absPath, nil, nil
		}
	}

	// Candidate CDN paths, best first: the stored direct path (the message's own,
	// or a verified retry re-upload), then the one derived from url.
	var paths []string
	for _, p := range []string{messageStore.GetMediaDirectPath(messageID, chatJID), urlDirectPath(url)} {
		if p != "" && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}

	if len(paths) == 0 || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", nil, fmt.Errorf("incomplete media information for download")
	}

	slog.Info("attempting to download media", "message_id", messageID, "chat_jid", chatJID)

	waMediaType, ok := waMediaTypeFor(mediaType)
	if !ok {
		return false, "", "", "", nil, fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	var mediaData []byte
	expired := false
	for _, p := range paths {
		downloader.DirectPath = p
		var keyType whatsmeow.MediaType
		mediaData, keyType, err = downloadWithKeyFallback(waMediaType, func(t whatsmeow.MediaType) ([]byte, error) {
			downloader.MediaType = t
			return client.Download(context.Background(), downloader)
		})
		downloader.MediaType = keyType
		if err == nil {
			break
		}
		expired = expired || isExpiredMediaErr(err)
	}
	if err != nil {
		// 403/404/410 mean the encrypted blob has expired off WhatsApp's CDN.
		// Ask the sender's device to re-upload it (silent protocol receipt) and
		// retry from the fresh direct path before giving up.
		if expired {
			mediaData, err = retryExpiredMedia(client, messageStore, messageID, chatJID, downloader)
		}
		if err != nil {
			return false, "", "", "", nil, fmt.Errorf("failed to download media: %v", err)
		}
	}

	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", nil, fmt.Errorf("failed to save media file: %v", err)
	}

	slog.Info("successfully downloaded media", "media_type", mediaType, "key_type", downloader.MediaType, "path", absPath, "bytes", len(mediaData))
	return true, mediaType, filename, absPath, mediaData, nil
}

// mediaRetryWaiter is the shared state for one in-flight media retry. The
// first download request for a message owns it (sends the receipt, waits on
// ch, fills data/err, closes done); any concurrent request for the same
// message joins by waiting on done and sharing the result instead of sending
// a duplicate retry receipt.
type mediaRetryWaiter struct {
	ch   chan *events.MediaRetry // event handler delivers the response here
	done chan struct{}           // closed by the owner once data/err are set
	data []byte
	err  error
}

// pendingMediaRetries maps a message ID to its in-flight mediaRetryWaiter.
var pendingMediaRetries sync.Map // string (message ID) -> *mediaRetryWaiter

// mediaRetryTimeout is how long a download request waits for the sender's
// device to answer a media retry receipt before giving up (the device may be
// offline; the response can still arrive later and a later request retries).
const mediaRetryTimeout = 30 * time.Second

// isExpiredMediaErr reports whether a download failure means the encrypted
// blob is gone from WhatsApp's CDN, or the blob the CDN served does not match
// the message's media key (invalid HMAC). Either way a media retry receipt can
// make the sender's device re-upload a fresh copy, so both trigger the retry.
func isExpiredMediaErr(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaHMAC)
}

// retryExpiredMedia handles expired CDN media: it sends a media retry receipt
// (an invisible protocol stanza — nothing appears in the chat) asking the
// original sender's device to re-upload the file, waits for the MediaRetry
// notification, and re-downloads from the fresh direct path it carries.
func retryExpiredMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string, d *MediaDownloader) ([]byte, error) {
	w := &mediaRetryWaiter{ch: make(chan *events.MediaRetry, 1), done: make(chan struct{})}
	if existing, inFlight := pendingMediaRetries.LoadOrStore(messageID, w); inFlight {
		// Another request already asked the sender's device to re-upload this
		// message's media — join its wait and share the outcome instead of
		// erroring out or sending a duplicate retry receipt.
		ew := existing.(*mediaRetryWaiter)
		<-ew.done
		return ew.data, ew.err
	}
	defer func() {
		pendingMediaRetries.Delete(messageID)
		close(w.done)
	}()
	w.data, w.err = performMediaRetry(client, messageStore, messageID, chatJID, d, w.ch)
	return w.data, w.err
}

// performMediaRetry does the actual receipt send + wait + re-download for the
// owning request; joiners never enter here.
func performMediaRetry(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string, d *MediaDownloader, ch chan *events.MediaRetry) ([]byte, error) {
	sender, isFromMe, err := messageStore.GetMessageSourceInfo(messageID, chatJID)
	if err != nil {
		return nil, fmt.Errorf("media expired on WhatsApp's servers and sender lookup failed: %v", err)
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return nil, fmt.Errorf("media expired on WhatsApp's servers and chat JID is invalid: %v", err)
	}
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chat,
			Sender:   types.NewJID(sender, types.DefaultUserServer),
			IsFromMe: isFromMe,
			IsGroup:  chat.Server == types.GroupServer,
		},
		ID: messageID,
	}

	if err := client.SendMediaRetryReceipt(context.Background(), info, d.MediaKey); err != nil {
		return nil, fmt.Errorf("media expired and the re-upload request failed to send: %v", err)
	}
	slog.Info("media expired on CDN; requested re-upload from sender's device",
		"message_id", messageID, "chat_jid", chatJID, "from_me", isFromMe)

	select {
	case evt := <-ch:
		notif, decErr := whatsmeow.DecryptMediaRetryNotification(evt, d.MediaKey)
		if decErr != nil {
			if errors.Is(decErr, whatsmeow.ErrMediaNotAvailableOnPhone) {
				return nil, fmt.Errorf("media expired and the sender's device no longer has the file")
			}
			return nil, fmt.Errorf("media expired and the retry response could not be decrypted: %v", decErr)
		}
		if notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
			return nil, fmt.Errorf("media expired and the sender's device could not re-upload it (result: %s)", notif.GetResult())
		}
		data, _, dlErr := downloadWithKeyFallback(d.MediaType, func(t whatsmeow.MediaType) ([]byte, error) {
			return client.DownloadMediaWithPath(context.Background(),
				notif.GetDirectPath(), d.FileEncSHA256, d.FileSHA256, d.MediaKey, t, "", false)
		})
		if dlErr != nil {
			// Not persisted: a re-upload that fails here (typically a ciphertext
			// that does not match this message's media key) must not replace the
			// stored path, or every later download fails on it for good.
			return nil, fmt.Errorf("re-download after media retry failed: %v", dlErr)
		}
		// Downloaded and decrypted, so the path is known good — keep it for
		// later downloads.
		if err := messageStore.SetMediaDirectPath(messageID, chatJID, notif.GetDirectPath()); err != nil {
			slog.Warn("failed to persist re-uploaded media path",
				"message_id", messageID, "chat_jid", chatJID, "error", err)
		}
		slog.Info("media retry succeeded; downloaded re-uploaded media",
			"message_id", messageID, "bytes", len(data))
		return data, nil
	case <-time.After(mediaRetryTimeout):
		return nil, fmt.Errorf("media expired; asked the sender's device to re-upload but got no response yet (device may be offline) — try again in a minute")
	}
}

// handleMediaRetryResponse processes a sender's answer to a media retry
// receipt. A download request waiting on it gets the event and persists the
// path itself once it has decrypted the media. An answer that arrives after the
// waiter timed out is checked here the same way — downloaded and decrypted —
// and only then persisted, so the next download uses it without a new
// round-trip to the sender's device.
func handleMediaRetryResponse(client *whatsmeow.Client, messageStore *MessageStore, evt *events.MediaRetry) {
	msgID := string(evt.MessageID)
	if w, ok := pendingMediaRetries.Load(msgID); ok {
		select {
		case w.(*mediaRetryWaiter).ch <- evt:
		default:
		}
		return
	}

	chatJID := normalizeUserJID(client, evt.ChatID).String()
	mediaType, _, _, mediaKey, fileSHA256, fileEncSHA256, _, err := messageStore.GetMediaInfo(msgID, chatJID)
	if err != nil || len(mediaKey) == 0 {
		return
	}
	waType, ok := waMediaTypeFor(mediaType)
	if !ok {
		return
	}
	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
	if err != nil || notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
		return
	}
	if _, _, err := downloadWithKeyFallback(waType, func(t whatsmeow.MediaType) ([]byte, error) {
		return client.DownloadMediaWithPath(context.Background(),
			notif.GetDirectPath(), fileEncSHA256, fileSHA256, mediaKey, t, "", false)
	}); err != nil {
		slog.Warn("late media retry response does not decrypt; keeping the stored path",
			"message_id", msgID, "chat_jid", chatJID, "error", err)
		return
	}
	if err := messageStore.SetMediaDirectPath(msgID, chatJID, notif.GetDirectPath()); err != nil {
		slog.Warn("failed to persist refreshed media path from retry response",
			"message_id", msgID, "chat_jid", chatJID, "error", err)
		return
	}
	slog.Info("persisted refreshed media path from retry response",
		"message_id", msgID, "chat_jid", chatJID)
}

// waMediaTypeFor maps a stored media_type to whatsmeow's download key type.
func waMediaTypeFor(mediaType string) (whatsmeow.MediaType, bool) {
	switch mediaType {
	case "image", "sticker":
		return whatsmeow.MediaImage, true
	case "video":
		return whatsmeow.MediaVideo, true
	case "audio":
		return whatsmeow.MediaAudio, true
	case "document":
		return whatsmeow.MediaDocument, true
	}
	return "", false
}

// downloadWithKeyFallback runs download with mediaType's keys and returns the
// key type that worked. WhatsApp Web/Desktop sometimes sends a photo as a
// documentMessage (mimetype image/*) while uploading and encrypting it as an
// image — such media sits under the /o1/v/... CDN path class rather than the
// document class t62.7119 — so the ciphertext is genuine but the
// "WhatsApp Document Keys" expansion fails the HMAC check every time. A document
// that fails its HMAC is retried with image keys; if that fails too, the
// original error is returned.
func downloadWithKeyFallback(mediaType whatsmeow.MediaType, download func(whatsmeow.MediaType) ([]byte, error)) ([]byte, whatsmeow.MediaType, error) {
	data, err := download(mediaType)
	if err == nil || mediaType != whatsmeow.MediaDocument || !errors.Is(err, whatsmeow.ErrInvalidMediaHMAC) {
		return data, mediaType, err
	}
	if data, imgErr := download(whatsmeow.MediaImage); imgErr == nil {
		return data, whatsmeow.MediaImage, nil
	}
	return nil, mediaType, err
}

// urlDirectPath is extractDirectPathFromURL for a possibly empty url.
func urlDirectPath(url string) string {
	if url == "" {
		return ""
	}
	return extractDirectPathFromURL(url)
}

func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...
	//
	// The query string MUST be kept: it carries the CDN auth tokens (oh=, oe=),
	// and whatsmeow's downloadMediaWithPath appends its own params with "&",
	// assuming the direct path still contains its "?" — a stripped path yields
	// ".../x.enc&hash=..." which the CDN answers with 403, previously
	// misdiagnosed here as expired media.

	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	return "/" + parts[1]
}

// Start a REST API server to expose the WhatsApp client functionality
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, cfg *config.Config, state *wastate.State) {
	apiMux := http.NewServeMux()

	// Send message
	// Group info — returns the full participant roster so the manager's mention
	// picker can offer every member, not just those who've spoken in the thread.
	apiMux.HandleFunc("/group-info", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			JID string `json:"jid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		gjid, err := types.ParseJID(req.JID)
		if err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid jid: %v", err))
			return
		}
		info, err := client.GetGroupInfo(context.Background(), gjid)
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to get group info: %v", err))
			return
		}
		participants := make([]map[string]interface{}, 0, len(info.Participants))
		for _, pp := range info.Participants {
			participants = append(participants, groupInfoParticipant(client, pp))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"participants": participants})
	})

	// Edit — replace the text of one of our own sent messages (WhatsApp permits
	// edits within ~15 min). Updates our store so the change shows locally too.
	apiMux.HandleFunc("/edit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Recipient string `json:"recipient"`
			MessageID string `json:"message_id"`
			NewText   string `json:"new_text"`
			// MentionedJIDs tags participants in the edited text, as on /send.
			// WhatsApp replaces the whole message on edit, so mentions not sent
			// again here stop being tags and show as plain "@<number>" text.
			MentionedJIDs []string `json:"mentioned_jids,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Recipient == "" || req.MessageID == "" || req.NewText == "" {
			respondError(w, http.StatusBadRequest, "recipient, message_id and new_text are required")
			return
		}
		chatJID, err := types.ParseJID(req.Recipient)
		if err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid recipient: %v", err))
			return
		}
		for _, m := range req.MentionedJIDs {
			if mj, perr := types.ParseJID(m); perr != nil || mj.User == "" {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid mentioned_jids entry %q", m))
				return
			}
		}
		chatJID = normalizeUserJID(client, chatJID)
		newContent := &waE2E.Message{Conversation: proto.String(req.NewText)}
		if len(req.MentionedJIDs) > 0 {
			newContent = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text:        proto.String(req.NewText),
				ContextInfo: &waE2E.ContextInfo{MentionedJID: req.MentionedJIDs},
			}}
		}
		editMsg := client.BuildEdit(chatJID, req.MessageID, newContent)
		if _, err := client.SendMessage(context.Background(), chatJID, editMsg); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to send edit: %v", err))
			return
		}
		presence.active(client)
		if messageStore != nil {
			if err := messageStore.UpdateMessageContent(chatJID.String(), req.MessageID, req.NewText+" (edited)"); err != nil {
				slog.Warn("failed to update edited message in store", "error", err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
	})

	// Revoke — delete one of our own messages for everyone. Marks it deleted in
	// our store so the tombstone shows locally too.
	apiMux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Recipient string `json:"recipient"`
			MessageID string `json:"message_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Recipient == "" || req.MessageID == "" {
			respondError(w, http.StatusBadRequest, "recipient and message_id are required")
			return
		}
		chatJID, err := types.ParseJID(req.Recipient)
		if err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid recipient: %v", err))
			return
		}
		chatJID = normalizeUserJID(client, chatJID)
		var sender types.JID
		if client.Store.ID != nil {
			sender = client.Store.ID.ToNonAD()
		}
		revokeMsg := client.BuildRevoke(chatJID, sender, req.MessageID)
		if _, err := client.SendMessage(context.Background(), chatJID, revokeMsg); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to send revoke: %v", err))
			return
		}
		presence.active(client)
		if messageStore != nil {
			if err := messageStore.DeleteMessage(chatJID.String(), req.MessageID); err != nil {
				slog.Warn("failed to mark revoked message in store", "error", err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
	})

	// React — add or remove (empty emoji) a reaction on a target message.
	// Mirrors edit/revoke but builds a ReactionMessage. `sender` is the target
	// message's author (required for group messages; defaults to the chat for
	// 1:1). Set from_me=true to react to one of our own messages.
	apiMux.HandleFunc("/react", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Recipient string `json:"recipient"`
			MessageID string `json:"message_id"`
			Emoji     string `json:"emoji"`
			Sender    string `json:"sender"`
			FromMe    bool   `json:"from_me"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Recipient == "" || req.MessageID == "" {
			respondError(w, http.StatusBadRequest, "recipient and message_id are required")
			return
		}
		chatJID, err := types.ParseJID(req.Recipient)
		if err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid recipient: %v", err))
			return
		}
		chatJID = normalizeUserJID(client, chatJID)
		// BuildReaction derives the key's FromMe from whether sender matches our
		// own JID, so own reactions need our JID; group reactions need the
		// participant; 1:1 defaults to the chat.
		var sender types.JID
		if req.FromMe {
			if client.Store.ID != nil {
				sender = client.Store.ID.ToNonAD()
			}
		} else if req.Sender != "" {
			// Callers send the author as bare phone digits ("60123456789"), and
			// ParseJID reads an @-less string as a SERVER, not a user — the LID
			// lookup then rejects it and the reaction keys an unmatchable
			// participant. Bare digits are a phone number.
			if !strings.Contains(req.Sender, "@") {
				req.Sender += "@" + types.DefaultUserServer
			}
			sender, err = types.ParseJID(req.Sender)
			if err != nil {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid sender: %v", err))
				return
			}
			if chatJID.Server == types.GroupServer {
				sender = reactionParticipant(client, chatJID, req.MessageID, sender)
			} else {
				sender = normalizeUserJID(client, sender)
			}
		} else {
			sender = chatJID
		}
		reactMsg := client.BuildReaction(chatJID, sender, req.MessageID, req.Emoji)
		if _, err := client.SendMessage(context.Background(), chatJID, reactMsg); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to send reaction: %v", err))
			return
		}
		presence.active(client)
		if messageStore != nil {
			var own string
			if client.Store.ID != nil {
				own = client.Store.ID.ToNonAD().String()
			}
			if req.Emoji == "" {
				if err := messageStore.DeleteReaction(req.MessageID, own); err != nil {
					slog.Warn("failed to delete reaction in store", "error", err)
				}
			} else if err := messageStore.StoreReaction(chatJID.String(), req.MessageID, own, req.Emoji, time.Now()); err != nil {
				slog.Warn("failed to store reaction in store", "error", err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
	})

	// POST /api/group/share-history. The old share sent a self-only
	// HISTORY_SYNC_NOTIFICATION to other users, which WhatsApp answers by
	// logging the number out (device_removed), so default builds answer 410.
	// A -tags grouphistory build sets shareGroupHistoryHandler to the native
	// share (grouphistory_send.go) for testing.
	apiMux.HandleFunc("/group/share-history", func(w http.ResponseWriter, r *http.Request) {
		if shareGroupHistoryHandler != nil {
			shareGroupHistoryHandler(client, messageStore)(w, r)
			return
		}
		respondError(w, http.StatusGone, "history sharing is disabled")
	})

	apiMux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" && req.MediaBase64 == "" {
			http.Error(w, "Message, media, or media_base64 is required", http.StatusBadRequest)
			return
		}

		slog.Info("received request to send message", "message", req.Message, "media_path", req.MediaPath, "schedule_at", req.ScheduleAt)

		var scheduleAt time.Time
		if req.ScheduleAt != "" {
			t, err := parseEventTime(req.ScheduleAt)
			if err != nil {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid schedule_at: %v", err))
				return
			}
			scheduleAt = t
		}

		// A reply that names only the quoted ID (the MCP send_message tool) gets
		// its preview and participant from the store. The manager sends all three.
		if req.QuotedID != "" && (req.QuotedText == "" || req.QuotedParticipant == "") {
			if err := fillQuote(client, messageStore, &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}

		success, message, sentID := sendWhatsAppMessage(client, messageStore, req.Recipient, req.Message, req.MediaPath, req.MediaBase64, req.MediaFilename, req.MediaMimetype, req.MentionedJIDs, req.QuotedID, req.QuotedText, req.QuotedParticipant, req.IsForwarded, req.NoDelay, req.SendAs, req.ViewOnce, scheduleAt)
		var reason string
		if !success {
			// Decode known WhatsApp nack codes (463 = reachout time-lock, 479 =
			// stale tcToken) into a readable message + a stable reason code, so
			// the logs and the manager UI explain the failure instead of just
			// echoing "server returned error 463".
			if r, friendly := classifySendError(message); r != "" {
				reason = r
				message = friendly
			}
		}
		slog.Info("message sent", "success", success, "message", message, "message_id", sentID, "reason", reason)
		w.Header().Set("Content-Type", "application/json")

		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		json.NewEncoder(w).Encode(SendMessageResponse{
			Success:   success,
			Message:   message,
			MessageID: sentID,
			Reason:    reason,
		})
	})

	apiMux.HandleFunc("/send-contact", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req SendContactRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Recipient == "" || req.Name == "" || len(req.Phones) == 0 {
			http.Error(w, "recipient, name and phones are required", http.StatusBadRequest)
			return
		}
		phones := make([]string, 0, len(req.Phones))
		for _, p := range req.Phones {
			digits := strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return r
				}
				return -1
			}, p)
			if len(digits) < 7 {
				http.Error(w, fmt.Sprintf("phone %q is not a full number with country code", p), http.StatusBadRequest)
				return
			}
			phones = append(phones, digits)
		}

		// Reuse the /send quote lookup so a bare quoted_id gets its preview and sender.
		quote := SendMessageRequest{Recipient: req.Recipient, QuotedID: req.QuotedID}
		if req.QuotedID != "" {
			if err := fillQuote(client, messageStore, &quote); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}

		success, message, sentID := sendContactMessage(client, messageStore, req.Recipient, req.Name, phones, quote.QuotedID, quote.QuotedText, quote.QuotedParticipant, req.NoDelay)
		var reason string
		if !success {
			if r, friendly := classifySendError(message); r != "" {
				reason = r
				message = friendly
			}
		}
		slog.Info("contact sent", "success", success, "message", message, "message_id", sentID, "reason", reason)
		w.Header().Set("Content-Type", "application/json")
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success:   success,
			Message:   message,
			MessageID: sentID,
			Reason:    reason,
		})
	})

	// Handler for downloading media
	apiMux.HandleFunc("/send-event", handleSendEvent(client, messageStore))
	apiMux.HandleFunc("/event-responses", handleEventResponses(messageStore))
	apiMux.HandleFunc("/edit-event", handleEditEvent(client, messageStore, false))
	apiMux.HandleFunc("/cancel-event", handleEditEvent(client, messageStore, true))
	apiMux.HandleFunc("/respond-event", handleRespondEvent(client, messageStore))
	registerScheduledRoutes(context.Background(), apiMux, client, messageStore)

	apiMux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		success, mediaType, filename, path, scan, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		w.Header().Set("Content-Type", "application/json")

		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
			FileScan: scan,
		})
	})

	// Logout — unlinks this device from WhatsApp (removes it from the phone's
	// Linked Devices), not just a local session wipe.
	apiMux.HandleFunc("/logout", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := client.Logout(context.Background()); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
	})

	// Manual chat resync — re-request history (re-seeds unread counts from
	// WhatsApp's own per-chat numbers) and re-fetch app state (replays read /
	// unread markers via MarkChatAsRead, and WA Business labels via LabelEdit /
	// LabelAssociationChat when EmitAppStateEventsOnFullSync is set). Both run
	// async; the data lands through the normal event handlers shortly after.
	apiMux.HandleFunc("/resync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if client.Store.ID == nil || !client.IsConnected() {
			respondError(w, http.StatusConflict, "not connected")
			return
		}
		go requestHistorySync(client, messageStore)
		go func() {
			for _, name := range []appstate.WAPatchName{appstate.WAPatchRegular, appstate.WAPatchRegularHigh, appstate.WAPatchRegularLow} {
				if err := client.FetchAppState(context.Background(), name, true, false); err != nil {
					slog.Warn("resync: fetch app state failed", "patch", string(name), "err", err)
					if errors.Is(err, appstate.ErrMismatchingLTHash) {
						requestAppStateRecovery(client, name)
					}
				}
			}
		}()
		respondJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// History replay (history_replay.go): re-download the saved pairing-upload
	// files and store them again, with no request to the phone.
	apiMux.HandleFunc("/history-replay", handleHistoryReplay(client, messageStore))

	// Per-chat history backfill — walks WhatsApp's on-demand history backwards
	// for one chat without re-pairing. POST starts it, GET reports progress.
	apiMux.HandleFunc("/backfill", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			chatJID := r.URL.Query().Get("chat_jid")
			if chatJID == "" {
				respondError(w, http.StatusBadRequest, "chat_jid required")
				return
			}
			st, ok := getBackfillStatus(chatJID)
			if !ok {
				respondJSON(w, http.StatusOK, map[string]interface{}{"chat_jid": chatJID, "running": false})
				return
			}
			respondJSON(w, http.StatusOK, st)
		case http.MethodPost:
			var body struct {
				ChatJID  string `json:"chat_jid"`
				Until    string `json:"until"`     // RFC3339; stop once the oldest stored message is at or before this
				MaxPages int    `json:"max_pages"` // optional cap, defaults to backfillMaxPages
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChatJID == "" {
				respondError(w, http.StatusBadRequest, "chat_jid required")
				return
			}
			chat, err := types.ParseJID(body.ChatJID)
			if err != nil {
				respondError(w, http.StatusBadRequest, "invalid chat_jid")
				return
			}
			until := time.Time{}
			if body.Until != "" {
				if until, err = time.Parse(time.RFC3339, body.Until); err != nil {
					respondError(w, http.StatusBadRequest, "until must be RFC3339")
					return
				}
			}
			if client.Store.ID == nil || !client.IsConnected() {
				respondError(w, http.StatusConflict, "not connected")
				return
			}
			chatJID := normalizeUserJID(client, chat).String()
			if !startBackfill(client, messageStore, chatJID, until, body.MaxPages) {
				respondError(w, http.StatusConflict, "backfill already running for this chat")
				return
			}
			st, _ := getBackfillStatus(chatJID)
			respondJSON(w, http.StatusAccepted, st)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Mark a chat as read — sends a real read receipt to WhatsApp (clearing the
	// unread state on the owner's phone, like opening the chat there would) and
	// zeroes the local unread badge so the manager's board reflects it at once.
	// Driven by the web UI when an operator opens a chat. No-op (still 200) when
	// the chat has no incoming message to receipt.
	apiMux.HandleFunc("/mark-read", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ChatJID string `json:"chat_jid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChatJID == "" {
			respondError(w, http.StatusBadRequest, "chat_jid required")
			return
		}
		chat, err := types.ParseJID(body.ChatJID)
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid chat_jid")
			return
		}
		// Clear the local badge unconditionally — the operator has seen the chat
		// in the manager regardless of whether we can send a receipt upstream.
		wasUnread, err := messageStore.ClearUnread(chat.String())
		if err != nil {
			slog.Warn("mark-read: clear unread failed", "chat", chat.String(), "err", err)
		}
		// Send the read receipt to WhatsApp so the phone (and the sender's ticks)
		// mirror it. Needs a concrete message ID + its sender; skip quietly if the
		// chat holds no incoming message or we're offline.
		if id, senderUser, ts, ok := messageStore.LatestIncoming(chat.String()); ok && client.IsConnected() {
			var sender types.JID
			if chat.Server == types.GroupServer {
				sender = types.NewJID(senderUser, types.DefaultUserServer)
			}
			if err := client.MarkRead(context.Background(), []types.MessageID{id}, time.Now(), chat, sender); err != nil {
				slog.Warn("mark-read: send receipt failed", "chat", chat.String(), "err", err)
			}
			// A receipt does not clear the phone's own unread flag. WhatsApp keeps
			// that flag in app state (MarkChatAsRead), so without this patch the
			// phone still counts the chat as unread, and the next history sync or
			// reconnect seeds the badge back from it. The manager calls this on
			// every chat open, so only a chat that was unread gets the patch, the
			// way WhatsApp Web does: one app-state write per real read.
			if wasUnread {
				key := &waCommon.MessageKey{
					RemoteJID: proto.String(chat.String()),
					FromMe:    proto.Bool(false),
					ID:        proto.String(string(id)),
				}
				if chat.Server == types.GroupServer {
					key.Participant = proto.String(sender.String())
				}
				go sendMarkChatRead(client, chat, ts, key)
			}
		}
		respondJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// ── WhatsApp Business labels (write path) ─────────────────────────────
	// Labels are app state: every mutation is sent to WhatsApp with
	// SendAppState so the phone (and other linked devices) pick it up, then
	// mirrored into wa_labels / wa_chat_labels right away so the manager sees
	// it without waiting for the echo event. A failed send leaves the mirror
	// untouched: the UI must never show a label the phone will not have.
	// Only a WhatsApp Business account has a label UI; the manager gates on
	// the "business" flag from /auth/status, and these handlers refuse too.
	requireBusiness := func(w http.ResponseWriter) bool {
		if client.Store.ID == nil || !client.IsConnected() {
			respondError(w, http.StatusConflict, "not connected")
			return false
		}
		if !isBusinessAccount(client) {
			respondError(w, http.StatusBadRequest, "Labels need a WhatsApp Business account")
			return false
		}
		return true
	}

	// Tag or untag one chat with an existing label.
	apiMux.HandleFunc("/labels/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ChatJID string `json:"chat_jid"`
			LabelID string `json:"label_id"`
			Labeled bool   `json:"labeled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChatJID == "" || body.LabelID == "" {
			respondError(w, http.StatusBadRequest, "chat_jid and label_id required")
			return
		}
		chat, err := types.ParseJID(body.ChatJID)
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid chat_jid")
			return
		}
		chat = normalizeUserJID(client, chat)
		if !requireBusiness(w) {
			return
		}
		if _, _, deleted, found, err := messageStore.GetWaLabel(body.LabelID); err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		} else if !found || deleted {
			respondError(w, http.StatusNotFound, "label not found")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if err := client.SendAppState(ctx, appstate.BuildLabelChat(chat, body.LabelID, body.Labeled)); err != nil {
			slog.Warn("labels: send chat label failed", "chat", chat.String(), "label", body.LabelID, "err", err)
			labelSendFailed(w, client, err)
			return
		}
		if err := messageStore.SetWaChatLabel(chat.String(), body.LabelID, body.Labeled); err != nil {
			slog.Warn("labels: mirror chat label failed", "chat", chat.String(), "label", body.LabelID, "err", err)
		}
		respondJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// Create (empty id) or edit (name / colour) a label.
	apiMux.HandleFunc("/labels", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Color int32  `json:"color"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			respondError(w, http.StatusBadRequest, "invalid body")
			return
		}
		body.Name = strings.TrimSpace(body.Name)
		if body.Name == "" || len([]rune(body.Name)) > 100 {
			respondError(w, http.StatusBadRequest, "name must be 1-100 characters")
			return
		}
		if body.Color < 0 || body.Color > 19 {
			respondError(w, http.StatusBadRequest, "color must be 0-19")
			return
		}
		if !requireBusiness(w) {
			return
		}
		id := strings.TrimSpace(body.ID)
		if id == "" {
			next, err := messageStore.NextWaLabelID()
			if err != nil {
				respondError(w, http.StatusInternalServerError, err.Error())
				return
			}
			id = next
		} else if _, _, deleted, found, err := messageStore.GetWaLabel(id); err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		} else if !found || deleted {
			respondError(w, http.StatusNotFound, "label not found")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if err := client.SendAppState(ctx, appstate.BuildLabelEdit(id, body.Name, body.Color, false)); err != nil {
			slog.Warn("labels: send label edit failed", "label", id, "err", err)
			labelSendFailed(w, client, err)
			return
		}
		if err := messageStore.UpsertWaLabel(id, body.Name, body.Color, false); err != nil {
			slog.Warn("labels: mirror label edit failed", "label", id, "err", err)
		}
		respondJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
	})

	// DELETE /labels/{id}: soft-delete a label and drop its chat associations.
	// GET /labels/{id} reports how many chats carry it (for the confirm step).
	apiMux.HandleFunc("/labels/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/labels/")
		if id == "" || strings.Contains(id, "/") {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		name, color, deleted, found, err := messageStore.GetWaLabel(id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !found || deleted {
			respondError(w, http.StatusNotFound, "label not found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			n, err := messageStore.CountWaChatLabel(id)
			if err != nil {
				respondError(w, http.StatusInternalServerError, err.Error())
				return
			}
			respondJSON(w, http.StatusOK, map[string]any{"id": id, "name": name, "color": color, "chats": n})
		case http.MethodDelete:
			if !requireBusiness(w) {
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			if err := client.SendAppState(ctx, appstate.BuildLabelEdit(id, name, color, true)); err != nil {
				slog.Warn("labels: send label delete failed", "label", id, "err", err)
				labelSendFailed(w, client, err)
				return
			}
			if err := messageStore.DeleteWaLabel(id); err != nil {
				slog.Warn("labels: mirror label delete failed", "label", id, "err", err)
			}
			respondJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Stream a typing indicator to a chat without sending a message. Driven by
	// the manager when an operator is typing in the composer, or by an upstream
	// caller (e.g. HR-AI) while it generates a reply — so the recipient sees
	// "typing…" during the genuine compose/think time. Composing presence expires
	// after ~10s, so the caller re-pings to keep it alive; "paused" clears it.
	// Cosmetic and best-effort: always 200 when a JID parses.
	apiMux.HandleFunc("/presence", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Recipient string `json:"recipient"`
			State     string `json:"state"` // "composing" | "paused"
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Recipient == "" {
			respondError(w, http.StatusBadRequest, "recipient required")
			return
		}
		rcpt := body.Recipient
		if !strings.Contains(rcpt, "@") {
			rcpt = rcpt + "@" + types.DefaultUserServer
		}
		jid, err := types.ParseJID(rcpt)
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid recipient")
			return
		}
		jid = normalizeUserJID(client, jid)
		state := types.ChatPresencePaused
		if body.State == "composing" {
			state = types.ChatPresenceComposing
		}
		sendChatPresence(client, jid, state)
		respondJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// List recent chats
	apiMux.HandleFunc("/chats", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		q := r.URL.Query().Get("q")
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		sortBy := r.URL.Query().Get("sort")
		unreadOnly := r.URL.Query().Get("unread_only") == "true"

		if limit < 1 {
			limit = 30
		}
		if page < 0 {
			page = 0
		}

		var queryPtr *string
		if q != "" {
			queryPtr = &q
		}

		chats, err := messageStore.ListChats(queryPtr, limit, page, true, sortBy, unreadOnly)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"chats": chats,
			"count": len(chats),
		})
	})

	// Get single chat
	apiMux.HandleFunc("/chats/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		jid := strings.TrimPrefix(r.URL.Path, "/chats/")
		if jid == "" {
			http.Error(w, "Missing chat JID", http.StatusBadRequest)
			return
		}

		chat, err := messageStore.GetChat(jid, true)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if chat == nil {
			http.Error(w, "Chat not found", http.StatusNotFound)
			return
		}

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"chat": chat,
		})
	})

	// List messages (very flexible)
	apiMux.HandleFunc("/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		params := ListMessagesParams{
			Limit:          50,
			Page:           0,
			IncludeContext: false,
			ContextBefore:  5,
			ContextAfter:   5,
		}

		q := r.URL.Query()
		if after := q.Get("after"); after != "" {
			params.After = after
		}
		if before := q.Get("before"); before != "" {
			params.Before = before
		}
		if chat := q.Get("chat"); chat != "" {
			params.ChatJid = &chat
		}
		if sender := q.Get("sender"); sender != "" {
			params.SenderPhoneNumber = &sender
		}
		if search := q.Get("search"); search != "" {
			params.Query = &search
		}
		if lim := q.Get("limit"); lim != "" {
			if v, err := strconv.Atoi(lim); err == nil && v > 0 {
				params.Limit = v
			}
		}
		if pg := q.Get("page"); pg != "" {
			if v, err := strconv.Atoi(pg); err == nil && v >= 0 {
				params.Page = v
			}
		}
		if ctx := q.Get("context"); ctx == "true" {
			params.IncludeContext = true
		}
		params.ContextBefore = contextParam(q.Get("context_before"), params.ContextBefore)
		params.ContextAfter = contextParam(q.Get("context_after"), params.ContextAfter)

		result, err := messageStore.ListMessages(params)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"result": result,
		})
	})

	// Get message + context
	apiMux.HandleFunc("/messages/context/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		messageID := strings.TrimPrefix(r.URL.Path, "/messages/context/")
		if messageID == "" {
			http.Error(w, "Missing message ID", http.StatusBadRequest)
			return
		}

		before, _ := strconv.Atoi(r.URL.Query().Get("before"))
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		if before == 0 {
			before = 6
		}
		if after == 0 {
			after = 6
		}

		ctx, err := messageStore.GetMessageContext(messageID, before, after)
		if err != nil {
			respondError(w, http.StatusNotFound, err.Error())
			return
		}

		respondJSON(w, http.StatusOK, ctx)
	})

	// Search contacts
	apiMux.HandleFunc("/contacts/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		query := r.URL.Query().Get("q")
		if query == "" {
			http.Error(w, "Missing search query (?q=...)", http.StatusBadRequest)
			return
		}

		contacts, err := messageStore.SearchContacts(query)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"contacts": contacts,
		})
	})

	// GET /api/group/participants?jid=<groupJID>
	// Full member roster for a group, so the manager's @-mention picker can offer
	// silent members too (not just those who have spoken in synced history).
	apiMux.HandleFunc("/group/participants", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		jidStr := r.URL.Query().Get("jid")
		if jidStr == "" {
			http.Error(w, "Missing group jid (?jid=...)", http.StatusBadRequest)
			return
		}
		gjid, err := types.ParseJID(jidStr)
		if err != nil {
			http.Error(w, "Invalid jid", http.StatusBadRequest)
			return
		}
		info, err := client.GetGroupInfo(context.Background(), gjid)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}

		type participant struct {
			Number string `json:"number"`
			Name   string `json:"name"`
			Admin  bool   `json:"admin"`
		}
		out := make([]participant, 0, len(info.Participants))
		for _, p := range info.Participants {
			// Prefer the real phone number; fall back to resolving the primary
			// (possibly @lid) JID to a phone number via the LID map. The number's
			// User part matches the manager's contacts-map keys and the bare-number
			// form its mention sender resolves against.
			pjid := p.PhoneNumber
			if pjid.User == "" {
				pjid = normalizeUserJID(client, p.JID)
			}
			number := pjid.User
			if number == "" {
				continue
			}
			name := ""
			if c, cErr := client.Store.Contacts.GetContact(context.Background(), pjid); cErr == nil {
				switch {
				case c.FullName != "":
					name = c.FullName
				case c.PushName != "":
					name = c.PushName
				case c.BusinessName != "":
					name = c.BusinessName
				case c.FirstName != "":
					name = c.FirstName
				}
			}
			// Members who hide their phone number expose only an obfuscated
			// DisplayName — use it so they don't surface as a bare LID number.
			if name == "" && p.DisplayName != "" {
				name = p.DisplayName
			}
			out = append(out, participant{Number: number, Name: name, Admin: p.IsAdmin || p.IsSuperAdmin})
		}

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"participants": out,
		})
	})

	// ── Group management (write) ───────────────────────────────────────────
	// All POST + JSON. JIDs may be passed as bare numbers ("60123…"), full user
	// JIDs ("…@s.whatsapp.net") or LID JIDs ("…@lid"); parseParticipantJID
	// normalizes the first two and passes the rest through.

	// POST /api/group/create  { "name": "...", "participants": ["60123...", ...] }
	// Creates a new group with us as owner. Name is capped at 25 chars by
	// WhatsApp (longer → 406). Returns the new group's jid + info.
	apiMux.HandleFunc("/group/create", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name         string   `json:"name"`
			Participants []string `json:"participants"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			respondError(w, http.StatusBadRequest, "invalid request format")
			return
		}
		if strings.TrimSpace(req.Name) == "" {
			respondError(w, http.StatusBadRequest, "name is required")
			return
		}
		parts, err := parseParticipantJIDs(req.Participants)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		info, err := client.CreateGroup(context.Background(), whatsmeow.ReqCreateGroup{
			Name:         req.Name,
			Participants: parts,
		})
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to create group: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, groupInfoJSON(info))
	})

	// POST /api/group/update-participants
	//   { "jid": "...@g.us", "participants": ["60123...", ...], "action": "add" }
	// action ∈ add | remove | promote | demote. Returns a per-participant result
	// so callers can see whose add failed (e.g. privacy settings → needs invite).
	apiMux.HandleFunc("/group/update-participants", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			JID          string   `json:"jid"`
			Participants []string `json:"participants"`
			Action       string   `json:"action"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			respondError(w, http.StatusBadRequest, "invalid request format")
			return
		}
		gjid, err := types.ParseJID(req.JID)
		if err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid jid: %v", err))
			return
		}
		var action whatsmeow.ParticipantChange
		switch req.Action {
		case "add":
			action = whatsmeow.ParticipantChangeAdd
		case "remove":
			action = whatsmeow.ParticipantChangeRemove
		case "promote":
			action = whatsmeow.ParticipantChangePromote
		case "demote":
			action = whatsmeow.ParticipantChangeDemote
		default:
			respondError(w, http.StatusBadRequest, "action must be one of add|remove|promote|demote")
			return
		}
		parts, err := parseParticipantJIDs(req.Participants)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(parts) == 0 {
			respondError(w, http.StatusBadRequest, "participants is required")
			return
		}
		res, err := client.UpdateGroupParticipants(context.Background(), gjid, parts, action)
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to update participants: %v", err))
			return
		}
		results := make([]map[string]interface{}, 0, len(res))
		for _, p := range res {
			entry := map[string]interface{}{
				"jid":          p.JID.String(),
				"phone_number": p.PhoneNumber.User,
				"lid":          p.LID.String(),
				"is_admin":     p.IsAdmin || p.IsSuperAdmin,
				// 0 = success; non-zero = WhatsApp error code (e.g. 403 = blocked
				// by the target's privacy settings, must invite instead).
				"error": p.Error,
			}
			if p.AddRequest != nil {
				// Direct add refused — caller should send the invite link instead.
				entry["needs_invite"] = true
			}
			results = append(results, entry)
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"results": results})
	})

	// POST /api/group/name  { "jid": "...@g.us", "name": "New name" }
	apiMux.HandleFunc("/group/name", func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.TrimSpace(req.Name) == "" {
			respondError(w, http.StatusBadRequest, "name is required")
			return
		}
		if err := client.SetGroupName(context.Background(), gjid, req.Name); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to set name: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	})

	// POST /api/group/topic  { "jid": "...@g.us", "topic": "Group description" }
	apiMux.HandleFunc("/group/topic", func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		var req struct {
			Topic string `json:"topic"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// Empty previousID/newID lets whatsmeow assign a fresh topic id.
		if err := client.SetGroupTopic(context.Background(), gjid, "", "", req.Topic); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to set topic: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	})

	// POST /api/group/photo  { "jid": "...@g.us", "photo_base64": "<jpeg/png>", "remove": false }
	// Sets (or clears) the group profile picture. WhatsApp expects JPEG; non-JPEG
	// images are re-encoded. photo_base64 empty + remove=true clears the photo.
	apiMux.HandleFunc("/group/photo", func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		var req struct {
			PhotoBase64 string `json:"photo_base64"`
			Remove      bool   `json:"remove"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var avatar []byte
		if req.Remove || strings.TrimSpace(req.PhotoBase64) == "" {
			if !req.Remove && strings.TrimSpace(req.PhotoBase64) == "" {
				respondError(w, http.StatusBadRequest, "photo_base64 is required (or set remove=true)")
				return
			}
			avatar = nil
		} else {
			raw, err := base64.StdEncoding.DecodeString(req.PhotoBase64)
			if err != nil {
				respondError(w, http.StatusBadRequest, "invalid photo_base64")
				return
			}
			jpegBytes, err := toGroupPhotoJPEG(raw)
			if err != nil {
				respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid image: %v", err))
				return
			}
			avatar = jpegBytes
		}
		pictureID, err := client.SetGroupPhoto(context.Background(), gjid, avatar)
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to set photo: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "picture_id": pictureID})
	})

	// POST /api/group/announce  { "jid": "...@g.us", "announce": true }
	// announce=true → only admins can send messages.
	apiMux.HandleFunc("/group/announce", func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		var req struct {
			Announce bool `json:"announce"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := client.SetGroupAnnounce(context.Background(), gjid, req.Announce); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to set announce: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	})

	// POST /api/group/locked  { "jid": "...@g.us", "locked": true }
	// locked=true → only admins can edit group info.
	apiMux.HandleFunc("/group/locked", func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		var req struct {
			Locked bool `json:"locked"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := client.SetGroupLocked(context.Background(), gjid, req.Locked); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to set locked: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	})

	// POST /api/group/leave  { "jid": "...@g.us" }
	apiMux.HandleFunc("/group/leave", func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		if err := client.LeaveGroup(context.Background(), gjid); err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to leave group: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	})

	// POST /api/group/invite-link  { "jid": "...@g.us", "reset": false }
	// Returns the group's invite URL. reset=true revokes the old link first.
	apiMux.HandleFunc("/group/invite-link", func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		var req struct {
			Reset bool `json:"reset"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		link, err := client.GetGroupInviteLink(context.Background(), gjid, req.Reset)
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to get invite link: %v", err))
			return
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"link": link})
	})

	// GET /api/groups — every group this number is a member of.
	apiMux.HandleFunc("/groups", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		groups, err := client.GetJoinedGroups(context.Background())
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to list groups: %v", err))
			return
		}
		out := make([]map[string]interface{}, 0, len(groups))
		for _, g := range groups {
			out = append(out, groupInfoJSON(g))
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"groups": out})
	})

	// GET /api/direct-contacts/:phone/chat
	// Find the 1:1 (direct) chat for a given phone number
	apiMux.HandleFunc("/direct-contacts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		path := strings.TrimPrefix(r.URL.Path, "/direct-contacts/")
		parts := strings.Split(path, "/")
		if len(parts) < 2 || parts[1] != "chat" {
			http.Error(w, "Invalid path. Use /api/direct-contacts/{phone}/chat", http.StatusBadRequest)
			return
		}

		phone := parts[0]
		if phone == "" {
			http.Error(w, "Phone number is required", http.StatusBadRequest)
			return
		}

		chat, err := messageStore.GetDirectChatByContact(phone)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if chat == nil {
			respondJSON(w, http.StatusNotFound, map[string]string{
				"error": "No direct chat found for this phone number",
			})
			return
		}

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"chat": chat,
		})
	})

	// GET /api/contacts/:jid/chats
	// List all chats where this contact (by JID) appears as sender or in group
	apiMux.HandleFunc("/contacts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		path := strings.TrimPrefix(r.URL.Path, "/contacts/")
		parts := strings.Split(path, "/")
		if len(parts) < 2 || parts[1] != "chats" {
			// Skip if not this endpoint (previous handler already took /chat)
			return
		}

		jid := parts[0]
		if jid == "" {
			http.Error(w, "JID is required", http.StatusBadRequest)
			return
		}

		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if limit <= 0 {
			limit = 20
		}
		if page < 0 {
			page = 0
		}

		chats, err := messageStore.GetContactChats(jid, limit, page)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"chats": chats,
			"count": len(chats),
		})
	})

	apiMux.HandleFunc("/auth/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Cross-check the cached event flags against the live client. The flags
		// are driven by the event stream, and that stream can deliver a stale
		// Connected AFTER a LoggedOut — the socket that was mid-reconnect when
		// the device got removed finishes connecting a few ms later. That used
		// to leave this endpoint reporting connected+logged_in forever on a
		// bridge with no session and a dead socket. Store.ID is the
		// authoritative "has a session" bit (whatsmeow clears it when it deletes
		// the device) and IsConnected() the authoritative socket bit.
		jid := ""
		if client.Store.ID != nil {
			jid = client.Store.ID.String()
		}
		respondJSON(w, http.StatusOK, map[string]any{
			"connected":        state.Connected() && client.IsConnected(),
			"logged_in":        state.LoggedIn() && client.Store.ID != nil,
			"pairing_required": state.PairingRequired(),
			"wa_version":       state.WAVersion(),
			"jid":              jid,
			// Paired to a WhatsApp Business app (labels, catalog…). Known from
			// the pairing handshake; false until a session exists.
			"business": client.Store.ID != nil && isBusinessAccount(client),
		})
	})

	apiMux.HandleFunc("/auth/pairing-qr", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		png := state.PairingQRPNG()
		if png == nil {
			http.Error(w, "no pairing QR available; client is logged in or has not started pairing yet", http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(png)
	})

	// Pair via phone number — caller supplies phone in E.164 format; bridge
	// returns the 8-char code the user types on their WhatsApp phone under
	// Linked Devices → Link with phone number.
	apiMux.HandleFunc("/auth/pair-phone", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Phone string `json:"phone"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Phone == "" {
			http.Error(w, "phone required", http.StatusBadRequest)
			return
		}
		slog.Info("pair-phone requested", "phone", body.Phone,
			"connected", client.IsConnected(), "loggedIn", client.IsLoggedIn(),
			"hasStoreID", client.Store.ID != nil)
		if client.Store.ID != nil {
			slog.Warn("pair-phone refused: already paired", "jid", client.Store.ID.String())
			http.Error(w, "already paired", http.StatusConflict)
			return
		}
		if !client.IsConnected() {
			slog.Warn("pair-phone: client not connected yet")
		}
		code, err := client.PairPhone(context.Background(), body.Phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
		if err != nil {
			slog.Error("pair-phone PairPhone failed", "err", err.Error())
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		slog.Info("pair-phone code generated", "code", code)
		respondJSON(w, http.StatusOK, map[string]string{"code": code})
	})

	// --- WhatsApp passkey (Shortcake) linking relay ---------------------------
	// GET /auth/passkey-request → pending WebAuthn challenge (204 if none, 409 on error).
	apiMux.HandleFunc("/auth/passkey-request", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		passkeyState.mu.Lock()
		req, errMsg := passkeyState.request, passkeyState.errMsg
		passkeyState.mu.Unlock()
		if errMsg != "" {
			respondJSON(w, http.StatusConflict, map[string]string{"error": errMsg})
			return
		}
		if req == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		respondJSON(w, http.StatusOK, req)
	})

	// POST /auth/passkey-response → body = WebAuthnResponse JSON; forwards to server.
	apiMux.HandleFunc("/auth/passkey-response", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var resp types.WebAuthnResponse
		if err := json.NewDecoder(r.Body).Decode(&resp); err != nil {
			http.Error(w, "invalid WebAuthnResponse: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := client.SendPasskeyResponse(context.Background(), &resp); err != nil {
			slog.Error("SendPasskeyResponse failed", "err", err.Error())
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		slog.Info("passkey response submitted to server")
		respondJSON(w, http.StatusOK, map[string]string{"status": "sent"})
	})

	// GET /auth/passkey-code → cross-device confirmation code (204 until ready).
	apiMux.HandleFunc("/auth/passkey-code", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		passkeyState.mu.Lock()
		code, skip, errMsg := passkeyState.code, passkeyState.skipUX, passkeyState.errMsg
		passkeyState.mu.Unlock()
		if errMsg != "" {
			respondJSON(w, http.StatusConflict, map[string]string{"error": errMsg})
			return
		}
		if code == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"code": code, "skip_handoff_ux": skip})
	})

	// POST /auth/passkey-confirm → SendPasskeyConfirmation (finishes linking).
	apiMux.HandleFunc("/auth/passkey-confirm", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := client.SendPasskeyConfirmation(context.Background()); err != nil {
			slog.Error("SendPasskeyConfirmation failed", "err", err.Error())
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		passkeyState.mu.Lock()
		passkeyState.request = nil
		passkeyState.code = ""
		passkeyState.mu.Unlock()
		slog.Info("passkey confirmation submitted; linking should complete")
		respondJSON(w, http.StatusOK, map[string]string{"status": "confirmed"})
	})

	// Authentication
	protected := auth.JwtAuthMiddleware(cfg, presenceActivityMiddleware(client, apiMux))
	http.Handle("/api/", http.StripPrefix("/api", protected))
	http.Handle("/auth/login", auth.LoginHandler(cfg))

	serverAddr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	slog.Info("starting REST API server", "addr", serverAddr)

	// Without these a client that trickles its headers, or holds an idle
	// keep-alive, keeps a connection (and a goroutine) forever, so a handful of
	// them can starve the API. Only the unauthenticated parts are bounded:
	// headers must arrive within 10s, before the JWT check runs, and an idle
	// connection is closed after 2m. ReadTimeout and WriteTimeout stay unset on
	// purpose: ReadTimeout caps the time to receive the whole request body, so
	// any fixed value would cut off a large base64 media send (up to ~135 MB of
	// JSON) from a slow link, and WriteTimeout would do the same to /download
	// streaming a large file to a slow reader.
	srv := &http.Server{
		Addr:              serverAddr,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			slog.Error("rest api server error", "err", err)
		}
	}()
}

// isBusinessAccount reports whether the paired phone runs WhatsApp Business.
// whatsmeow records the phone's platform at pairing: "smba" (Android Business)
// and "smbi" (iPhone Business) versus "android" / "iphone" for the personal
// app. The business name is a second signal for older sessions whose platform
// string was not persisted.
func isBusinessAccount(client *whatsmeow.Client) bool {
	if client == nil || client.Store == nil {
		return false
	}
	switch strings.ToLower(client.Store.Platform) {
	case "smba", "smbi":
		return true
	}
	return client.Store.BusinessName != ""
}

func respondJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func respondError(w http.ResponseWriter, status int, msg string) {
	respondJSON(w, status, map[string]string{
		"error": msg,
	})
}

// toGroupPhotoJPEG normalizes arbitrary image bytes to JPEG for SetGroupPhoto.
// Already-JPEG payloads pass through; PNG/etc. are decoded and re-encoded.
func toGroupPhotoJPEG(data []byte) ([]byte, error) {
	if len(data) >= 2 && data[0] == 0xff && data[1] == 0xd8 {
		return data, nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	if buf.Len() == 0 {
		return nil, fmt.Errorf("empty jpeg")
	}
	return buf.Bytes(), nil
}

// parseParticipantJID turns a caller-supplied identifier into a types.JID.
// Bare numbers ("60123…") become user JIDs; anything already qualified
// ("…@s.whatsapp.net", "…@lid") is parsed as-is so the caller can target a
// member by their LID when they hide their phone number.
func parseParticipantJID(raw string) (types.JID, error) {
	s := strings.TrimSpace(strings.TrimPrefix(raw, "@"))
	if s == "" {
		return types.JID{}, fmt.Errorf("empty participant")
	}
	if strings.Contains(s, "@") {
		return types.ParseJID(s)
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if digits == "" {
		return types.JID{}, fmt.Errorf("invalid participant: %q", raw)
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

// shareGroupHistoryHandler is nil unless the bridge is built with
// -tags grouphistory (see grouphistory_send.go).
var shareGroupHistoryHandler func(client *whatsmeow.Client, store *MessageStore) http.HandlerFunc

func parseParticipantJIDs(raws []string) ([]types.JID, error) {
	out := make([]types.JID, 0, len(raws))
	for _, raw := range raws {
		jid, err := parseParticipantJID(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, jid)
	}
	return out, nil
}

// decodeGroupJID is the shared preamble for the single-group write handlers:
// enforces POST and pulls a valid group jid out of the JSON body. It does not
// consume the rest of the body — handlers re-decode for their own fields, which
// is fine since each reads a distinct key.
func decodeGroupJID(w http.ResponseWriter, r *http.Request) (types.JID, bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return types.JID{}, false
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		respondError(w, http.StatusBadRequest, "failed to read body")
		return types.JID{}, false
	}
	// Re-seat the body so the handler's own json.Decode can read it again.
	r.Body = io.NopCloser(bytes.NewReader(body))
	var head struct {
		JID string `json:"jid"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request format")
		return types.JID{}, false
	}
	gjid, err := types.ParseJID(head.JID)
	if err != nil {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("invalid jid: %v", err))
		return types.JID{}, false
	}
	return gjid, true
}

// groupInfoJSON serializes a *types.GroupInfo to the JSON shape the manager
// consumes (jid + name + topic + participant roster).
func groupInfoJSON(info *types.GroupInfo) map[string]interface{} {
	participants := make([]map[string]interface{}, 0, len(info.Participants))
	for _, pp := range info.Participants {
		participants = append(participants, map[string]interface{}{
			"jid":          pp.JID.String(),
			"phone_number": pp.PhoneNumber.User,
			"lid":          pp.LID.String(),
			"is_admin":     pp.IsAdmin || pp.IsSuperAdmin,
			"display_name": pp.DisplayName,
		})
	}
	return map[string]interface{}{
		"jid":          info.JID.String(),
		"name":         info.Name,
		"topic":        info.Topic,
		"owner_jid":    info.OwnerJID.String(),
		"participants": participants,
	}
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// The chat with your own number is the "Message yourself" chat — label it
	// clearly instead of showing your own phone number.
	if client.Store.ID != nil && jid.Server != "g.us" && jid.User == client.Store.ID.User {
		return "Me"
	}

	nameQ := "SELECT name FROM chats WHERE jid = ?"
	if isPostgres {
		nameQ = "SELECT name FROM chats WHERE jid = $1"
	}
	var existingName string
	err := messageStore.db.QueryRow(nameQ, chatJID).Scan(&existingName)
	// Reuse a previously stored name only if it's a *real* name — not the bare
	// phone number / sender digits we fall back to when no contact name is known.
	// Without this, a chat first seen before its contact name was available stays
	// stuck showing the number forever (e.g. it never picks up a later-saved contact).
	if err == nil && existingName != "" && existingName != jid.User && existingName != sender {
		logger.Infof("Using existing chat name for %s: %q", chatJID, existingName)
		return existingName
	}

	var name string

	if jid.Server == "g.us" {
		logger.Infof("Getting name for group: %s", chatJID)

		if conversation != nil {
			var displayName, convName *string
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %q", name)
	} else {
		logger.Infof("Getting name for contact: %s", chatJID)

		// Mirror WhatsApp's own display priority: the name you saved in your
		// address book (FullName) wins, then the contact's self-set WhatsApp name
		// (PushName), then a business name, then their first name. Only when none
		// of those exist do we fall back to the bare number.
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil {
			switch {
			case contact.FullName != "":
				name = contact.FullName
			case contact.PushName != "":
				name = contact.PushName
			case contact.BusinessName != "":
				name = contact.BusinessName
			case contact.FirstName != "":
				name = contact.FirstName
			}
		}
		if name == "" {
			if sender != "" {
				name = sender
			} else {
				name = jid.User
			}
		}

		logger.Infof("Using contact name: %q", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	slog.Info("received history sync event", "conversations", len(historySync.Data.Conversations), "type", historySync.Data.GetSyncType().String())

	onDemand := historySync.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND
	// FULL chunks, stored by the paced queue, can land hours after pairing:
	// their unread counts are stale by then (a chat read on the phone
	// meanwhile would get its badge back), so they only seed chats the store
	// has never seen.
	fullSync := historySync.Data.GetSyncType() == waHistorySync.HistorySync_FULL
	syncedCount := 0
	undated := 0
	for _, conversation := range historySync.Data.Conversations {
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}
		if !storableChatJID(jid) {
			logger.Warnf("Skipping history for unexpected chat JID %q", chatJID)
			continue
		}
		jid = normalizeUserJID(client, jid)
		chatJID = jid.String()

		if u := conversation.GetUsername(); u != "" {
			messageStore.SaveContactUsername(chatJID, u)
		}

		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		messages := conversation.Messages
		// What the chat already held before this chunk. History chunks are
		// stored by a paced queue, so one can land long after live messages
		// for the same chat; its unread count is then stale (see below).
		heldUntil := messageStore.ChatLastMessageTime(chatJID)
		if onDemand && len(messages) == 0 {
			// The phone answered a backfill page with an empty conversation:
			// nothing older exists. Wake the walk so it can finish as exhausted
			// instead of waiting out its timeout.
			notifyBackfill(chatJID, backfillPage{})
		}
		if len(messages) > 0 {
			// Newest timestamp among the messages this loop actually stores. The
			// chat row is bumped from that — not from conversation.Messages[0] —
			// because the newest history entry is often content-less (protocol
			// or undecryptable) and skipped below, which used to leave the chat
			// stamped later than any message the manager can show.
			var newestStored time.Time
			// Per-conversation tally handed to a waiting backfill so it can
			// decide whether to page further back.
			var oldestStored time.Time
			convStored := 0
			// Set once this conversation's chat row is known to exist. A chat the
			// store has never seen has no row, and messages.chat_jid references
			// chats(jid): without this every message of a new chat failed the
			// foreign key, nothing was stored, and so the row bumped after the
			// loop was never written either — a fresh store synced zero history.
			chatEnsured := false

			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				var content string
				if msg.Message.Message != nil {
					if conv := msg.Message.Message.GetConversation(); conv != "" {
						content = conv
					} else if ext := msg.Message.Message.GetExtendedTextMessage(); ext != nil {
						content = ext.GetText()
					}
				}
				if content == "" {
					content = captionOf(msg.Message.Message)
				}

				var mediaType, filename, url, directPath string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
					directPath = mediaDirectPath(msg.Message.Message)
				}

				if content == "" && mediaType == "" {
					content = contactCardContent(unwrapMessage(msg.Message.Message))
				}

				logger.Infof("Message content: %q, Media Type: %q", content, mediaType)

				if content == "" && mediaType == "" {
					continue
				}

				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						if pJid, err := types.ParseJID(*msg.Message.Key.Participant); err == nil {
							sender = normalizeUserJID(client, pJid).User
						} else {
							sender = *msg.Message.Key.Participant
						}
					} else if isFromMe {
						sender = client.Store.ID.User
					} else if p := msg.Message.GetParticipant(); p != "" {
						// Group history entries frequently carry the participant on
						// the WebMessageInfo itself rather than the message key.
						// Without this, every history-synced group message falls back
						// to the group JID as its sender, so per-participant name and
						// avatar can never resolve in the UI.
						if pJid, err := types.ParseJID(p); err == nil {
							sender = normalizeUserJID(client, pJid).User
						} else {
							sender = p
						}
					} else {
						sender = jid.User
					}
				} else {
					sender = jid.User
				}

				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					undated++
					continue
				}

				quotedID, quotedSender, quotedContent := quotedFromMessage(unwrapMessage(msg.Message.Message))
				isForwarded := contextInfoOf(unwrapMessage(msg.Message.Message)).GetIsForwarded()

				// Stamped with this message's own time: it is about to be stored,
				// so the chat never claims a time no message backs (554842b), and
				// StoreChat only ever moves last_message_time forward.
				if !chatEnsured {
					if err := messageStore.StoreChat(chatJID, name, timestamp); err != nil {
						logger.Warnf("Failed to store chat: %v", err)
					} else {
						chatEnsured = true
					}
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					directPath,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
					quotedID,
					quotedSender,
					quotedContent,
					isForwarded,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					convStored++
					if timestamp.After(newestStored) {
						newestStored = timestamp
					}
					if oldestStored.IsZero() || timestamp.Before(oldestStored) {
						oldestStored = timestamp
					}
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %q -> %q: [%q: %q] %q",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, mediaType, filename, content)
					} else {
						logger.Infof("Stored message: [%s] %q -> %q: %q",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, content)
					}
				}
			}

			if onDemand {
				notifyBackfill(chatJID, backfillPage{stored: convStored, oldest: oldestStored})
			}
			if newestStored.IsZero() {
				// Nothing storable in this conversation — no chat row to bump.
				continue
			}
			if err := messageStore.StoreChat(chatJID, name, newestStored); err != nil {
				logger.Warnf("Failed to store chat: %v", err)
			}
			if onDemand {
				// An on-demand page is older history, not the phone's current
				// unread state — re-seeding here would wipe a live badge.
				continue
			}
			if (fullSync && !heldUntil.IsZero()) || heldUntil.After(newestStored) {
				// The chat already has newer messages than this chunk (live
				// traffic since the phone made it), so its count is out of date.
				continue
			}
			// Seed the unread badge from WhatsApp's own per-chat count so the
			// manager shows true unread state right after a (re)sync. A chat the
			// user explicitly marked unread reports count 0 but MarkedAsUnread.
			unreadSeed := int(conversation.GetUnreadCount())
			if unreadSeed == 0 && conversation.GetMarkedAsUnread() {
				unreadSeed = 1
			}
			if err := messageStore.SetUnreadCount(chatJID, unreadSeed); err != nil {
				logger.Warnf("Failed to set unread count: %v", err)
			}
		}
	}

	slog.Info("history sync complete", "stored_messages", syncedCount, "undated_skipped", undated)
}

// ---- Per-chat history backfill -------------------------------------------
//
// WhatsApp's on-demand history request is scoped to one chat and anchored on a
// message we already hold: the phone answers with the page that precedes it.
// A backfill walks that backwards — anchor on the oldest stored message, ask,
// wait for the HistorySync page to land, repeat — until it reaches the
// requested date, the phone has nothing older, or the page budget runs out.
// The store's upsert means a re-sent message overwrites what we hold, which is
// also how a row stored with a wrong timestamp gets its real one back.

type backfillPage struct {
	stored int
	oldest time.Time
}

// BackfillStatus is the JSON shape reported to the manager.
type BackfillStatus struct {
	ChatJID   string `json:"chat_jid"`
	Running   bool   `json:"running"`
	Pages     int    `json:"pages"`
	Stored    int    `json:"stored"`
	Oldest    string `json:"oldest,omitempty"`
	Until     string `json:"until,omitempty"`
	Outcome   string `json:"outcome,omitempty"` // reached | exhausted | budget | timeout | error
	Error     string `json:"error,omitempty"`
	StartedAt string `json:"started_at"`
	UpdatedAt string `json:"updated_at"`
}

const (
	backfillPageSize    = 100
	backfillMaxPages    = 200
	backfillPageTimeout = 90 * time.Second
	backfillProbeTimeout = 25 * time.Second
	backfillPageGap     = 1500 * time.Millisecond
)

var (
	backfillWaiters  sync.Map // chatJID -> chan backfillPage
	backfillStatuses sync.Map // chatJID -> *BackfillStatus
	backfillMu       sync.Mutex
)

func notifyBackfill(chatJID string, page backfillPage) {
	if ch, ok := backfillWaiters.Load(chatJID); ok {
		select {
		case ch.(chan backfillPage) <- page:
		default:
		}
	}
}

func setBackfillStatus(chatJID string, mutate func(st *BackfillStatus)) *BackfillStatus {
	backfillMu.Lock()
	defer backfillMu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	v, _ := backfillStatuses.LoadOrStore(chatJID, &BackfillStatus{ChatJID: chatJID, StartedAt: now})
	st := v.(*BackfillStatus)
	mutate(st)
	st.UpdatedAt = now
	cp := *st
	return &cp
}

func getBackfillStatus(chatJID string) (*BackfillStatus, bool) {
	backfillMu.Lock()
	defer backfillMu.Unlock()
	v, ok := backfillStatuses.Load(chatJID)
	if !ok {
		return nil, false
	}
	cp := *v.(*BackfillStatus)
	return &cp, true
}

// startBackfill kicks the walk for one chat. Returns false when one is already
// running for that chat.
func startBackfill(client *whatsmeow.Client, messageStore *MessageStore, chatJID string, until time.Time, maxPages int) bool {
	if st, ok := getBackfillStatus(chatJID); ok && st.Running {
		return false
	}
	if maxPages <= 0 || maxPages > backfillMaxPages {
		maxPages = backfillMaxPages
	}
	now := time.Now().UTC().Format(time.RFC3339)
	backfillMu.Lock()
	backfillStatuses.Store(chatJID, &BackfillStatus{
		ChatJID:   chatJID,
		Running:   true,
		Until:     until.UTC().Format(time.RFC3339),
		StartedAt: now,
		UpdatedAt: now,
	})
	backfillMu.Unlock()
	go runBackfill(client, messageStore, chatJID, until, maxPages)
	return true
}

func runBackfill(client *whatsmeow.Client, messageStore *MessageStore, chatJID string, until time.Time, maxPages int) {
	finish := func(outcome, errMsg string) {
		setBackfillStatus(chatJID, func(st *BackfillStatus) {
			st.Running = false
			st.Outcome = outcome
			st.Error = errMsg
		})
		slog.Info("backfill finished", "chat_jid", chatJID, "outcome", outcome, "error", errMsg)
	}

	ch := make(chan backfillPage, 1)
	backfillWaiters.Store(chatJID, ch)
	defer backfillWaiters.Delete(chatJID)

	jid, err := types.ParseJID(chatJID)
	if err != nil {
		finish("error", "invalid chat jid")
		return
	}

	// The phone looks the chat up by the JID in the request. Since the LID
	// migration many 1:1 chats live on the phone under their LID, and a request
	// naming the phone-number JID gets no answer at all — so try both, and keep
	// using whichever one the phone answered.
	addresses := []types.JID{jid}
	if jid.Server == types.DefaultUserServer {
		if lid, err := client.Store.LIDs.GetLIDForPN(context.Background(), jid); err == nil && !lid.IsEmpty() {
			addresses = append(addresses, lid)
		}
	}

	var prevAnchor string
	for page := 1; page <= maxPages; page++ {
		if client.Store.ID == nil || !client.IsConnected() {
			finish("error", "not connected")
			return
		}
		id, isFromMe, ts, ok := messageStore.OldestMessage(chatJID)
		if !ok {
			finish("error", "no stored message to anchor on")
			return
		}
		if id == prevAnchor {
			// The last page moved nothing older into the store: the phone has
			// no earlier history for this chat.
			finish("exhausted", "")
			return
		}
		if !ts.After(until) {
			finish("reached", "")
			return
		}
		prevAnchor = id

		var got backfillPage
		answered := false
		for ai, addr := range addresses {
			lastKnown := &types.MessageInfo{
				MessageSource: types.MessageSource{Chat: addr, IsFromMe: isFromMe},
				ID:            id,
				Timestamp:     ts,
			}
			historyMsg := client.BuildHistorySyncRequest(lastKnown, backfillPageSize)
			if historyMsg == nil {
				finish("error", "failed to build history request")
				return
			}
			if _, err := client.SendPeerMessage(context.Background(), historyMsg); err != nil {
				finish("error", "history request failed: "+err.Error())
				return
			}
			slog.Info("backfill page requested", "chat_jid", chatJID, "as", addr.String(), "page", page, "anchor", id, "anchor_ts", ts.Format(time.RFC3339))

			// A phone that knows the chat answers within a few seconds; give
			// an alternate address a shorter probe when there is one left to try.
			wait := backfillPageTimeout
			if ai < len(addresses)-1 {
				wait = backfillProbeTimeout
			}
			select {
			case got = <-ch:
				answered = true
			case <-time.After(wait):
			}
			if answered {
				if ai > 0 {
					// Promote the address that worked so later pages skip the probe.
					addresses = append([]types.JID{addr}, addresses[:ai]...)
				}
				break
			}
		}
		if !answered {
			finish("timeout", "the phone did not answer the history request (it may be offline)")
			return
		}
		setBackfillStatus(chatJID, func(st *BackfillStatus) {
			st.Pages = page
			st.Stored += got.stored
			if !got.oldest.IsZero() {
				st.Oldest = got.oldest.UTC().Format(time.RFC3339)
			}
		})
		if got.stored == 0 {
			finish("exhausted", "")
			return
		}
		time.Sleep(backfillPageGap)
	}
	finish("budget", "")
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client, messageStore *MessageStore) {
	if client == nil {
		slog.Error("client is not initialized, cannot request history sync")
		return
	}

	if !client.IsConnected() {
		slog.Warn("client is not connected to whatsapp")
		return
	}

	if client.Store.ID == nil {
		slog.Warn("client is not logged in, please scan the qr code")
		return
	}

	// whatsmeow ≥ 2026-05 (pin eb05d94) dereferences lastKnownMessageInfo
	// unconditionally in BuildHistorySyncRequest — passing nil panics and takes
	// the whole bridge down (supervisor restart storm on every /resync). The
	// old nil call built a "global" on-demand request; that contract is gone.
	// Anchor the request on the most recent message we have; without one there
	// is nothing valid to request, so skip — the FetchAppState refetch in the
	// /resync handler still replays read/unread markers.
	if messageStore == nil {
		slog.Warn("history sync skipped: no message store")
		return
	}
	id, chatJID, isFromMe, ts, ok := messageStore.LatestAnywhere()
	if !ok {
		slog.Warn("history sync skipped: no anchor message for BuildHistorySyncRequest (nil would panic)")
		return
	}
	jid, jidErr := types.ParseJID(chatJID)
	if jidErr != nil {
		slog.Warn("history sync skipped: bad anchor chat jid", "jid", chatJID, "err", jidErr)
		return
	}
	lastKnown := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: jid, IsFromMe: isFromMe},
		ID:            id,
		Timestamp:     ts,
	}
	historyMsg := client.BuildHistorySyncRequest(lastKnown, 100)
	if historyMsg == nil {
		slog.Error("failed to build history sync request")
		return
	}

	_, err := client.SendPeerMessage(context.Background(), historyMsg)

	if err != nil {
		slog.Error("failed to request history sync", "err", err)
	} else {
		slog.Info("history sync requested, waiting for server response")
	}
}

// voiceNoteMimetype is the only label WhatsApp accepts for a PTT voice note.
const voiceNoteMimetype = "audio/ogg; codecs=opus"

// normalizeVoiceNoteMimetype restores the codecs parameter on Ogg/Opus labels.
// Callers derive MIME from the extension (Go's mime package says bare
// "audio/ogg"), and WhatsApp silently drops a voice note labelled that way.
func normalizeVoiceNoteMimetype(mt string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mt, ";")[0]))
	switch base {
	case "", "audio/ogg", "audio/opus", "application/ogg":
		return voiceNoteMimetype
	}
	return mt
}

// opusHead reads the OpusHead identification header (RFC 7845 §5.1) from an
// Ogg page: "OpusHead"(8) version(1) channels(1) pre-skip(2, LE)
// input-sample-rate(4, LE) gain(2) mapping-family(1). It never reads past the
// page. The input sample rate is informational only — Opus granule positions
// always count 48 kHz samples.
func opusHead(page []byte) (preSkip uint16, inputRate uint32, ok bool) {
	pos := bytes.Index(page, []byte("OpusHead"))
	if pos < 0 || pos+19 > len(page) {
		return 0, 0, false
	}
	h := page[pos+8:]
	return binary.LittleEndian.Uint16(h[2:4]), binary.LittleEndian.Uint32(h[4:8]), true
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Opus granule positions always count 48 kHz samples (RFC 7845 §4).
	//
	// A file may chain several logical streams back to back (TTS output
	// generated a sentence at a time and appended, or `cat a.ogg b.ogg`). Each
	// stream starts with a BOS page and its own OpusHead, and its granule
	// position restarts from zero, so the last page alone measures only the
	// last stream. Each stream's length (its last granule minus its own
	// pre-skip) is summed instead. Pages are grouped by serial number, and a
	// BOS page starts a new stream even when it reuses a serial. Grouping by
	// serial (rather than "serial changed") keeps interleaved streams, such as
	// a skeleton track, from being split into many fragments; only streams
	// that carry an OpusHead are counted when any does.
	//
	// A granule of -1 (all bits set) means no packet ends on that page and
	// carries no position, so it is skipped like 0.
	const opusGranuleRate = 48000
	const noGranule = ^uint64(0)
	type oggStream struct {
		preSkip uint16
		last    uint64
		opus    bool
	}
	var streams []*oggStream
	bySerial := map[uint32]*oggStream{}
	var foundOpusHead bool

	for i := 0; i < len(data); {
		if i+27 >= len(data) {
			break
		}

		if string(data[i:i+4]) != "OggS" {
			i++
			continue
		}

		headerType := data[i+5]
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		serial := binary.LittleEndian.Uint32(data[i+14 : i+18])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// headerType bit 0x02 marks the first page of a logical stream (BOS).
		s := bySerial[serial]
		if s == nil || headerType&0x02 != 0 {
			s = &oggStream{}
			streams = append(streams, s)
			bySerial[serial] = s
		}

		if pageSeqNum <= 1 && i+pageSize <= len(data) {
			// The OpusHead fields sit at fixed offsets after the magic. Each
			// chained stream carries its own, with its own pre-skip.
			if ps, rate, ok := opusHead(data[i : i+pageSize]); ok {
				s.preSkip = ps
				s.opus = true
				foundOpusHead = true
				slog.Info("found OpusHead", "input_sample_rate", rate, "pre_skip", ps, "stream", len(streams))
			}
		}

		if granulePos != 0 && granulePos != noGranule {
			s.last = granulePos
		}

		i += pageSize
	}

	if !foundOpusHead {
		slog.Warn("opushead not found, using default values")
	}

	var totalSamples uint64
	for _, s := range streams {
		if (s.opus || !foundOpusHead) && s.last > uint64(s.preSkip) {
			totalSamples += s.last - uint64(s.preSkip)
		}
	}

	if totalSamples > 0 {
		durationSeconds := float64(totalSamples) / opusGranuleRate
		duration = uint32(math.Ceil(durationSeconds))
		slog.Info("calculated Opus duration from granule", "duration_seconds", durationSeconds, "streams", len(streams))
	} else {
		slog.Warn("no valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0
		duration = uint32(durationEstimate)
	}

	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	waveform = placeholderWaveform(duration)

	slog.Info("ogg opus analysis complete", "size_bytes", len(data), "duration_sec", duration, "waveform_bytes", len(waveform))

	return duration, waveform, nil
}

func placeholderWaveform(duration uint32) []byte {
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	source := rand.NewSource(int64(duration))
	rng := rand.New(source)

	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		pos := float64(i) / float64(waveformLength)

		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		val += (rng.Float64() - 0.5) * 15

		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		val = val + 50

		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

// GetSenderName resolves a sender to the name of their own chat. Senders are
// stored as bare user digits, so look up that user's exact JIDs; a substring
// match borrowed the name of any chat whose JID merely contained the digits
// (sender 4791112345 showed as the contact at 447911123456).
func (store *MessageStore) GetSenderName(senderJID string) string {
	user := senderJID
	if idx := strings.IndexAny(user, "@:"); idx > 0 {
		user = user[:idx]
	}
	q := "SELECT name FROM chats WHERE jid = ? LIMIT 1"
	if isPostgres {
		q = "SELECT name FROM chats WHERE jid = $1 LIMIT 1"
	}
	for _, jid := range []string{senderJID, user + "@s.whatsapp.net", user + "@lid"} {
		var name string
		if err := store.db.QueryRow(q, jid).Scan(&name); err == nil && name != "" {
			return name
		}
	}
	return senderJID
}

func (store *MessageStore) FormatMessage(msg MessageInteraction, showChatInfo bool) string {
	var sb strings.Builder

	ts := msg.Timestamp.Format("2006-01-02 15:04:05")

	if showChatInfo && msg.ChatName != "" {
		sb.WriteString(fmt.Sprintf("[%s] Chat: %s ", ts, oneLine(msg.ChatName)))
	} else {
		sb.WriteString(fmt.Sprintf("[%s] ", ts))
	}

	// Every line carries its message ID and chat JID so a caller can reply to,
	// react to or download that exact message. Media lines keep their original
	// "[type - Message ID: … - Chat JID: …]" shape; text lines get the same
	// bracket without the type.
	// Message IDs are chosen by the sending client, so they are kept to one
	// line like every other sender-written field.
	prefix := fmt.Sprintf("[Message ID: %s - Chat JID: %s] ", oneLine(msg.ID), oneLine(msg.ChatJID))
	if msg.MediaType != "" {
		prefix = fmt.Sprintf("[%s - Message ID: %s - Chat JID: %s] ", oneLine(msg.MediaType), oneLine(msg.ID), oneLine(msg.ChatJID))
	}

	// The sender's number (or LID user when unmapped) follows the display name,
	// since a name alone can't address anyone in a group.
	senderName := "Me"
	if !msg.IsFromMe {
		senderName = store.GetSenderName(msg.Sender)
		if user := senderUser(msg.Sender); user != "" && user != senderName {
			senderName = fmt.Sprintf("%s (%s)", senderName, user)
		}
	}

	sb.WriteString(fmt.Sprintf("From: %s: %s%s\n", oneLine(senderName), prefix, frameContinuation(contactCardSummary(msg.Content))))

	// A reply names the message it quotes, so a bare "received" can be tied to
	// the exact card it answers.
	if msg.QuotedMessageID != "" {
		sb.WriteString(store.formatQuoteLine(msg))
	}

	// A flagged file says why before anyone downloads or opens it.
	// Known malware says so in its reason; the marker is the same for every flag.
	if msg.ScanStatus == scanMalware || msg.ScanStatus == scanSuspicious {
		sb.WriteString("    ⤷ ⚠ flagged file: " + oneLine(msg.ScanReason) + "\n")
	}

	// Reactions on their own indented sub-line so they're clearly distinct from
	// the message text (which may itself be long or contain brackets/pipes).
	if rx := store.GetReactions(msg.ID); len(rx) > 0 {
		sb.WriteString("    ⤷ reactions: " + oneLine(strings.Join(rx, ", ")) + "\n")
	}

	// RSVPs to an event, grouped by answer.
	if strings.HasPrefix(msg.Content, "[event") {
		if rsvp := formatEventResponses(store.GetEventResponses(msg.ID)); rsvp != "" {
			sb.WriteString("    ⤷ RSVPs: " + oneLine(rsvp) + "\n")
		}
	}

	return sb.String()
}

// Message text and names are written by other people, and this listing goes
// to a model as plain text. A newline in a message must not be able to start
// a line that looks like a real entry ("[ts] From: Me: ..."), so every
// continuation line of a message is marked "    │ ", which no entry or
// sub-line starts with, and names are kept to one line.
var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", " ", "\n", " ", "\n", "\u0085", "\n", "\v", "\n", "\f", "\n")

func frameContinuation(s string) string {
	return strings.ReplaceAll(lineBreaks.Replace(s), "\n", "\n    │ ")
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(lineBreaks.Replace(s)), " ")
}

// formatQuoteLine renders the "replying to" sub-line: who wrote the quoted
// message, its ID (for get_message_context / reply_to_message_id) and a
// one-line preview.
func (store *MessageStore) formatQuoteLine(msg MessageInteraction) string {
	who := "unknown"
	if msg.QuotedSender != "" {
		who = store.GetSenderName(msg.QuotedSender)
		if user := senderUser(msg.QuotedSender); user != "" && user != who {
			who = fmt.Sprintf("%s (%s)", who, user)
		}
	}
	preview := strings.Join(strings.Fields(contactCardSummary(msg.QuotedContent)), " ")
	if r := []rune(preview); len(r) > quotePreviewMaxRunes {
		preview = string(r[:quotePreviewMaxRunes]) + "…"
	}
	// The quoted ID is the sender's own stanzaId field, so it is as untrusted
	// as their text.
	return fmt.Sprintf("    ⤷ replying to %s [Message ID: %s]: %s\n", oneLine(who), oneLine(msg.QuotedMessageID), preview)
}

// quotePreviewMaxRunes caps the quoted preview so a long card doesn't swamp
// the reply line; the full text is one get_message_context call away.
const quotePreviewMaxRunes = 300

// senderUser reduces a stored sender ("60123456789", "60123456789@s.whatsapp.net"
// or "60123456789:12@s.whatsapp.net") to its bare user part.
func senderUser(sender string) string {
	if idx := strings.Index(sender, "@"); idx >= 0 {
		sender = sender[:idx]
	}
	if idx := strings.Index(sender, ":"); idx >= 0 {
		sender = sender[:idx]
	}
	return sender
}

func (store *MessageStore) FormatMessagesList(messages []MessageInteraction, showChatInfo bool) string {
	if len(messages) == 0 {
		return "No messages to display.\n"
	}
	var sb strings.Builder
	for _, m := range messages {
		sb.WriteString(store.FormatMessage(m, showChatInfo))
	}
	return sb.String()
}

func (store *MessageStore) ListMessages(s ListMessagesParams) (string, error) {
	var args []any
	var where []string

	placeholder := func(n int) string {
		if isPostgres {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	q := `
        SELECT 
            m.timestamp, m.sender, c.name, CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS content, m.is_from_me, 
            c.jid, m.id, m.media_type,
            m.quoted_message_id, m.quoted_sender, CASE WHEN EXISTS (SELECT 1 FROM messages qm WHERE qm.id = m.quoted_message_id AND qm.chat_jid = m.chat_jid AND qm.deleted_at IS NOT NULL) THEN '[message deleted]' ELSE m.quoted_content END, m.scan_status, m.scan_reason
        FROM messages m
        JOIN chats c ON m.chat_jid = c.jid
    `

	// Rows hold the bridge's local wall-clock time (UTC in our containers): the
	// Postgres TIMESTAMP column drops the offset on write and when comparing,
	// and SQLite compares the stored strings. So "09:00+08:00" on a UTC bridge
	// matched from 09:00 UTC. Bind the bounds in the zone rows are written in.
	if s.After != "" {
		t, err := time.Parse(time.RFC3339, s.After)
		if err != nil {
			return "", fmt.Errorf("invalid after format: %w", err)
		}
		where = append(where, "m.timestamp > "+placeholder(len(args)+1))
		args = append(args, t.In(time.Local))
	}

	if s.Before != "" {
		t, err := time.Parse(time.RFC3339, s.Before)
		if err != nil {
			return "", fmt.Errorf("invalid before format: %w", err)
		}
		where = append(where, "m.timestamp < "+placeholder(len(args)+1))
		args = append(args, t.In(time.Local))
	}

	if s.SenderPhoneNumber != nil && *s.SenderPhoneNumber != "" {
		where = append(where, "m.sender = "+placeholder(len(args)+1))
		args = append(args, *s.SenderPhoneNumber)
	}

	if s.ChatJid != nil && *s.ChatJid != "" {
		where = append(where, "m.chat_jid = "+placeholder(len(args)+1))
		args = append(args, *s.ChatJid)
	}

	if s.Query != nil && *s.Query != "" {
		// A message deleted for everyone is not searched: a hit would show
		// "[message deleted]" yet tell the searcher what the text contained.
		where = append(where, "m.deleted_at IS NULL AND LOWER(m.content) LIKE LOWER("+placeholder(len(args)+1)+")")
		args = append(args, "%"+*s.Query+"%")
	}

	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}

	q += " ORDER BY m.timestamp DESC"
	q += " LIMIT " + placeholder(len(args)+1)
	args = append(args, s.Limit)

	q += " OFFSET " + placeholder(len(args)+1)
	args = append(args, s.Page*s.Limit)

	rows, err := store.db.Query(q, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var msgs []MessageInteraction
	for rows.Next() {
		var (
			ts        time.Time
			sender    string
			chatName  sql.NullString
			content   string
			isFromMe  bool
			cJid      string
			id        string
			mediaType sql.NullString
			qID, qSender, qContent sql.NullString
		)

		var scanSt, scanRe sql.NullString
		if err := rows.Scan(&ts, &sender, &chatName, &content, &isFromMe, &cJid, &id, &mediaType, &qID, &qSender, &qContent, &scanSt, &scanRe); err != nil {
			log.Printf("scan error: %v", err)
			continue
		}

		m := MessageInteraction{
			Timestamp: ts.In(displayLoc),
			Sender:    sender,
			Content:   content,
			IsFromMe:  isFromMe,
			ChatJID:   cJid,
			ID:        id,
		}

		if chatName.Valid {
			m.ChatName = chatName.String
		}
		if mediaType.Valid {
			m.MediaType = mediaType.String
		}
		m.setQuote(qID, qSender, qContent)
		m.setScan(scanSt, scanRe)

		msgs = append(msgs, m)
	}

	if s.IncludeContext && len(msgs) > 0 {
		// Matches close together in one chat share their surroundings; each
		// message is listed once, where it first appears.
		var all []MessageInteraction
		seen := map[string]bool{}
		add := func(ms ...MessageInteraction) {
			for _, m := range ms {
				key := m.ChatJID + "\x00" + m.ID
				if !seen[key] {
					seen[key] = true
					all = append(all, m)
				}
			}
		}
		for _, m := range msgs {
			ctx, err := store.GetMessageContext(m.ID, s.ContextBefore, s.ContextAfter)
			if err != nil {
				log.Printf("context error for %s: %v", m.ID, err)
				continue
			}
			add(ctx.Before...)
			add(ctx.Message)
			add(ctx.After...)
		}
		return store.FormatMessagesList(all, true), nil
	}

	return store.FormatMessagesList(msgs, true), nil
}

// contextParam reads a /messages context size. 0 is a real choice (only the
// matches), so only a missing or bad value keeps the default.
func contextParam(raw string, def int) int {
	if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
		return v
	}
	return def
}

// quoteSource is what a reply needs from the message it quotes.
type quoteSource struct {
	ChatJID   string
	Sender    string
	Content   string
	MediaType string
	IsFromMe  bool
}

// GetQuoteSource loads a stored message by ID so a reply can be built from the
// ID alone. An empty chatJID matches the newest message with that ID.
func (store *MessageStore) GetQuoteSource(messageID, chatJID string) (quoteSource, error) {
	// A message its sender deleted for everyone can no longer be quoted: its
	// text must not reach a new reply.
	q := "SELECT chat_jid, sender, content, media_type, is_from_me FROM messages WHERE id = ? AND deleted_at IS NULL"
	args := []any{messageID}
	if chatJID != "" {
		q += " AND chat_jid = ?"
		args = append(args, chatJID)
	}
	q += " ORDER BY timestamp DESC LIMIT 1"
	if isPostgres {
		q = strings.Replace(strings.Replace(q, "?", "$1", 1), "?", "$2", 1)
	}

	var src quoteSource
	var sender, content, mediaType sql.NullString
	err := store.db.QueryRow(q, args...).Scan(&src.ChatJID, &sender, &content, &mediaType, &src.IsFromMe)
	src.Sender, src.Content, src.MediaType = sender.String, content.String, mediaType.String
	return src, err
}

// fillQuote completes a reply request that names only the quoted message ID:
// the preview text comes from the stored message and the participant is the
// JID it was sent under (own JID for our messages, group LID/phone resolved
// the same way reactions are, the contact for 1:1 chats).
func fillQuote(client *whatsmeow.Client, store *MessageStore, req *SendMessageRequest) error {
	chatJID := ""
	if strings.Contains(req.Recipient, "@") {
		if jid, err := types.ParseJID(req.Recipient); err == nil {
			chatJID = normalizeUserJID(client, jid).String()
		}
	} else {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, req.Recipient)
		chatJID = digits + "@" + types.DefaultUserServer
	}

	src, err := store.GetQuoteSource(req.QuotedID, chatJID)
	if err != nil {
		return fmt.Errorf("message %s not found in this chat", req.QuotedID)
	}

	if req.QuotedText == "" {
		req.QuotedText = contactCardSummary(src.Content)
		if req.QuotedText == "" && src.MediaType != "" {
			req.QuotedText = "[" + src.MediaType + "]"
		}
	}

	if req.QuotedParticipant == "" {
		switch {
		case src.IsFromMe && client.Store.ID != nil:
			req.QuotedParticipant = client.Store.ID.ToNonAD().String()
		case src.Sender != "":
			sender := src.Sender
			if !strings.Contains(sender, "@") {
				sender += "@" + types.DefaultUserServer
			}
			sjid, perr := types.ParseJID(sender)
			if perr != nil {
				return fmt.Errorf("stored sender %q of message %s is not a JID", src.Sender, req.QuotedID)
			}
			sjid = sjid.ToNonAD()
			if gjid, gerr := types.ParseJID(src.ChatJID); gerr == nil && gjid.Server == types.GroupServer {
				sjid = reactionParticipant(client, gjid, req.QuotedID, sjid)
			}
			req.QuotedParticipant = sjid.String()
		default:
			req.QuotedParticipant = src.ChatJID
		}
	}
	return nil
}

func (store *MessageStore) GetMessageContext(messageID string, before, after int) (MessageContext, error) {
	placeholder := func(n int) string {
		if isPostgres {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	// --- Fetch the target message ---
	q := `
        SELECT m.timestamp, m.sender, c.name, CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS content, m.is_from_me,
               c.jid, m.id, m.media_type, m.chat_jid,
               m.quoted_message_id, m.quoted_sender, CASE WHEN EXISTS (SELECT 1 FROM messages qm WHERE qm.id = m.quoted_message_id AND qm.chat_jid = m.chat_jid AND qm.deleted_at IS NOT NULL) THEN '[message deleted]' ELSE m.quoted_content END, m.scan_status, m.scan_reason
        FROM messages m
        JOIN chats c ON m.chat_jid = c.jid
        WHERE m.id = ` + placeholder(1)

	var (
		ts       time.Time
		sender   string
		chatName sql.NullString
		content  string
		isFromMe bool
		chatJid  string
		id       string
		media    sql.NullString
		chatJid2 string
		qID, qSender, qContent sql.NullString
	)

	row := store.db.QueryRow(q, messageID)
	var scanSt, scanRe sql.NullString
	if err := row.Scan(&ts, &sender, &chatName, &content, &isFromMe, &chatJid, &id, &media, &chatJid2, &qID, &qSender, &qContent, &scanSt, &scanRe); err != nil {
		if err == sql.ErrNoRows {
			return MessageContext{}, fmt.Errorf("message not found: %s", messageID)
		}
		return MessageContext{}, err
	}

	target := MessageInteraction{
		Timestamp: ts.In(displayLoc),
		Sender:    sender,
		Content:   content,
		IsFromMe:  isFromMe,
		ChatJID:   chatJid,
		ID:        id,
	}
	if chatName.Valid {
		target.ChatName = chatName.String
	}
	if media.Valid {
		target.MediaType = media.String
	}
	target.setQuote(qID, qSender, qContent)
	target.setScan(scanSt, scanRe)

	qBefore := `
        SELECT m.timestamp, m.sender, c.name, CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS content, m.is_from_me,
               c.jid, m.id, m.media_type,
               m.quoted_message_id, m.quoted_sender, CASE WHEN EXISTS (SELECT 1 FROM messages qm WHERE qm.id = m.quoted_message_id AND qm.chat_jid = m.chat_jid AND qm.deleted_at IS NOT NULL) THEN '[message deleted]' ELSE m.quoted_content END, m.scan_status, m.scan_reason
        FROM messages m
        JOIN chats c ON m.chat_jid = c.jid
        WHERE m.chat_jid = ` + placeholder(1) + `
          AND m.timestamp < ` + placeholder(2) + `
        ORDER BY m.timestamp DESC
        LIMIT ` + placeholder(3)

	bRows, err := store.db.Query(qBefore, chatJid2, ts, before)
	if err != nil {
		return MessageContext{}, err
	}
	defer bRows.Close()

	var beforeMsgs []MessageInteraction
	for bRows.Next() {
		var (
			bts      time.Time
			bsender  sql.NullString
			bname    sql.NullString
			bcontent string
			bif      bool
			bjid     string
			bid      string
			bmedia   sql.NullString
			bqID, bqSender, bqContent sql.NullString
		)

		var scanSt, scanRe sql.NullString
		if err := bRows.Scan(&bts, &bsender, &bname, &bcontent, &bif, &bjid, &bid, &bmedia, &bqID, &bqSender, &bqContent, &scanSt, &scanRe); err != nil {
			continue
		}

		m := MessageInteraction{
			Timestamp: bts.In(displayLoc),
			Sender:    bsender.String,
			Content:   bcontent,
			IsFromMe:  bif,
			ChatJID:   bjid,
			ID:        bid,
		}
		if bname.Valid {
			m.ChatName = bname.String
		}
		if bmedia.Valid {
			m.MediaType = bmedia.String
		}
		m.setQuote(bqID, bqSender, bqContent)
		m.setScan(scanSt, scanRe)
		beforeMsgs = append(beforeMsgs, m)
	}

	qAfter := `
        SELECT m.timestamp, m.sender, c.name, CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS content, m.is_from_me,
               c.jid, m.id, m.media_type,
               m.quoted_message_id, m.quoted_sender, CASE WHEN EXISTS (SELECT 1 FROM messages qm WHERE qm.id = m.quoted_message_id AND qm.chat_jid = m.chat_jid AND qm.deleted_at IS NOT NULL) THEN '[message deleted]' ELSE m.quoted_content END, m.scan_status, m.scan_reason
        FROM messages m
        JOIN chats c ON m.chat_jid = c.jid
        WHERE m.chat_jid = ` + placeholder(1) + `
          AND m.timestamp > ` + placeholder(2) + `
        ORDER BY m.timestamp ASC
        LIMIT ` + placeholder(3)

	aRows, err := store.db.Query(qAfter, chatJid2, ts, after)
	if err != nil {
		return MessageContext{}, err
	}
	defer aRows.Close()

	var afterMsgs []MessageInteraction
	for aRows.Next() {
		var (
			ats      time.Time
			asender  sql.NullString
			aname    sql.NullString
			acontent string
			aif      bool
			ajid     string
			aid      string
			amedia   sql.NullString
			aqID, aqSender, aqContent sql.NullString
		)

		var scanSt, scanRe sql.NullString
		if err := aRows.Scan(&ats, &asender, &aname, &acontent, &aif, &ajid, &aid, &amedia, &aqID, &aqSender, &aqContent, &scanSt, &scanRe); err != nil {
			continue
		}

		m := MessageInteraction{
			Timestamp: ats.In(displayLoc),
			Sender:    asender.String,
			Content:   acontent,
			IsFromMe:  aif,
			ChatJID:   ajid,
			ID:        aid,
		}
		if aname.Valid {
			m.ChatName = aname.String
		}
		if amedia.Valid {
			m.MediaType = amedia.String
		}
		m.setQuote(aqID, aqSender, aqContent)
		m.setScan(scanSt, scanRe)
		afterMsgs = append(afterMsgs, m)
	}

	return MessageContext{
		Message: target,
		Before:  beforeMsgs,
		After:   afterMsgs,
	}, nil
}

func (store *MessageStore) ListChats(
	query *string,
	limit, page int,
	includeLastMessage bool,
	sortBy string,
	unreadOnly bool,
) ([]Chat, error) {

	placeholder := func(n int) string {
		if isPostgres {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	q := `
        SELECT 
            c.jid, c.name, c.last_message_time, c.unread_count,
            CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS last_message,
            m.sender AS last_sender,
            m.is_from_me AS last_is_from_me
        FROM chats c
    `

	if includeLastMessage {
		q += `
            LEFT JOIN messages m 
            ON c.jid = m.chat_jid 
            AND c.last_message_time = m.timestamp
        `
	}

	var args []any
	var where []string

	if query != nil && *query != "" {
		if isPostgres {
			where = append(where, "(LOWER(c.name) LIKE LOWER("+placeholder(len(args)+1)+") OR c.jid LIKE "+placeholder(len(args)+2)+")")
		} else {
			where = append(where, "(LOWER(c.name) LIKE LOWER(?) OR c.jid LIKE ?)")
		}
		args = append(args, "%"+*query+"%", "%"+*query+"%")
	}

	if unreadOnly {
		where = append(where, "c.unread_count > 0")
	}

	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}

	order := "c.last_message_time DESC"
	if sortBy == "name" {
		order = "c.name ASC"
	}
	q += " ORDER BY " + order

	cast := ""
	if isPostgres {
		cast = "::int"
	}
	q += " LIMIT " + placeholder(len(args)+1) + cast
	args = append(args, limit)

	q += " OFFSET " + placeholder(len(args)+1) + cast
	args = append(args, page*limit)

	rows, err := store.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []Chat
	for rows.Next() {
		var (
			jid         string
			name        sql.NullString
			lastMsgTime sql.NullTime
			unreadCount int
			lastMsg     sql.NullString
			lastSender  sql.NullString
			lastFromMe  sql.NullBool
		)

		if err := rows.Scan(&jid, &name, &lastMsgTime, &unreadCount, &lastMsg, &lastSender, &lastFromMe); err != nil {
			log.Printf("list_chats scan error: %v", err)
			continue
		}

		c := Chat{JID: jid, UnreadCount: unreadCount}

		if name.Valid {
			c.Name = name.String
		}
		if lastMsgTime.Valid {
			c.LastMessageTime = lastMsgTime.Time.In(displayLoc)
		}
		if lastMsg.Valid {
			c.LastMessage = lastMsg.String
		}
		if lastSender.Valid {
			c.LastSender = lastSender.String
		}
		if lastFromMe.Valid {
			c.LastIsFromMe = lastFromMe.Bool
		}

		chats = append(chats, c)
	}

	return chats, nil
}

func (store *MessageStore) SaveContactUsername(jid, username string) {
	username = strings.TrimPrefix(username, "@")
	q := `INSERT INTO contact_usernames (jid, username) VALUES (?, ?)
		ON CONFLICT (jid) DO UPDATE SET username = excluded.username`
	if isPostgres {
		q = `INSERT INTO contact_usernames (jid, username) VALUES ($1, $2)
		ON CONFLICT (jid) DO UPDATE SET username = EXCLUDED.username`
	}
	if _, err := store.db.Exec(q, jid, username); err != nil {
		slog.Warn("failed to save contact username", "jid", jid, "err", err)
	}
}

// foldText lowercases and strips diacritics so "Yëë Jïün" matches "yee jiun".
var foldTransformer = transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)

func foldText(s string) string {
	out, _, err := transform.String(foldTransformer, s)
	if err != nil {
		out = s
	}
	return strings.ToLower(out)
}

// SearchContacts matches the query against every stored name (saved, push and
// business), the @username and the JID, ignoring case and accents. Matching runs
// in Go because SQL LOWER/LIKE can't fold accents portably across SQLite and
// Postgres; the contact table is small enough to scan.
func (store *MessageStore) SearchContacts(query string) ([]Contact, error) {
	needle := foldText(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	if needle == "" {
		return nil, nil
	}

	rows, err := store.contactsDB.Query(`
        SELECT c.their_jid, c.first_name, c.full_name, c.push_name, c.business_name, u.username
        FROM whatsmeow_contacts c
        LEFT JOIN contact_usernames u ON u.jid = c.their_jid
        WHERE c.their_jid NOT LIKE '%@g.us'
        UNION
        SELECT u.jid, NULL, NULL, NULL, NULL, u.username
        FROM contact_usernames u
        WHERE NOT EXISTS (SELECT 1 FROM whatsmeow_contacts c WHERE c.their_jid = u.jid)
    `)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	seen := make(map[string]bool)
	var contacts []Contact

	for rows.Next() {
		var jid, first, full, push, business, username sql.NullString
		if err := rows.Scan(&jid, &first, &full, &push, &business, &username); err != nil {
			continue
		}
		if !jid.Valid || seen[jid.String] {
			continue
		}

		names := []string{first.String, full.String, push.String, business.String}
		matched := strings.Contains(foldText(jid.String), needle) ||
			(username.Valid && strings.Contains(foldText(username.String), needle))
		for _, n := range names {
			if matched {
				break
			}
			matched = n != "" && strings.Contains(foldText(n), needle)
		}
		if !matched {
			continue
		}
		seen[jid.String] = true

		c := Contact{
			PhoneNumber: strings.Split(jid.String, "@")[0],
			JID:         jid.String,
			Username:    username.String,
		}
		for _, n := range names {
			if n != "" {
				c.Name = n
				break
			}
		}
		contacts = append(contacts, c)
	}

	sort.Slice(contacts, func(i, j int) bool {
		if contacts[i].Name != contacts[j].Name {
			return contacts[i].Name < contacts[j].Name
		}
		return contacts[i].JID < contacts[j].JID
	})
	if len(contacts) > 50 {
		contacts = contacts[:50]
	}

	return contacts, nil
}

func (store *MessageStore) GetContactChats(jid string, limit, page int) ([]Chat, error) {
	placeholder := func(n int) string {
		if isPostgres {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	q := `
        SELECT DISTINCT
            c.jid, c.name, c.last_message_time, c.unread_count,
            CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS last_message,
            m.sender AS last_sender,
            m.is_from_me AS last_is_from_me
        FROM chats c
        JOIN messages m ON c.jid = m.chat_jid
        WHERE m.sender = ` + placeholder(1) + ` 
           OR c.jid = ` + placeholder(2) + `
        ORDER BY c.last_message_time DESC
        LIMIT ` + placeholder(3) + `
        OFFSET ` + placeholder(4)

	args := []any{jid, jid, limit, page * limit}

	rows, err := store.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []Chat

	for rows.Next() {
		var (
			cjid        string
			name        sql.NullString
			lmt         sql.NullTime
			unreadCount int
			lmsg        sql.NullString
			lsender     sql.NullString
			lfromme     sql.NullBool
		)

		if err := rows.Scan(&cjid, &name, &lmt, &unreadCount, &lmsg, &lsender, &lfromme); err != nil {
			continue
		}

		c := Chat{JID: cjid, UnreadCount: unreadCount}

		if name.Valid {
			c.Name = name.String
		}
		if lmt.Valid {
			c.LastMessageTime = lmt.Time
		}
		if lmsg.Valid {
			c.LastMessage = lmsg.String
		}
		if lsender.Valid {
			c.LastSender = lsender.String
		}
		if lfromme.Valid {
			c.LastIsFromMe = lfromme.Bool
		}

		chats = append(chats, c)
	}

	return chats, nil
}

func (store *MessageStore) GetLastInteraction(jid string) (string, error) {
	placeholder := func(n int) string {
		if isPostgres {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	q := `
        SELECT 
            m.timestamp, m.sender, c.name, CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS content, m.is_from_me,
            c.jid, m.id, m.media_type,
            m.quoted_message_id, m.quoted_sender, CASE WHEN EXISTS (SELECT 1 FROM messages qm WHERE qm.id = m.quoted_message_id AND qm.chat_jid = m.chat_jid AND qm.deleted_at IS NOT NULL) THEN '[message deleted]' ELSE m.quoted_content END, m.scan_status, m.scan_reason
        FROM messages m
        JOIN chats c ON m.chat_jid = c.jid
        WHERE m.sender = ` + placeholder(1) + `
           OR c.jid = ` + placeholder(2) + `
        ORDER BY m.timestamp DESC
        LIMIT 1
    `

	row := store.db.QueryRow(q, jid, jid)

	var (
		ts        time.Time
		sender    string
		chatName  sql.NullString
		content   string
		isFromMe  bool
		chatJid   string
		id        string
		mediaType sql.NullString
		qID, qSender, qContent sql.NullString
	)

	var scanSt, scanRe sql.NullString
	if err := row.Scan(&ts, &sender, &chatName, &content, &isFromMe, &chatJid, &id, &mediaType, &qID, &qSender, &qContent, &scanSt, &scanRe); err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}

	msg := MessageInteraction{
		Timestamp: ts.In(displayLoc),
		Sender:    sender,
		Content:   content,
		IsFromMe:  isFromMe,
		ChatJID:   chatJid,
		ID:        id,
	}

	if chatName.Valid {
		msg.ChatName = chatName.String
	}
	if mediaType.Valid {
		msg.MediaType = mediaType.String
	}
	msg.setQuote(qID, qSender, qContent)
	msg.setScan(scanSt, scanRe)

	return store.FormatMessage(msg, true), nil
}

func (store *MessageStore) GetChat(chatJID string, includeLastMessage bool) (*Chat, error) {
	placeholder := func(n int) string {
		if isPostgres {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	q := `
        SELECT 
            c.jid, c.name, c.last_message_time, c.unread_count,
            CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS last_message,
            m.sender AS last_sender,
            m.is_from_me AS last_is_from_me
        FROM chats c
    `

	if includeLastMessage {
		q += `
            LEFT JOIN messages m 
            ON c.jid = m.chat_jid 
            AND c.last_message_time = m.timestamp
        `
	}

	q += " WHERE c.jid = " + placeholder(1)

	row := store.db.QueryRow(q, chatJID)

	var (
		jid         string
		name        sql.NullString
		lmt         sql.NullTime
		unreadCount int
		lmsg        sql.NullString
		lsender     sql.NullString
		lfromme     sql.NullBool
	)

	if err := row.Scan(&jid, &name, &lmt, &unreadCount, &lmsg, &lsender, &lfromme); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	c := Chat{JID: jid, UnreadCount: unreadCount}

	if name.Valid {
		c.Name = name.String
	}
	if lmt.Valid {
		c.LastMessageTime = lmt.Time
	}
	if lmsg.Valid {
		c.LastMessage = lmsg.String
	}
	if lsender.Valid {
		c.LastSender = lsender.String
	}
	if lfromme.Valid {
		c.LastIsFromMe = lfromme.Bool
	}

	return &c, nil
}

func (store *MessageStore) GetDirectChatByContact(phone string) (*Chat, error) {
	placeholder := func(n int) string {
		if isPostgres {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	q := `
       SELECT 
           c.jid, c.name, c.last_message_time, c.unread_count,
           CASE WHEN m.deleted_at IS NOT NULL THEN '[message deleted]' ELSE m.content END AS last_message,
           m.sender AS last_sender,
           m.is_from_me AS last_is_from_me
       FROM chats c
       LEFT JOIN messages m 
           ON c.jid = m.chat_jid 
          AND c.last_message_time = m.timestamp
       WHERE c.jid LIKE ` + placeholder(1) + `
         AND c.jid NOT LIKE '%@g.us'
       LIMIT 1
    `

	arg := "%" + phone + "%"

	row := store.db.QueryRow(q, arg)

	var (
		jid         string
		name        sql.NullString
		lmt         sql.NullTime
		unreadCount int
		lmsg        sql.NullString
		lsender     sql.NullString
		lfromme     sql.NullBool
	)

	if err := row.Scan(&jid, &name, &lmt, &unreadCount, &lmsg, &lsender, &lfromme); err != nil {
		return nil, err
	}

	return &Chat{
		JID:             jid,
		Name:            name.String,
		LastMessageTime: lmt.Time,
		LastMessage:     lmsg.String,
		LastSender:      lsender.String,
		LastIsFromMe:    lfromme.Bool,
		UnreadCount:     unreadCount,
	}, nil
}

// Full app-state refetch after a hash mismatch, at most once per collection
// per appStateResyncGap.
//
// whatsmeow only full-syncs app state on the first connect after pairing; every
// later fetch is incremental from the version stored in the session. When a
// patch fails its LTHash check that stored state has drifted from WhatsApp's,
// and each later notification restarts from it and fails on the same patch —
// so archive / pin / mute / read markers / labels for that collection stop
// updating until a re-pair (seen on prod Oct 2026: one line failed 10 times in
// 15 minutes). A fullSync fetch drops the stored state and takes a fresh
// snapshot from the server. Server-only: no request to the phone, no history
// sync, nothing shown on the device.
//
// The fresh snapshot is not always enough: the server can hold a patch whose
// LTHash never matched its own mutations (a device wrote it on a wrong base;
// the server cannot check, it cannot decrypt). Every fetch then stops at that
// patch, snapshot or not (prod Nov 2026: BBP Showroom stuck at regular v934 /
// regular_low v2094, label sends 409 forever). Official companions recover by
// asking the primary phone for its own copy of the collection, so when the
// refetch fails the same way we send that recovery request too.
const appStateResyncGap = time.Hour

type appStateGate struct {
	sync.Mutex
	last map[appstate.WAPatchName]time.Time
}

// allow reports whether name may run now, and records the run.
func (g *appStateGate) allow(name appstate.WAPatchName) bool {
	g.Lock()
	defer g.Unlock()
	if last, ok := g.last[name]; ok && time.Since(last) < appStateResyncGap {
		return false
	}
	g.last[name] = time.Now()
	return true
}

var (
	appStateResync   = &appStateGate{last: map[appstate.WAPatchName]time.Time{}}
	appStateRecovery = &appStateGate{last: map[appstate.WAPatchName]time.Time{}}
)

func resyncAppStateCollection(client *whatsmeow.Client, name appstate.WAPatchName) {
	if !appStateResync.allow(name) {
		return
	}
	// whatsmeow dispatches AppStateSyncError while still holding its app-state
	// lock, so the refetch has to wait in its own goroutine — run inline it
	// would deadlock.
	go func() {
		slog.Warn("app state hash mismatch; refetching collection from a fresh snapshot", "patch", string(name))
		if err := client.FetchAppState(context.Background(), name, true, false); err != nil {
			slog.Error("app state full refetch failed", "patch", string(name), "err", err)
			if errors.Is(err, appstate.ErrMismatchingLTHash) {
				requestAppStateRecovery(client, name)
			}
			return
		}
		slog.Info("app state collection refetched", "patch", string(name))
	}()
}

// requestAppStateRecovery asks the primary phone to send its own copy of the
// collection (a peer message: silent, nothing shown on the phone). whatsmeow
// applies the answer itself — it replaces the stored version and hash, so the
// next incremental fetch starts past the broken patch — and emits
// AppStateSyncComplete{Recovery: true}. A phone that is offline answers once it
// comes back. At most once per collection per appStateResyncGap.
func requestAppStateRecovery(client *whatsmeow.Client, name appstate.WAPatchName) {
	if !appStateRecovery.allow(name) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := client.SendPeerMessage(ctx, whatsmeow.BuildAppStateRecoveryRequest(name)); err != nil {
			slog.Error("app state recovery request failed", "patch", string(name), "err", err)
			return
		}
		slog.Warn("app state recovery requested from the phone", "patch", string(name))
	}()
}

// markReadPatchMu sends one mark-read patch at a time. Each app-state write is
// encoded against the collection's current version, so two concurrent writes
// from this device would race for the same version.
var markReadPatchMu sync.Mutex

// sendMarkChatRead clears the phone's unread flag for one chat. It runs off the
// request so the manager's call never waits on the app-state round trip. A
// failure leaves the phone's flag set: the next history sync or reconnect brings
// the badge back, and opening the chat then sends the patch again.
func sendMarkChatRead(client *whatsmeow.Client, chat types.JID, ts time.Time, key *waCommon.MessageKey) {
	markReadPatchMu.Lock()
	defer markReadPatchMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := client.SendAppState(ctx, appstate.BuildMarkChatAsRead(chat, true, ts, key))
	if err == nil {
		return
	}
	slog.Warn("mark-read: app-state patch failed", "chat", chat.String(), "err", err)
	if errors.Is(err, appstate.ErrMismatchingLTHash) {
		// Same stuck-collection case as labels: ask the phone for a fresh copy.
		requestAppStateRecovery(client, appstate.WAPatchRegularLow)
	}
}

// labelSendFailed answers a failed label SendAppState. A hash mismatch means
// the collection is stuck (see requestAppStateRecovery): ask the phone for a
// fresh copy and tell the caller to retry once it has arrived.
func labelSendFailed(w http.ResponseWriter, client *whatsmeow.Client, err error) {
	if errors.Is(err, appstate.ErrMismatchingLTHash) {
		requestAppStateRecovery(client, appstate.WAPatchRegular)
		respondError(w, http.StatusServiceUnavailable, "Label sync with the phone is being repaired. Keep the phone online and try again in a minute.")
		return
	}
	respondError(w, http.StatusBadGateway, "WhatsApp rejected the label change: "+err.Error())
}

func main() {
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	dbLog := waLog.Stdout("Database", "INFO", true)

	if err := os.MkdirAll("store", 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	slog.SetDefault(bridgelogger.New(os.Getenv("LOG_LEVEL")))

	cfg, err := config.LoadConfig()
	if err != nil {
		logger.Errorf("Failed to load config: %v", err)
		return
	}

	dialect := "sqlite3"
	connStr := "file:store/whatsapp.db?_foreign_keys=on&_busy_timeout=5000&_journal_mode=WAL"

	if cfg.DB.IsPostgres {
		dialect = "postgres"
		connStr = fmt.Sprintf("postgresql://%s:%s@%s:%s/%s?sslmode=disable", cfg.DB.User,
			cfg.DB.Pass, cfg.DB.Host, cfg.DB.Port, "whatsapp")
	}

	// Opened here rather than via sqlstore.New so the session store's pool gets
	// the same idle trimming as the message store's.
	storeDB, err := sql.Open(dialect, connStr)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}
	if cfg.DB.IsPostgres {
		trimIdlePool(storeDB)
	}
	container := sqlstore.NewWithDB(storeDB, dialect, dbLog)
	if err := container.Upgrade(context.Background()); err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	state := wastate.New()

	version, err := CustomGetLatestVersion(context.Background(), nil)
	if err != nil {
		logger.Errorf("Failed to retrieve current WhatsApp Web client Version")
	} else {
		store.SetWAVersion(*version)
		state.SetWAVersion(fmt.Sprintf("%d.%d.%d", version[0], version[1], version[2]))
		logger.Infof("WhatsApp Web Client Version: %d.%d.%d\n", version[0], version[1], version[2])
	}
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}
	// Replay LabelEdit / LabelAssociationChat (and MarkChatAsRead) during full
	// FetchAppState so /resync and login rehydrate WA Business labels into PG.
	client.EmitAppStateEventsOnFullSync = true

	// Per-number outbound proxy for WhatsApp traffic. Set by the supervisor via
	// PROXY_URL (socks5://, http://, or https://). Must be configured before
	// Connect(); changing it requires a bridge restart.
	if addr := os.Getenv("PROXY_URL"); addr != "" {
		if err := configureProxy(client, addr, logger); err != nil {
			logger.Errorf("invalid PROXY_URL: %v", err)
		} else {
			logger.Infof("using proxy for WhatsApp traffic")
		}
	}

	store.SetOSInfo("Linux", store.GetWAVersion())
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()

	// Device name shown in the phone's Linked Devices list, set per-number by the
	// supervisor via DEVICE_NAME so each linked device is identifiable. Baked into
	// the link-time registration, so it only applies on (re-)pair.
	if dn := os.Getenv("DEVICE_NAME"); dn != "" {
		store.DeviceProps.Os = proto.String(dn)
	}

	// Per-number history-sync window. WhatsApp's default companion sync only
	// pushes a recent window (~6 months, server-decided), so dormant chats and
	// older history never reach the store. When the manager sets FULL_SYNC=true
	// for this number, request a full sync covering FULLSYNC_DAYS days (default
	// 3650 ≈ 10y) with generous size caps so the day limit — not the size cap —
	// is the boundary. RequireFullSync is baked into the link-time registration
	// payload, so this only takes effect when the number (re-)pairs.
	if strings.EqualFold(os.Getenv("FULL_SYNC"), "true") {
		days := 3650
		if d, err := strconv.Atoi(os.Getenv("FULLSYNC_DAYS")); err == nil && d > 0 {
			days = d
		}
		store.DeviceProps.RequireFullSync = proto.Bool(true)
		store.DeviceProps.HistorySyncConfig = &waCompanionReg.DeviceProps_HistorySyncConfig{
			FullSyncDaysLimit:   proto.Uint32(uint32(days)),
			FullSyncSizeMbLimit: proto.Uint32(102400),
			StorageQuotaMb:      proto.Uint32(102400),
		}
		logger.Infof("Full history sync enabled: up to %d days", days)
	}

	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()
	// History chunks are downloaded by our own paced queue (history_queue.go)
	// instead of all at once the moment they arrive; whatsmeow still
	// acknowledges each notification to the phone immediately. Without a
	// usable queue table, whatsmeow's automatic download stays on so history
	// is never silently dropped. Set before Connect.
	var historySyncQueue *historyQueue
	if err := ensureHistoryNotificationTable(messageStore); err != nil {
		logger.Warnf("Failed to create history_sync_notifications, using automatic history download: %v", err)
	} else if err := ensureHistoryQueueColumns(messageStore); err != nil {
		logger.Warnf("Failed to add history queue columns, using automatic history download: %v", err)
	} else {
		client.ManualHistorySyncDownload = true
		historySyncQueue = newHistoryQueue(client, messageStore)
		historyQueueOn.Store(true)
		historySyncQueue.start()
	}

	state.SetLoggedIn(client.Store.ID != nil) // existing session means already logged in

	const maxOutdatedRetries = 3
	var outdatedRetries int
	var outdatedRetriesMu sync.Mutex

	// Scheduled messages others sent us, and the owner's phone-scheduled ones,
	// are revealed from WhatsApp's mex notifications (scheduled_reveal.go);
	// only a build with the patched whatsmeow can see them.
	if registerScheduledReveal != nil {
		registerScheduledReveal(client, messageStore, logger)
	}

	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			if notif, saveFailed := saveHistoryNotification(messageStore, v); historySyncQueue == nil {
				// Automatic download is on; whatsmeow stores the chunk itself.
			} else if saveFailed {
				go historySyncQueue.storeNow(string(v.Info.ID), notif)
			} else if notif != nil {
				historySyncQueue.notify()
			}
			if v.Info.IsGroup && !v.Info.IsFromMe {
				groupSenders.remember(v.Info.ID, v.Info.Sender.ToNonAD())
			}
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Only with automatic download on (queue unavailable).
			storeHistoryChunk(client, messageStore, v)

		case *events.UndecryptableMessage:
			handleUnavailableViewOnce(client, messageStore, v, logger)

		case *events.Contact:
			if u := v.Action.GetUsername(); u != "" {
				messageStore.SaveContactUsername(v.JID.ToNonAD().String(), u)
				for _, alt := range []string{v.Action.GetPnJID(), v.Action.GetLidJID()} {
					if alt != "" {
						messageStore.SaveContactUsername(alt, u)
					}
				}
			}

		case *events.Receipt:
			// Clear the unread badge when *we* read the chat elsewhere (phone or
			// another linked device). IsFromMe distinguishes our own read from a
			// contact reading our outgoing message, which must not clear unread.
			if v.IsFromMe && (v.Type == types.ReceiptTypeRead || v.Type == types.ReceiptTypeReadSelf) {
				readChat := normalizeUserJID(client, v.Chat).String()
				if err := messageStore.SetUnreadCount(readChat, 0); err != nil {
					logger.Warnf("Failed to clear unread on read receipt: %v", err)
				}
			} else if !v.IsFromMe {
				// A receipt from the contact about our OUTGOING message(s): stamp the
				// matching column so the board renders the grey→blue tick. Delivered =
				// reached device (double grey); Read/Played = seen (double blue).
				// markReceipt scopes to is_from_me rows, so an inbound message is never
				// stamped by mistake.
				readChat := normalizeUserJID(client, v.Chat).String()
				ids := make([]string, len(v.MessageIDs))
				for i, m := range v.MessageIDs {
					ids[i] = string(m)
				}
				switch v.Type {
				case types.ReceiptTypeDelivered:
					if err := messageStore.MarkDelivered(readChat, ids, v.Timestamp); err != nil {
						logger.Warnf("Failed to stamp delivered receipt: %v", err)
					}
				case types.ReceiptTypeRead, types.ReceiptTypePlayed:
					if err := messageStore.MarkRead(readChat, ids, v.Timestamp); err != nil {
						logger.Warnf("Failed to stamp read receipt: %v", err)
					}
				}
			}

		case *events.MarkChatAsRead:
			// App-state read/unread toggle from another device (the owner's
			// phone). Replays on connect via FromFullSync, so the board mirrors
			// the phone's read state, including the explicit "mark as unread".
			markChat := normalizeUserJID(client, v.JID).String()
			if v.Action != nil && v.Action.GetRead() {
				if err := messageStore.SetUnreadCount(markChat, 0); err != nil {
					logger.Warnf("Failed to clear unread on mark-read: %v", err)
				}
			} else if v.Action != nil {
				if err := messageStore.MarkUnread(markChat); err != nil {
					logger.Warnf("Failed to mark unread: %v", err)
				}
			}

		case *events.LabelEdit:
			// WA Business label create/rename/color/delete from any linked device.
			if v.Action == nil {
				break
			}
			if v.Action.GetDeleted() {
				if err := messageStore.DeleteWaLabel(v.LabelID); err != nil {
					logger.Warnf("Failed to delete WA label %s: %v", v.LabelID, err)
				}
			} else if err := messageStore.UpsertWaLabel(v.LabelID, v.Action.GetName(), v.Action.GetColor(), false); err != nil {
				logger.Warnf("Failed to upsert WA label %s: %v", v.LabelID, err)
			}

		case *events.LabelAssociationChat:
			// Chat tagged/untagged with a WA Business label on any linked device.
			chatJID := normalizeUserJID(client, v.JID).String()
			labeled := v.Action != nil && v.Action.GetLabeled()
			if err := messageStore.SetWaChatLabel(chatJID, v.LabelID, labeled); err != nil {
				logger.Warnf("Failed to set WA chat label %s on %s: %v", v.LabelID, chatJID, err)
			}

		case *events.AppStateSyncError:
			// Only an incremental fetch that hit a hash mismatch. A failed full
			// fetch is not retried from here, so this can never loop on itself.
			if !v.FullSync && errors.Is(v.Error, appstate.ErrMismatchingLTHash) {
				resyncAppStateCollection(client, v.Name)
			}

		case *events.AppStateSyncComplete:
			if v.Recovery {
				slog.Info("app state recovered from the phone", "patch", string(v.Name), "version", v.Version)
			}

		case *events.MediaRetry:
			// Response to a media retry receipt we sent for expired CDN media.
			// Feeds any waiting download request AND persists the refreshed
			// direct path so late answers still fix the next attempt.
			handleMediaRetryResponse(client, messageStore, v)

		case *events.GroupInfo:
			// Membership / role change in a group we're in (someone added,
			// removed, promoted or demoted — by us or anyone else). whatsmeow
			// emits this live; offline changes arrive via history sync instead.
			// Surface it to the number's webhook so automations can react (e.g.
			// auto-welcome a new member). Best-effort, fire-and-forget.
			handleGroupInfoEvent(client, v, logger)

		case *events.PairPasskeyRequest:
			passkeyState.mu.Lock()
			passkeyState.request = v.PublicKey
			passkeyState.code = ""
			passkeyState.errMsg = ""
			passkeyState.mu.Unlock()
			slog.Info("passkey request captured; awaiting browser assertion",
				"rpId", v.PublicKey.RelyingPartID, "uv", v.PublicKey.UserVerification,
				"allowCreds", len(v.PublicKey.AllowCredentials))

		case *events.PairPasskeyConfirmation:
			passkeyState.mu.Lock()
			passkeyState.code = v.Code
			passkeyState.skipUX = v.SkipHandoffUX
			passkeyState.mu.Unlock()
			slog.Info("passkey confirmation code ready", "code", v.Code, "skipHandoffUX", v.SkipHandoffUX)

		case *events.PairPasskeyError:
			passkeyState.mu.Lock()
			passkeyState.errMsg = v.Error.Error()
			passkeyState.mu.Unlock()
			slog.Error("passkey linking error", "err", v.Error.Error(), "continuation", v.Continuation)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			state.SetConnected(true)
			// Only a real session counts as logged in. A Connected event can
			// arrive after LoggedOut has already deleted the device (the
			// in-flight reconnect completes a few ms later), and blindly setting
			// true there pinned the bridge to connected+logged_in with no
			// session: the manager never flipped the number to logged_out and
			// every send failed with "Not connected to WhatsApp".
			state.SetLoggedIn(client.Store.ID != nil)
			state.ClearPairingQR()
			outdatedRetriesMu.Lock()
			outdatedRetries = 0
			outdatedRetriesMu.Unlock()
			presence.start(client)

		case *events.Disconnected:
			logger.Warnf("Disconnected from WhatsApp")
			state.SetConnected(false)

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
			if historySyncQueue != nil {
				forgetPendingHistory(messageStore)
			}

		case *events.PairSuccess:
			// A new pairing may be a different phone: drop whatever the last
			// session left queued (an unlink through /logout fires no
			// LoggedOut). The new account's chunks only arrive after this.
			if historySyncQueue != nil {
				forgetPendingHistory(messageStore)
			}
			state.SetLoggedIn(false)
			state.SetConnected(false)

		case *events.ClientOutdated:
			outdatedRetriesMu.Lock()
			outdatedRetries++
			n := outdatedRetries
			outdatedRetriesMu.Unlock()
			state.SetConnected(false)
			if n > maxOutdatedRetries {
				slog.Error("client outdated: exceeded retry budget; whatsmeow library likely needs a real upgrade",
					"retries", n, "max", maxOutdatedRetries)
				return
			}
			slog.Warn("client outdated (405); refreshing wa version and reconnecting",
				"attempt", n, "max", maxOutdatedRetries)
			go func() {
				time.Sleep(5 * time.Second)
				newVersion, err := CustomGetLatestVersion(context.Background(), nil)
				if err != nil {
					slog.Error("failed to refresh wa version", "err", err)
					return
				}
				store.SetWAVersion(*newVersion)
				state.SetWAVersion(fmt.Sprintf("%d.%d.%d", newVersion[0], newVersion[1], newVersion[2]))
				slog.Info("applied refreshed wa version, attempting reconnect", "version", state.WAVersion())
				if err := client.Connect(); err != nil {
					slog.Error("reconnect after wa version refresh failed", "err", err)
				}
			}()
		}
	})

	migrateLIDChatsToPhoneJIDs(client, messageStore, logger, cfg.DB.IsPostgres)

	// REST server comes up first so /api/auth/status and /api/auth/pairing-qr
	// are reachable during pairing. WhatsApp connect runs concurrently below.
	startRESTServer(client, messageStore, cfg, state)

	// Periodically refresh the WhatsApp Web client version so reconnects
	// after transient drops use a current version string. Only the next
	// connection picks up the refreshed value; the active session is unaffected.
	go func() {
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for range t.C {
			v, err := CustomGetLatestVersion(context.Background(), nil)
			if err != nil {
				slog.Warn("periodic wa version refresh failed", "err", err)
				continue
			}
			store.SetWAVersion(*v)
			next := fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
			if next != state.WAVersion() {
				slog.Info("wa version updated by periodic refresh", "from", state.WAVersion(), "to", next)
				state.SetWAVersion(next)
			}
		}
	}()

	// Pair / connect to WhatsApp in a goroutine so main can block on signals.
	go func() {
		if client.Store.ID == nil {
			if os.Getenv("PAIR_MODE") == "phone" {
				// Phone-code mode: just connect; /auth/pair-phone drives pairing.
				if err := client.Connect(); err != nil {
					logger.Errorf("Failed to connect: %v", err)
					return
				}
			} else {
				qrChan, _ := client.GetQRChannel(context.Background())
				if err := client.Connect(); err != nil {
					logger.Errorf("Failed to connect: %v", err)
					return
				}
				for evt := range qrChan {
					switch evt.Event {
					case "code":
						fmt.Println("\nScan this QR code with your WhatsApp app:")
						qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
						if png, err := qrcode.Encode(evt.Code, qrcode.Medium, 256); err == nil {
							state.SetPairingQRPNG(png)
						} else {
							slog.Warn("failed to encode pairing qr as png", "err", err)
						}
					case "success":
						fmt.Println("\nSuccessfully connected and authenticated!")
						return
					case "timeout":
						logger.Errorf("Pairing QR timeout")
						return
					}
				}
			}
		} else {
			connectLinkedWithRetry(client, logger)
		}
	}()

	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	<-exitChan

	fmt.Println("Disconnecting...")
	client.Disconnect()
}

// First-connect retry backoff for a linked session: 5s, 10s, 20s, 40s, then
// every minute.
const (
	firstConnectBackoff    = 5 * time.Second
	firstConnectBackoffMax = time.Minute
)

// connectLinkedWithRetry dials WhatsApp for an already-linked session until the
// websocket comes up. whatsmeow's auto-reconnect only covers a connection that
// once came up, so a first dial that fails (a proxy timeout, a network blip)
// used to leave the bridge idle and the line offline until the process was
// restarted (15 Nov 2026: six lines stayed down for two hours after a worker
// restart during a Bright Data outage). It stops once connected, or when the
// session is gone (logged out), which retrying cannot fix.
func connectLinkedWithRetry(client *whatsmeow.Client, logger waLog.Logger) {
	backoff := firstConnectBackoff
	for attempt := 1; ; attempt++ {
		err := client.Connect()
		if err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			if attempt > 1 {
				logger.Infof("Connected on attempt %d", attempt)
			}
			return
		}
		if client.Store.ID == nil {
			logger.Errorf("Failed to connect: %v (session gone, not retrying)", err)
			return
		}
		logger.Errorf("Failed to connect (attempt %d), retrying in %s: %v", attempt, backoff, err)
		time.Sleep(backoff)
		backoff = min(backoff*2, firstConnectBackoffMax)
	}
}
