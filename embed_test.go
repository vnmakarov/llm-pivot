package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

var testFrameTarget = &url.URL{Scheme: "http", Host: "127.0.0.1:8888"}

func TestFrameURLValue(t *testing.T) {
	cases := []struct{ in, want string }{
		// Root-absolute paths belong under the prefix.
		{"/assets/app.js", embedPrefix + "/assets/app.js"},
		{"/", embedPrefix + "/"},
		{"/api/chat?x=1#top", embedPrefix + "/api/chat?x=1#top"},
		// The engine's own origin becomes a path under the proxy.
		{"http://127.0.0.1:8888/api/x?a=1#f", embedPrefix + "/api/x?a=1#f"},
		{"HTTP://127.0.0.1:8888/x", embedPrefix + "/x"},
		// Everything that already resolves correctly is left alone.
		{"assets/app.js", "assets/app.js"},
		{"#top", "#top"},
		{"", ""},
		{"//cdn.example/x.js", "//cdn.example/x.js"},
		{"https://cdn.example/x.js", "https://cdn.example/x.js"},
		{"http://127.0.0.1:9999/x", "http://127.0.0.1:9999/x"},
		{"data:image/png;base64,AAA", "data:image/png;base64,AAA"},
		{"mailto:someone@example.com", "mailto:someone@example.com"},
	}
	for _, c := range cases {
		if got := frameURLValue(c.in, testFrameTarget); got != c.want {
			t.Errorf("frameURLValue(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestRewriteFrameHTML(t *testing.T) {
	in := `<html><head><script src="/assets/app.js"></script>` +
		`<link rel="stylesheet" href='/s.css'></head>` +
		`<body><img src=/i.png>` +
		`<a href="https://cdn.example/x">c</a>` +
		`<img srcset="/a.png 1x, /b.png 2x">` +
		`<div style="background:url(/bg.png)"></div>` +
		`<a href="#top">t</a></body></html>`
	out := string(rewriteFrameHTML([]byte(in), testFrameTarget))

	for _, want := range []string{
		`<script src="/engine/assets/app.js">`,
		`href='/engine/s.css'`,
		`src=/engine/i.png`, // unquoted values keep their form
		`href="https://cdn.example/x"`,
		`srcset="/engine/a.png 1x, /engine/b.png 2x"`,
		`background:url(/engine/bg.png)`,
		`href="#top"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rewritten page is missing %q:\n%s", want, out)
		}
	}
}

func TestRewriteFrameHTMLTouchesNoRelativeLinks(t *testing.T) {
	// The page the existing embed test uses is written from relative links
	// and must pass through byte for byte.
	in := `<html><script src="assets/app.js"></script>alpha</html>`
	if out := string(rewriteFrameHTML([]byte(in), testFrameTarget)); out != in {
		t.Errorf("relative page was rewritten:\n got %q\nwant %q", out, in)
	}
}

func TestInjectFrameShim(t *testing.T) {
	target := testFrameTarget
	shim := `<script src="/engine/__llm_pivot_frame.js?t=127.0.0.1%3A8888"></script>`

	// Inside the head, ahead of every script the page runs itself.
	out := string(injectFrameShim([]byte(`<html><head><script src="/x.js"></script></head></html>`), target))
	if want := `<head>` + shim + `<script`; !strings.Contains(out, want) {
		t.Errorf("shim was not placed first in the head:\n%s", out)
	}

	// A page without a head still gets the shim before its scripts.
	out = string(injectFrameShim([]byte(`<html><script src="/x.js"></script></html>`), target))
	if want := `<html>` + shim + `<script`; !strings.Contains(out, want) {
		t.Errorf("shim was not placed first in the document:\n%s", out)
	}

	// And one without any structure gets it at the very start.
	out = string(injectFrameShim([]byte(`plain`), target))
	if !strings.HasPrefix(out, shim+"plain") {
		t.Errorf("shim was not prepended:\n%s", out)
	}
}

func TestStripFrameBlockingHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy",
		"default-src 'self'; frame-ancestors 'none'; img-src 'self' data:")
	stripFrameBlockingHeaders(h)

	if got := h.Get("X-Frame-Options"); got != "" {
		t.Errorf("X-Frame-Options survived: %q", got)
	}
	if got, want := h.Get("Content-Security-Policy"), "default-src 'self'; img-src 'self' data:"; got != want {
		t.Errorf("CSP = %q, want %q (only frame-ancestors may go)", got, want)
	}

	// A policy that was nothing but frame-ancestors leaves no header behind.
	h = http.Header{}
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	stripFrameBlockingHeaders(h)
	if got := h.Values("Content-Security-Policy"); len(got) != 0 {
		t.Errorf("an emptied CSP was left as %q", got)
	}
}

func TestRewriteFrameLocation(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/login", embedPrefix + "/login"},
		{"/login?next=%2Fa", embedPrefix + "/login?next=%2Fa"},
		{"//elsewhere.example/x", "//elsewhere.example/x"},
		{"//127.0.0.1:8888/x", embedPrefix + "/x"},
		{"http://127.0.0.1:8888/login?x=1", embedPrefix + "/login?x=1"},
		{"http://elsewhere.example/x", "http://elsewhere.example/x"},
		{"next", "next"}, // relative: resolves under the prefix already
	}
	for _, c := range cases {
		h := http.Header{}
		h.Set("Location", c.in)
		rewriteFrameLocation(h, testFrameTarget)
		if got := h.Get("Location"); got != c.want {
			t.Errorf("Location %q -> %q, want %q", c.in, got, c.want)
		}
	}
}
