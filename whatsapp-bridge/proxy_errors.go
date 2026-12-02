package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"go.mau.fi/whatsmeow"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// proxyErrorHeaders are the response headers a proxy uses to say why it
// refused a CONNECT. Bright Data sends the x-brd-* set and an RFC 9209
// Proxy-Status; x-luminati-error is its pre-May-2026 name, kept so an older
// super proxy still reports something.
var proxyErrorHeaders = []string{
	"X-Brd-Err-Code",
	"X-Brd-Error",
	"X-Brd-Err-Msg",
	"Proxy-Status",
	"X-Luminati-Error",
}

// configureProxy points the client's WhatsApp traffic at addr.
//
// For http(s) proxies it builds the same transport whatsmeow's SetProxyAddress
// would (DefaultTransport clone, one transport shared by the pre-login,
// websocket and media clients), plus an OnProxyConnectResponse hook. Go's
// transport turns a refused CONNECT into an error built from the status line
// only ("Proxy Error: server_error Error creating ext request: timeout") and
// drops the headers; the hook logs them first, so a failed reconnect names the
// failing hop (peer_* = our IP, target_* = WhatsApp, client_* = the request).
// SOCKS proxies have no such headers and keep whatsmeow's own path.
func configureProxy(client *whatsmeow.Client, addr string, logger waLog.Logger) error {
	parsed, err := url.Parse(addr)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return client.SetProxyAddress(addr)
	}
	transport := proxyTransport(parsed, logger)
	client.SetPreLoginHTTPClient(&http.Client{Transport: transport})
	client.SetWebsocketHTTPClient(&http.Client{Transport: transport})
	client.SetMediaHTTPClient(&http.Client{Transport: transport})
	return nil
}

func proxyTransport(proxyURL *url.URL, logger waLog.Logger) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	transport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, req *http.Request, res *http.Response) error {
		if res.StatusCode != http.StatusOK {
			logger.Warnf("Proxy refused CONNECT to %s: %s", req.Host, describeProxyRefusal(res))
		}
		// nil: the transport still fails the dial with its usual error, so
		// callers and existing log parsing see exactly what they saw before.
		return nil
	}
	return transport
}

// describeProxyRefusal renders the status and every error header present as
// one log-safe line. Header values come from the proxy, so newlines are
// flattened and each value is capped; nothing from the request (and so no
// proxy credentials) is included.
func describeProxyRefusal(res *http.Response) string {
	parts := []string{fmt.Sprintf("status=%d", res.StatusCode)}
	for _, h := range proxyErrorHeaders {
		v := res.Header.Get(h)
		if v == "" {
			continue
		}
		v = strings.Join(strings.Fields(v), " ")
		if len(v) > 300 {
			v = v[:300] + "…"
		}
		parts = append(parts, fmt.Sprintf("%s=%q", strings.ToLower(h), v))
	}
	return strings.Join(parts, " ")
}
