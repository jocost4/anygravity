package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mkProfiles(t *testing.T, names ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(root, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestAccountPoolDiscover(t *testing.T) {
	root := mkProfiles(t, "ultra2", "ultra1", ".hidden", "bad name")
	_ = os.WriteFile(filepath.Join(root, "afile"), []byte("x"), 0o644)

	p := NewAccountPool(root)
	if p.Enabled() {
		t.Fatal("pool must be disabled before discovery")
	}
	added, removed := p.Discover()
	if len(added) != 2 || len(removed) != 0 || added[0] != "ultra1" || added[1] != "ultra2" {
		t.Fatalf("added=%v removed=%v", added, removed)
	}
	a := p.Get("ultra1")
	if a == nil || a.HomeDir != filepath.Join(root, "ultra1") || a.RemainingFraction != -1 {
		t.Fatalf("bad account: %+v", a)
	}
	a.MarkQuotaExceeded(time.Hour, "test")

	_ = os.MkdirAll(filepath.Join(root, "ultra3"), 0o755)
	_ = os.RemoveAll(filepath.Join(root, "ultra2"))
	added, removed = p.Discover()
	if len(added) != 1 || added[0] != "ultra3" || len(removed) != 1 || removed[0] != "ultra2" {
		t.Fatalf("rescan added=%v removed=%v", added, removed)
	}
	if p.Get("ultra1") != a || a.Available() {
		t.Fatal("rescan must keep existing account state")
	}

	if empty := NewAccountPool(filepath.Join(root, "missing")); func() bool { empty.Discover(); return empty.Enabled() }() {
		t.Fatal("missing profiles dir must mean legacy mode")
	}

	t.Setenv("ANYGRAVITY_DISABLE_POOL", "1")
	pDisabled := NewAccountPool(root)
	pDisabled.Discover()
	if pDisabled.Enabled() {
		t.Fatal("pool must be disabled when ANYGRAVITY_DISABLE_POOL=1")
	}
}

func TestAccountPoolNextAvailable(t *testing.T) {
	p := NewAccountPool(mkProfiles(t, "a", "b", "c"))
	p.Discover()

	var seq []string
	for i := 0; i < 4; i++ {
		seq = append(seq, p.NextAvailable().Name)
	}
	if strings.Join(seq, "") != "abca" {
		t.Fatalf("round robin = %v", seq)
	}

	p.Get("b").MarkQuotaExceeded(time.Hour, "q")
	seq = nil
	for i := 0; i < 4; i++ {
		seq = append(seq, p.NextAvailable().Name)
	}
	for _, n := range seq {
		if n == "b" {
			t.Fatalf("exhausted account selected: %v", seq)
		}
	}
	if got := p.NextAvailable("a", "c"); got != nil {
		t.Fatalf("expected nil with all healthy excluded, got %s", got.Name)
	}
	p.Get("a").MarkQuotaExceeded(2*time.Hour, "q")
	p.Get("c").MarkQuotaExceeded(3*time.Hour, "q")
	if p.NextAvailable() != nil {
		t.Fatal("all exhausted must return nil")
	}
	if got := p.SoonestAvailable(); got == nil || got.Name != "b" {
		t.Fatalf("soonest = %+v", got)
	}
}

func TestAccountExpiredCooldownIsAvailable(t *testing.T) {
	a := newAccount("x", t.TempDir())
	a.QuotaExceededUntil = time.Now().Add(-time.Second)
	if !a.Available() {
		t.Fatal("expired cooldown must be available")
	}
}

func TestAgyEnvFor(t *testing.T) {
	t.Setenv("HOME", "/real/home")
	t.Setenv("XDG_CONFIG_HOME", "/real/home/.config")
	t.Setenv("PATH", "/usr/bin")

	legacy := agyEnvFor(nil)
	if !containsEnv(legacy, "PATH=/real/home/.local/bin:/usr/bin") || !containsEnv(legacy, "XDG_CONFIG_HOME=/real/home/.config") {
		t.Fatalf("legacy env altered: %v", legacy)
	}

	acct := newAccount("ultra1", "/profiles/ultra1")
	env := agyEnvFor(acct)
	homes, paths := 0, 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			homes++
			if kv != "HOME=/profiles/ultra1" {
				t.Fatalf("HOME = %s", kv)
			}
		}
		if strings.HasPrefix(kv, "PATH=") {
			paths++
			if kv != "PATH=/real/home/.local/bin:/usr/bin" {
				t.Fatalf("PATH = %s", kv)
			}
		}
		if strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			t.Fatal("XDG_CONFIG_HOME must not leak into a profile")
		}
	}
	if homes != 1 || paths != 1 {
		t.Fatalf("expected exactly one HOME and PATH, got %d/%d", homes, paths)
	}

	cmd := newAgyCmdFor(acct, []string{"--x"})
	if cmd.Dir != workspaceDir || !containsEnv(cmd.Env, "HOME=/profiles/ultra1") {
		t.Fatalf("cmd dir=%q env ok=%v", cmd.Dir, containsEnv(cmd.Env, "HOME=/profiles/ultra1"))
	}
}

