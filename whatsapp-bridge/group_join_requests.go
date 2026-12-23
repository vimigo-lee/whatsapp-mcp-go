package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// Join requests: people waiting for an admin to let them into a group that has
// "approve new members" on. Both calls need this number to be a group admin.

// joinRequest is one pending request. PhoneNumber and LID are empty when
// WhatsApp did not send them.
type joinRequest struct {
	JID, PhoneNumber, LID types.JID
	RequestedAt           time.Time
}

// parseJoinRequests reads the reply to a membership_approval_requests query.
// whatsmeow's GetGroupRequestParticipants keeps only the jid and the time; the
// other address matters here because people who come through an invite link are
// often strangers whose number we have not stored. A reply without the list
// means nobody is waiting.
func parseJoinRequests(resp *waBinary.Node) []joinRequest {
	list, _ := resp.GetOptionalChildByTag("membership_approval_requests")
	var out []joinRequest
	for _, child := range list.GetChildrenByTag("membership_approval_request") {
		ag := child.AttrGetter()
		req := joinRequest{JID: ag.OptionalJIDOrEmpty("jid"), RequestedAt: ag.OptionalUnixTime("request_time")}
		switch req.JID.Server {
		case types.HiddenUserServer:
			req.LID = req.JID
			req.PhoneNumber = ag.OptionalJIDOrEmpty("phone_number")
		case types.DefaultUserServer:
			req.PhoneNumber = req.JID
			req.LID = ag.OptionalJIDOrEmpty("lid")
		default:
			continue
		}
		out = append(out, req)
	}
	return out
}

// joinRequestMappings are the LID-number pairs WhatsApp sent with the requests.
// Storing them lets the group_join webhook name the person by number later.
func joinRequestMappings(reqs []joinRequest) []store.LIDMapping {
	var out []store.LIDMapping
	for _, req := range reqs {
		if !req.LID.IsEmpty() && !req.PhoneNumber.IsEmpty() {
			out = append(out, store.LIDMapping{LID: req.LID, PN: req.PhoneNumber})
		}
	}
	return out
}

// memberAddresses gives a person's bare number and full @lid JID. Addresses
// WhatsApp sent win; a missing one comes from our stored mapping. The number is
// "" when it is not known, never the digits of a LID.
func memberAddresses(client *whatsmeow.Client, jid, pn, lid types.JID) (string, string) {
	addr := joinParticipants(client, []types.JID{jid})[0]
	phone, lidStr := addr["phone_number"], addr["lid"]
	if pn.User != "" {
		phone = pn.User
	}
	if !lid.IsEmpty() {
		lidStr = lid.String()
	}
	return phone, lidStr
}

func joinRequestJSON(client *whatsmeow.Client, req joinRequest) map[string]interface{} {
	phone, lid := memberAddresses(client, req.JID, req.PhoneNumber, req.LID)
	requestedAt := ""
	if !req.RequestedAt.IsZero() {
		requestedAt = req.RequestedAt.UTC().Format(time.RFC3339)
	}
	return map[string]interface{}{
		"jid":          req.JID.String(),
		"phone_number": phone,
		"lid":          lid,
		"requested_at": requestedAt,
	}
}

// joinApprovalJSON renders the outcome for one person. error 0 = approved.
func joinApprovalJSON(client *whatsmeow.Client, p types.GroupParticipant) map[string]interface{} {
	phone, lid := memberAddresses(client, p.JID, p.PhoneNumber, p.LID)
	return map[string]interface{}{
		"jid":          p.JID.String(),
		"phone_number": phone,
		"lid":          lid,
		"error":        p.Error,
	}
}

// handleGroupJoinRequests serves GET /api/group/join-requests?jid=<groupJID>.
func handleGroupJoinRequests(client *whatsmeow.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		gjid, err := types.ParseJID(r.URL.Query().Get("jid"))
		if err != nil || gjid.Server != types.GroupServer {
			respondError(w, http.StatusBadRequest, "a group jid is required (?jid=...@g.us)")
			return
		}
		resp, err := client.DangerousInternals().SendGroupIQ(r.Context(), "get", gjid, waBinary.Node{
			Tag: "membership_approval_requests",
		})
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to list join requests: %v", err))
			return
		}
		pending := parseJoinRequests(resp)
		if pairs := joinRequestMappings(pending); len(pairs) > 0 {
			if err := client.Store.LIDs.PutManyLIDMappings(r.Context(), pairs); err != nil {
				slog.Warn("could not store numbers from group join requests", "group", gjid.String(), "error", err)
			}
		}
		out := make([]map[string]interface{}, 0, len(pending))
		for _, req := range pending {
			out = append(out, joinRequestJSON(client, req))
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"requests": out})
	}
}

// handleApproveGroupJoinRequests serves POST /api/group/approve-join-requests
//
//	{ "jid": "...@g.us", "participants": ["<jid from the list>", ...] }
//
// The group_join webhook is not sent from here: WhatsApp announces the new
// member to the group, and handleGroupInfoEvent reports it like any other join.
func handleApproveGroupJoinRequests(client *whatsmeow.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		gjid, ok := decodeGroupJID(w, r)
		if !ok {
			return
		}
		if gjid.Server != types.GroupServer {
			respondError(w, http.StatusBadRequest, "jid is not a group")
			return
		}
		var req struct {
			Participants []string `json:"participants"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			respondError(w, http.StatusBadRequest, "invalid request format")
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
		// Not tied to the request: an approval must not be cut off half-way
		// because the caller hung up.
		res, err := client.UpdateGroupRequestParticipants(context.Background(), gjid, parts, whatsmeow.ParticipantChangeApprove)
		if err != nil {
			respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to approve join requests: %v", err))
			return
		}
		results := make([]map[string]interface{}, 0, len(res))
		for _, p := range res {
			results = append(results, joinApprovalJSON(client, p))
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{"results": results})
	}
}
