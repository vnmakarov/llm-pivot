package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxInspectBody caps how much of a request body is buffered in order to find
// the "model" field. Larger bodies are forwarded whole but without inspection,
// so they go to the engine already running rather than switching models.
const maxInspectBody = 64 << 20

// Response headers that say who actually answered a request.
//
//	X-Llm-Pivot           always set; you are talking to llm-pivot
//	X-Llm-Pivot-Upstream  only on proxied replies: "<engine>/<model>:<port>"
//
// So a response carrying the Upstream header came from the engine, and one
// without it was produced by llm-pivot itself. That distinction is the
// difference between "my client asked for a path this engine does not serve"
// and "llm-pivot could not route this".
const (
	HeaderRouter   = "X-Llm-Pivot"
	HeaderUpstream = "X-Llm-Pivot-Upstream"
)

type targetCtxKey struct{}

// routeTarget is the engine a single request was aimed at.
type routeTarget struct {
	engine  string
	model   string
	port    int
	started time.Time // when this request first left for the engine
}

func (t routeTarget) String() string {
	return fmt.Sprintf("%s/%s:%d", t.engine, t.model, t.port)
}

// Router detects OpenAI and Anthropic requests by path. A request naming
// a different model first
// stops that engine and starts the right one.
type Router struct {
	mgr      *Manager
	proxy    *httputil.ReverseProxy
	throttle *logThrottle
}

func NewRouter(mgr *Manager) *Router {
	rt := &Router{mgr: mgr, throttle: newLogThrottle()}
	rt.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			t, _ := pr.In.Context().Value(targetCtxKey{}).(routeTarget)
			pr.SetURL(&url.URL{
				Scheme: "http",
				Host:   net.JoinHostPort(engineHost, strconv.Itoa(t.port)),
			})
			// The engine's own credential, when one is configured, replaces
			// whatever the client sent: llm-pivot is the one the engine
			// authenticates, and a client should not need to know the key.
			if key := rt.engineKey(t.engine); key != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+key)
			}
			// The response observer needs the body in the clear. An engine on
			// loopback has nothing to gain from compressing it, and streaming
			// flushes stay immediate.
			pr.Out.Header.Set("Accept-Encoding", "identity")
			pr.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			t, _ := resp.Request.Context().Value(targetCtxKey{}).(routeTarget)
			resp.Header.Set(HeaderUpstream, t.String())
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				rt.observeResponse(t, resp)
			}
			// Make the engine's own rejections visible on the monitor page.
			// Without this a 404 from the engine looks identical to a 404
			// from llm-pivot to anyone reading the page.
			if resp.StatusCode >= 400 {
				rt.logUpstreamError(t, resp.Request.Method, resp.Request.URL.Path, resp.StatusCode)
			}
			return nil
		},
		// -1 flushes immediately, which keeps SSE token streaming live.
		FlushInterval: -1,
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			MaxIdleConns:          64,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 0, // generation can take a long time
			ExpectContinueTimeout: time.Second,
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // the client went away
			}
			t, _ := r.Context().Value(targetCtxKey{}).(routeTarget)
			log.Printf("router: proxying %s %s failed: %v", r.Method, r.URL.Path, err)
			rt.mgr.Log().System(fmt.Sprintf("✗ engine %q did not answer %s %s: %v",
				t.engine, r.Method, r.URL.Path, err))
			writeOpenAIError(w, http.StatusBadGateway,
				"the engine did not answer: "+err.Error(), "engine_unavailable")
		},
	}
	return rt
}

// engineKey is the credential llm-pivot itself presents to an engine that
// asks for one. Writing it on the request that actually leaves for the
// engine keeps every client from having to know it.
func (rt *Router) engineKey(engine string) string { return rt.mgr.engineKey(engine) }

// logUpstreamError notes an error status the engine itself returned, with a
// hint for the mistake this almost always is: a path the engine does not
// serve, usually a base URL missing its "/v1".
func (rt *Router) logUpstreamError(t routeTarget, method, path string, code int) {
	if !rt.throttle.allow(fmt.Sprintf("%d %s %s", code, method, path), 10*time.Second) {
		return
	}
	msg := fmt.Sprintf("engine %q answered %d to %s %s (the engine rejected it, not llm-pivot)",
		t.engine, code, method, path)
	if code == http.StatusNotFound && !strings.HasPrefix(path, "/v1/") {
		msg += fmt.Sprintf("; %q has no %q — most OpenAI engines only serve /v1/…, "+
			"so check that your client's base URL ends in /v1", t.engine, path)
	}
	rt.mgr.Log().System(msg)
}

