package main

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ptrFloat(v float64) *float64 { return &v }

func near(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestStatsAccumulateWeightedAveragesPerModel(t *testing.T) {
	r := newStatsRegistry()
	// Two requests for alpha: a short slow one and a long fast one. The
	// average must be total tokens over total seconds, not the mean of the
	// two per-request speeds.
	r.record("alpha", tokenSample{prefillTokens: 100, prefillSeconds: 2,
		generationTokens: 10, generationSeconds: 1})
	r.record("alpha", tokenSample{prefillTokens: 300, prefillSeconds: 4,
		generationTokens: 30, generationSeconds: 3})
	r.record("beta", tokenSample{prefillTokens: 50, prefillSeconds: 1,
		generationTokens: 5, generationSeconds: 0.5})

	snap := r.snapshot()
	alpha := snap["alpha"]
	if alpha.Requests != 2 || alpha.PrefillTokens != 400 || alpha.GenerationTokens != 40 {
		t.Fatalf("alpha counters = %+v", alpha)
	}
	near(t, "alpha prefill speed", alpha.PrefillTokensPerSecond, 400.0/6.0)
	near(t, "alpha generation speed", alpha.GenerationTokensPerSecond, 10)
	beta := snap["beta"]
	if beta.Requests != 1 || beta.PrefillTokensPerSecond != 50 || beta.GenerationTokensPerSecond != 10 {
		t.Fatalf("beta stats = %+v", beta)
	}
}

func TestStatsRenameAndForget(t *testing.T) {
	r := newStatsRegistry()
	r.record("old", tokenSample{prefillTokens: 10, prefillSeconds: 1})
	r.rename("old", "new")
	if _, ok := r.snapshot()["old"]; ok {
		t.Fatal("old name still has statistics")
	}
	if r.snapshot()["new"].PrefillTokens != 10 {
		t.Fatalf("renamed statistics = %+v", r.snapshot()["new"])
	}
	r.forget("new")
	if _, ok := r.snapshot()["new"]; ok {
		t.Fatal("forgotten name still has statistics")
	}
}

func TestSamplePrefersEngineTimings(t *testing.T) {
	m := responseMetrics{
		Usage: &engineUsage{PromptTokens: 999, CompletionTokens: 999},
		Timings: &engineTimings{
			PromptN: ptrFloat(120), PromptMS: ptrFloat(200), PromptPerSecond: ptrFloat(600),
			PredictedN: ptrFloat(40), PredictedMS: ptrFloat(1000), PredictedPerSecond: ptrFloat(40),
		},
	}
	started := time.Unix(0, 0)
	fallback := &streamTiming{
		started: started, firstToken: started.Add(time.Second), end: started.Add(3 * time.Second),
	}
	got := sampleFromMetrics(m, fallback)
	if got.prefillTokens != 120 || got.generationTokens != 40 {
		t.Fatalf("tokens = %+v", got)
	}
	near(t, "prefill seconds", got.prefillSeconds, 0.2)
	near(t, "generation seconds", got.generationSeconds, 1)
}

func TestSampleUsesRateWhenOnlyTimingRateIsReported(t *testing.T) {
	m := responseMetrics{
		Timings: &engineTimings{
			PromptN: ptrFloat(100), PromptPerSecond: ptrFloat(200),
			PredictedN: ptrFloat(20), PredictedPerSecond: ptrFloat(40),
		},
	}
	got := sampleFromMetrics(m, nil)
	if got.prefillTokens != 100 || got.generationTokens != 20 {
		t.Fatalf("tokens = %+v", got)
	}
	near(t, "prefill seconds", got.prefillSeconds, 0.5)
	near(t, "generation seconds", got.generationSeconds, 0.5)
}

func TestSampleTimingsTreatZeroAsCachedPrompt(t *testing.T) {
	// llama.cpp reports prompt_n=0 when the whole prompt was served from
	// cache. That is no prefill work; usage must not be substituted for it.
	m := responseMetrics{
		Usage: &engineUsage{PromptTokens: 500, CompletionTokens: 25},
		Timings: &engineTimings{
			PromptN: ptrFloat(0), PromptMS: ptrFloat(0),
			PredictedN: ptrFloat(25), PredictedMS: ptrFloat(500),
		},
	}
	fallback := &streamTiming{
		started: time.Unix(0, 0), firstToken: time.Unix(0, 0).Add(time.Second),
		end: time.Unix(0, 0).Add(3 * time.Second),
	}
	got := sampleFromMetrics(m, fallback)
	if got.prefillTokens != 0 || got.prefillSeconds != 0 {
		t.Fatalf("cached prompt was counted as prefill work: %+v", got)
	}
	if got.generationTokens != 25 {
		t.Fatalf("generation tokens = %d, want 25", got.generationTokens)
	}
	near(t, "generation seconds", got.generationSeconds, 0.5)
}

func TestSampleFallsBackToStreamClockWithUsage(t *testing.T) {
	m := responseMetrics{Usage: &engineUsage{PromptTokens: 100, CompletionTokens: 50}}
	started := time.Unix(0, 0)
	got := sampleFromMetrics(m, &streamTiming{
		started: started, firstToken: started.Add(500 * time.Millisecond),
		end: started.Add(2500 * time.Millisecond),
	})
	if got.prefillTokens != 100 || got.generationTokens != 50 {
		t.Fatalf("tokens = %+v", got)
	}
	near(t, "prefill seconds", got.prefillSeconds, 0.5)
	near(t, "generation seconds", got.generationSeconds, 2)
}

func TestRegisteredBodyPassesThroughAndRecordsBeforeClose(t *testing.T) {
	const body = `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3},` +
		`"timings":{"prompt_n":7,"prompt_ms":70,"predicted_n":3,"predicted_ms":150}}`
	var got tokenSample
	calls := 0
	ob := newObservedBody(io.NopCloser(strings.NewReader(body)), "application/json",
		time.Now(), func(s tokenSample) { got = s; calls++ })
	raw, err := io.ReadAll(ob)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != body {
		t.Fatalf("body changed:\n got %s\nwant %s", raw, body)
	}
	if err := ob.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("sample recorded %d times, want 1", calls)
	}
	if got.prefillTokens != 7 || got.generationTokens != 3 {
		t.Fatalf("sample = %+v", got)
	}
	near(t, "prefill seconds", got.prefillSeconds, 0.07)
	near(t, "generation seconds", got.generationSeconds, 0.15)
}

