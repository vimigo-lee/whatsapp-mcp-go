package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

type learningLIDs struct {
	wastore.LIDStore
	mu sync.Mutex
	m  map[string]string // LID user -> phone user
}

func (f *learningLIDs) PutLIDMapping(_ context.Context, lid, pn types.JID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[lid.User] = pn.User
	return nil
}

func (f *learningLIDs) PutManyLIDMappings(ctx context.Context, ms []wastore.LIDMapping) error {
	for _, m := range ms {
		_ = f.PutLIDMapping(ctx, m.LID, m.PN)
	}
	return nil
}

func (f *learningLIDs) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pn := f.m[lid.User]; pn != "" {
		return types.NewJID(pn, types.DefaultUserServer), nil
	}
	return types.EmptyJID, nil
}

func (f *learningLIDs) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for l, p := range f.m {
		if p == pn.User {
			return types.NewJID(l, types.HiddenUserServer), nil
		}
	}
	return types.EmptyJID, nil
}

func (f *learningLIDs) GetManyLIDsForPNs(ctx context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	out := map[types.JID]types.JID{}
	for _, pn := range pns {
		if lid, _ := f.GetLIDForPN(ctx, pn); !lid.IsEmpty() {
			out[pn] = lid
		}
	}
	return out, nil
}

type lidTestContacts struct {
	wastore.ContactStore
	m map[types.JID]types.ContactInfo
}

func (f *lidTestContacts) GetContact(_ context.Context, jid types.JID) (types.ContactInfo, error) {
	return f.m[jid], nil
}

var (
	tOwn = types.NewJID("60100000001", types.DefaultUserServer)
	tPN  = types.NewJID("60100000002", types.DefaultUserServer)
	tLID = types.NewJID("200000000000002", types.HiddenUserServer)
)

func lidTestClient() (*whatsmeow.Client, *lidTestContacts) {
	own := tOwn
	contacts := &lidTestContacts{m: map[types.JID]types.ContactInfo{}}
	return &whatsmeow.Client{Store: &wastore.Device{ID: &own, LIDs: &learningLIDs{m: map[string]string{}}, Contacts: contacts}}, contacts
}

func putMsg(t *testing.T, ms *MessageStore, chat types.JID, id, sender string, fromMe bool, at time.Time) {
	t.Helper()
	if err := ms.StoreMessage(id, chat.String(), sender, "text "+id, at, fromMe, "", "", "", "", nil, nil, nil, 0, "", "", "", false); err != nil {
		t.Fatal(err)
	}
}

func chatState(t *testing.T, ms *MessageStore, chat types.JID) (name string, unread, messages int, present bool) {
	t.Helper()
	if err := ms.db.QueryRow(pgPlaceholders(`SELECT name, unread_count, (SELECT COUNT(*) FROM messages WHERE chat_jid = chats.jid) FROM chats WHERE jid = ?`), chat.String()).
		Scan(&name, &unread, &messages); err != nil {
		return "", 0, 0, false
	}
	return name, unread, messages, true
}

// mergeInBackground wires merging up the way main does. The test must learn
// exactly one number; its end waits for that merge pass, which would otherwise
// run on into the next test.
func mergeInBackground(t *testing.T, client *whatsmeow.Client, ms *MessageStore) {
	passed := make(chan struct{}, 1)
	watchLIDMappings(client, startLIDMerger(func() bool {
		defer func() { passed <- struct{}{} }()
		return mergeLIDChats(client, ms)
	}))
	t.Cleanup(func() {
		select {
		case <-passed:
		case <-time.After(10 * time.Second):
			t.Error("the background merge never ran")
		}
	})
}

