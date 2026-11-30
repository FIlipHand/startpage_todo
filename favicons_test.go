package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A site like the ones that broke: /favicon.ico is an HTML 404, the real icon is declared in <head>.
func TestFaviconFromLinkTag(t *testing.T) {
	icon := pngBytes(t)
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`<html><head>
			<link rel="icon" href="/dark.png" media="(prefers-color-scheme: dark)">
			<link rel="apple-touch-icon" href="/big.png">
			<link rel='icon' type='image/png' href='img/icon.png?v=1&amp;x=2'>
			</head></html>`))
	})
	mux.HandleFunc("/img/icon.png", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "v=1&x=2" {
			t.Errorf("entities not unescaped: %q", r.URL.RawQuery)
		}
		w.Write(icon)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte("<html>not found</html>"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newFaviconCache(t.TempDir(), srv.Client())
	ic := c.get(context.Background(), srv.URL+"/page")
	if ic == nil || ic.mime != "image/png" || !bytes.Equal(ic.data, icon) {
		t.Fatalf("got %+v", ic)
	}
	// Cached: no second page load, also not after a restart (disk cache).
	c.get(context.Background(), srv.URL+"/page")
	c2 := newFaviconCache(c.dir, srv.Client())
	if ic := c2.get(context.Background(), srv.URL+"/other"); ic == nil {
		t.Fatal("disk cache miss")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("page fetched %d times", n)
	}
}

func TestFaviconRejectsHTML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/x-icon") // lying server
		w.Write([]byte("<!doctype html><html><body>hi</body></html>"))
	}))
	defer srv.Close()
	if ic := newFaviconCache("", srv.Client()).get(context.Background(), srv.URL); ic != nil {
		t.Fatalf("HTML accepted as icon: %+v", ic)
	}
}

// Login redirects (USOS) fail without keeping cookies across the redirect chain.
func TestFaviconFollowsLoginRedirectWithCookies(t *testing.T) {
	icon := pngBytes(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "s", Value: "1", Path: "/"})
		http.Redirect(w, r, "/login", http.StatusFound)
	})
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("s"); err != nil {
			http.Error(w, "no session", 400)
			return
		}
		w.Write([]byte(`<link rel="shortcut icon" href="/res/fav.png">`))
	})
	mux.HandleFunc("/res/fav.png", func(w http.ResponseWriter, r *http.Request) { w.Write(icon) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if ic := newFaviconCache("", srv.Client()).get(context.Background(), srv.URL+"/app"); ic == nil {
		t.Fatal("no icon")
	}
}

func TestIconLinksOrder(t *testing.T) {
	page := []byte(`<base href="https://cdn.example/s/">
		<link rel="mask-icon" href="mask.svg">
		<link rel="apple-touch-icon" href="apple.png">
		<link rel="icon" href="512.png" sizes="512x512">
		<link rel="icon" href="32.png" sizes="32x32">
		<link rel="icon" href="javascript:alert(1)">
		<link rel="stylesheet" href="x.css">`)
	base, _ := url.Parse("https://example.com/a/b")
	got := strings.Join(iconLinks(page, base), " ")
	want := "https://cdn.example/s/32.png https://cdn.example/s/512.png https://cdn.example/s/apple.png"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestBookmarkFaviconRoute(t *testing.T) {
	icon := pngBytes(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/favicon.ico" {
			w.Write(icon)
			return
		}
		w.Write([]byte("<html></html>"))
	}))
	defer site.Close()

	a := newTestApp(t)
	a.favicons = newFaviconCache("", site.Client())
	post(t, a, "/bookmarks/groups", url.Values{"name": {"g"}})
	post(t, a, "/bookmarks", url.Values{"group_id": {"1"}, "url": {site.URL}})

	page := get(t, a, "/").Body.String()
	u, _ := url.Parse(site.URL)
	src := "/bookmarks/1/favicon?h=" + url.QueryEscape(u.Host)
	if !strings.Contains(page, `src="`+src+`"`) {
		t.Fatalf("img src %q not in page", src)
	}
	rec := get(t, a, src)
	if rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), icon) {
		t.Fatalf("bad icon response: %v", rec.Header())
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("missing CSP: %q", csp)
	}
}
