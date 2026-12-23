package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func joinRequestClient(pn, lid types.JID) *whatsmeow.Client {
	return &whatsmeow.Client{Store: &wastore.Device{LIDs: fakeLIDs{
		pnByLID: map[string]types.JID{lid.User: pn},
		lidByPN: map[string]types.JID{pn.User: lid},
	}}}
}

func TestJoinRequestJSON(t *testing.T) {
	pn := types.NewJID("60123456789", types.DefaultUserServer)
	lid := types.NewJID("111222333", types.HiddenUserServer)
	unknown := types.NewJID("999888777", types.HiddenUserServer)
	client := joinRequestClient(pn, lid)
	at := time.Date(2026, 12, 23, 15, 0, 0, 0, time.FixedZone("MYT", 8*3600))

	for _, tc := range []struct {
		name                       string
		req                        joinRequest
		jid, phone, lid, requested string
	}{
		{"named by LID", joinRequest{JID: lid, RequestedAt: at}, "111222333@lid", "60123456789", "111222333@lid", "2026-12-23T07:00:00Z"},
		{"named by phone", joinRequest{JID: pn, RequestedAt: at}, "60123456789@s.whatsapp.net", "60123456789", "111222333@lid", "2026-12-23T07:00:00Z"},
		{"number unknown, no time", joinRequest{JID: unknown}, "999888777@lid", "", "999888777@lid", ""},
	} {
		got := joinRequestJSON(client, tc.req)
		if got["jid"] != tc.jid || got["phone_number"] != tc.phone || got["lid"] != tc.lid || got["requested_at"] != tc.requested {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestParseJoinRequests(t *testing.T) {
	pn := types.NewJID("60123456789", types.DefaultUserServer)
	lid := types.NewJID("111222333", types.HiddenUserServer)
	bare := types.NewJID("999888777", types.HiddenUserServer)
	req := func(attrs waBinary.Attrs) waBinary.Node {
		return waBinary.Node{Tag: "membership_approval_request", Attrs: attrs}
	}
	resp := &waBinary.Node{Tag: "iq", Content: []waBinary.Node{{
		Tag: "membership_approval_requests",
		Content: []waBinary.Node{
			req(waBinary.Attrs{"jid": lid, "phone_number": pn, "request_time": "1798009200"}),
			req(waBinary.Attrs{"jid": pn, "lid": lid}),
			req(waBinary.Attrs{"jid": bare}),
			req(waBinary.Attrs{}), // unusable: nobody to approve
		},
	}}}
	got := parseJoinRequests(resp)
	want := []joinRequest{
		{JID: lid, PhoneNumber: pn, LID: lid, RequestedAt: time.Unix(1798009200, 0)},
		{JID: pn, PhoneNumber: pn, LID: lid},
		{JID: bare, LID: bare},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d requests, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d = %v, want %v", i, got[i], want[i])
		}
	}
	if m := joinRequestMappings(got); len(m) != 2 || m[0].LID != lid || m[0].PN != pn {
		t.Errorf("mappings = %v", m)
	}
	// The number WhatsApp sent is used even when nothing is stored.
	if j := joinRequestJSON(&whatsmeow.Client{Store: &wastore.Device{}}, got[0]); j["phone_number"] != "60123456789" {
		t.Errorf("sent number not used: %v", j)
	}
	if empty := parseJoinRequests(&waBinary.Node{Tag: "iq"}); len(empty) != 0 {
		t.Errorf("reply without a list = %v", empty)
	}
}

func TestJoinApprovalJSON(t *testing.T) {
	pn := types.NewJID("60123456789", types.DefaultUserServer)
	lid := types.NewJID("111222333", types.HiddenUserServer)
	other := types.NewJID("60198765432", types.DefaultUserServer)
	client := joinRequestClient(pn, lid)

	// Only a LID in the reply: the number comes from the stored mapping.
	got := joinApprovalJSON(client, types.GroupParticipant{JID: lid, LID: lid})
	if got["phone_number"] != "60123456789" || got["lid"] != "111222333@lid" || got["error"] != 0 {
		t.Errorf("stored mapping: got %v", got)
	}
	// A number in the reply wins, and the error code is passed through.
	got = joinApprovalJSON(client, types.GroupParticipant{JID: lid, LID: lid, PhoneNumber: other, Error: 404})
	if got["phone_number"] != "60198765432" || got["error"] != 404 {
		t.Errorf("reply address: got %v", got)
	}
}

// Bad input is refused before anything is sent to WhatsApp (the nil client
// would panic if it were used).
func TestJoinRequestHandlersRejectBadInput(t *testing.T) {
	for _, tc := range []struct {
		name, method, url, body string
		h                       http.HandlerFunc
		want                    int
	}{
		{"list: wrong method", "POST", "/?jid=1@g.us", "", handleGroupJoinRequests(nil), 405},
		{"list: no jid", "GET", "/", "", handleGroupJoinRequests(nil), 400},
		{"list: not a group", "GET", "/?jid=60123456789@s.whatsapp.net", "", handleGroupJoinRequests(nil), 400},
		{"approve: wrong method", "GET", "/", "", handleApproveGroupJoinRequests(nil), 405},
		{"approve: not a group", "POST", "/", `{"jid":"60123456789@s.whatsapp.net","participants":["1@lid"]}`, handleApproveGroupJoinRequests(nil), 400},
		{"approve: nobody", "POST", "/", `{"jid":"1@g.us","participants":[]}`, handleApproveGroupJoinRequests(nil), 400},
		{"approve: blank person", "POST", "/", `{"jid":"1@g.us","participants":[" "]}`, handleApproveGroupJoinRequests(nil), 400},
	} {
		w := httptest.NewRecorder()
		tc.h(w, httptest.NewRequest(tc.method, tc.url, strings.NewReader(tc.body)))
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d (%s)", tc.name, w.Code, tc.want, w.Body.String())
		}
	}
}