// logThrottle keeps a client retrying a bad path from flooding the
// monitoring buffer.
type logThrottle struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func newLogThrottle() *logThrottle {
	return &logThrottle{seen: map[string]time.Time{}}
}

// maxThrottleKeys bounds how many distinct messages are remembered. The
// keys come from the request path, so a client walking a namespace of bad
// URLs invents them as fast as it likes.
const maxThrottleKeys = 64

func (t *logThrottle) allow(key string, every time.Duration) bool {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.seen[key]; ok && now.Sub(last) < every {
		return false
	}
	if len(t.seen) >= maxThrottleKeys {
		t.evictLocked(now, every)
	}
	t.seen[key] = now
	return true
}

// evictLocked first drops what can no longer suppress anything. Sweeping
// stale entries alone does not bound the map, though - nothing is stale
// when every key arrived inside the same window - so if it is still full
// the oldest half goes too. Letting a few old messages through again is a
// better outcome than remembering every path a client cares to invent.
func (t *logThrottle) evictLocked(now time.Time, every time.Duration) {
	for k, v := range t.seen {
		if now.Sub(v) >= every {
			delete(t.seen, k)
		}
	}
	if len(t.seen) < maxThrottleKeys {
		return
	}
	keys := make([]string, 0, len(t.seen))
	for k := range t.seen {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return t.seen[keys[i]].Before(t.seen[keys[j]]) })
	for _, k := range keys[:len(keys)-maxThrottleKeys/2] {
		delete(t.seen, k)
	}
}

func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Stamped on everything, including the replies below that never reach an
	// engine, so a client can always tell llm-pivot is in the path.
	w.Header().Set(HeaderRouter, Version)

	switch {
	case r.URL.Path == "/v1/models" && r.Method == http.MethodGet:
		rt.listModels(w, r)
		return
	case r.URL.Path == "/router/status":
		writeJSON(w, http.StatusOK, rt.mgr.Status())
		return
	}

	anthropic := r.URL.Path == "/v1/messages" || strings.HasPrefix(r.URL.Path, "/v1/messages/")
	countTokens := r.URL.Path == "/v1/messages/count_tokens"
	writeError := writeOpenAIError
	var anthropicIn anthropicRequest
	if anthropic {
		writeError = func(w http.ResponseWriter, status int, msg, kind string) {
			switch status {
			case 404:
				kind = "not_found_error"
			case 503:
				kind = "overloaded_error"
			case 502:
				kind = "api_error"
			}
			writeAnthropicError(w, status, msg, kind)
		}
		known := r.URL.Path == "/v1/messages" || countTokens
		if !known || r.Method != http.MethodPost {
			status := http.StatusNotFound
			if known {
				status = http.StatusMethodNotAllowed
				w.Header().Set("Allow", "POST")
			}
			writeError(w, status,
				"supported Anthropic endpoints: POST /v1/messages and POST /v1/messages/count_tokens",
				"invalid_request_error")
			return
		}
		var err error
		anthropicIn, err = prepareAnthropic(r)
		// max_tokens belongs to Messages alone; count_tokens never carries one.
		if err == nil && !countTokens && anthropicIn.MaxTokens <= 0 {
			err = errors.New("max_tokens must be a positive integer")
		}
		if err != nil {
			writeError(w, 400, err.Error(), "invalid_request_error")
			return
		}
	}
	wanted := anthropicIn.Model
	var err error
	if !anthropic {
		wanted, err = requestedModel(r, maxInspectBody)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}

	if wanted != "" {
		if eng, _ := rt.mgr.Config().FindModel(wanted); eng == nil {
			writeError(w, http.StatusNotFound,
				"model "+strconv.Quote(wanted)+" is not configured in llm-pivot; "+
					"add it on the monitor page or GET /v1/models for the list",
				"model_not_found")
			return
		}
	}
	// From here on the request may reach the engine, so it counts as in
	// flight before any idle-stop decision. Marking it after EnsureModel
	// leaves a gap in which the sweep can stop the engine just routed to.
	defer rt.mgr.MarkUsed()()

	var target routeTarget
	if wanted != "" {
		// This kills the engine currently serving another model. The target
		// comes back from the same call: asking afterwards what is running
		// would be a different question, and a concurrent request for
		// another model can already have changed the answer.
		engine, port, err := rt.mgr.EnsureModel(wanted)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable,
				"could not start model "+strconv.Quote(wanted)+": "+err.Error(),
				"engine_start_failed")
			return
		}
		target = routeTarget{engine: engine, model: wanted, port: port}
	} else {
		var ready bool
		target.engine, target.model, target.port, ready = rt.mgr.RunningTarget()
		if target.model == "" {
			writeError(w, http.StatusServiceUnavailable,
				"no engine is running and the request does not name a model; "+
					"start one on the monitor page or send a \"model\" field",
				"no_engine_running")
			return
		}
		if !ready {
			writeError(w, http.StatusServiceUnavailable,
				"engine for model "+strconv.Quote(target.model)+" is still starting",
				"engine_starting")
			return
		}
	}
	if target.port == 0 {
		writeError(w, http.StatusServiceUnavailable,
			"the engine stopped before the request could be forwarded", "no_engine_running")
		return
	}

	if countTokens {
		rt.anthropicCountTokens(w, r, target)
		return
	}
	target.started = time.Now()
	if anthropic {
		rt.anthropicMessages(w, r, target, anthropicIn)
		return
	}
	rt.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetCtxKey{}, target)))
}

