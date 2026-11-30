package main

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// The frame under /engine/ is a same-origin proxy of the engine's own page.
// A page written from relative links needs nothing more than that, but a
// single-page app usually is not: it loads its scripts from "/assets/…",
// calls "/api/…" at run time and sends CSP that forbids framing altogether.
// Left alone, every one of those addresses escapes the prefix and reaches
// llm-pivot's own page instead of the engine's.
//
// So the proxy rewrites what it can see - the document, its stylesheets and
// redirects - and injects a small shim that rewrites the addresses the page
// invents later. The shim is a separate script rather than inline code so
// that a strict script-src 'self' policy still allows it.
const (
	embedPrefix   = "/engine"
	embedShimPath = embedPrefix + "/__llm_pivot_frame.js"
)

// frameShimJS maps the page's root-absolute addresses back under the prefix.
// The engine's real origin, when the page names it outright, is passed in
// the script tag's query because the shim cannot know what the engine host is.
const frameShimJS = `(function () {
  var PREFIX = "/engine";
  var PREFIXED = /^\/engine(?:\/|$)/;
  var engineHost = "";
  try {
    engineHost = new URL(document.currentScript.src).searchParams.get("t") || "";
  } catch (e) {}

  function rootAbsolute(s) {
    return typeof s === "string" && s.charAt(0) === "/" && s.charAt(1) !== "/";
  }

  function underPrefix(s) {
    if (rootAbsolute(s)) return PREFIX + s;
    return s;
  }

  function fix(s) {
    if (typeof s !== "string" || s === "") return s;
    if (rootAbsolute(s)) return underPrefix(s);
    var u;
    try { u = new URL(s, document.baseURI); } catch (e) { return s; }
    if (PREFIXED.test(u.pathname)) return s;
    if (u.host !== location.host && u.host !== engineHost) return s;
    return PREFIX + u.pathname + u.search + u.hash;
  }

  if (window.fetch) {
    var fetchOrig = window.fetch;
    window.fetch = function (input, init) {
      try {
        if (typeof input === "string") {
          input = fix(input);
        } else if (input && typeof input.href === "string" && input instanceof URL) {
          var href = fix(input.href);
          if (href !== input.href) input = href;
        } else if (input && typeof input.url === "string") {
          var fixed = fix(input.url);
          if (fixed !== input.url) input = new Request(fixed, input);
        }
      } catch (e) {}
      return fetchOrig.call(this, input, init);
    };
  }

  if (window.XMLHttpRequest) {
    var xhrOpen = XMLHttpRequest.prototype.open;
    XMLHttpRequest.prototype.open = function (method, url) {
      var args = Array.prototype.slice.call(arguments);
      if (typeof args[1] === "string") args[1] = fix(args[1]);
      return xhrOpen.apply(this, args);
    };
  }

  function wrapConstructor(name) {
    var Orig = window[name];
    if (typeof Orig !== "function") return;
    var Wrapped = function (url, opts) {
      var args = arguments.length > 1 ? [fix(url), opts] : [fix(url)];
      return Reflect.construct(Orig, args);
    };
    Wrapped.prototype = Orig.prototype;
    Object.getOwnPropertyNames(Orig).forEach(function (k) {
      if (k === "prototype" || k === "length" || k === "name") return;
      try { Object.defineProperty(Wrapped, k, Object.getOwnPropertyDescriptor(Orig, k)); } catch (e) {}
    });
    window[name] = Wrapped;
  }
  wrapConstructor("WebSocket");
  wrapConstructor("EventSource");

  if (navigator.sendBeacon) {
    var beacon = navigator.sendBeacon.bind(navigator);
    navigator.sendBeacon = function (url, data) { return beacon(fix(url), data); };
  }

  if (window.Element) {
    var setAttribute = Element.prototype.setAttribute;
    Element.prototype.setAttribute = function (name, value) {
      if (typeof value === "string" && /^(src|href|action|poster|data)$/i.test(name)) value = fix(value);
      return setAttribute.call(this, name, value);
    };
  }

  function wrapURLProperty(protoName, prop) {
    var proto = window[protoName] && window[protoName].prototype;
    var desc = proto && Object.getOwnPropertyDescriptor(proto, prop);
    if (!desc || !desc.set) return;
    Object.defineProperty(proto, prop, {
      configurable: desc.configurable,
      enumerable: desc.enumerable,
      get: desc.get,
      set: function (v) { desc.set.call(this, fix(String(v))); }
    });
  }
  wrapURLProperty("HTMLImageElement", "src");
  wrapURLProperty("HTMLScriptElement", "src");
  wrapURLProperty("HTMLLinkElement", "href");
  wrapURLProperty("HTMLIFrameElement", "src");
  wrapURLProperty("HTMLSourceElement", "src");

  ["pushState", "replaceState"].forEach(function (name) {
    var orig = history[name];
    if (typeof orig !== "function") return;
    history[name] = function (state, title, url) {
      var args = Array.prototype.slice.call(arguments);
      if (typeof args[2] === "string") args[2] = fix(args[2]);
      return orig.apply(this, args);
    };
  });
})();`