func containsEnv(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

func TestClassifyAccountFailure(t *testing.T) {
	cases := []struct {
		in   string
		kind string
	}{
		{"Error: RESOURCE_EXHAUSTED: Quota exceeded for model", "quota"},
		{"HTTP 429 Too Many Requests", "quota"},
		{"you have hit your usage limit", "quota"},
		{"Please sign in to continue", "auth"},
		{"invalid_grant: token expired", "auth"},
		{"exit status 1: something else broke", ""},
		{"", ""},
	}
	for _, c := range cases {
		if kind, d := classifyAccountFailure(c.in); kind != c.kind || (kind != "" && d <= 0) {
			t.Errorf("classify(%q) = %q, %s", c.in, kind, d)
		}
	}
	if _, d := classifyAccountFailure("Quota exceeded. Your quota will reset in 2h 15m"); d != 2*time.Hour+15*time.Minute {
		t.Errorf("retry hint cooldown = %s", d)
	}
	if _, d := classifyAccountFailure("rate limit, retry in 5 seconds"); d != time.Minute {
		t.Errorf("short hint must clamp to 1m, got %s", d)
	}
	t.Setenv("ANYGRAVITY_QUOTA_COOLDOWN", "7m")
	if _, d := classifyAccountFailure("quota exceeded"); d != 7*time.Minute {
		t.Errorf("env cooldown = %s", d)
	}
}

func TestStreamAccountFailureIgnoresNormalAnswers(t *testing.T) {
	ok := agyStreamOutcome{SawText: true, ResultReceived: true, ResultStatus: "SUCCESS", Stderr: "quota"}
	if k, _, _ := ok.accountFailure(); k != "" {
		t.Fatal("answer with text must never trigger failover")
	}
	bad := agyStreamOutcome{Stderr: "rate limit exceeded"}
	if k, _, _ := bad.accountFailure(); k != "quota" {
		t.Fatal("empty run with rate limit stderr must be quota")
	}
}

func TestSelectForRequestAccountAffinity(t *testing.T) {
	root := mkProfiles(t, "a", "b")
	p := NewAccountPool(root)
	p.Discover()
	a, b := p.Get("a"), p.Get("b")
	_ = os.MkdirAll(filepath.Join(a.HomeDir, ".gemini/antigravity-cli/brain/conv-a"), 0o755)

	// Session bound to a healthy account keeps it (delta allowed).
	st := &SessionState{ConvID: "conv-a", Account: "a"}
	acct, state, conv := p.SelectForRequest(st, "conv-a")
	if acct != a || state != st || conv != "conv-a" {
		t.Fatalf("affinity broken: %v %v %q", accountName(acct), state, conv)
	}

	// Owner exhausted: state and conversation must be dropped, other account used.
	a.MarkQuotaExceeded(time.Hour, "q")
	acct, state, conv = p.SelectForRequest(st, "conv-a")
	if acct != b || state != nil || conv != "" {
		t.Fatalf("failover must drop session: %v %v %q", accountName(acct), state, conv)
	}

	// Legacy session (no account) cannot be continued in pool mode.
	a.mu.Lock()
	a.QuotaExceededUntil = time.Time{}
	a.mu.Unlock()
	acct, state, _ = p.SelectForRequest(&SessionState{ConvID: "old"}, "")
	if acct == nil || state != nil {
		t.Fatalf("legacy session must be dropped: %v %v", accountName(acct), state)
	}

	// X-Conversation-Id routes to the owning account; unknown IDs are discarded.
	acct, _, conv = p.SelectForRequest(nil, "conv-a")
	if acct != a || conv != "conv-a" {
		t.Fatalf("conv owner routing: %v %q", accountName(acct), conv)
	}
	_, _, conv = p.SelectForRequest(nil, "nobody-has-this")
	if conv != "" {
		t.Fatal("unknown conversation must be discarded")
	}
	if a.HasConversation("../../etc") {
		t.Fatal("path traversal must be rejected")
	}
}

func TestApplyUsage(t *testing.T) {
	a := newAccount("x", t.TempDir())
	reset := time.Now().Add(3 * time.Hour).UTC().Format(time.RFC3339)
	a.applyUsage([]AgyUsageGroup{{Name: "Gemini", Buckets: []AgyUsageBucket{
		{Window: "5h", RemainingFraction: 0.4, ResetTime: reset},
		{Window: "weekly", RemainingFraction: 0.9, ResetTime: reset},
	}}})
	if a.RemainingFraction != 0.4 || !a.Available() {
		t.Fatalf("remaining=%v available=%v", a.RemainingFraction, a.Available())
	}
	a.applyUsage([]AgyUsageGroup{{Name: "Gemini", Buckets: []AgyUsageBucket{
		{Window: "5h", RemainingFraction: 0, ResetTime: reset},
	}}})
	if a.Available() || a.RemainingFraction != 0 {
		t.Fatalf("exhausted usage must park the account (remaining=%v)", a.RemainingFraction)
	}
	st := a.Status()
	if st.Available || st.QuotaExceededUntil == nil || st.RemainingFraction == nil {
		t.Fatalf("status = %+v", st)
	}
}

// writeFakeAgy installs a fake agy that reports a quota error for HOME=.../a and a
// normal answer otherwise, logging "HOME|args" per invocation.
func writeFakeAgy(t *testing.T, dir string) (bin, logFile string) {
	t.Helper()
	logFile = filepath.Join(dir, "calls.log")
	bin = filepath.Join(dir, "fake-agy.sh")
	script := `#!/bin/bash
cat >/dev/null
echo "$HOME|$*" >> ` + logFile + `
case "$HOME" in
  */a)
    echo "Error: RESOURCE_EXHAUSTED: quota exceeded (429)" >&2
    exit 1;;
esac
case "$*" in
  *stream-json*)
    echo '{"event":"init","conversation_id":"conv-b"}'
    echo '{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"hello from b"}}'
    echo '{"event":"result","result":{"conversation_id":"conv-b","status":"SUCCESS","response":"hello from b"}}'
    ;;
  *)
    echo '{"conversation_id":"conv-b","status":"SUCCESS","response":"hello from b","conversation":"conv-b"}'
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logFile
}

func setupFailoverEnv(t *testing.T) (pool *AccountPool, logFile string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "profiles")
	for _, n := range []string{"a", "b"} {
		_ = os.MkdirAll(filepath.Join(root, n), 0o755)
	}
	bin, logFile := writeFakeAgy(t, dir)
	origBin, origWS, origPool := agyBin, workspaceDir, accountPool
	agyBin, workspaceDir = bin, filepath.Join(dir, "ws")
	_ = os.MkdirAll(workspaceDir, 0o755)
	pool = NewAccountPool(root)
	pool.Discover()
	accountPool = pool
	globalSessions.mu.Lock()
	origSessions := globalSessions.sessions
	globalSessions.sessions = map[string]*SessionState{}
	globalSessions.mu.Unlock()
	t.Cleanup(func() {
		agyBin, workspaceDir, accountPool = origBin, origWS, origPool
		globalSessions.mu.Lock()
		globalSessions.sessions = origSessions
		globalSessions.mu.Unlock()
	})
	// Conversation conv-a belongs to account a only.
	_ = os.MkdirAll(filepath.Join(root, "a", ".gemini/antigravity-cli/brain/conv-a"), 0o755)
	return pool, logFile
}

func TestQuotaFailoverNonStreaming(t *testing.T) {
	pool, logFile := setupFailoverEnv(t)

	body := `{"messages":[{"role":"user","content":"hi"}],"stream":false}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Conversation-Id", "conv-a")
	rec := httptest.NewRecorder()
	handleChatCompletions(rec, req)

	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "hello from b") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if pool.Get("a").Available() {
		t.Fatal("account a must be parked after quota error")
	}
	calls := readLines(t, logFile)
	if len(calls) != 2 || !strings.HasPrefix(calls[0], pool.Get("a").HomeDir+"|") || !strings.HasPrefix(calls[1], pool.Get("b").HomeDir+"|") {
		t.Fatalf("calls = %v", calls)
	}
	if !strings.Contains(calls[0], "--conversation conv-a") {
		t.Fatalf("first call should resume conv-a on its owner: %s", calls[0])
	}
	if strings.Contains(calls[1], "--conversation") {
		t.Fatalf("conversation of another account leaked into failover: %s", calls[1])
	}
}

