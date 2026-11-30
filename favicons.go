package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bookmark favicons are resolved on the server. Many sites don't serve
// /favicon.ico (they send an HTML 404, or redirect to a login page) and declare
// the icon with <link rel="icon" href="..."> instead. The browser can't follow
// that from the start page, so the server reads the bookmark's page, finds the
// icon, makes sure it really is an image, and caches it per site.

const (
	iconMaxPage  = 1 << 20   // read at most this much of a page looking for <link> tags
	iconMaxBytes = 512 << 10 // largest icon we accept
	iconMaxAge   = 30 * 24 * time.Hour
	iconRetry    = 6 * time.Hour // after a failure, don't try the site again for this long
)

type favicon struct {
	mime string
	data []byte
}

type faviconCache struct {
	client *http.Client
	dir    string // on-disk cache; "" keeps icons in memory only

	mu       sync.Mutex
	mem      map[string]*favicon  // by origin
	failed   map[string]time.Time // origin -> when the last lookup failed
	inflight map[string]*iconCall
}

type iconCall struct {
	done chan struct{}
	icon *favicon
}

func newFaviconCache(dir string, client *http.Client) *faviconCache {
	if client == nil {
		client = &http.Client{
			Timeout: 8 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				return nil
			},
		}
	}
	return &faviconCache{client: client, dir: dir,
		mem: map[string]*favicon{}, failed: map[string]time.Time{}, inflight: map[string]*iconCall{}}
}

// get returns the icon for the site of pageURL, or nil if it has none.
// Concurrent requests for the same site share one lookup.
func (c *faviconCache) get(ctx context.Context, pageURL string) *favicon {
	u, err := url.Parse(pageURL)
	if err != nil || u.Host == "" {
		return nil
	}
	origin := u.Scheme + "://" + u.Host

	c.mu.Lock()
	if ic := c.mem[origin]; ic != nil {
		c.mu.Unlock()
		return ic
	}
	if t, ok := c.failed[origin]; ok && time.Since(t) < iconRetry {
		c.mu.Unlock()
		return nil
	}
	if call := c.inflight[origin]; call != nil {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.icon
		case <-ctx.Done():
			return nil
		}
	}
	call := &iconCall{done: make(chan struct{})}
	c.inflight[origin] = call
	c.mu.Unlock()

	// Not tied to the request's context: if the browser gives up, the result is still cached.
	ic := c.loadDisk(origin)
	if ic == nil {
		if ic = c.fetch(context.Background(), pageURL, origin); ic != nil {
			c.saveDisk(origin, ic)
		}
	}

	c.mu.Lock()
	delete(c.inflight, origin)
	if ic != nil {
		c.mem[origin] = ic
		delete(c.failed, origin)
	} else {
		c.failed[origin] = time.Now()
	}
	c.mu.Unlock()
	call.icon = ic
	close(call.done)
	return ic
}

func (c *faviconCache) diskPath(origin string) string {
	sum := sha256.Sum256([]byte(origin))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:12]))
}

// On disk an icon is stored as "<mime>\n<bytes>".
func (c *faviconCache) loadDisk(origin string) *favicon {
	if c.dir == "" {
		return nil
	}
	p := c.diskPath(origin)
	if st, err := os.Stat(p); err != nil || time.Since(st.ModTime()) > iconMaxAge {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	mime, data, ok := bytes.Cut(b, []byte("\n"))
	if !ok || len(data) == 0 {
		return nil
	}
	return &favicon{mime: string(mime), data: data}
}

func (c *faviconCache) saveDisk(origin string, ic *favicon) {
	if c.dir == "" {
		return
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return
	}
	tmp := c.diskPath(origin) + ".tmp"
	if err := os.WriteFile(tmp, append([]byte(ic.mime+"\n"), ic.data...), 0o644); err == nil {
		os.Rename(tmp, c.diskPath(origin))
	}
}

// fetch tries the icons declared by the page, then /favicon.ico.
func (c *faviconCache) fetch(ctx context.Context, pageURL, origin string) *favicon {
	// A fresh cookie jar per lookup: login redirects (USOS, SSO) answer 400 without their session cookie.
	cl := *c.client
	cl.Jar, _ = cookiejar.New(nil)

	candidates := []string{}
	if body, final, err := download(ctx, &cl, pageURL, iconMaxPage); err == nil {
		candidates = iconLinks(body, final)
	}
	// After a redirect (e.g. to a login page) the icon may live on the final host;
	// the original host's /favicon.ico is tried as well.
	candidates = append(candidates, origin+"/favicon.ico")

	seen := map[string]bool{}
	for _, cand := range candidates {
		if seen[cand] {
			continue
		}
		seen[cand] = true
		if strings.HasPrefix(cand, "data:") {
			if ic := decodeDataIcon(cand); ic != nil {
				return ic
			}
			continue
		}
		body, _, err := download(ctx, &cl, cand, iconMaxBytes)
		if err != nil {
			continue
		}
		if mime := iconMime(body); mime != "" {
			return &favicon{mime: mime, data: body}
		}
	}
	return nil
}

// download GETs u and returns up to max bytes of a 200 response and the final URL.
func download(ctx context.Context, client *http.Client, u string, max int64) ([]byte, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, nil, err
	}
	// Some sites refuse clients that don't look like a browser.
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) startpage-favicon")
	req.Header.Set("Accept", "text/html,image/*;q=0.9,*/*;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, errors.New(resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(body)) > max {
		if max == iconMaxBytes {
			return nil, nil, errors.New("icon too large")
		}
		body = body[:max] // a page: the <head> is at the start anyway
	}
	return body, resp.Request.URL, nil
}