// The reported case: a contact writes with their number hidden, we message
// their number, and only then does WhatsApp link the two. The chats must join
// without a restart, under the contact's name, with nothing lost.
func TestLearningANumberMergesTheSplitChat(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	mergeInBackground(t, client, ms)
	watchLIDMappings(client, func() { t.Error("a second watcher was installed") })

	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, err := range []error{
		ms.StoreChat(tLID.String(), "Alice", t0),
		ms.StoreChat(tPN.String(), tOwn.String(), t0.Add(time.Minute)), // the bad name live data holds
		ms.IncrementUnread(tLID.String()),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	putMsg(t, ms, tLID, "IN", tLID.User, false, t0)
	putMsg(t, ms, tPN, "OUT", tOwn.String(), true, t0.Add(time.Minute))
	if _, err := ms.db.Exec(pgPlaceholders(`INSERT INTO pending_revokes (id, chat_jid, is_from_me, senders, revoked_at) VALUES ('X', ?, ?, 's', ?)`), tLID.String(), false, t0); err != nil {
		t.Fatal(err)
	}

	mergeLIDChats(client, ms) // number unknown: nothing may change
	if _, _, n, ok := chatState(t, ms, tLID); !ok || n != 1 {
		t.Fatal("a chat with an unknown number was touched")
	}

	if err := client.Store.LIDs.PutManyLIDMappings(context.Background(), []wastore.LIDMapping{{LID: tLID, PN: tPN}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, _, _, ok := chatState(t, ms, tLID); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the @lid chat was not merged after its number became known")
		}
		time.Sleep(20 * time.Millisecond)
	}
	name, unread, n, ok := chatState(t, ms, tPN)
	if !ok || name != "Alice" || unread != 1 || n != 2 {
		t.Errorf("merged chat = %q unread %d messages %d, want Alice, 1, 2", name, unread, n)
	}
	var pending int
	if err := ms.db.QueryRow(pgPlaceholders(`SELECT COUNT(*) FROM pending_revokes WHERE chat_jid = ?`), tPN.String()).Scan(&pending); err != nil || pending != 1 {
		t.Errorf("pending revoke did not follow the chat: %d (%v)", pending, err)
	}
}

func TestMergeKeepsTheSavedNameAndCreatesAMissingChat(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	now := time.Now().Truncate(time.Second)
	_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
	if err := ms.StoreChat(tLID.String(), "Push Name", now); err != nil {
		t.Fatal(err)
	}
	putMsg(t, ms, tLID, "A", tLID.User, false, now)
	mergeLIDChats(client, ms)
	if name, _, n, _ := chatState(t, ms, tPN); name != "Push Name" || n != 1 {
		t.Errorf("new phone chat = %q with %d messages", name, n)
	}
	if err := ms.StoreChat(tPN.String(), "Saved Name", now); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreChat(tLID.String(), "Push Name", now); err != nil {
		t.Fatal(err)
	}
	mergeLIDChats(client, ms)
	if name, _, _, _ := chatState(t, ms, tPN); name != "Saved Name" {
		t.Errorf("merge replaced the saved name with %q", name)
	}
}

// A merge running while messages arrive must not take a chat row away from
// under a message being stored.
func TestMergeDoesNotLoseMessagesArrivingMeanwhile(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	const total = 120
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				mergeLIDChats(client, ms)
			}
		}
	}()
	for i := 0; i < total; i++ {
		if i == total/2 {
			_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
		}
		chat, release := ms.holdChat(client, tLID)
		at := base.Add(time.Duration(i) * time.Second)
		err := ms.StoreChat(chat, "Alice", at)
		if err == nil {
			err = ms.StoreMessage("M"+time.Duration(i).String(), chat, tPN.User, "hi", at, false, "", "", "", "", nil, nil, nil, 0, "", "", "", false)
		}
		release()
		if err != nil {
			t.Errorf("message %d was lost: %v", i, err)
		}
	}
	close(stop)
	<-done
	mergeLIDChats(client, ms)
	if _, _, n, _ := chatState(t, ms, tPN); n != total {
		t.Errorf("phone chat has %d messages, want %d", n, total)
	}
}