func TestQuotaFailoverStreaming(t *testing.T) {
	pool, logFile := setupFailoverEnv(t)

	body := `{"messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Conversation-Id", "conv-a")
	rec := httptest.NewRecorder()
	handleChatCompletions(rec, req)

	out := rec.Body.String()
	if !strings.Contains(out, "hello from b") || !strings.Contains(out, "[DONE]") || strings.Contains(out, "Antigravity Error") {
		t.Fatalf("stream body = %s", out)
	}
	calls := readLines(t, logFile)
	if len(calls) != 2 || strings.Contains(calls[1], "--conversation") || !strings.HasPrefix(calls[1], pool.Get("b").HomeDir+"|") {
		t.Fatalf("calls = %v", calls)
	}
	if pool.Get("a").Available() {
		t.Fatal("account a must be parked")
	}
}

func TestQuotaAllAccountsExhaustedNonStreaming(t *testing.T) {
	pool, _ := setupFailoverEnv(t)
	// Make b fail too by pointing it at a script that always reports quota.
	bad := filepath.Join(t.TempDir(), "bad-agy.sh")
	_ = os.WriteFile(bad, []byte("#!/bin/bash\ncat >/dev/null\necho 'quota exceeded' >&2\nexit 1\n"), 0o755)
	agyBin = bad

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	handleChatCompletions(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if pool.NextAvailable() != nil {
		t.Fatal("both accounts must be parked")
	}
}

func TestAccountsEndpoint(t *testing.T) {
	pool, _ := setupFailoverEnv(t)
	pool.Get("a").MarkQuotaExceeded(time.Hour, "quota: test")
	pool.Get("a").applyUsage([]AgyUsageGroup{{Name: "G", Buckets: []AgyUsageBucket{{Window: "5h", RemainingFraction: 0.25}}}})
	pool.Get("b").applyUsage([]AgyUsageGroup{{Name: "G", Buckets: []AgyUsageBucket{{Window: "5h", RemainingFraction: 0.75}}}})

	rec := httptest.NewRecorder()
	handleAccounts(rec, httptest.NewRequest(http.MethodGet, "/v1/accounts", nil))
	var res struct {
		Mode     string          `json:"mode"`
		Accounts []AccountStatus `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("%v: %s", err, rec.Body.String())
	}
	if res.Mode != "pool" || len(res.Accounts) != 2 {
		t.Fatalf("res = %+v", res)
	}
	if res.Accounts[0].Available || res.Accounts[0].RemainingFraction == nil || *res.Accounts[0].RemainingFraction != 0.25 ||
		!res.Accounts[1].Available || *res.Accounts[1].RemainingFraction != 0.75 {
		t.Fatalf("accounts = %+v", res.Accounts)
	}
}

