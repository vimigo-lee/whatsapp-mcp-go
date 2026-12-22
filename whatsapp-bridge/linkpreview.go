package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// WhatsApp link previews are built by the SENDER: the recipient's phone never
// fetches the URL itself. A plain Conversation with a link therefore arrives
// as bare blue text — every API send looked like that, YouTube Shorts
// included. attachLinkPreview fetches the first link's title and thumbnail and
// sends the text as an ExtendedTextMessage carrying them, the way the phone
// app does. Any failure leaves the message as plain text; a preview is never
// worth failing or delaying a send for long.

const (
	linkPreviewTimeout   = 6 * time.Second
	linkPreviewPageBytes = 512 << 10
	linkPreviewImageMax  = 4 << 20
	linkPreviewThumbEdge = 400
	// The byte cap alone does not bound decoding: a 48 KB PNG can declare
	// 20000x20000 and make image.Decode allocate ~400 MB. 4096 per side and
	// 4 MP is ample for a 400 px thumbnail and stays under ~32 MB decoded.
	linkPreviewImageMaxSide   = 4096
	linkPreviewImageMaxPixels = 4_000_000
)

var (
	firstLinkRe = regexp.MustCompile(`https?://[^\s<>"']+`)
	youTubeIDRe = regexp.MustCompile(`(?:youtu\.be/|[?&]v=|/shorts/|/embed/|/live/)([A-Za-z0-9_-]{11})`)
	metaTagRe   = regexp.MustCompile(`(?is)<meta\s[^>]*>`)
	metaAttrRe  = regexp.MustCompile(`(?is)(property|name|content)\s*=\s*("([^"]*)"|'([^']*)')`)
	titleTagRe  = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

type linkPreview struct {
	matched     string
	title       string
	description string
	imageURL    string
	video       bool
}

// firstLink is the first http(s) URL in the text, without the sentence
// punctuation that usually follows it ("watch this: https://…/abc).").
func firstLink(text string) string {
	link := firstLinkRe.FindString(text)
	return strings.TrimRight(link, ".,;:!?)]}*_~")
}

func isYouTubeHost(host string) bool {
	host = strings.TrimPrefix(strings.ToLower(host), "www.")
	host = strings.TrimPrefix(host, "m.")
	return host == "youtube.com" || host == "youtu.be" || host == "music.youtube.com" || host == "youtube-nocookie.com"
}

// The link and the og:image it names come from whoever wrote the message, so
// a preview must not become a way to read the bridge's own network (cloud
// metadata, the database, other containers). The check runs on the address
// actually dialed, after DNS and on every redirect, so a name that resolves to
// a private address, or re-resolves to one, is refused too. No proxy: a proxy
// would make the dialed address the proxy's.
var previewClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: linkPreviewTimeout,
			Control: publicAddressOnly,
		}).DialContext,
		TLSHandshakeTimeout:   linkPreviewTimeout,
		ResponseHeaderTimeout: linkPreviewTimeout,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// sharedAddressSpace is 100.64.0.0/10 (carrier-grade NAT, Tailscale), which
// IsPrivate does not cover.
var sharedAddressSpace = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func publicAddressOnly(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !isPublicIP(ip) {
		return fmt.Errorf("refusing to fetch a preview from non-public address %s", host)
	}
	return nil
}