func TestChatIsNeverNamedAfterOurOwnNumber(t *testing.T) {
	ms := realStore(t)
	client, contacts := lidTestClient()
	name := func(jid types.JID, chat, sender string) string {
		return GetChatName(client, ms, jid, chat, nil, sender, waLog.Noop)
	}
	own := tOwn.String()
	if got := name(tPN, tPN.String(), own); got != tPN.User {
		t.Errorf("send to an unknown contact named the chat %q, want their number", got)
	}
	// Sent from the phone: the event's sender is our bare number.
	if got := name(tPN, tPN.String(), tOwn.User); got != tPN.User {
		t.Errorf("phone send named the chat %q", got)
	}
	// A bad name already stored is not reused.
	for _, bad := range []string{own, tOwn.User} {
		if err := ms.StoreChat(tPN.String(), bad, time.Now()); err != nil {
			t.Fatal(err)
		}
		if got := name(tPN, tPN.String(), tPN.User); got != tPN.User {
			t.Errorf("stored name %q was reused as %q", bad, got)
		}
	}
	// A contact known only under their LID is found from their number.
	contacts.m[tLID] = types.ContactInfo{Found: true, PushName: "Alice"}
	_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
	if got := name(tPN, tPN.String(), own); got != "Alice" {
		t.Errorf("contact saved under a LID named %q", got)
	}
	if got := name(tOwn, own, own); got != "Me" {
		t.Errorf("own chat named %q", got)
	}
}

func TestRepairChatNames(t *testing.T) {
	ms := realStore(t)
	client, contacts := lidTestClient()
	other := types.NewJID("60100000003", types.DefaultUserServer)
	good := types.NewJID("60100000004", types.DefaultUserServer)
	group := types.NewJID("120363000000000001", types.GroupServer)
	contacts.m[tPN] = types.ContactInfo{Found: true, FullName: "Alice Tan"}
	names := map[types.JID]string{tPN: tOwn.String(), other: tOwn.User, good: "Ali", tOwn: "Me", group: "Team"}
	for jid, n := range names {
		if err := ms.StoreChat(jid.String(), n, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	repairChatNames(client, ms)
	for jid, want := range map[types.JID]string{tPN: "Alice Tan", other: other.User, good: "Ali", tOwn: "Me", group: "Team"} {
		if got, _, _, _ := chatState(t, ms, jid); got != want {
			t.Errorf("%s named %q, want %q", jid, got, want)
		}
	}
}

// Both chats are written to while they merge: the send that reveals a number
// creates the phone chat at that very moment.
func TestMergeWhileThePhoneChatIsBeingCreated(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	for round := 0; round < 25; round++ {
		if _, err := ms.db.Exec(`DELETE FROM messages`); err != nil {
			t.Fatal(err)
		}
		if _, err := ms.db.Exec(`DELETE FROM chats`); err != nil {
			t.Fatal(err)
		}
		if err := ms.StoreChat(tLID.String(), "Alice", at); err != nil {
			t.Fatal(err)
		}
		putMsg(t, ms, tLID, "IN", tLID.User, false, at)
		done := make(chan error, 1)
		go func() {
			err := ms.StoreChat(tPN.String(), tPN.User, at)
			if err == nil {
				err = ms.StoreMessage("OUT", tPN.String(), tOwn.String(), "hi", at, true, "", "", "", "", nil, nil, nil, 0, "", "", "", false)
			}
			done <- err
		}()
		mergeLIDChats(client, ms)
		if err := <-done; err != nil {
			t.Fatalf("round %d: send not stored: %v", round, err)
		}
		if _, _, _, ok := chatState(t, ms, tLID); ok {
			t.Fatalf("round %d: the @lid chat is still there", round)
		}
		if _, _, n, _ := chatState(t, ms, tPN); n != 2 {
			t.Fatalf("round %d: phone chat has %d messages, want 2", round, n)
		}
	}
}

func TestOldLIDChatIDStillFindsTheMergedChat(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	if err := ms.StoreChat(tLID.String(), "Alice", time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
	if got := ms.currentChatJID(client, tLID.String()); got != tLID.String() {
		t.Errorf("before the merge got %q, want the @lid chat that still holds the messages", got)
	}
	mergeLIDChats(client, ms)
	if got := ms.currentChatJID(client, tLID.String()); got != tPN.String() {
		t.Errorf("after the merge got %q, want the phone chat", got)
	}
	if got := ms.currentChatJID(client, "120363000000000001@g.us"); got != "120363000000000001@g.us" {
		t.Errorf("a group JID became %q", got)
	}
}

// The event that reveals a number is often a revoke or an edit of a message
// stored while it was hidden. It must reach that message, not miss it because
// the background merge has yet to run.
func TestRevokeAndEditThatRevealTheNumberReachTheMessage(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := ms.StoreChat(tLID.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	putMsg(t, ms, tLID, "GONE", tLID.User, false, at)
	putMsg(t, ms, tLID, "TYPO", tLID.User, false, at)
	_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)

	event := func(id string, pm *waE2E.ProtocolMessage) *events.Message {
		e := &events.Message{Message: &waE2E.Message{ProtocolMessage: pm}}
		e.Info.ID, e.Info.Chat, e.Info.Sender, e.Info.Timestamp = id, tLID, tLID, time.Now()
		return e
	}
	handleMessage(client, ms, event("E1", &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("GONE")},
	}), waLog.Noop)
	handleMessage(client, ms, event("E2", &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("TYPO")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("fixed")},
	}), waLog.Noop)

	if r := readRow(t, ms, "GONE", tPN.String()); !r.present || !r.deleted {
		t.Errorf("the revoke missed its message: %+v", r)
	}
	if r := readRow(t, ms, "TYPO", tPN.String()); r.content != "fixed (edited)" {
		t.Errorf("the edit missed its message: %+v", r)
	}
}

