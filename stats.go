package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ModelStats is the accumulated token throughput for one model. Speeds are
// averages over all work llm-pivot has measured for that model: total tokens
// divided by total time, not the average of individual request speeds. A short
// request and a long one therefore weigh according to the work they did.
type ModelStats struct {
	Requests                  int64   `json:"requests"`
	PrefillTokens             int64   `json:"prefill_tokens"`
	PrefillSeconds            float64 `json:"prefill_seconds"`
	PrefillTokensPerSecond    float64 `json:"prefill_tokens_per_second"`
	GenerationTokens          int64   `json:"generation_tokens"`
	GenerationSeconds         float64 `json:"generation_seconds"`
	GenerationTokensPerSecond float64 `json:"generation_tokens_per_second"`
}

// modelCounters is what a request adds to before the averages are derived.
type modelCounters struct {
	requests          int64
	prefillTokens     int64
	prefillSeconds    float64
	generationTokens  int64
	generationSeconds float64
}

// statsRegistry keeps the counters per model name. Switching models stops and
// starts engines, so counters cannot live on the running instance: they would
// reset every time the model changed, which is exactly the history the page is
// meant to show. With a path set, every update is also written to that sidecar
// and a new process reads it back.
type statsRegistry struct {
	mu          sync.RWMutex
	byModel     map[string]*modelCounters
	path        string // sidecar file; empty keeps the counters in memory only
	lastSaveErr string
}

func newStatsRegistry() *statsRegistry {
	return &statsRegistry{byModel: map[string]*modelCounters{}}
}

// newStatsRegistryAt loads the sidecar file, when it exists, so throughput
// history survives llm-pivot restarts. A missing file is simply an empty
// history; an unreadable one is reported and then treated the same way.
func newStatsRegistryAt(path string) *statsRegistry {
	r := newStatsRegistry()
	r.path = path
	r.load()
	return r
}

// statsFilePath is the sidecar next to the configuration. Keeping it tied to
// the configuration file lets several llm-pivot configurations share a
// directory without sharing their histories.
func statsFilePath(configPath string) string {
	if configPath == "" {
		return ""
	}
	return configPath + ".stats.json"
}

const statsFileVersion = 1

// savedModelStats is the persisted form of the additive counters. Derived
// speeds are deliberately not stored: they are computed from the counters
// when read, so a change in their formula applies to the old history too.
type savedModelStats struct {
	Requests          int64   `json:"requests"`
	PrefillTokens     int64   `json:"prefill_tokens"`
	PrefillSeconds    float64 `json:"prefill_seconds"`
	GenerationTokens  int64   `json:"generation_tokens"`
	GenerationSeconds float64 `json:"generation_seconds"`
}

type statsFile struct {
	Version int                        `json:"version"`
	Models  map[string]savedModelStats `json:"models"`
}

func (c *modelCounters) hasWork() bool {
	return c.prefillTokens > 0 && c.prefillSeconds > 0 ||
		c.generationTokens > 0 && c.generationSeconds > 0
}

func (s *statsRegistry) load() {
	if s.path == "" {
		return
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("statistics: cannot read %s: %v", s.path, err)
		}
		return
	}
	var file statsFile
	if err := json.Unmarshal(data, &file); err != nil {
		log.Printf("statistics: ignoring unreadable %s: %v", s.path, err)
		return
	}
	for model, saved := range file.Models {
		if model == "" || saved.Requests <= 0 ||
			saved.PrefillTokens < 0 || saved.PrefillSeconds < 0 ||
			saved.GenerationTokens < 0 || saved.GenerationSeconds < 0 {
			continue
		}
		c := &modelCounters{
			requests:          saved.Requests,
			prefillTokens:     saved.PrefillTokens,
			prefillSeconds:    saved.PrefillSeconds,
			generationTokens:  saved.GenerationTokens,
			generationSeconds: saved.GenerationSeconds,
		}
		if c.hasWork() {
			s.byModel[model] = c
		}
	}
}

