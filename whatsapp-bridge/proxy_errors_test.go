package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	waLog "go.mau.fi/whatsmeow/util/log"
)

type captureLogger struct {
	mu    sync.Mutex
	warns []string
}

func (l *captureLogger) Warnf(msg string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, fmt.Sprintf(msg, args...))
}
func (l *captureLogger) Errorf(string, ...interface{}) {}
func (l *captureLogger) Infof(string, ...interface{})  {}
func (l *captureLogger) Debugf(string, ...interface{}) {}
func (l *captureLogger) Sub(string) waLog.Logger       { return l }

func TestProxyTransportLogsRefusalHeaders(t *testing.T) {
	// A proxy that refuses every CONNECT the way Bright Data does.
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("want CONNECT, got %s", r.Method)
		}
		w.Header().Set("X-Brd-Err-Code", "peer_30040")
		w.Header().Set("X-Brd-Error", "Peer did not connect to destination due timeout")
		w.Header().Set("Proxy-Status", "brd.superproxy.io; error=connection_timeout;\r\n details=\"x\"")
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer px.Close()

	pu, _ := url.Parse(px.URL)
	pu.User = url.UserPassword("brd-customer-x-zone-y", "secret-pw")
	log := &captureLogger{}
	c := &http.Client{Transport: proxyTransport(pu, log)}

	_, err := c.Get("https://web.whatsapp.com/ws/chat")
	if err == nil {
		t.Fatal("want the dial to fail through a refusing proxy")
	}
	if len(log.warns) != 1 {
		t.Fatalf("want 1 warning, got %d: %v", len(log.warns), log.warns)
	}
	w := log.warns[0]
	for _, want := range []string{
		"web.whatsapp.com:443",
		"status=502",
		`x-brd-err-code="peer_30040"`,
		`x-brd-error="Peer did not connect to destination due timeout"`,
		"proxy-status=",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("warning %q lacks %q", w, want)
		}
	}
	if strings.Contains(w, "secret-pw") || strings.Contains(w, "brd-customer") {
		t.Errorf("warning leaks proxy credentials: %q", w)
	}
	if strings.ContainsAny(w, "\r\n") {
		t.Errorf("warning is not one line: %q", w)
	}
}

func TestDescribeProxyRefusalNoHeaders(t *testing.T) {
	got := describeProxyRefusal(&http.Response{StatusCode: 407, Header: http.Header{}})
	if got != "status=407" {
		t.Errorf("got %q", got)
	}
}