// A backfill waits under the JID it started with. A page must reach it when
// the number became known on the way, and must not reach other chats' walks.
func TestBackfillPageFollowsTheChatToItsNumber(t *testing.T) {
	client, _ := lidTestClient()
	other := "60199999999@s.whatsapp.net"
	walk, bystander := make(chan backfillPage, 1), make(chan backfillPage, 1)
	backfillWaiters.Store(tLID.String(), walk)
	backfillWaiters.Store(other, bystander)
	t.Cleanup(func() { backfillWaiters.Delete(tLID.String()); backfillWaiters.Delete(other) })

	notifyBackfill(client, tPN.String(), backfillPage{stored: 1})
	if len(walk) != 0 {
		t.Fatal("matched before the number was known")
	}
	_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
	notifyBackfill(client, tPN.String(), backfillPage{stored: 2})
	if len(walk) != 1 {
		t.Error("the page did not reach the walk that started on the @lid chat")
	}
	if len(bystander) != 0 {
		t.Error("the page reached another chat's walk")
	}
}

// A scheduled message whose key came first is revealed while its own arrival
// is still being handled. With a merge waiting at that moment, holding the
// chat twice would stop both for good.
func TestRevealingAScheduledMessageDoesNotDeadlockAMerge(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	stop, merges := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(merges)
		for {
			select {
			case <-stop:
				return
			default:
				ms.mergeMu.Lock() // what a merge does first
				ms.mergeMu.Unlock()
			}
		}
	}()
	const n = 60
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < n; i++ {
			outer, key, keyID := sealedFor(t, "later")
			if err := ms.saveIncomingKey(keyID, key, time.Now().Add(-time.Minute)); err != nil {
				t.Error(err)
				return
			}
			evt := incomingEvt(fmt.Sprintf("S%d", i), false, tLID, outer)
			evt.Info.Chat = tLID
			handleMessage(client, ms, evt, waLog.Noop)
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("handleMessage and a waiting merge blocked each other")
	}
	close(stop)
	<-merges
	if _, _, got, _ := chatState(t, ms, tLID); got != n {
		t.Errorf("%d of %d scheduled messages were revealed", got, n)
	}
}