// saveLocked writes the additive counters atomically. It must be called with
// s.mu held, which also orders concurrent saves so an older snapshot cannot
// overwrite a newer one.
func (s *statsRegistry) saveLocked() {
	if s.path == "" {
		return
	}
	file := statsFile{
		Version: statsFileVersion,
		Models:  make(map[string]savedModelStats, len(s.byModel)),
	}
	for model, c := range s.byModel {
		if !c.hasWork() {
			continue
		}
		file.Models[model] = savedModelStats{
			Requests:          c.requests,
			PrefillTokens:     c.prefillTokens,
			PrefillSeconds:    c.prefillSeconds,
			GenerationTokens:  c.generationTokens,
			GenerationSeconds: c.generationSeconds,
		}
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err == nil {
		data = append(data, '\n')
		err = writeStatsFile(s.path, data)
	}
	if err != nil {
		msg := fmt.Sprintf("cannot write %s: %v", s.path, err)
		if msg != s.lastSaveErr {
			s.lastSaveErr = msg
			log.Printf("statistics: %s", msg)
		}
		return
	}
	s.lastSaveErr = ""
}

func writeStatsFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".stats-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// tokenSample is one completed request's measured work. Either side may be
// absent; an engine that does not report timing still contributes nothing for
// that side rather than a guessed speed.
type tokenSample struct {
	prefillTokens     int64
	prefillSeconds    float64
	generationTokens  int64
	generationSeconds float64
}

func (s tokenSample) hasWork() bool {
	return s.prefillTokens > 0 && s.prefillSeconds > 0 ||
		s.generationTokens > 0 && s.generationSeconds > 0
}

func (s *statsRegistry) record(model string, sample tokenSample) {
	if model == "" || !sample.hasWork() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.byModel[model]
	if c == nil {
		c = &modelCounters{}
		s.byModel[model] = c
	}
	c.requests++
	if sample.prefillTokens > 0 && sample.prefillSeconds > 0 {
		c.prefillTokens += sample.prefillTokens
		c.prefillSeconds += sample.prefillSeconds
	}
	if sample.generationTokens > 0 && sample.generationSeconds > 0 {
		c.generationTokens += sample.generationTokens
		c.generationSeconds += sample.generationSeconds
	}
	s.saveLocked()
}

// snapshot returns a copy ready for the JSON API. Speeds are derived here so
// the stored counters stay additive.
func (s *statsRegistry) snapshot() map[string]ModelStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]ModelStats, len(s.byModel))
	for model, c := range s.byModel {
		st := ModelStats{
			Requests:          c.requests,
			PrefillTokens:     c.prefillTokens,
			PrefillSeconds:    c.prefillSeconds,
			GenerationTokens:  c.generationTokens,
			GenerationSeconds: c.generationSeconds,
		}
		if c.prefillSeconds > 0 {
			st.PrefillTokensPerSecond = float64(c.prefillTokens) / c.prefillSeconds
		}
		if c.generationSeconds > 0 {
			st.GenerationTokensPerSecond = float64(c.generationTokens) / c.generationSeconds
		}
		out[model] = st
	}
	return out
}

func (s *statsRegistry) forget(model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byModel[model]; !ok {
		return
	}
	delete(s.byModel, model)
	s.saveLocked()
}

