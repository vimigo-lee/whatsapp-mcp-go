package main

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// A contact who hides their number reaches us under a private ID (@lid) only,
// so their chat is stored under it. WhatsApp can tell us the phone number at
// any later moment (typically when we message that number), and from then on
// their messages go to the phone-number chat. This file joins the two chats as
// soon as that happens, instead of at the next bridge start.

// lidWatcher wraps whatsmeow's LID store and calls learned after it saves a
// mapping that is new or changed. whatsmeow learns mappings in many places
// (messages, sends, group info, contact sync) and fires no event for them; all
// go through here. Most calls repeat what is known: every message that carries
// both IDs saves its mapping again.
type lidWatcher struct {
	store.LIDStore
	learned func()
}

func (w *lidWatcher) PutLIDMapping(ctx context.Context, lid, pn types.JID) error {
	known, lookupErr := w.LIDStore.GetPNForLID(ctx, lid)
	err := w.LIDStore.PutLIDMapping(ctx, lid, pn)
	if err == nil && (lookupErr != nil || known.User != pn.User) {
		w.learned()
	}
	return err
}

func (w *lidWatcher) PutManyLIDMappings(ctx context.Context, mappings []store.LIDMapping) error {
	// Compared before the call, which may change the slice.
	pns := make([]types.JID, len(mappings))
	for i, m := range mappings {
		pns[i] = m.PN
	}
	known, lookupErr := w.LIDStore.GetManyLIDsForPNs(ctx, pns)
	isNew := false
	for _, m := range mappings {
		if lookupErr != nil || known[m.PN].User != m.LID.User {
			isNew = true
			break
		}
	}
	err := w.LIDStore.PutManyLIDMappings(ctx, mappings)
	if err == nil && isNew {
		w.learned()
	}
	return err
}

// watchLIDMappings installs lidWatcher on the client. Pairing makes whatsmeow
// replace the device's stores, so it is called again after PairSuccess.
func watchLIDMappings(client *whatsmeow.Client, learned func()) {
	if client == nil || client.Store == nil || client.Store.LIDs == nil {
		return
	}
	if _, ok := client.Store.LIDs.(*lidWatcher); ok {
		return
	}
	client.Store.LIDs = &lidWatcher{LIDStore: client.Store.LIDs, learned: learned}
}

// lidMergeDelay gathers a burst of new mappings (a group's member list) into
// one merge pass.
const lidMergeDelay = 500 * time.Millisecond

const lidMergeAttempts = 4

// lidMergeRetry is the wait before another pass when one could not merge a
// chat it should have, for instance while the database was down.
const lidMergeRetry = time.Minute

// startLIDMerger runs merge in the background after each call of the returned
// function. Calls never block, and calls made while a pass is waiting share
// it. merge reports whether it succeeded; if not, it runs again later.
func startLIDMerger(merge func() bool) (request func()) {
	wake := make(chan struct{}, 1)
	request = func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	go func() {
		for range wake {
			time.Sleep(lidMergeDelay)
			// Calls up to here are covered by the pass below.
			select {
			case <-wake:
			default:
			}
			if !merge() {
				time.AfterFunc(lidMergeRetry, request)
			}
		}
	}()
	return request
}

// holdChat returns the JID to store a chat under, and keeps that chat from
// being merged away until release is called. Without it a merge could delete
// the @lid chat between a message's chat row and the message itself, which
// would then fail its foreign key and be lost. Only a chat still under an @lid
// can be merged away, so nothing is locked for any other.
//
// Do not call it again before release: a waiting merge would deadlock both.
// release may be called more than once.
func (store *MessageStore) holdChat(client *whatsmeow.Client, jid types.JID) (chatJID string, release func()) {
	chat := store.settleChat(client, jid)
	if chat.Server != types.HiddenUserServer {
		return chat.String(), func() {}
	}
	store.mergeMu.RLock()
	// The number may have become known while waiting for the lock.
	if now := normalizeUserJID(client, jid); now.Server != types.HiddenUserServer {
		store.mergeMu.RUnlock()
		return store.settleChat(client, jid).String(), func() {}
	}
	return chat.String(), sync.OnceFunc(store.mergeMu.RUnlock)
}