// whatsmeow saves the mapping again with every message that carries both IDs.
// Only a new or changed one may start a merge pass.
func TestKnownMappingsDoNotStartAMerge(t *testing.T) {
	client, _ := lidTestClient()
	ctx, learned := context.Background(), 0
	watchLIDMappings(client, func() { learned++ })
	many := []wastore.LIDMapping{{LID: tLID, PN: tPN}}
	other := types.NewJID("200000000000009", types.HiddenUserServer)
	for i, step := range []struct {
		put  func() error
		want int
	}{
		{func() error { return client.Store.LIDs.PutLIDMapping(ctx, tLID, tPN) }, 1},
		{func() error { return client.Store.LIDs.PutLIDMapping(ctx, tLID, tPN) }, 1},
		{func() error { return client.Store.LIDs.PutManyLIDMappings(ctx, many) }, 1},
		{func() error {
			return client.Store.LIDs.PutManyLIDMappings(ctx, append(many, wastore.LIDMapping{LID: other, PN: tOwn}))
		}, 2},
	} {
		if err := step.put(); err != nil {
			t.Fatal(err)
		}
		if learned != step.want {
			t.Errorf("step %d: %d merge requests, want %d", i, learned, step.want)
		}
	}
}

// History that lands in a chat merged on the way must judge its unread count
// against the phone chat, which can hold newer messages.
func TestHistoryDoesNotResetTheBadgeOfTheChatItMovedTo(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := ms.StoreChat(tPN.String(), "Alice", old.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	putMsg(t, ms, tPN, "NEW", tPN.User, false, old.Add(time.Hour))
	for i := 0; i < 3; i++ {
		if err := ms.IncrementUnread(tPN.String()); err != nil {
			t.Fatal(err)
		}
	}
	// The number becomes known after the chunk's chat was looked up.
	client.Store.Contacts = &contactsThatLearn{ContactStore: client.Store.Contacts, learn: func() {
		_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
	}}
	msg := &waWeb.WebMessageInfo{
		Key:              &waCommon.MessageKey{ID: proto.String("OLD"), RemoteJID: proto.String(tLID.String()), FromMe: proto.Bool(false)},
		Message:          &waE2E.Message{Conversation: proto.String("hi")},
		MessageTimestamp: proto.Uint64(uint64(old.Unix())),
	}
	handleHistorySync(client, ms, &events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(tLID.String()), UnreadCount: proto.Uint32(0),
			Messages: []*waHistorySync.HistorySyncMsg{{Message: msg}},
		}},
	}}, waLog.Noop)
	name, unread, n, _ := chatState(t, ms, tPN)
	if n != 2 || name != "Alice" || unread != 3 {
		t.Errorf("phone chat is %q with %d messages and %d unread, want Alice, 2, 3", name, n, unread)
	}
}

type contactsThatLearn struct {
	wastore.ContactStore
	learn func()
}

func (c *contactsThatLearn) GetContact(ctx context.Context, jid types.JID) (types.ContactInfo, error) {
	c.learn()
	return c.ContactStore.GetContact(ctx, jid)
}

// Messages come in under both addresses, from several goroutines, while the
// number is learned. None may be lost, counted twice or left under the @lid.
func TestNothingIsLostWhileChatsMergeUnderLoad(t *testing.T) {
	ms := realStore(t)
	client, _ := lidTestClient()
	mergeInBackground(t, client, ms)
	const workers, each = 6, 20
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			from := tLID
			if w%3 == 0 {
				from = tPN
			}
			for i := 0; i < each; i++ {
				if w == 1 && i == each/2 {
					_ = client.Store.LIDs.PutLIDMapping(context.Background(), tLID, tPN)
				}
				e := &events.Message{Message: &waE2E.Message{Conversation: proto.String("hi")}}
				e.Info.ID, e.Info.Chat, e.Info.Sender = fmt.Sprintf("W%d-%d", w, i), from, from
				e.Info.Timestamp = at.Add(time.Duration(i) * time.Second)
				handleMessage(client, ms, e, waLog.Noop)
			}
		}()
	}
	wg.Wait()
	mergeLIDChats(client, ms)
	if _, _, n, ok := chatState(t, ms, tLID); ok {
		t.Errorf("the @lid chat is still there with %d messages", n)
	}
	if _, unread, n, _ := chatState(t, ms, tPN); n != workers*each || unread != workers*each {
		t.Errorf("phone chat has %d messages and %d unread, want %d of both", n, unread, workers*each)
	}
}
