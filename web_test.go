package main

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedWebUI(t *testing.T) {
	a := newAPIEnv(t, false)

	// Root serves embedded React HTML with security headers.
	resp, err := http.Get(a.ts.URL + "/")
	a.must(err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	a.must(err)
	html := string(body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(html, "<title>NZBduck") || !strings.Contains(html, `id="root"`) {
		t.Fatalf("unexpected index response (%d): %s", resp.StatusCode, html)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: %+v", resp.Header)
	}
	if !strings.Contains(html, `href="/favicon.svg"`) {
		t.Fatalf("expected /favicon.svg link in index.html: %s", html)
	}

	// Verify brand SVG favicon resolves cleanly from embedded dist.
	fav, err := http.Get(a.ts.URL + "/favicon.svg")
	a.must(err)
	favBody, err := io.ReadAll(fav.Body)
	fav.Body.Close()
	a.must(err)
	if fav.StatusCode != http.StatusOK || !strings.Contains(fav.Header.Get("Content-Type"), "svg") || !strings.Contains(string(favBody), "#FFD21F") {
		t.Fatalf("unexpected /favicon.svg response: status=%d ct=%q len=%d", fav.StatusCode, fav.Header.Get("Content-Type"), len(favBody))
	}

	// Verify embedded JS & CSS assets resolve with immutable cache headers.
	assetRe := regexp.MustCompile(`(?:src|href)="(/assets/[^"]+)"`)
	matches := assetRe.FindAllStringSubmatch(html, -1)
	if len(matches) < 2 {
		t.Fatalf("expected embedded JS and CSS assets in index.html: %s", html)
	}
	for _, m := range matches {
		ar, err := http.Get(a.ts.URL + m[1])
		a.must(err)
		ab, err := io.ReadAll(ar.Body)
		ar.Body.Close()
		a.must(err)
		if ar.StatusCode != http.StatusOK || len(ab) == 0 || !strings.Contains(ar.Header.Get("Cache-Control"), "immutable") {
			t.Fatalf("asset %s failed: status=%d len=%d cc=%q", m[1], ar.StatusCode, len(ab), ar.Header.Get("Cache-Control"))
		}
	}

	// Unknown /api/v1/... returns 404 JSON rather than index.html.
	notFound, err := http.Get(a.ts.URL + "/api/v1/does-not-exist")
	a.must(err)
	notFound.Body.Close()
	if notFound.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown API route returned %d, want 404", notFound.StatusCode)
	}
}