// settleChat resolves a JID like normalizeUserJID, and makes sure a contact's
// messages are where it points: if their @lid chat has not been merged yet, it
// is merged now. The event being handled is often the one that revealed the
// number, and a revoke, edit or receipt must find the messages it is about.
func (store *MessageStore) settleChat(client *whatsmeow.Client, jid types.JID) types.JID {
	chat := normalizeUserJID(client, jid)
	if jid.Server != types.HiddenUserServer || chat.Server != types.DefaultUserServer {
		return chat
	}
	lid := jid.ToNonAD()
	var one int
	if err := store.db.QueryRow(pgPlaceholders(`SELECT 1 FROM chats WHERE jid = ?`), lid.String()).Scan(&one); err == nil {
		_ = store.mergeChat(client, lid, chat.ToNonAD()) // logged there
	}
	return chat
}

// currentChatJID translates a chat JID a caller got earlier (in a webhook, a
// chat list) to where the chat is now: an @lid chat may have been merged into
// its phone chat since. Any other JID comes back as it is.
func (store *MessageStore) currentChatJID(client *whatsmeow.Client, chatJID string) string {
	jid, err := types.ParseJID(chatJID)
	if err != nil || jid.Server != types.HiddenUserServer {
		return chatJID
	}
	var one int
	if err := store.db.QueryRow(pgPlaceholders(`SELECT 1 FROM chats WHERE jid = ?`), chatJID).Scan(&one); err != sql.ErrNoRows {
		return chatJID // still there (or unknown)
	}
	return normalizeUserJID(client, jid).String()
}

// mergeLIDChats merges every chat stored under an @lid whose phone number is
// known into the phone-number chat. Safe to run at any time and repeatedly.
// It reports false when one failed and is worth another try.
func mergeLIDChats(client *whatsmeow.Client, store *MessageStore) (ok bool) {
	if client == nil || store == nil || store.db == nil {
		return true
	}
	jids, err := store.lidChats()
	if err != nil {
		slog.Error("LID merge: failed listing chats", "error", err)
		return false
	}
	ok = true
	for _, chat := range jids {
		lid, err := types.ParseJID(chat)
		if err != nil {
			slog.Warn("LID merge: invalid jid", "jid", chat, "error", err)
			continue
		}
		pn := normalizeUserJID(client, lid)
		if pn.Server != types.DefaultUserServer {
			continue // number still hidden
		}
		if err := store.mergeChat(client, lid, pn); err != nil {
			ok = false
		}
	}
	return ok
}

// mergeChat runs mergeLIDChat with retries and logs the outcome.
func (store *MessageStore) mergeChat(client *whatsmeow.Client, lid, pn types.JID) error {
	if _, kept := store.keptLIDs.Load(lid.String()); kept {
		return nil // what could not move then cannot move now
	}
	merged, kept, err := store.mergeLIDChat(client, lid, pn)
	// The phone chat is not held, so a message arriving there can collide
	// with the merge. The whole merge is undone then; run it again.
	for retry := 1; err != nil && retry < lidMergeAttempts; retry++ {
		time.Sleep(time.Duration(retry) * 100 * time.Millisecond)
		merged, kept, err = store.mergeLIDChat(client, lid, pn)
	}
	switch {
	case err != nil:
		slog.Warn("LID merge failed", "from", lid.String(), "to", pn.String(), "error", err)
	case kept:
		store.keptLIDs.Store(lid.String(), true)
		slog.Warn("LID merge: kept the @lid chat, it holds messages whose IDs another author used", "from", lid.String(), "to", pn.String())
	case merged:
		slog.Info("LID merge: merged chat", "from", lid.String(), "to", pn.String())
	}
	return err
}