func (s *statsRegistry) rename(from, to string) {
	if from == "" || to == "" || from == to {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.byModel[from]
	if !ok {
		return
	}
	if old := s.byModel[to]; old != nil {
		old.requests += c.requests
		old.prefillTokens += c.prefillTokens
		old.prefillSeconds += c.prefillSeconds
		old.generationTokens += c.generationTokens
		old.generationSeconds += c.generationSeconds
	} else {
		s.byModel[to] = c
	}
	delete(s.byModel, from)
	s.saveLocked()
}

// engineUsage and engineTimings cover the usage and timing fields of the
// OpenAI-compatible responses engines actually send. llama.cpp adds timings;
// other engines generally send usage only, and the stream fallback below
// measures those.
type engineUsage struct {
	PromptTokens     float64 `json:"prompt_tokens"`
	CompletionTokens float64 `json:"completion_tokens"`
}

type engineTimings struct {
	PromptN            *float64 `json:"prompt_n"`
	PromptMS           *float64 `json:"prompt_ms"`
	PromptPerSecond    *float64 `json:"prompt_per_second"`
	PredictedN         *float64 `json:"predicted_n"`
	PredictedMS        *float64 `json:"predicted_ms"`
	PredictedPerSecond *float64 `json:"predicted_per_second"`
}

type responseMetrics struct {
	Usage   *engineUsage   `json:"usage"`
	Timings *engineTimings `json:"timings"`
}

// sseChunk is the subset of a streamed Chat Completions chunk the observer
// needs: usage/timings at the end, and whether a chunk carried a token so the
// fallback can time the first and the end of generation.
type sseChunk struct {
	Usage   *engineUsage   `json:"usage"`
	Timings *engineTimings `json:"timings"`
	Choices []struct {
		Delta struct {
			Content   string       `json:"content"`
			Reasoning string       `json:"reasoning_content"`
			ToolCalls []openAITool `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

type streamTiming struct {
	started    time.Time
	firstToken time.Time
	end        time.Time
}

func floatValue(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func tokenCount(v float64) int64 {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return int64(math.Round(v))
}

// timingSide turns one category of engine timing into tokens and seconds.
// The token pointer distinguishes "the engine reported zero work" (a fully
// cached prompt, for example) from "the engine did not report this field at
// all", where usage is the fallback count.
func timingSide(tokens, ms, perSecond *float64, usageTokens int64) (int64, float64) {
	n := usageTokens
	if tokens != nil {
		n = tokenCount(*tokens)
	}
	seconds := floatValue(ms) / 1000
	rate := floatValue(perSecond)
	// Some engines report only the rate, or only milliseconds and the rate.
	if seconds <= 0 && rate > 0 && n > 0 {
		seconds = float64(n) / rate
	}
	if n <= 0 && tokens == nil && rate > 0 && seconds > 0 {
		n = tokenCount(rate * seconds)
	}
	if n <= 0 || seconds <= 0 {
		return 0, 0
	}
	return n, seconds
}

// sampleFromMetrics prefers the engine's own timing, which is the only
// accurate split between prefill and generation. Streaming responses that
// report usage but no timing fall back to the wall clock: time to first token
// is prefill, and the rest of the stream is generation.
func sampleFromMetrics(m responseMetrics, timing *streamTiming) tokenSample {
	var usagePrompt, usageGenerated int64
	if m.Usage != nil {
		usagePrompt = tokenCount(m.Usage.PromptTokens)
		usageGenerated = tokenCount(m.Usage.CompletionTokens)
	}
	var out tokenSample
	if t := m.Timings; t != nil {
		if n, s := timingSide(t.PromptN, t.PromptMS, t.PromptPerSecond, usagePrompt); n > 0 {
			out.prefillTokens, out.prefillSeconds = n, s
		}
		if n, s := timingSide(t.PredictedN, t.PredictedMS, t.PredictedPerSecond, usageGenerated); n > 0 {
			out.generationTokens, out.generationSeconds = n, s
		}
		if out.hasWork() {
			return out
		}
	}
	if timing != nil && !timing.firstToken.IsZero() {
		if timing.firstToken.After(timing.started) && usagePrompt > 0 {
			out.prefillTokens = usagePrompt
			out.prefillSeconds = timing.firstToken.Sub(timing.started).Seconds()
		}
		if timing.end.After(timing.firstToken) && usageGenerated > 0 {
			out.generationTokens = usageGenerated
			out.generationSeconds = timing.end.Sub(timing.firstToken).Seconds()
		}
	}
	return out
}

func parseJSONSample(r io.Reader, started time.Time) tokenSample {
	var m responseMetrics
	if err := json.NewDecoder(r).Decode(&m); err != nil {
		return tokenSample{}
	}
	// The decoder may stop before trailing whitespace, and the pipe writer
	// needs a reader until it sees the end of the body.
	_, _ = io.Copy(io.Discard, r)
	return sampleFromMetrics(m, nil)
}

func parseSSESample(r io.Reader, started time.Time) tokenSample {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), int(maxInspectBody))
	var data []string
	var m responseMetrics
	var firstToken time.Time
	done := false

	process := func(raw string) {
		if raw == "[DONE]" {
			done = true
			return
		}
		var chunk sseChunk
		if json.Unmarshal([]byte(raw), &chunk) != nil {
			return
		}
		if chunk.Usage != nil {
			if m.Usage == nil {
				m.Usage = &engineUsage{}
			}
			if chunk.Usage.PromptTokens > 0 {
				m.Usage.PromptTokens = chunk.Usage.PromptTokens
			}
			if chunk.Usage.CompletionTokens > 0 {
				m.Usage.CompletionTokens = chunk.Usage.CompletionTokens
			}
		}
		if chunk.Timings != nil {
			m.Timings = chunk.Timings
		}
		for _, c := range chunk.Choices {
			d := c.Delta
			if d.Content != "" || d.Reasoning != "" || len(d.ToolCalls) > 0 {
				if firstToken.IsZero() {
					firstToken = time.Now()
				}
			}
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(data) > 0 {
				process(strings.Join(data, "\n"))
				data = nil
				if done {
					break
				}
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if !done && len(data) > 0 {
		process(strings.Join(data, "\n"))
	}
	if scanner.Err() != nil {
		return tokenSample{} // a broken stream is not a completed request
	}
	var timing *streamTiming
	if !firstToken.IsZero() {
		timing = &streamTiming{started: started, firstToken: firstToken, end: time.Now()}
	}
	return sampleFromMetrics(m, timing)
}

func parseObservedResponse(r io.Reader, contentType string, started time.Time) tokenSample {
	if strings.Contains(strings.ToLower(contentType), "event-stream") {
		return parseSSESample(r, started)
	}
	return parseJSONSample(r, started)
}

// observedBody relays a response body unchanged while a parser watches it.
// The parser works on a pipe in its own goroutine, so reading the body remains
// streaming: a long SSE response is not buffered to be measured.
type observedBody struct {
	rc         io.ReadCloser
	pw         *io.PipeWriter
	finishOnce sync.Once
	done       chan struct{}
}

func newObservedBody(rc io.ReadCloser, contentType string, started time.Time, onSample func(tokenSample)) io.ReadCloser {
	pr, pw := io.Pipe()
	b := &observedBody{rc: rc, pw: pw, done: make(chan struct{})}
	go func() {
		defer close(b.done)
		sample := parseObservedResponse(pr, contentType, started)
		_ = pr.Close()
		if sample.hasWork() && onSample != nil {
			onSample(sample)
		}
	}()
	return b
}

func (b *observedBody) finish(err error) {
	b.finishOnce.Do(func() {
		if err != nil {
			_ = b.pw.CloseWithError(err)
		} else {
			_ = b.pw.Close()
		}
	})
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		// The parser may have stopped on a malformed body; the client still
		// gets every byte the engine sent.
		_, _ = b.pw.Write(p[:n])
	}
	if err != nil {
		if err == io.EOF {
			b.finish(nil)
		} else {
			b.finish(err)
		}
	}
	return n, err
}

func (b *observedBody) Close() error {
	b.finish(io.ErrClosedPipe)
	err := b.rc.Close()
	// Wait for the sample to be recorded: a caller that has finished reading
	// the response should see the updated statistics immediately.
	<-b.done
	return err
}
