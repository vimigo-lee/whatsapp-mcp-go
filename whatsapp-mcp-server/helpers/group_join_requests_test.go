package helpers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestGroupJoinRequestTools(t *testing.T) {
	var got []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		w.WriteHeader(status)
		w.Write([]byte(`{"requests":[{"jid":"1@lid"}],"results":[{"jid":"1@lid","error":0}]}`))
	}))
	defer srv.Close()

	prevBase := apiBaseURL
	apiBaseURL = srv.URL + "/api"
	tokenMutex.Lock()
	prevTok, prevExp := jwtToken, tokenExpiresAt
	jwtToken, tokenExpiresAt = "test", time.Now().Add(time.Hour)
	tokenMutex.Unlock()
	defer func() {
		apiBaseURL = prevBase
		tokenMutex.Lock()
		jwtToken, tokenExpiresAt = prevTok, prevExp
		tokenMutex.Unlock()
	}()

	ctx := context.Background()
	list := func(jid string) *mcp.CallToolResult {
		r, _, _ := listGroupJoinRequestsHandler(ctx, nil, listGroupJoinRequestsInput{Jid: jid})
		return r
	}
	approve := func(jid string, who ...string) *mcp.CallToolResult {
		r, _, _ := approveGroupJoinRequestsHandler(ctx, nil, approveGroupJoinRequestsInput{Jid: jid, Participants: who})
		return r
	}

	if r := list("9@g.us"); r.IsError || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, "1@lid") {
		t.Errorf("list result = %+v", r)
	}
	list("9@g.us&reset=true") // stays one query value
	if approve("9@g.us", "1@lid").IsError {
		t.Error("approve failed")
	}
	want := []string{
		"GET /api/group/join-requests?jid=9%40g.us ",
		"GET /api/group/join-requests?jid=9%40g.us%26reset%3Dtrue ",
		`POST /api/group/approve-join-requests {"jid":"9@g.us","participants":["1@lid"]}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("bridge calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Missing input never reaches the bridge; a refusal comes back as an error.
	if !list("").IsError || !approve("", "1@lid").IsError || !approve("9@g.us").IsError || len(got) != len(want) {
		t.Error("missing input was not refused")
	}
	status = http.StatusInternalServerError
	if !list("9@g.us").IsError || !approve("9@g.us", "1@lid").IsError {
		t.Error("bridge refusal not reported")
	}
}