func (store *MessageStore) lidChats() ([]string, error) {
	rows, err := store.db.Query(pgPlaceholders(`SELECT jid FROM chats WHERE jid LIKE ?`), "%@"+types.HiddenUserServer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jids []string
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			return nil, err
		}
		jids = append(jids, jid)
	}
	return jids, rows.Err()
}

// mergeLIDChat moves one @lid chat into its phone-number chat. merged is false
// when there was no such chat (any more). kept reports that some messages
// could not move, so the @lid chat stays (see moveLIDChatRows).
func (store *MessageStore) mergeLIDChat(client *whatsmeow.Client, lid, pn types.JID) (merged, kept bool, err error) {
	store.mergeMu.Lock()
	defer store.mergeMu.Unlock()

	lidStr, pnStr := lid.String(), pn.String()
	own := ownJID(client)
	var one int
	if err := store.db.QueryRow(pgPlaceholders(`SELECT 1 FROM chats WHERE jid = ?`), lidStr).Scan(&one); err == sql.ErrNoRows {
		return false, false, nil // another merge got here first
	} else if err != nil {
		return false, false, err
	}
	tx, err := store.db.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()

	// Create the phone chat, or lock it, before reading it: a send may be
	// storing the same chat right now.
	if _, err := tx.Exec(pgPlaceholders(`INSERT INTO chats (jid, name, last_message_time)
		SELECT ?, name, last_message_time FROM chats WHERE jid = ? ON CONFLICT (jid) DO NOTHING`), pnStr, lidStr); err != nil {
		return false, false, err
	}
	if _, err := tx.Exec(pgPlaceholders(`UPDATE chats SET unread_count = unread_count + (SELECT unread_count FROM chats WHERE jid = ?) WHERE jid = ?`), lidStr, pnStr); err != nil {
		return false, false, err
	}
	read := func(jid string) (name string, last sql.NullTime, err error) {
		err = tx.QueryRow(pgPlaceholders(`SELECT COALESCE(name, ''), last_message_time FROM chats WHERE jid = ?`), jid).Scan(&name, &last)
		return name, last, err
	}
	lidName, lidTime, err := read(lidStr)
	if err != nil {
		return false, false, err
	}
	name, last, err := read(pnStr)
	if err != nil {
		return false, false, err
	}
	// The phone chat keeps its own name unless that is only a placeholder.
	if !isRealChatName(name, own, lid, pn) {
		name = lidName
		if !isRealChatName(name, own, lid, pn) {
			name = pn.User
		}
	}
	if !last.Valid || (lidTime.Valid && lidTime.Time.After(last.Time)) {
		last = lidTime
	}
	if _, err := tx.Exec(pgPlaceholders(`UPDATE chats SET name = ?, last_message_time = ? WHERE jid = ?`), name, last, pnStr); err != nil {
		return false, false, err
	}
	if err := moveLIDChatRows(tx, isPostgres, lidStr, pnStr); err != nil {
		return false, false, err
	}
	if err := moveLIDPendingRows(tx, lidStr, pnStr); err != nil {
		return false, false, err
	}
	// The @lid chat goes only once it is empty.
	res, err := tx.Exec(pgPlaceholders(`DELETE FROM chats WHERE jid = ? AND NOT EXISTS (SELECT 1 FROM messages WHERE chat_jid = ?)`), lidStr, lidStr)
	if err != nil {
		return false, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if n == 0 {
		// Its badge has been carried over; do not add it again next time.
		if _, err := tx.Exec(pgPlaceholders(`UPDATE chats SET unread_count = 0 WHERE jid = ? AND unread_count <> 0`), lidStr); err != nil {
			return false, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, n == 0, nil
}

// moveLIDPendingRows re-addresses what is still waiting to happen in a merged
// chat: scheduled messages and revokes that came before their message. Left
// under the @lid they would act on a chat that no longer exists.
func moveLIDPendingRows(tx *sql.Tx, lidJID, pnJID string) error {
	for _, table := range []string{"scheduled_messages", "pending_revokes"} {
		if _, err := tx.Exec(pgPlaceholders(`UPDATE `+table+` SET chat_jid = ? WHERE chat_jid = ? AND id NOT IN (SELECT id FROM `+table+` WHERE chat_jid = ?)`),
			pnJID, lidJID, pnJID); err != nil {
			return err
		}
	}
	_, err := tx.Exec(pgPlaceholders(`UPDATE scheduled_incoming SET chat_jid = ? WHERE chat_jid = ?`), pnJID, lidJID)
	return err
}

func ownJID(client *whatsmeow.Client) types.JID {
	if client == nil || client.Store == nil || client.Store.ID == nil {
		return types.EmptyJID
	}
	return client.Store.ID.ToNonAD()
}

// isRealChatName reports whether a stored chat name is an actual name, not a
// placeholder: empty, a raw user JID, or the bare number or LID of the chat
// (ids) or of this account.
func isRealChatName(name string, own types.JID, ids ...types.JID) bool {
	if name == "" || strings.HasSuffix(name, "@"+types.DefaultUserServer) || strings.HasSuffix(name, "@"+types.HiddenUserServer) {
		return false
	}
	for _, id := range append(ids, own) {
		if name == id.User {
			return false
		}
	}
	return true
}

// contactName returns the best known name of a 1:1 contact, or "". It mirrors
// WhatsApp's own display priority: the name saved in the address book, then
// the contact's own WhatsApp name, a business name, their first name. A
// contact may be saved under their number or their LID, so both are tried.
func contactName(client *whatsmeow.Client, ids ...types.JID) string {
	if client == nil || client.Store == nil || client.Store.Contacts == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, id := range ids {
		if id.Server == types.DefaultUserServer && client.Store.LIDs != nil {
			if lid, err := client.Store.LIDs.GetLIDForPN(ctx, id); err == nil && !lid.IsEmpty() {
				ids = append(ids, lid)
			}
			break
		}
	}
	var fallback string
	for _, id := range ids {
		contact, err := client.Store.Contacts.GetContact(ctx, id.ToNonAD())
		if err != nil {
			continue
		}
		if contact.FullName != "" {
			return contact.FullName
		}
		for _, name := range []string{contact.PushName, contact.BusinessName, contact.FirstName} {
			if fallback == "" {
				fallback = name
			}
		}
	}
	return fallback
}

// repairChatNames renames 1:1 chats that carry a raw JID or this account's own
// number as their name. Sends to a contact without a known name used to store
// ours, and the name then stuck.
func repairChatNames(client *whatsmeow.Client, store *MessageStore) {
	own := ownJID(client)
	if store == nil || store.db == nil || own.IsEmpty() {
		return
	}
	rows, err := store.db.Query(pgPlaceholders(`SELECT jid, name FROM chats WHERE name LIKE ? OR name LIKE ? OR name = ?`),
		"%@"+types.DefaultUserServer, "%@"+types.HiddenUserServer, own.User)
	if err != nil {
		slog.Error("chat name repair: failed listing chats", "error", err)
		return
	}
	bad := map[string]string{}
	for rows.Next() {
		var jid, name string
		if err := rows.Scan(&jid, &name); err == nil {
			bad[jid] = name
		}
	}
	rows.Close()

	repaired := 0
	for chat, old := range bad {
		jid, err := types.ParseJID(chat)
		if err != nil || jid.User == own.User || (jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
			continue
		}
		name := contactName(client, jid)
		if name == "" {
			name = jid.User
		}
		if _, err := store.db.Exec(pgPlaceholders(`UPDATE chats SET name = ? WHERE jid = ? AND name = ?`), name, chat, old); err != nil {
			slog.Warn("chat name repair failed", "jid", chat, "error", err)
			continue
		}
		repaired++
	}
	if repaired > 0 {
		slog.Info("chat name repair: renamed chats", "count", repaired)
	}
}