func TestSSEUsageFallsBackToStreamTiming(t *testing.T) {
	const body = `data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":4}}` + "\n\n" +
		"data: [DONE]\n\n"
	started := time.Now().Add(-time.Second)
	sample := parseSSESample(strings.NewReader(body), started)
	if sample.prefillTokens != 8 || sample.generationTokens != 4 {
		t.Fatalf("tokens = %+v", sample)
	}
	if sample.prefillSeconds <= 0 || sample.generationSeconds <= 0 {
		t.Fatalf("times = %+v", sample)
	}
}

func TestSSETimingsWinOverWallClock(t *testing.T) {
	const body = `data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":4},` +
		`"timings":{"prompt_n":8,"prompt_ms":80,"predicted_n":4,"predicted_ms":200}}` + "\n\n" +
		"data: [DONE]\n\n"
	started := time.Now().Add(-time.Minute)
	sample := parseSSESample(strings.NewReader(body), started)
	near(t, "prefill seconds", sample.prefillSeconds, 0.08)
	near(t, "generation seconds", sample.generationSeconds, 0.2)
}

func TestModelStatsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &Config{
		LogLines: DefaultLogLines,
		path:     path,
		Engines:  []*Engine{{Name: "fake", Models: []*Model{{Name: "alpha"}, {Name: "beta"}}}},
	}
	mgr := NewManager(cfg)
	mgr.recordUsage("alpha", tokenSample{prefillTokens: 100, prefillSeconds: 2,
		generationTokens: 10, generationSeconds: 1})
	mgr.recordUsage("beta", tokenSample{prefillTokens: 50, prefillSeconds: 1,
		generationTokens: 5, generationSeconds: 0.5})

	info, err := os.Stat(statsFilePath(path))
	if err != nil {
		t.Fatalf("statistics file was not written: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("statistics file mode = %o, want 600", got)
	}

	restarted := NewManager(cfg)
	stats := restarted.Stats()
	if a := stats["alpha"]; a.Requests != 1 || a.PrefillTokens != 100 || a.GenerationTokens != 10 {
		t.Fatalf("alpha after restart = %+v", a)
	}
	if b := stats["beta"]; b.Requests != 1 || b.PrefillTokens != 50 {
		t.Fatalf("beta after restart = %+v", b)
	}

	// Clearing is persisted too: the next process must not bring the model
	// back from the file.
	if err := restarted.ClearStats("alpha"); err != nil {
		t.Fatal(err)
	}
	third := NewManager(cfg)
	stats = third.Stats()
	if _, ok := stats["alpha"]; ok {
		t.Fatalf("cleared alpha came back after restart: %+v", stats["alpha"])
	}
	if stats["beta"].Requests != 1 {
		t.Fatalf("clearing alpha disturbed beta on disk: %+v", stats["beta"])
	}
}

func TestUnreadableStatsFileStartsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml.stats.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newStatsRegistryAt(path)
	if len(r.snapshot()) != 0 {
		t.Fatalf("unreadable statistics loaded as %+v", r.snapshot())
	}
}