// serveFrameShim hands the injected script to the frame. It lives under the
// proxy prefix but never reaches the engine: the mux's more specific pattern
// wins over the catch-all "/engine/" that forwards.
func serveFrameShim(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, frameShimJS)
}

// NewEmbedProxy serves the running embed engine at its own origin, which is
// what embed_port opens.
//
// The /engine/ prefix works for pages built from relative links, but it
// cannot hold a single-page app: the router reads the address bar, and a
// full navigation - window.location.href, whose setter no script can wrap -
// leaves the prefix entirely. On its own origin the page needs no rewriting
// at all; the only thing that must change is the pair of headers that forbid
// framing it.
func NewEmbedProxy(mgr *Manager) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := mgr.EmbedTarget()
		if target == nil {
			st := mgr.Status()
			switch {
			case st.State == StateStarting:
				writeFrameError(w, http.StatusServiceUnavailable, "The engine is still starting.",
					"Its page will appear here as soon as it answers.")
			case st.State == StateFailed:
				writeFrameError(w, http.StatusServiceUnavailable, "The engine failed.",
					st.LastError)
			default:
				writeFrameError(w, http.StatusServiceUnavailable,
					"No engine with a framed monitoring page is running.",
					"Start one from the monitor page.")
			}
			return
		}
		engine, _, _, _ := mgr.RunningTarget()
		key := mgr.engineKey(engine)
		proxy := &httputil.ReverseProxy{
			// The path is the engine's own: only the origin is replaced.
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				if key != "" {
					pr.Out.Header.Set("Authorization", "Bearer "+key)
				}
			},
			ModifyResponse: func(resp *http.Response) error {
				stripFrameBlockingHeaders(resp.Header)
				return nil
			},
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				if r.Context().Err() != nil {
					return // the browser went away
				}
				writeFrameError(w, http.StatusBadGateway,
					"The engine's page did not answer.",
					fmt.Sprintf("llm-pivot tried %s and got: %v", target, err))
			},
		}
		proxy.ServeHTTP(w, r)
	})
}

// rewriteFrameResponse makes a proxied engine response safe to frame and
// keeps its addresses inside the prefix. Only documents, stylesheets and
// redirects are touched; everything else is streamed as it came.
func rewriteFrameResponse(resp *http.Response, target *url.URL) error {
	stripFrameBlockingHeaders(resp.Header)
	rewriteFrameLocation(resp.Header, target)

	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	var rewrite func([]byte) []byte
	switch {
	case strings.HasPrefix(ct, "text/html"):
		rewrite = func(b []byte) []byte {
			return injectFrameShim(rewriteFrameHTML(b, target), target)
		}
	case strings.HasPrefix(ct, "text/css"):
		rewrite = func(b []byte) []byte {
			return []byte(rewriteFrameCSS(string(b), target))
		}
	default:
		return nil
	}
	// A HEAD response has no body to rewrite; its Content-Length still has to
	// describe the body a GET would get, so leave it exactly as the engine sent.
	if resp.Request != nil && resp.Request.Method == http.MethodHead || resp.Body == nil {
		return nil
	}

	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	out := rewrite(body)
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	resp.TransferEncoding = nil
	return nil
}