// observeResponse measures a successful generation response without changing
// it: the body is relayed untouched while usage and timings are parsed as it
// streams past. Only the model name is kept as the statistics key.
func (rt *Router) observeResponse(t routeTarget, resp *http.Response) {
	started := t.started
	if started.IsZero() {
		started = time.Now()
	}
	model := t.model
	resp.Body = newObservedBody(resp.Body, resp.Header.Get("Content-Type"), started,
		func(sample tokenSample) { rt.mgr.recordUsage(model, sample) })
}

// requestedModel finds the model a request asks for, looking at the JSON body
// and at a "model" query parameter. The body is restored for forwarding.
// maxBody is how much of it may be buffered to do so; it is a parameter only
// so that the tests can exercise the cap without building one that big.
func requestedModel(r *http.Request, maxBody int64) (string, error) {
	if m := strings.TrimSpace(r.URL.Query().Get("model")); m != "" {
		return m, nil
	}
	if r.Body == nil || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return "", nil
	}
	ct := r.Header.Get("Content-Type")
	if ct != "" && !strings.Contains(strings.ToLower(ct), "json") {
		return "", nil // multipart uploads and friends go to the running engine
	}
	if r.ContentLength > maxBody {
		return "", nil
	}

	// Read one byte past the cap: that is what tells a body which just fits
	// from one which is too big. A chunked request arrives with
	// ContentLength -1, so the check above never sees it and this read is
	// the only place its size can be found out.
	orig := r.Body
	body, err := io.ReadAll(io.LimitReader(orig, maxBody+1))
	if err != nil {
		orig.Close()
		return "", err
	}
	if int64(len(body)) > maxBody {
		// Too big to sniff, exactly like a declared length over the cap.
		// The bytes already read cannot be unread, so they are put back in
		// front of the rest rather than becoming the whole body: rewriting
		// it here - as a buffer, a new ContentLength and no transfer
		// encoding - would forward the request silently truncated at the
		// cap. Everything else is left as it came in, and the remainder
		// streams straight through.
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), orig), orig}
		return "", nil
	}
	orig.Close()
	// Put the body back so the proxy can forward it unchanged.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}

	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return "", nil // not our business; let the engine reject it
	}
	return strings.TrimSpace(probe.Model), nil
}

// listModels answers /v1/models from the configuration, so clients can see
// every model the router can route to, not just the running one.
func (rt *Router) listModels(w http.ResponseWriter, r *http.Request) {
	cfg := rt.mgr.Config()
	_, running, _, _ := rt.mgr.RunningTarget()
	// Both APIs use /v1/models. Anthropic clients identify themselves by
	// their version header; requests without it retain the OpenAI format.
	if r.Header.Get("anthropic-version") != "" {
		data := []any{}
		first, last := "", ""
		for _, e := range cfg.Engines {
			for _, m := range e.Models {
				if first == "" {
					first = m.Name
				}
				last = m.Name
				data = append(data, map[string]any{"id": m.Name, "type": "model", "display_name": m.Name, "created_at": time.Now().UTC().Format(time.RFC3339)})
			}
		}
		writeJSON(w, 200, map[string]any{"data": data, "has_more": false, "first_id": first, "last_id": last})
		return
	}

	type modelObj struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
		Running bool   `json:"running"`
	}
	out := struct {
		Object string     `json:"object"`
		Data   []modelObj `json:"data"`
	}{Object: "list", Data: []modelObj{}}

	now := time.Now().Unix()
	for _, e := range cfg.Engines {
		for _, m := range e.Models {
			out.Data = append(out.Data, modelObj{
				ID:      m.Name,
				Object:  "model",
				Created: now,
				OwnedBy: e.Name,
				Running: m.Name == running,
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// writeOpenAIError replies in the shape OpenAI clients expect.
func writeOpenAIError(w http.ResponseWriter, code int, msg, kind string) {
	writeJSON(w, code, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    kind,
			"param":   nil,
			"code":    kind,
		},
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
