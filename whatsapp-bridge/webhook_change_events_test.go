package main

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func changeEvent(m *waE2E.Message) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:   types.NewJID("601110929928", types.DefaultUserServer),
				Sender: types.NewJID("601110929928", types.DefaultUserServer),
			},
			ID: "CHANGE1",
		},
		Message: m,
	}
}

var targetKey = &waCommon.MessageKey{ID: proto.String("TARGET1")}

// Reactions, revokes and edits are forwarded to the webhook as changes to an
// earlier message: labelled by message_type and pointing at it.
func TestWebhookPayloadForChangeEvents(t *testing.T) {
	chat := "601110929928@s.whatsapp.net"
	cases := []struct {
		name    string
		msg     *waE2E.Message
		typ     string
		content string
	}{
		{"reaction", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: targetKey, Text: proto.String("👍")}}, "reaction", "👍"},
		{"reaction removed", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: targetKey, Text: proto.String("")}}, "reaction", ""},
		{"revoke", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Key: targetKey, Type: waE2E.ProtocolMessage_REVOKE.Enum()}}, "revoked", ""},
		{"text edit", &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Key: targetKey, Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
			EditedMessage: &waE2E.Message{Conversation: proto.String("new text")},
		}}}}, "edited", "new text"},
		{"caption edit", &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Key: targetKey, Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
			EditedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("new caption")}},
		}}}}, "edited", "new caption"},
	}
	for _, c := range cases {
		p := buildWebhookPayload(nil, changeEvent(c.msg), chat)
		if got := p["message_type"]; got != c.typ {
			t.Errorf("%s: message_type = %v, want %s", c.name, got, c.typ)
		}
		if got := p["target_message_id"]; got != "TARGET1" {
			t.Errorf("%s: target_message_id = %v, want TARGET1", c.name, got)
		}
		if got := p["content"]; got != c.content {
			t.Errorf("%s: content = %q, want %q", c.name, got, c.content)
		}
		if _, ok := p["raw"]; !ok {
			t.Errorf("%s: raw missing", c.name)
		}
	}
}