// stripFrameBlockingHeaders removes the two things that make a browser
// refuse to display the engine's page in llm-pivot's frame. The page is
// already same-origin with the monitor page, so this removes a protection
// that would only ever fire against the embed the user asked for.
func stripFrameBlockingHeaders(h http.Header) {
	h.Del("X-Frame-Options")
	vals := h.Values("Content-Security-Policy")
	if len(vals) == 0 {
		return
	}
	h.Del("Content-Security-Policy")
	for _, v := range vals {
		if kept := withoutFrameAncestors(v); kept != "" {
			h.Add("Content-Security-Policy", kept)
		}
	}
}

// withoutFrameAncestors drops just the frame-ancestors directive, leaving
// every other policy in force.
func withoutFrameAncestors(csp string) string {
	kept := make([]string, 0, 8)
	for _, d := range strings.Split(csp, ";") {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		name := d
		if i := strings.IndexAny(d, " \t"); i >= 0 {
			name = d[:i]
		}
		if strings.EqualFold(name, "frame-ancestors") {
			continue
		}
		kept = append(kept, d)
	}
	return strings.Join(kept, "; ")
}

// rewriteFrameLocation keeps a redirect on the engine pointing at the proxy.
// A root-absolute Location escapes the prefix like any other absolute URL;
// a Location naming the engine's own origin would send the browser to a
// loopback port it cannot reach.
func rewriteFrameLocation(h http.Header, target *url.URL) {
	loc := h.Get("Location")
	if loc == "" {
		return
	}
	u, err := url.Parse(loc)
	if err != nil {
		return
	}
	// Absolute and protocol-relative references name a host; only the
	// engine's own host is ours to rewrite.
	if u.Scheme != "" || u.Host != "" {
		if target == nil || !strings.EqualFold(u.Host, target.Host) {
			return
		}
		p := u.EscapedPath()
		if p == "" {
			p = "/"
		}
		out := embedPrefix + p
		if u.RawQuery != "" {
			out += "?" + u.RawQuery
		}
		if u.Fragment != "" {
			out += "#" + u.Fragment
		}
		h.Set("Location", out)
		return
	}
	// A relative Location already resolves under the prefix.
	if !strings.HasPrefix(u.Path, "/") {
		return
	}
	u.Path = embedPrefix + u.Path
	h.Set("Location", u.String())
}

// frameURLAttrRE finds URL-bearing attributes in HTML. Unquoted values are
// accepted because engines do emit them; the value groups are tried in the
// order double-quoted, single-quoted, bare.
var frameURLAttrRE = regexp.MustCompile(
	`(?is)(\s)(src|href|action|formaction|poster|data|srcset|imagesrcset|style|xlink:href)\s*=\s*` +
		`(?:"([^"]*)"|'([^']*)'|([^\s"'=<>\x60]+))`)

// frameCSSURLRE finds url(...) references in a stylesheet or a style
// attribute.
var frameCSSURLRE = regexp.MustCompile(`(?is)url\(\s*(?:"([^"]*)"|'([^']*)'|([^'")]*))\s*\)`)

// rewriteFrameHTML prefixes the URL of every URL-bearing attribute whose
// address is root-absolute or names the engine's own origin.
func rewriteFrameHTML(body []byte, target *url.URL) []byte {
	matches := frameURLAttrRE.FindAllSubmatchIndex(body, -1)
	if len(matches) == 0 {
		return body
	}
	var out bytes.Buffer
	out.Grow(len(body))
	last := 0
	for _, m := range matches {
		out.Write(body[last:m[0]])
		name := string(body[m[4]:m[5]])
		var val string
		var quote byte
		switch {
		case m[6] >= 0:
			val, quote = string(body[m[6]:m[7]]), '"'
		case m[8] >= 0:
			val, quote = string(body[m[8]:m[9]]), '\''
		default:
			val = string(body[m[10]:m[11]])
		}
		val = rewriteFrameAttrValue(strings.ToLower(name), val, target)

		out.Write(body[m[2]:m[3]]) // the whitespace before the attribute
		out.WriteString(name)
		out.WriteByte('=')
		if quote != 0 {
			out.WriteByte(quote)
		}
		out.WriteString(val)
		if quote != 0 {
			out.WriteByte(quote)
		}
		last = m[1]
	}
	out.Write(body[last:])
	return out.Bytes()
}