var (
	linkTagRe = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	baseTagRe = regexp.MustCompile(`(?is)<base\b[^>]*>`)
	attrRe    = regexp.MustCompile(`(?s)([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
)

func tagAttrs(tag string) map[string]string {
	attrs := map[string]string{}
	for _, m := range attrRe.FindAllStringSubmatch(tag, -1) {
		attrs[strings.ToLower(m[1])] = html.UnescapeString(m[2] + m[3] + m[4])
	}
	return attrs
}

// iconLinks returns the icon URLs a page declares, best first.
func iconLinks(page []byte, pageURL *url.URL) []string {
	base := pageURL
	if m := baseTagRe.Find(page); m != nil {
		if href := tagAttrs(string(m))["href"]; href != "" {
			if b, err := pageURL.Parse(href); err == nil {
				base = b
			}
		}
	}

	type cand struct {
		url   string
		score int
		order int
	}
	var cands []cand
	for i, tag := range linkTagRe.FindAll(page, -1) {
		a := tagAttrs(string(tag))
		rels := strings.Fields(strings.ToLower(a["rel"]))
		score, isIcon := 0, false
		for _, r := range rels {
			switch r {
			case "icon":
				isIcon = true
			case "apple-touch-icon", "apple-touch-icon-precomposed":
				isIcon, score = true, score+20 // big, but usually fine scaled down
			}
		}
		if !isIcon || a["href"] == "" {
			continue
		}
		if a["media"] != "" {
			score += 10 // e.g. a dark-mode-only variant
		}
		score += sizePenalty(a["sizes"])
		href := strings.TrimSpace(a["href"])
		if !strings.HasPrefix(href, "data:") {
			u, err := base.Parse(href)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
				continue
			}
			href = u.String()
		}
		cands = append(cands, cand{href, score, i})
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].score < cands[j].score })
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.url
	}
	return out
}

// sizePenalty prefers icons around 32px (shown at 16px, sharp on HiDPI).
func sizePenalty(sizes string) int {
	sizes = strings.ToLower(strings.TrimSpace(sizes))
	if sizes == "" || sizes == "any" {
		return 2
	}
	best := 100
	for _, s := range strings.Fields(sizes) {
		w, _, _ := strings.Cut(s, "x")
		n, err := strconv.Atoi(w)
		if err != nil {
			continue
		}
		p := 0
		switch {
		case n < 16:
			p = 8
		case n < 32:
			p = 1
		case n <= 64:
			p = 0
		case n <= 256:
			p = 3
		default:
			p = 5
		}
		best = min(best, p)
	}
	if best == 100 {
		return 2
	}
	return best
}

// iconMime says what kind of image data is, or "" if it isn't one (an HTML error page, say).
func iconMime(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	sniffed := http.DetectContentType(data)
	if strings.HasPrefix(sniffed, "image/") {
		return sniffed
	}
	head := bytes.ToLower(data[:min(len(data), 1024)])
	if bytes.Contains(head, []byte("<svg")) && !bytes.Contains(head, []byte("<html")) {
		return "image/svg+xml"
	}
	return ""
}

func decodeDataIcon(s string) *favicon {
	meta, payload, ok := strings.Cut(strings.TrimPrefix(s, "data:"), ",")
	if !ok {
		return nil
	}
	var data []byte
	if strings.HasSuffix(meta, ";base64") {
		var err error
		if data, err = base64.StdEncoding.DecodeString(payload); err != nil {
			return nil
		}
	} else {
		p, err := url.PathUnescape(payload)
		if err != nil {
			return nil
		}
		data = []byte(p)
	}
	if mime := iconMime(data); mime != "" && len(data) <= iconMaxBytes {
		return &favicon{mime: mime, data: data}
	}
	return nil
}

// faviconPath is the <img src> for a bookmark's icon. The host is part of the
// URL so the browser's cache never shows another site's icon (SQLite can reuse
// the id of a deleted bookmark).
func faviconPath(id int64, raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return "/bookmarks/" + strconv.FormatInt(id, 10) + "/favicon?h=" + url.QueryEscape(u.Host)
}

func (a *App) bookmarkFavicon(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var raw string
	if err := a.db.QueryRow(`SELECT url FROM bookmarks WHERE id = ?`, id).Scan(&raw); err != nil {
		http.NotFound(w, r)
		return
	}
	var ic *favicon
	if a.favicons != nil {
		ic = a.favicons.get(r.Context(), raw)
	}
	if ic == nil {
		w.Header().Set("Cache-Control", "max-age=3600")
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ic.mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// An SVG opened directly must not run scripts on the start page's origin.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Cache-Control", "max-age=86400")
	w.Write(ic.data)
}