func TestLegacyModeWithoutProfiles(t *testing.T) {
	orig := accountPool
	accountPool = NewAccountPool(filepath.Join(t.TempDir(), "none"))
	accountPool.Discover()
	defer func() { accountPool = orig }()

	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	r2, st, conv := selectAccountForRequest(req, &SessionState{ConvID: "c", Account: ""}, "hdr")
	if r2 != req || st == nil || conv != "hdr" || accountFromContext(r2.Context()) != nil {
		t.Fatal("legacy mode must leave request, session and conversation untouched")
	}
	if maxExecAttempts(nil) != 2 {
		t.Fatal("legacy attempt budget must stay 2")
	}
	if got := agyEnvFor(nil); len(got) != len(agyEnv()) {
		t.Fatal("legacy env must be unchanged")
	}
	rec := httptest.NewRecorder()
	handleAccounts(rec, httptest.NewRequest(http.MethodGet, "/v1/accounts", nil))
	if !strings.Contains(rec.Body.String(), `"mode":"legacy"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestQuotaFailoverAnthropic(t *testing.T) {
	for _, stream := range []string{"false", "true"} {
		pool, logFile := setupFailoverEnv(t)
		body := `{"model":"x","max_tokens":10,"stream":` + stream + `,"messages":[{"role":"user","content":"hi"}]}`
		rec := httptest.NewRecorder()
		handleAnthropicMessages(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if !strings.Contains(rec.Body.String(), "hello from b") || rec.Code != 200 {
			t.Fatalf("stream=%s code=%d body=%s", stream, rec.Code, rec.Body.String())
		}
		calls := readLines(t, logFile)
		if len(calls) != 2 || !strings.HasPrefix(calls[1], pool.Get("b").HomeDir+"|") || pool.Get("a").Available() {
			t.Fatalf("stream=%s calls=%v", stream, calls)
		}
	}
}
