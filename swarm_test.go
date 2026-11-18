package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func stubSwarmCleanup(t *testing.T) {
	t.Helper()
	orig := swarmCleanupConv
	swarmCleanupConv = func([]string) {}
	t.Cleanup(func() { swarmCleanupConv = orig })
}

// fakeSwarmRunner simulates agy stages: behaviour is chosen per model ID.
type fakeSwarmRunner struct {
	mu      sync.Mutex
	calls   []fakeSwarmCall
	plan    []string // deltas emitted by stage 1
	answer  []string // deltas emitted by stage 2
	failFor map[string]func(acct *Account) agyStreamOutcome
}

type fakeSwarmCall struct {
	Model, Prompt, Acct string
}

func (f *fakeSwarmRunner) run(ctx context.Context, acct *Account, model, prompt string, onDelta func(string)) agyStreamOutcome {
	f.mu.Lock()
	f.calls = append(f.calls, fakeSwarmCall{Model: model, Prompt: prompt, Acct: accountName(acct)})
	fail := f.failFor[model]
	f.mu.Unlock()
	if fail != nil {
		if out := fail(acct); out.StopReason != "" {
			return out
		}
	}
	deltas := f.answer
	if strings.Contains(prompt, "STAGE 1 OF 2") {
		deltas = f.plan
	}
	var all strings.Builder
	for _, d := range deltas {
		all.WriteString(d)
		onDelta(d)
	}
	return agyStreamOutcome{ConvID: "conv-" + model, ResultReceived: true, ResultStatus: "SUCCESS", ResultResponse: all.String(), SawText: len(deltas) > 0, StopReason: agyStopResult}
}

func (f *fakeSwarmRunner) modelsCalled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var m []string
	for _, c := range f.calls {
		m = append(m, c.Model)
	}
	return m
}

func failEOF(stderr string) func(*Account) agyStreamOutcome {
	return func(*Account) agyStreamOutcome {
		return agyStreamOutcome{StopReason: agyStopEOF, WaitErr: errors.New("exit status 1"), Stderr: stderr}
	}
}

func newFakeRunner() *fakeSwarmRunner {
	return &fakeSwarmRunner{
		plan:   []string{"1. design ", "the thing"},
		answer: []string{"final ", "answer"},
	}
}

