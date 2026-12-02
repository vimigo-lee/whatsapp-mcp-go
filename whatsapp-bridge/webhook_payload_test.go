package main

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func lidImageEvent(chat types.JID) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:   chat,
				Sender: types.NewJID("60132097728", types.DefaultUserServer),
			},
			ID: "A5107371954C84E870F76619393B2ABA",
		},
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("")}},
	}
}

// A 1:1 chat WhatsApp addressed by LID is stored under the phone JID; the
// webhook must name that same chat, or a consumer's later lookup misses.
func TestWebhookPayloadUsesStoredChat(t *testing.T) {
	lid := types.NewJID("70056000123010", types.HiddenUserServer)
	stored := "601110929928@s.whatsapp.net"

	p := buildWebhookPayload(nil, lidImageEvent(lid), stored)

	if got := p["chat_jid"]; got != stored {
		t.Fatalf("chat_jid = %v, want the stored chat %s", got, stored)
	}
	if got := p["chat_lid"]; got != lid.String() {
		t.Fatalf("chat_lid = %v, want the raw LID %s", got, lid.String())
	}
	if got := p["message_type"]; got != "image" {
		t.Fatalf("message_type = %v, want image (rest of the payload unchanged)", got)
	}
}

// When the store kept the chat as WhatsApp sent it (a phone chat, a group, or a
// LID whose phone is not known yet), there is nothing to add.
func TestWebhookPayloadNoChatLidWhenUnchanged(t *testing.T) {
	for _, chat := range []types.JID{
		types.NewJID("601110929928", types.DefaultUserServer),
		types.NewJID("120363412548814507", types.GroupServer),
		types.NewJID("70056000123010", types.HiddenUserServer),
	} {
		p := buildWebhookPayload(nil, lidImageEvent(chat), chat.String())
		if got := p["chat_jid"]; got != chat.String() {
			t.Fatalf("%s: chat_jid = %v, want it unchanged", chat, got)
		}
		if _, ok := p["chat_lid"]; ok {
			t.Fatalf("%s: chat_lid set although the chat was not rewritten", chat)
		}
	}
}

// A message this client sent through the REST API or an MCP tool never comes
// back as an events.Message, so webhookSelfSend synthesizes one. Its payload
// must read as a normal outbound message: is_from_me=true, the real stanza ID,
// and the usual type/content fields, so a consumer can mark the chat answered.
func TestWebhookPayloadForSelfSend(t *testing.T) {
	chat := types.NewJID("60196680763", types.DefaultUserServer)
	evt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   types.NewJID("60123456789", types.DefaultUserServer),
				IsFromMe: true,
				IsGroup:  chat.Server == types.GroupServer,
			},
			ID: "3EB0C8D7A9F2B1E4D5C6",
		},
		Message: &waE2E.Message{Conversation: proto.String("hello from the API")},
	}

	p := buildWebhookPayload(nil, evt, chat.String())

	if got := p["is_from_me"]; got != true {
		t.Fatalf("is_from_me = %v, want true", got)
	}
	if got := p["message_id"]; got != "3EB0C8D7A9F2B1E4D5C6" {
		t.Fatalf("message_id = %v, want the send's stanza ID", got)
	}
	if got := p["message_type"]; got != "text" {
		t.Fatalf("message_type = %v, want text", got)
	}
	if got := p["content"]; got != "hello from the API" {
		t.Fatalf("content = %v, want the sent text", got)
	}
	if got := p["chat_jid"]; got != chat.String() {
		t.Fatalf("chat_jid = %v, want %s", got, chat.String())
	}
	if got := p["is_group"]; got != false {
		t.Fatalf("is_group = %v, want false", got)
	}
}