// IPv6 forms that carry an IPv4 address inside. NAT64 (64:ff9b::/96) is
// judged by the address it wraps; the others (local NAT64, 6to4, Teredo,
// IPv4-compatible) have no business in a link preview and are refused.
var (
	nat64Prefix     = netip.MustParsePrefix("64:ff9b::/96")
	wrappedV4Ranges = []netip.Prefix{
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("2001::/32"),
		netip.MustParsePrefix("::/96"),
	}
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	// Special-purpose ranges IsGlobalUnicast lets through: IETF protocol
	// assignments (incl. a cloud metadata address), benchmarking (fake-IP TUN
	// proxies), documentation, reserved, deprecated site-local and discard.
	nonPublicRanges = []netip.Prefix{
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("fec0::/10"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
)

func isPublicIP(raw net.IP) bool {
	ip, ok := netip.AddrFromSlice(raw)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	if nat64Prefix.Contains(ip) {
		b := ip.As16()
		return isPublicIP(net.IP(b[12:]))
	}
	for _, ranges := range [][]netip.Prefix{wrappedV4Ranges, nonPublicRanges} {
		for _, p := range ranges {
			if p.Contains(ip) {
				return false
			}
		}
	}
	std := net.IP(ip.AsSlice())
	return std.IsGlobalUnicast() && !std.IsPrivate() && !sharedAddressSpace.Contains(std) && !thisNetwork.Contains(ip)
}

func previewHTTPGet(ctx context.Context, rawURL string, limit int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	// The crawler UA most sites already answer with Open Graph tags.
	req.Header.Set("User-Agent", "facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)")
	req.Header.Set("Accept-Language", "en")
	resp, err := previewClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return body, resp.Header.Get("Content-Type"), err
}

// youTubePreview uses oEmbed and the static thumbnail rather than the page:
// youtube.com HTML is megabytes of script and often a consent wall from a
// server IP, and /shorts/ pages carry no usable og: tags at all.
func youTubePreview(ctx context.Context, link, videoID string) (*linkPreview, error) {
	watch := "https://www.youtube.com/watch?v=" + videoID
	body, _, err := previewHTTPGet(ctx, "https://www.youtube.com/oembed?format=json&url="+url.QueryEscape(watch), 64<<10)
	if err != nil {
		return nil, err
	}
	var oembed struct {
		Title      string `json:"title"`
		AuthorName string `json:"author_name"`
	}
	if err := json.Unmarshal(body, &oembed); err != nil || oembed.Title == "" {
		return nil, fmt.Errorf("oembed: no title")
	}
	return &linkPreview{
		matched:     link,
		title:       oembed.Title,
		description: oembed.AuthorName,
		imageURL:    "https://i.ytimg.com/vi/" + videoID + "/hqdefault.jpg",
		video:       true,
	}, nil
}

func pagePreview(ctx context.Context, link string) (*linkPreview, error) {
	body, contentType, err := previewHTTPGet(ctx, link, linkPreviewPageBytes)
	if err != nil {
		return nil, err
	}
	if contentType != "" && !strings.Contains(contentType, "html") {
		return nil, fmt.Errorf("not html: %s", contentType)
	}
	meta := map[string]string{}
	for _, tag := range metaTagRe.FindAllString(string(body), -1) {
		var key, content string
		for _, attr := range metaAttrRe.FindAllStringSubmatch(tag, -1) {
			value := attr[3] + attr[4]
			if strings.EqualFold(attr[1], "content") {
				content = value
			} else {
				key = strings.ToLower(value)
			}
		}
		if key != "" && content != "" {
			if _, seen := meta[key]; !seen {
				meta[key] = html.UnescapeString(strings.TrimSpace(content))
			}
		}
	}
	p := &linkPreview{matched: link}
	p.title = firstNonEmpty(meta["og:title"], meta["twitter:title"])
	if p.title == "" {
		if m := titleTagRe.FindSubmatch(body); m != nil {
			p.title = html.UnescapeString(strings.TrimSpace(string(m[1])))
		}
	}
	if p.title == "" {
		return nil, fmt.Errorf("no title")
	}
	p.description = firstNonEmpty(meta["og:description"], meta["twitter:description"], meta["description"])
	if img := firstNonEmpty(meta["og:image"], meta["og:image:url"], meta["twitter:image"]); img != "" {
		if base, err := url.Parse(link); err == nil {
			if ref, err := url.Parse(img); err == nil {
				p.imageURL = base.ResolveReference(ref).String()
			}
		}
	}
	p.video = strings.HasPrefix(meta["og:type"], "video")
	return p, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// previewThumbnail downloads the preview image and re-encodes it as a JPEG no
// larger than linkPreviewThumbEdge on its long side.
func previewThumbnail(ctx context.Context, imageURL string) ([]byte, int, int, error) {
	data, _, err := previewHTTPGet(ctx, imageURL, linkPreviewImageMax)
	if err != nil {
		return nil, 0, 0, err
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > linkPreviewImageMaxSide || cfg.Height > linkPreviewImageMaxSide ||
		int64(cfg.Width)*int64(cfg.Height) > linkPreviewImageMaxPixels {
		return nil, 0, 0, fmt.Errorf("preview image too large: %dx%d", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return nil, 0, 0, fmt.Errorf("empty image")
	}
	if long := max(w, h); long > linkPreviewThumbEdge {
		w, h = w*linkPreviewThumbEdge/long, h*linkPreviewThumbEdge/long
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dst.Set(x, y, src.At(b.Min.X+x*b.Dx()/w, b.Min.Y+y*b.Dy()/h))
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 80}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), w, h, nil
}

// wantsLargeCard reports whether a preview gets the full-width card. The card
// is as tall as its image, so a square logo or a portrait picture would fill
// the whole bubble; those get the compact row with a small thumbnail instead.
func wantsLargeCard(video bool, w, h int) bool {
	return video || w*4 >= h*5
}

// attachLinkPreview turns a text-only message that contains a link into an
// ExtendedTextMessage with a title, description and thumbnail. It keeps any
// ContextInfo (mentions, reply) already built. Best effort: on any error the
// message is left exactly as it was.
func attachLinkPreview(client *whatsmeow.Client, msg *waE2E.Message, text string) {
	if msg.ImageMessage != nil || msg.VideoMessage != nil || msg.DocumentMessage != nil || msg.AudioMessage != nil {
		return
	}
	link := firstLink(text)
	if link == "" {
		return
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Host == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), linkPreviewTimeout)
	defer cancel()

	var p *linkPreview
	if m := youTubeIDRe.FindStringSubmatch(link); m != nil && isYouTubeHost(parsed.Host) {
		p, err = youTubePreview(ctx, link, m[1])
	} else {
		p, err = pagePreview(ctx, link)
	}
	if err != nil || p == nil {
		fmt.Printf("Link preview skipped for %s: %v\n", link, err)
		return
	}

	ext := msg.ExtendedTextMessage
	if ext == nil {
		ext = &waE2E.ExtendedTextMessage{Text: proto.String(text)}
	}
	ext.MatchedText = proto.String(p.matched)
	ext.Title = proto.String(p.title)
	if p.description != "" {
		ext.Description = proto.String(p.description)
	}
	if p.video {
		ext.PreviewType = waE2E.ExtendedTextMessage_VIDEO.Enum()
	} else {
		ext.PreviewType = waE2E.ExtendedTextMessage_NONE.Enum()
	}

	if p.imageURL != "" {
		if thumb, w, h, err := previewThumbnail(ctx, p.imageURL); err == nil {
			ext.JPEGThumbnail = thumb
			// Clients render the large card only from an uploaded thumbnail;
			// with the inline JPEG alone they show the compact row.
			if wantsLargeCard(p.video, w, h) {
				if up, err := client.Upload(ctx, thumb, whatsmeow.MediaLinkThumbnail); err == nil {
					ext.ThumbnailWidth = proto.Uint32(uint32(w))
					ext.ThumbnailHeight = proto.Uint32(uint32(h))
					ext.ThumbnailDirectPath = proto.String(up.DirectPath)
					ext.ThumbnailSHA256 = up.FileSHA256
					ext.ThumbnailEncSHA256 = up.FileEncSHA256
					ext.MediaKey = up.MediaKey
					ext.MediaKeyTimestamp = proto.Int64(time.Now().Unix())
				} else {
					fmt.Printf("Link preview thumbnail upload failed for %s: %v\n", link, err)
				}
			}
		} else {
			fmt.Printf("Link preview thumbnail skipped for %s: %v\n", link, err)
		}
	}

	msg.Conversation = nil
	msg.ExtendedTextMessage = ext
}