func testSwarmCfg(t *testing.T, id string) SwarmConfig {
	t.Helper()
	cfg, ok := resolveSwarmModel(id)
	if !ok {
		t.Fatalf("%s not recognized", id)
	}
	cfg, err := cfg.withLiveModels()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestResolveSwarmModel(t *testing.T) {
	cases := []struct {
		in, id, s1, s2 string
	}{
		{"swarm:pair", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"swarm:code", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"swarm:duo", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"SWARM:Pair", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"anygravity/swarm:pair", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"custom:swarm:pair", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"swarm-pair", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"swarm", "swarm:pair", "gemini-3.8-flash-high", "claude-sonnet-5-5-high"},
		{"swarm:review", "swarm:review", "claude-sonnet-5-5-high", "gemini-4-argon-high"},
		{"swarm:audit", "swarm:review", "claude-sonnet-5-5-high", "gemini-4-argon-high"},
	}
	for _, c := range cases {
		cfg, ok := resolveSwarmModel(c.in)
		if !ok || cfg.ID != c.id || cfg.Stage1Model != c.s1 || cfg.Stage2Model != c.s2 {
			t.Errorf("%q => %+v ok=%v; want %s %s->%s", c.in, cfg, ok, c.id, c.s1, c.s2)
		}
	}
	for _, in := range []string{"", "gemini-4-argon", "claude-sonnet-5-5-high", "swarm:nope", "swarmy", "auto"} {
		if cfg, ok := resolveSwarmModel(in); ok {
			t.Errorf("%q must not be a swarm model, got %s", in, cfg.ID)
		}
	}
}

func TestSwarmStageModelsResolveInLiveCatalog(t *testing.T) {
	for _, c := range swarmCatalog {
		live, err := c.withLiveModels()
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		if live.Stage1Model != c.Stage1Model || live.Stage2Model != c.Stage2Model {
			t.Errorf("%s stage models changed by catalog resolution: %s/%s", c.ID, live.Stage1Model, live.Stage2Model)
		}
	}
}

func TestResolveModelAndEffortSwarmDegradesToStage2(t *testing.T) {
	got, _, err := resolveModelAndEffort("swarm:pair", "")
	if err != nil || got != "claude-sonnet-5-5-high" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, _, err = resolveModelAndEffort("swarm:audit", "")
	if err != nil || got != "gemini-4-argon-high" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestSwarmPrompts(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	conv := "User: build a cache\n\nAssistant:"
	p1 := cfg.stage1Prompt(conv)
	if !strings.Contains(p1, "STAGE 1 OF 2") || !strings.HasSuffix(p1, conv) {
		t.Fatalf("bad stage 1 prompt: %q", p1)
	}
	p2 := cfg.stage2Prompt(conv, "THE PLAN")
	for _, want := range []string{"STAGE 2 OF 2", "<architect_plan>\nTHE PLAN\n</architect_plan>", conv} {
		if !strings.Contains(p2, want) {
			t.Errorf("stage 2 prompt missing %q: %q", want, p2)
		}
	}
	long := cfg.stage2Prompt(conv, strings.Repeat("x", swarmMaxPlanChars*2))
	if len(long) > swarmMaxPlanChars+len(conv)+2000 || !strings.Contains(long, "plan truncated") {
		t.Errorf("plan not truncated (len=%d)", len(long))
	}
	rev := testSwarmCfg(t, "swarm:review").stage2Prompt(conv, "DRAFT")
	if !strings.Contains(rev, "<implementer_draft>\nDRAFT\n</implementer_draft>") {
		t.Errorf("review prompt missing draft block: %q", rev)
	}
}

func TestModelsEndpointListsSwarm(t *testing.T) {
	rec := httptest.NewRecorder()
	handleModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var body struct {
		Data []struct {
			ID, Name string
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, m := range body.Data {
		found[m.ID] = true
	}
	if !found["swarm:pair"] || !found["swarm:review"] || !found["claude-sonnet-5-5"] {
		t.Fatalf("model list incomplete: %v", found)
	}

	rec = httptest.NewRecorder()
	handleModelInfo(rec, httptest.NewRequest(http.MethodGet, "/v1/models/swarm:duo", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"swarm:pair"`) {
		t.Fatalf("alias lookup failed: %d %s", rec.Code, rec.Body.String())
	}
}

// --- pipeline execution ---

type sseEvent struct{ Event, Data string }

func parseSSE(body string) []sseEvent {
	var evs []sseEvent
	for _, block := range strings.Split(body, "\n\n") {
		var ev sseEvent
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.Data = strings.TrimPrefix(line, "data: ")
			}
		}
		if ev.Data != "" || ev.Event != "" {
			evs = append(evs, ev)
		}
	}
	return evs
}

const swarmConv = "User: write a cache\n\nAssistant:"

func servePipeline(t *testing.T, cfg SwarmConfig, sreq swarmRequest, runner *fakeSwarmRunner, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	stubSwarmCleanup(t)
	if req == nil {
		req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	}
	sreq.Conversation = swarmConv
	rec := httptest.NewRecorder()
	runSwarmPipeline(req.Context(), rec, req, cfg, sreq, runner.run)
	return rec
}

func TestSwarmPipelineOpenAIStreaming(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	runner := newFakeRunner()
	rec := servePipeline(t, cfg, swarmRequest{Stream: true}, runner, nil)

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type %q", ct)
	}
	var reasoning, content strings.Builder
	var order []string
	var sawStop, sawDone, sawUsage bool
	for _, ev := range parseSSE(rec.Body.String()) {
		if ev.Data == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Role             string `json:"role"`
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]int `json:"usage"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			t.Fatalf("bad chunk %q: %v", ev.Data, err)
		}
		if chunk.Model != "swarm:pair" {
			t.Errorf("model echo = %q", chunk.Model)
		}
		if chunk.Usage != nil {
			sawUsage = chunk.Usage["total_tokens"] > 0
		}
		for _, c := range chunk.Choices {
			if c.Delta.ReasoningContent != "" {
				reasoning.WriteString(c.Delta.ReasoningContent)
				order = append(order, "r")
			}
			if c.Delta.Content != "" {
				content.WriteString(c.Delta.Content)
				order = append(order, "c")
			}
			if c.FinishReason != nil && *c.FinishReason == "stop" {
				sawStop = true
			}
		}
	}
	if reasoning.String() != "1. design the thing" {
		t.Errorf("reasoning_content = %q", reasoning.String())
	}
	if content.String() != "final answer" {
		t.Errorf("content = %q (stage 1 tokens must never leak into content)", content.String())
	}
	if got := strings.Join(order, ""); got != "rrcc" {
		t.Errorf("token order = %q; want all reasoning before all content", got)
	}
	if !sawStop || !sawDone || !sawUsage {
		t.Errorf("stop=%v done=%v usage=%v", sawStop, sawDone, sawUsage)
	}

	if got := runner.modelsCalled(); len(got) != 2 || got[0] != "gemini-3.8-flash-high" || got[1] != "claude-sonnet-5-5-high" {
		t.Fatalf("stage models = %v", got)
	}
	if p := runner.calls[1].Prompt; !strings.Contains(p, "1. design the thing") || !strings.Contains(p, "write a cache") {
		t.Errorf("stage 2 prompt must carry plan + original prompt: %q", p)
	}
	if p := runner.calls[0].Prompt; strings.Contains(p, "design the thing") || !strings.Contains(p, "write a cache") {
		t.Errorf("stage 1 prompt wrong: %q", p)
	}
}

func TestSwarmPipelineOpenAIStreamingIncludeUsage(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	rec := servePipeline(t, cfg, swarmRequest{Stream: true, IncludeUsage: true}, newFakeRunner(), nil)
	evs := parseSSE(rec.Body.String())
	var last map[string]interface{}
	for _, ev := range evs {
		if ev.Data != "" && ev.Data != "[DONE]" {
			_ = json.Unmarshal([]byte(ev.Data), &last)
		}
	}
	if ch, _ := last["choices"].([]interface{}); len(ch) != 0 || last["usage"] == nil {
		t.Fatalf("final chunk must be the dedicated usage chunk, got %v", last)
	}
}

func TestSwarmPipelineOpenAINonStreaming(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	rec := servePipeline(t, cfg, swarmRequest{}, newFakeRunner(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var res struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Object != "chat.completion" || res.Model != "swarm:pair" || len(res.Choices) != 1 {
		t.Fatalf("bad envelope: %s", rec.Body.String())
	}
	m := res.Choices[0].Message
	if m.Content != "final answer" || m.ReasoningContent != "1. design the thing" || res.Choices[0].FinishReason != "stop" {
		t.Errorf("message = %+v", res.Choices[0])
	}
	if res.Usage["total_tokens"] <= 0 {
		t.Errorf("usage = %v", res.Usage)
	}
}

func TestSwarmPipelineAnthropicStreaming(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	rec := servePipeline(t, cfg, swarmRequest{Anthropic: true, Stream: true}, newFakeRunner(),
		httptest.NewRequest(http.MethodPost, "/v1/messages", nil))

	var names []string
	var thinking, text strings.Builder
	blockTypes := map[int]string{}
	for _, ev := range parseSSE(rec.Body.String()) {
		names = append(names, ev.Event)
		var d struct {
			Index int `json:"index"`
			Block struct {
				Type string `json:"type"`
			} `json:"content_block"`
			Delta struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			} `json:"delta"`
		}
		_ = json.Unmarshal([]byte(ev.Data), &d)
		switch ev.Event {
		case "content_block_start":
			blockTypes[d.Index] = d.Block.Type
		case "content_block_delta":
			switch d.Delta.Type {
			case "thinking_delta":
				if blockTypes[d.Index] != "thinking" {
					t.Errorf("thinking_delta in %q block", blockTypes[d.Index])
				}
				thinking.WriteString(d.Delta.Thinking)
			case "text_delta":
				if blockTypes[d.Index] != "text" {
					t.Errorf("text_delta in %q block", blockTypes[d.Index])
				}
				text.WriteString(d.Delta.Text)
			}
		}
	}
	if thinking.String() != "1. design the thing" || text.String() != "final answer" {
		t.Errorf("thinking=%q text=%q", thinking.String(), text.String())
	}
	if blockTypes[0] != "thinking" || blockTypes[1] != "text" {
		t.Errorf("block layout = %v", blockTypes)
	}
	want := "message_start,content_block_start,content_block_delta,content_block_delta,content_block_stop," +
		"content_block_start,content_block_delta,content_block_delta,content_block_stop,message_delta,message_stop"
	if got := strings.Join(names, ","); got != want {
		t.Errorf("events:\n got %s\nwant %s", got, want)
	}
}

func TestSwarmPipelineAnthropicNonStreaming(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:review")
	rec := servePipeline(t, cfg, swarmRequest{Anthropic: true}, newFakeRunner(),
		httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	var res struct {
		Type       string `json:"type"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Type != "message" || res.Model != "swarm:review" || res.StopReason != "end_turn" || len(res.Content) != 2 {
		t.Fatalf("bad message: %s", rec.Body.String())
	}
	if res.Content[0].Type != "thinking" || res.Content[0].Thinking != "1. design the thing" ||
		res.Content[1].Type != "text" || res.Content[1].Text != "final answer" {
		t.Errorf("content = %+v", res.Content)
	}
}

func TestSwarmPipelineFallbackWhenStage1Fails(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	for _, stream := range []bool{true, false} {
		runner := newFakeRunner()
		runner.failFor = map[string]func(*Account) agyStreamOutcome{"gemini-3.8-flash-high": failEOF("boom")}
		rec := servePipeline(t, cfg, swarmRequest{Stream: stream}, runner, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "final") || !strings.Contains(body, "answer") {
			t.Fatalf("stream=%v: request must still succeed: %d %s", stream, rec.Code, body)
		}
		if strings.Contains(body, "Antigravity Error") {
			t.Errorf("stream=%v: fallback must not surface an error: %s", stream, body)
		}
		if !strings.Contains(body, "continu") || !strings.Contains(body, "reasoning_content") {
			t.Errorf("stream=%v: fallback note missing from reasoning: %s", stream, body)
		}
		// stage 1 attempted (with one retry), then stage 2 once with the ORIGINAL conversation.
		last := runner.calls[len(runner.calls)-1]
		if last.Model != "claude-sonnet-5-5-high" || last.Prompt != swarmConv {
			t.Errorf("stream=%v: stage 2 must run on the original prompt, got model=%s prompt=%q", stream, last.Model, last.Prompt)
		}
		if strings.Contains(last.Prompt, "architect_plan") {
			t.Errorf("stream=%v: no plan expected in fallback prompt", stream)
		}
	}
}

func TestSwarmPipelineFallbackWhenStage1Empty(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	runner := newFakeRunner()
	runner.plan = []string{"  \n"}
	rec := servePipeline(t, cfg, swarmRequest{}, runner, nil)
	if !strings.Contains(rec.Body.String(), "final answer") {
		t.Fatalf("body: %s", rec.Body.String())
	}
	if last := runner.calls[len(runner.calls)-1]; last.Prompt != swarmConv {
		t.Errorf("whitespace-only plan must trigger fallback, prompt=%q", last.Prompt)
	}
}

func TestSwarmPipelineStage2FailureSurfacesError(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")

	runner := newFakeRunner()
	runner.failFor = map[string]func(*Account) agyStreamOutcome{"claude-sonnet-5-5-high": failEOF("kaput")}
	rec := servePipeline(t, cfg, swarmRequest{Stream: true}, runner, nil)
	if !strings.Contains(rec.Body.String(), "Antigravity Error") || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Errorf("streaming error must be reported and terminated: %s", rec.Body.String())
	}

	rec = servePipeline(t, cfg, swarmRequest{}, runner, nil)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "AGY Error") {
		t.Errorf("non-stream openai: %d %s", rec.Code, rec.Body.String())
	}

	rec = servePipeline(t, cfg, swarmRequest{Anthropic: true}, runner, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Errorf("non-stream anthropic: %d %s", rec.Code, rec.Body.String())
	}

	rec = servePipeline(t, cfg, swarmRequest{Anthropic: true, Stream: true}, runner, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	if !strings.Contains(rec.Body.String(), "event: error") {
		t.Errorf("stream anthropic: %s", rec.Body.String())
	}
}

func TestSwarmPipelineQuotaReturns429WhenNoAccountLeft(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "solo"), 0o755)
	pool := NewAccountPool(root)
	pool.Discover()
	orig := accountPool
	accountPool = pool
	t.Cleanup(func() { accountPool = orig })

	runner := newFakeRunner()
	quota := failEOF("Error: RESOURCE_EXHAUSTED: quota exceeded (429)")
	runner.failFor = map[string]func(*Account) agyStreamOutcome{"claude-sonnet-5-5-high": quota, "gemini-3.8-flash-high": quota}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req = req.WithContext(withAccount(req.Context(), pool.Get("solo")))
	rec := servePipeline(t, cfg, swarmRequest{}, runner, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("want 429, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSwarmPipelineAccountFailoverAcrossStages(t *testing.T) {
	cfg := testSwarmCfg(t, "swarm:pair")
	root := t.TempDir()
	for _, n := range []string{"a", "b"} {
		_ = os.MkdirAll(filepath.Join(root, n), 0o755)
	}
	pool := NewAccountPool(root)
	pool.Discover()
	orig := accountPool
	accountPool = pool
	t.Cleanup(func() { accountPool = orig })

	runner := newFakeRunner()
	// Account "a" is out of quota for every model.
	quotaOnA := func(a *Account) agyStreamOutcome {
		if accountName(a) == "a" {
			return agyStreamOutcome{StopReason: agyStopEOF, WaitErr: errors.New("exit status 1"), Stderr: "RESOURCE_EXHAUSTED: quota exceeded"}
		}
		return agyStreamOutcome{}
	}
	runner.failFor = map[string]func(*Account) agyStreamOutcome{"gemini-3.8-flash-high": quotaOnA, "claude-sonnet-5-5-high": quotaOnA}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req = req.WithContext(withAccount(req.Context(), pool.Get("a")))
	rec := servePipeline(t, cfg, swarmRequest{}, runner, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "final answer") {
		t.Fatalf("failover must recover: %d %s", rec.Code, rec.Body.String())
	}
	if pool.Get("a").Available() {
		t.Error("account a must be parked after the quota error")
	}
	// Stage 1 tried on a (failed) then b; stage 2 must go straight to b.
	var s1, s2 []string
	for _, c := range runner.calls {
		if c.Model == "gemini-3.8-flash-high" {
			s1 = append(s1, c.Acct)
		} else {
			s2 = append(s2, c.Acct)
		}
	}
	if strings.Join(s1, ",") != "a,b" || strings.Join(s2, ",") != "b" {
		t.Errorf("stage1 accounts=%v stage2 accounts=%v", s1, s2)
	}
}

func TestSwarmPipelineClientCancelSkipsStage2(t *testing.T) {
	stubSwarmCleanup(t)
	cfg := testSwarmCfg(t, "swarm:pair")
	ctx, cancel := context.WithCancel(context.Background())
	runner := newFakeRunner()
	run := func(c context.Context, a *Account, model, prompt string, on func(string)) agyStreamOutcome {
		out := runner.run(c, a, model, prompt, on)
		cancel() // client disconnects right after stage 1
		return out
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	runSwarmPipeline(ctx, rec, req, cfg, swarmRequest{Conversation: swarmConv}, run)
	if got := runner.modelsCalled(); len(got) != 1 {
		t.Errorf("stage 2 must not run after cancellation, calls=%v", got)
	}
}

// --- end to end through the HTTP handlers with a fake agy binary ---

func writeSwarmFakeAgy(t *testing.T, dir string, failModel string) (bin, logFile string) {
	t.Helper()
	logFile = filepath.Join(dir, "swarm-calls.log")
	bin = filepath.Join(dir, "fake-agy-swarm.sh")
	script := `#!/bin/bash
in=$(cat)
model=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--model" ]; then model="$a"; fi
  prev="$a"
done
plan=no
case "$in" in *"<architect_plan>"*|*"<implementer_draft>"*) plan=yes;; esac
echo "$model plan=$plan" >> ` + logFile + `
if [ "$model" = "` + failModel + `" ]; then
  echo "kaboom" >&2
  exit 1
fi
text="from $model plan=$plan"
echo '{"event":"init","conversation_id":"conv-'$model'"}'
echo '{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"'"$text"'"}}'
echo '{"event":"result","result":{"conversation_id":"conv-'$model'","status":"SUCCESS","response":"'"$text"'"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logFile
}

func withSwarmFakeAgy(t *testing.T, failModel string) (logFile string) {
	t.Helper()
	stubSwarmCleanup(t)
	dir := t.TempDir()
	bin, logFile := writeSwarmFakeAgy(t, dir, failModel)
	origBin, origWS, origPool := agyBin, workspaceDir, accountPool
	agyBin, workspaceDir = bin, filepath.Join(dir, "ws")
	_ = os.MkdirAll(workspaceDir, 0o755)
	accountPool = NewAccountPool(filepath.Join(dir, "no-profiles"))
	t.Cleanup(func() { agyBin, workspaceDir, accountPool = origBin, origWS, origPool })
	return logFile
}

func readLog(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestSwarmEndToEndChatCompletions(t *testing.T) {
	logFile := withSwarmFakeAgy(t, "")
	body := `{"model":"swarm:pair","messages":[{"role":"user","content":"write a cache"}],"stream":false}`
	rec := httptest.NewRecorder()
	handleChatCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var raw map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	msg := raw["choices"].([]interface{})[0].(map[string]interface{})["message"].(map[string]interface{})
	if msg["content"] != "from claude-sonnet-5-5-high plan=yes" {
		t.Errorf("content = %v", msg["content"])
	}
	if msg["reasoning_content"] != "from gemini-3.8-flash-high plan=no" {
		t.Errorf("reasoning_content = %v", msg["reasoning_content"])
	}
	calls := readLog(t, logFile)
	if len(calls) != 2 || calls[0] != "gemini-3.8-flash-high plan=no" || calls[1] != "claude-sonnet-5-5-high plan=yes" {
		t.Errorf("agy calls = %v", calls)
	}
}

func TestSwarmEndToEndAnthropicStreamingReview(t *testing.T) {
	withSwarmFakeAgy(t, "")
	body := `{"model":"swarm:review","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"review me"}]}`
	rec := httptest.NewRecorder()
	handleAnthropicMessages(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	out := rec.Body.String()
	if !strings.Contains(out, `"thinking":"from claude-sonnet-5-5-high plan=no","type":"thinking_delta"`) ||
		!strings.Contains(out, `"text":"from gemini-4-argon-high plan=yes","type":"text_delta"`) {
		t.Fatalf("unexpected stream:\n%s", out)
	}
}

func TestSwarmEndToEndFallbackWhenStage1Crashes(t *testing.T) {
	logFile := withSwarmFakeAgy(t, "gemini-3.8-flash-high")
	body := `{"model":"swarm:code","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	handleChatCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	out := rec.Body.String()
	if !strings.Contains(out, "from claude-sonnet-5-5-high plan=no") || strings.Contains(out, "Antigravity Error") {
		t.Fatalf("expected graceful fallback:\n%s", out)
	}
	calls := readLog(t, logFile)
	if calls[len(calls)-1] != "claude-sonnet-5-5-high plan=no" {
		t.Errorf("agy calls = %v", calls)
	}
}

func TestSwarmToolRequestsBypassPipeline(t *testing.T) {
	logFile := withSwarmFakeAgy(t, "")
	body := `{"model":"swarm:pair","stream":false,"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`
	rec := httptest.NewRecorder()
	handleChatCompletions(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	calls := readLog(t, logFile)
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "claude-sonnet-5-5-high") {
		t.Errorf("tool-calling requests must run only the stage 2 model, calls=%v", calls)
	}
}