func rewriteFrameAttrValue(name, val string, target *url.URL) string {
	switch name {
	case "style":
		return rewriteFrameCSS(val, target)
	case "srcset", "imagesrcset":
		return rewriteFrameSrcset(val, target)
	}
	return frameURLValue(val, target)
}

// rewriteFrameSrcset rewrites each candidate's URL, leaving data: candidates
// and their density descriptors alone.
func rewriteFrameSrcset(v string, target *url.URL) string {
	parts := strings.Split(v, ",")
	for i, p := range parts {
		rest := strings.TrimLeft(p, " \t\r\n")
		lead := p[:len(p)-len(rest)]
		if rest == "" || strings.HasPrefix(rest, "data:") {
			continue
		}
		u, tail := rest, ""
		if k := strings.IndexAny(rest, " \t\r\n"); k >= 0 {
			u, tail = rest[:k], rest[k:]
		}
		parts[i] = lead + frameURLValue(u, target) + tail
	}
	return strings.Join(parts, ",")
}

// rewriteFrameCSS maps url(...) references the same way.
func rewriteFrameCSS(v string, target *url.URL) string {
	return frameCSSURLRE.ReplaceAllStringFunc(v, func(m string) string {
		sm := frameCSSURLRE.FindStringSubmatch(m)
		if sm == nil {
			return m
		}
		q, val := "", sm[3]
		switch {
		case sm[1] != "":
			q, val = `"`, sm[1]
		case sm[2] != "":
			q, val = "'", sm[2]
		}
		if strings.TrimSpace(val) == "" {
			return m
		}
		return "url(" + q + frameURLValue(val, target) + q + ")"
	})
}

// frameURLValue moves one URL under the proxy prefix. Only addresses that
// would otherwise leave it are touched: root-absolute paths and absolute
// URLs naming the engine's own origin. Fragments, relative paths and other
// origins are left to the browser, which resolves them correctly.
func frameURLValue(v string, target *url.URL) string {
	t := strings.TrimSpace(v)
	if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
		return v
	}
	if strings.HasPrefix(t, "/") {
		return embedPrefix + t
	}
	u, err := url.Parse(t)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return v
	}
	if target == nil || !strings.EqualFold(u.Host, target.Host) {
		return v
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	out := embedPrefix + p
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		out += "#" + u.Fragment
	}
	return out
}

// frameHeadRE and frameHTMLRE find where the shim script has to go: ahead of
// every script the page itself runs.
var (
	frameHeadRE = regexp.MustCompile(`(?is)<head(?:\s[^>]*)?>`)
	frameHTMLRE = regexp.MustCompile(`(?is)<html(?:\s[^>]*)?>`)
)

// injectFrameShim puts the shim script first inside the document's head. The
// engine's origin rides along so the shim can also rescue addresses that
// name the engine outright.
func injectFrameShim(body []byte, target *url.URL) []byte {
	src := embedShimPath
	if target != nil && target.Host != "" {
		src += "?t=" + url.QueryEscape(target.Host)
	}
	tag := []byte(`<script src="` + html.EscapeString(src) + `"></script>`)

	at := -1
	if m := frameHeadRE.FindIndex(body); m != nil {
		at = m[1]
	}
	if at < 0 {
		if m := frameHTMLRE.FindIndex(body); m != nil {
			at = m[1]
		}
	}
	if at < 0 {
		at = 0
	}
	out := make([]byte, 0, len(body)+len(tag))
	out = append(out, body[:at]...)
	out = append(out, tag...)
	out = append(out, body[at:]...)
	return out
}
