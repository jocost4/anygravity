package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// -----------------------------------------------------------------------------
// Constants & Configuration
// -----------------------------------------------------------------------------
const (
	DefaultHost    = "127.0.0.1"
	DefaultPort    = "20130"
	Version        = "4.0-anygravity"
	DefaultTimeout = 180 * time.Second
	StreamTimeout  = 600 * time.Second
)

// noLocalExecReminder is repeated in every prompt variant (GEMINI.md, tools prompt,
// anchor reminder and delta reminder) because in delta mode the model only sees the
// per-turn reminder, not the original [AVAILABLE TOOLS] block.
const noLocalExecReminder = "- You are an external completion model. You do NOT have terminal access. " +
	"NEVER attempt to execute bash commands, scripts, or local CLI calls like 'agy' to create subagents. " +
	"When asked to delegate or run subagents, choose strictly from [AVAILABLE TOOLS] (e.g. 'delegate_task' or client tools)."

// envDuration reads a Go duration (e.g. "15s") or a plain number of seconds from env.
func envDuration(name string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

// Streaming watchdog tunables. Package-level vars so tests can shrink them.
var (
	// Max silence on agy stdout once the model is mid-response (an agent_response step
	// is streaming text) or while a <tool_call> is being buffered.
	streamIdleTimeout = envDuration("ANYGRAVITY_STREAM_IDLE_TIMEOUT", 15*time.Second)
	// Max silence before the response started / between agent steps (covers time-to-
	// first-token on huge contexts and the re-generation after a denied native tool).
	streamFirstOutputTimeout = envDuration("ANYGRAVITY_STREAM_FIRST_OUTPUT_TIMEOUT", 120*time.Second)
	// After step_update{step_type:agent_response,state:DONE}, how long to wait for the
	// "result" event before finalizing the turn ourselves.
	agentDoneGrace = envDuration("ANYGRAVITY_AGENT_DONE_GRACE", 1500*time.Millisecond)
	// After "result", how long agy may linger before its process group is terminated.
	agyResultExitGrace = 500 * time.Millisecond
	// After stdout EOF, how long agy may take to exit on its own.
	agyEOFExitGrace = 2 * time.Second
	// SIGTERM -> SIGKILL escalation delay for the agy process group.
	agyTermGrace = 1500 * time.Millisecond
)

// utf8Head returns at most n bytes of s without splitting a UTF-8 sequence.
// Byte-slicing multi-byte runes produced invalid UTF-8 prompts, which agy fails to
// serialize ("string field contains invalid UTF-8") and then hangs silently.
func utf8Head(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// utf8Tail returns at most the last n bytes of s without splitting a UTF-8 sequence.
func utf8Tail(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// sanitizePromptUTF8 guarantees the prompt piped into agy is valid UTF-8.
func sanitizePromptUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// limitedBuffer is a goroutine-safe writer that keeps only the first max bytes.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func agyEnv() []string {
	return append(os.Environ(), "PATH="+filepath.Join(os.Getenv("HOME"), ".local/bin")+":"+os.Getenv("PATH"))
}

// agyEnvFor returns the environment agy runs under. With a nil account it is the
// legacy single-account environment (machine default $HOME). With an account, HOME is
// replaced by the profile directory so agy uses that account's credentials, config and
// brain/conversation store; XDG base dirs are dropped so they cannot leak the default
// account's state into the profile. PATH still points at the real ~/.local/bin.
func agyEnvFor(acct *Account) []string {
	if acct == nil {
		return agyEnv()
	}
	realHome := os.Getenv("HOME")
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "HOME="), strings.HasPrefix(kv, "PATH="),
			strings.HasPrefix(kv, "XDG_CONFIG_HOME="), strings.HasPrefix(kv, "XDG_DATA_HOME="),
			strings.HasPrefix(kv, "XDG_STATE_HOME="), strings.HasPrefix(kv, "XDG_CACHE_HOME="):
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+acct.HomeDir,
		"PATH="+filepath.Join(realHome, ".local/bin")+":"+os.Getenv("PATH"),
	)
	return env
}

// newAgyCmd builds an agy command for the legacy (default account) environment.
func newAgyCmd(args []string) *exec.Cmd { return newAgyCmdFor(nil, args) }

// newAgyCmdFor builds an agy command that runs in its own process group, so the whole
// tree (agy + MCP servers + language servers + anything it spawned) can be signalled.
// When acct is non-nil it runs under that account's isolated HOME.
func newAgyCmdFor(acct *Account, args []string) *exec.Cmd {
	cmd := exec.Command(agyBin, args...)
	cmd.Dir = workspaceDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = agyEnvFor(acct)
	// Bound Wait() if a grandchild that escaped the group keeps stdout/stderr open.
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// reapProcessGroup waits for a started command to exit. If it has not exited within
// naturalGrace, the whole process group gets SIGTERM, then SIGKILL after termGrace.
// Finally any surviving group members are swept with SIGKILL. Always returns after
// the leader has been reaped, so no zombie or orphaned agy is left behind.
func reapProcessGroup(cmd *exec.Cmd, naturalGrace, termGrace time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pgid := cmd.Process.Pid
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var err error
	exited := false
	if naturalGrace > 0 {
		select {
		case err = <-waitCh:
			exited = true
		case <-time.After(naturalGrace):
		}
	}
	if !exited {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case err = <-waitCh:
		case <-time.After(termGrace):
			log.Printf("[Proxy] agy process group %d ignored SIGTERM for %s; sending SIGKILL", pgid, termGrace)
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			err = <-waitCh
		}
	}
	// Sweep leftovers (MCP servers, language servers, sub-processes) sharing the group.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	return err
}

// toolStreamFilter implements the sliding-window <tool_call> marker detection used
// while streaming: plain text is released immediately, a possible marker prefix is
// held back, and once a full marker is seen everything else is buffered.
type toolStreamFilter struct {
	pending   strings.Builder
	buffering bool
}

var toolStreamMarkers = []string{"<tool_call>", "<function_call>", "call:default_api:", "```tool_call"}

func (f *toolStreamFilter) Reset() {
	f.pending.Reset()
	f.buffering = false
}

func (f *toolStreamFilter) Buffering() bool { return f.buffering }

// Feed consumes a delta and returns the text that is safe to stream now.
func (f *toolStreamFilter) Feed(delta string) string {
	if f.buffering || delta == "" {
		return ""
	}
	f.pending.WriteString(delta)
	pending := f.pending.String()

	toolMarkerIdx := -1
	maxMarkerLen := 0
	for _, m := range toolStreamMarkers {
		if len(m) > maxMarkerLen {
			maxMarkerLen = len(m)
		}
		if idx := strings.Index(pending, m); idx != -1 && (toolMarkerIdx == -1 || idx < toolMarkerIdx) {
			toolMarkerIdx = idx
		}
	}
	if toolMarkerIdx != -1 {
		f.buffering = true
		f.pending.Reset()
		return pending[:toolMarkerIdx]
	}

	splitIdx := len(pending)
	maxK := len(pending)
	if maxK > maxMarkerLen {
		maxK = maxMarkerLen
	}
	for k := maxK; k > 0 && splitIdx == len(pending); k-- {
		suffix := pending[len(pending)-k:]
		for _, m := range toolStreamMarkers {
			if strings.HasPrefix(m, suffix) {
				splitIdx = len(pending) - k
				break
			}
		}
	}
	f.pending.Reset()
	f.pending.WriteString(pending[splitIdx:])
	return pending[:splitIdx]
}

// Flush releases held-back text when no tool call is being buffered.
func (f *toolStreamFilter) Flush() string {
	if f.buffering {
		return ""
	}
	s := f.pending.String()
	f.pending.Reset()
	return s
}

// Stop reasons reported by runAgyStream.
const (
	agyStopResult        = "result"               // agy emitted its final "result" event
	agyStopEOF           = "eof"                  // agy closed stdout / exited by itself
	agyStopAgentDone     = "agent_done"           // agent_response DONE, no result within grace
	agyStopAgentDoneTool = "agent_done_tool_call" // same, with a <tool_call> buffered
	agyStopIdle          = "idle_timeout"         // stdout silent mid-response / while buffering a tool call
	agyStopFirstOutput   = "first_output_timeout" // stdout silent before/between responses
	agyStopDeadline      = "deadline"             // absolute StreamTimeout reached
	agyStopCanceled      = "canceled"             // client disconnected
	agyStopStartError    = "start_error"
)

type agyStreamHooks struct {
	// OnTextDelta receives every text_delta, synchronously, in the caller goroutine.
	OnTextDelta func(delta string)
	// IsBufferingTool reports whether the caller is currently holding back a tool call.
	IsBufferingTool func() bool
}

type agyStreamOutcome struct {
	ConvID         string
	ResultReceived bool
	ResultStatus   string
	ResultResponse string
	SawText        bool
	GotStdout      bool
	StopReason     string
	WaitErr        error
	StartErr       error
	Stderr         string
	Elapsed        time.Duration
	IdleFor        time.Duration
}

// watchdogStopped reports whether the run was ended by Anygravity (not by agy itself).
func (o agyStreamOutcome) watchdogStopped() bool {
	switch o.StopReason {
	case agyStopIdle, agyStopFirstOutput, agyStopDeadline, agyStopAgentDone, agyStopAgentDoneTool:
		return true
	}
	return false
}

// retryable: only fast, self-inflicted agy failures (process exited with an error and
// produced nothing). Watchdog/timeout/cancel stops are NEVER retried, because a retry
// re-sends the whole (possibly 300k+ token) context and can loop for many minutes.
func (o agyStreamOutcome) retryable() bool {
	return o.StopReason == agyStopEOF && o.WaitErr != nil && !o.ResultReceived && !o.SawText
}

// failureMessage builds a human-readable explanation for an empty/failed turn.
func (o agyStreamOutcome) failureMessage() string {
	detail := strings.TrimSpace(o.Stderr)
	if len(detail) > 600 {
		detail = utf8Tail(detail, 600)
	}
	var msg string
	switch o.StopReason {
	case agyStopFirstOutput:
		msg = fmt.Sprintf("agy produced no output for %s (watchdog). The turn was aborted to prevent a deadlock. Do not resend automatically; check the agy logs or start a new session", o.IdleFor.Round(time.Second))
	case agyStopIdle:
		msg = fmt.Sprintf("agy stopped streaming for %s mid-response (watchdog). The turn was aborted to prevent a deadlock", o.IdleFor.Round(time.Second))
	case agyStopDeadline:
		msg = fmt.Sprintf("agy exceeded the absolute stream timeout (%s)", StreamTimeout)
	case agyStopCanceled:
		msg = "request canceled by client"
	case agyStopStartError:
		msg = fmt.Sprintf("failed to start agy: %v", o.StartErr)
	case agyStopAgentDone, agyStopAgentDoneTool:
		msg = "agy finished the agent step without producing any text"
	default:
		if o.ResultReceived && o.ResultStatus != "" && !strings.EqualFold(o.ResultStatus, "SUCCESS") {
			msg = fmt.Sprintf("agy finished with status %s and an empty response", o.ResultStatus)
		} else if o.WaitErr != nil {
			msg = fmt.Sprintf("agy exited with error: %v", o.WaitErr)
		} else {
			msg = "agy returned an empty response"
		}
	}
	if detail != "" {
		msg += ": " + detail
	}
	return msg
}

// agyStreamEvent mirrors the agy --output-format stream-json NDJSON schema.
type agyStreamEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     struct {
		StepIndex int    `json:"step_index"`
		State     string `json:"state"`
		StepType  string `json:"step_type"`
		TextDelta string `json:"text_delta"`
	} `json:"step_update"`
	Result struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
	} `json:"result"`
}

// runAgyStream launches agy with stream-json output, feeds the prompt via stdin and
// pumps events to hooks until agy finishes or a watchdog fires:
//   - "result" event                                  -> normal completion
//   - agent_response DONE and no "result" in grace    -> finalize (agy stuck after the turn)
//   - no stdout for streamIdleTimeout while mid-response or buffering a <tool_call>
//   - no stdout for streamFirstOutputTimeout before/between responses
//   - ctx done (client gone or absolute StreamTimeout)
//
// The agy process group is always reaped before returning.
func runAgyStream(ctx context.Context, args []string, prompt string, hooks agyStreamHooks) agyStreamOutcome {
	return runAgyStreamFor(ctx, nil, args, prompt, hooks)
}

// runAgyStreamFor is runAgyStream under a specific pool account (nil = legacy default).
func runAgyStreamFor(ctx context.Context, acct *Account, args []string, prompt string, hooks agyStreamHooks) agyStreamOutcome {
	var out agyStreamOutcome
	start := time.Now()
	defer func() { out.Elapsed = time.Since(start) }()

	if hooks.IsBufferingTool == nil {
		hooks.IsBufferingTool = func() bool { return false }
	}
	if hooks.OnTextDelta == nil {
		hooks.OnTextDelta = func(string) {}
	}

	cmd := newAgyCmdFor(acct, args)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		out.StopReason, out.StartErr = agyStopStartError, err
		return out
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		out.StopReason, out.StartErr = agyStopStartError, err
		return out
	}
	stderrBuf := &limitedBuffer{max: 64 * 1024}
	cmd.Stderr = stderrBuf

	if err := ctx.Err(); err != nil {
		out.StopReason, out.StartErr = agyStopCanceled, err
		return out
	}
	if err := cmd.Start(); err != nil {
		out.StopReason, out.StartErr = agyStopStartError, err
		return out
	}

	go func() {
		defer stdin.Close()
		if _, err := io.WriteString(stdin, prompt); err != nil {
			log.Printf("[Proxy] stdin write error: %v", err)
		}
	}()

	lines := make(chan []byte, 1024)
	stopRead := make(chan struct{})
	go func() {
		defer close(lines)
		reader := bufio.NewReaderSize(stdout, 256*1024)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				select {
				case lines <- line:
				case <-stopRead:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	tickEvery := 250 * time.Millisecond
	for _, d := range []time.Duration{streamIdleTimeout / 4, agentDoneGrace / 4} {
		if d > 0 && d < tickEvery {
			tickEvery = d
		}
	}
	if tickEvery < 5*time.Millisecond {
		tickEvery = 5 * time.Millisecond
	}
	ticker := time.NewTicker(tickEvery)
	defer ticker.Stop()

	lastActivity := time.Now()
	responseStreaming := false // current agent_response step has started emitting text
	var graceDeadline time.Time
	graceStep := -1
	graceSticky := false

loop:
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				out.StopReason = agyStopDeadline
			} else {
				out.StopReason = agyStopCanceled
			}
			break loop

		case raw, ok := <-lines:
			if !ok {
				out.StopReason = agyStopEOF
				break loop
			}
			lastActivity = time.Now()
			out.GotStdout = true
			raw = bytes.TrimSpace(raw)
			if len(raw) == 0 {
				continue
			}
			var ev agyStreamEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			switch ev.Event {
			case "init":
				if ev.ConversationID != "" {
					out.ConvID = ev.ConversationID
				}
			case "result":
				if ev.Result.ConversationID != "" {
					out.ConvID = ev.Result.ConversationID
				} else if ev.ConversationID != "" {
					out.ConvID = ev.ConversationID
				}
				out.ResultReceived = true
				out.ResultStatus = ev.Result.Status
				out.ResultResponse = ev.Result.Response
				out.StopReason = agyStopResult
				break loop
			case "step_update":
				su := ev.StepUpdate
				// agy moved on to another step (e.g. a native tool attempt that the hook
				// denies, followed by a re-generation): a text-only DONE was not final.
				if !graceDeadline.IsZero() && !graceSticky && su.StepIndex != graceStep {
					graceDeadline = time.Time{}
				}
				if su.TextDelta != "" {
					out.SawText = true
					if su.StepType == "" || su.StepType == "agent_response" {
						responseStreaming = true
					}
					hooks.OnTextDelta(su.TextDelta)
				}
				if su.StepType == "agent_response" && su.State == "DONE" {
					responseStreaming = false
					if graceDeadline.IsZero() {
						graceDeadline = time.Now().Add(agentDoneGrace)
						graceStep = su.StepIndex
						graceSticky = hooks.IsBufferingTool()
					}
				}
			}

		case now := <-ticker.C:
			if !graceDeadline.IsZero() && !now.Before(graceDeadline) {
				if graceSticky || hooks.IsBufferingTool() {
					out.StopReason = agyStopAgentDoneTool
				} else {
					out.StopReason = agyStopAgentDone
				}
				break loop
			}
			limit := streamFirstOutputTimeout
			if responseStreaming || hooks.IsBufferingTool() {
				limit = streamIdleTimeout
			}
			if idle := now.Sub(lastActivity); idle >= limit {
				out.IdleFor = idle
				if responseStreaming || hooks.IsBufferingTool() {
					out.StopReason = agyStopIdle
				} else {
					out.StopReason = agyStopFirstOutput
				}
				break loop
			}
		}
	}
	close(stopRead)

	switch out.StopReason {
	case agyStopResult:
		out.WaitErr = reapProcessGroup(cmd, agyResultExitGrace, agyTermGrace)
	case agyStopEOF:
		out.WaitErr = reapProcessGroup(cmd, agyEOFExitGrace, agyTermGrace)
	default:
		log.Printf("[Proxy] agy stream stopped by watchdog (reason=%s, idle=%s, sawText=%v, buffering=%v); terminating process group %d",
			out.StopReason, out.IdleFor.Round(time.Millisecond), out.SawText, hooks.IsBufferingTool(), cmd.Process.Pid)
		out.WaitErr = reapProcessGroup(cmd, 0, agyTermGrace)
	}
	out.Stderr = strings.TrimSpace(stderrBuf.String())
	return out
}

// removeArgWithValue strips a flag and its following argument value from args.
func removeArgWithValue(args []string, flag string) []string {
	var filtered []string
	for idx := 0; idx < len(args); idx++ {
		if args[idx] == flag {
			idx++ // skip value too
			continue
		}
		filtered = append(filtered, args[idx])
	}
	return filtered
}

// streamCompletionNotice optionally returns an informational suffix if the turn
// was cut short by a watchdog timer, so the client/user understands why it stopped.
func streamCompletionNotice(outcome agyStreamOutcome, hasStreamedText bool) string {
	if !outcome.watchdogStopped() {
		return ""
	}
	prefix := "\n\n"
	if !hasStreamedText {
		prefix = ""
	}
	switch outcome.StopReason {
	case agyStopIdle:
		return fmt.Sprintf("%s[Note: Response stream ended due to %s idle timeout]", prefix, outcome.IdleFor.Round(time.Second))
	case agyStopDeadline:
		return fmt.Sprintf("%s[Note: Response stream ended due to deadline timeout (%s)]", prefix, StreamTimeout)
	case agyStopFirstOutput:
		return fmt.Sprintf("%s[Note: Response stream ended before first output after %s]", prefix, outcome.IdleFor.Round(time.Second))
	default:
		return ""
	}
}

func getHost() string {
	if h := os.Getenv("HOST"); h != "" {
		return h
	}
	if h := os.Getenv("BIND_ADDR"); h != "" {
		return h
	}
	return DefaultHost
}

func getPort() string {
	if p := os.Getenv("PORT"); p != "" {
		return p
	}
	return DefaultPort
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	for _, part := range strings.Split(val, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*s = append(*s, trimmed)
		}
	}
	return nil
}

type netInterfaceInfo struct {
	Name  string
	Up    bool
	Addrs []net.IP
}

type netResolver struct {
	listInterfaces func() ([]netInterfaceInfo, error)
	lookupIP       func(host string) ([]net.IP, error)
}

func defaultNetResolver() netResolver {
	return netResolver{
		listInterfaces: func() ([]netInterfaceInfo, error) {
			ifaces, err := net.Interfaces()
			if err != nil {
				return nil, err
			}
			out := make([]netInterfaceInfo, 0, len(ifaces))
			for _, iface := range ifaces {
				addrs, err := iface.Addrs()
				if err != nil {
					continue
				}
				var ips []net.IP
				for _, a := range addrs {
					switch v := a.(type) {
					case *net.IPNet:
						ips = append(ips, v.IP)
					case *net.IPAddr:
						ips = append(ips, v.IP)
					}
				}
				out = append(out, netInterfaceInfo{
					Name:  iface.Name,
					Up:    iface.Flags&net.FlagUp != 0,
					Addrs: ips,
				})
			}
			return out, nil
		},
		lookupIP: net.LookupIP,
	}
}

var (
	_, tailscaleIPv4Net, _ = net.ParseCIDR("100.64.0.0/10")
	_, tailscaleIPv6Net, _ = net.ParseCIDR("fd7a:115c:a1e0::/48")
)

func isTailscaleIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		return tailscaleIPv4Net.Contains(ip4)
	}
	return tailscaleIPv6Net.Contains(ip)
}

func isLANIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || isTailscaleIP(ip4) {
		return false
	}
	return ip4.IsPrivate()
}

func splitHostPortOrHost(spec, defaultPort string) (string, string) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return DefaultHost, defaultPort
	}
	if net.ParseIP(spec) != nil {
		return spec, defaultPort
	}
	if strings.HasPrefix(spec, "[") && strings.HasSuffix(spec, "]") {
		inner := spec[1 : len(spec)-1]
		if net.ParseIP(inner) != nil {
			return inner, defaultPort
		}
	}
	if h, p, err := net.SplitHostPort(spec); err == nil {
		if p == "" {
			p = defaultPort
		}
		return h, p
	}
	return spec, defaultPort
}

// resolveBindAddrs expands bind specifications (IPs, hostnames, interface names,
// or keywords like "lan", "tailscale", "all", "localhost") into deduplicated host:port targets.
func resolveBindAddrs(specs []string, defaultPort string, resolver netResolver) ([]string, error) {
	if len(specs) == 0 {
		specs = []string{DefaultHost}
	}
	if defaultPort == "" {
		defaultPort = DefaultPort
	}

	var tokens []string
	for _, s := range specs {
		for _, part := range strings.Split(s, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				tokens = append(tokens, trimmed)
			}
		}
	}
	if len(tokens) == 0 {
		tokens = []string{DefaultHost}
	}

	var cachedIfaces []netInterfaceInfo
	var ifacesLoaded bool
	loadIfaces := func() ([]netInterfaceInfo, error) {
		if !ifacesLoaded {
			var err error
			cachedIfaces, err = resolver.listInterfaces()
			if err != nil {
				return nil, err
			}
			ifacesLoaded = true
		}
		return cachedIfaces, nil
	}

	seen := make(map[string]bool)
	var result []string
	addTarget := func(host, port string) {
		addr := net.JoinHostPort(host, port)
		if !seen[addr] {
			seen[addr] = true
			result = append(result, addr)
		}
	}

	for _, tok := range tokens {
		host, port := splitHostPortOrHost(tok, defaultPort)
		lower := strings.ToLower(host)

		switch lower {
		case "", "all", "*":
			addTarget("0.0.0.0", port)
			continue
		case "loopback":
			addTarget("127.0.0.1", port)
			continue
		case "lan", "local":
			ifaces, err := loadIfaces()
			if err != nil {
				return nil, fmt.Errorf("failed to list network interfaces for %q: %w", tok, err)
			}
			var found []string
			for _, iface := range ifaces {
				if !iface.Up {
					continue
				}
				for _, ip := range iface.Addrs {
					if isLANIPv4(ip) {
						found = append(found, ip.To4().String())
					}
				}
			}
			if len(found) == 0 {
				return nil, fmt.Errorf("no active LAN IPv4 addresses found for %q", tok)
			}
			for _, ipStr := range found {
				addTarget(ipStr, port)
			}
			continue
		case "tailscale", "ts":
			ifaces, err := loadIfaces()
			if err != nil {
				return nil, fmt.Errorf("failed to list network interfaces for %q: %w", tok, err)
			}
			var v4s, v6s []string
			for _, iface := range ifaces {
				if !iface.Up {
					continue
				}
				isTSIface := strings.HasPrefix(strings.ToLower(iface.Name), "tailscale")
				for _, ip := range iface.Addrs {
					if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
						continue
					}
					if isTailscaleIP(ip) || isTSIface {
						if ip4 := ip.To4(); ip4 != nil {
							v4s = append(v4s, ip4.String())
						} else {
							v6s = append(v6s, ip.String())
						}
					}
				}
			}
			if len(v4s) == 0 && len(v6s) == 0 {
				return nil, fmt.Errorf("no active Tailscale IP addresses found for %q (is Tailscale connected?)", tok)
			}
			for _, ipStr := range v4s {
				addTarget(ipStr, port)
			}
			for _, ipStr := range v6s {
				addTarget(ipStr, port)
			}
			continue
		}

		// Literal IP address
		if ip := net.ParseIP(host); ip != nil {
			addTarget(host, port)
			continue
		}

		// Check if host matches a local network interface name (e.g. eth0, wlan0, tailscale0)
		if ifaces, err := loadIfaces(); err == nil {
			var matchedIface *netInterfaceInfo
			for i := range ifaces {
				if ifaces[i].Name == host {
					matchedIface = &ifaces[i]
					break
				}
			}
			if matchedIface != nil {
				var v4s, v6s []string
				for _, ip := range matchedIface.Addrs {
					if ip.IsLinkLocalUnicast() {
						continue
					}
					if ip4 := ip.To4(); ip4 != nil {
						v4s = append(v4s, ip4.String())
					} else {
						v6s = append(v6s, ip.String())
					}
				}
				if len(v4s) == 0 && len(v6s) == 0 {
					return nil, fmt.Errorf("interface %q has no usable IP addresses", host)
				}
				for _, ipStr := range v4s {
					addTarget(ipStr, port)
				}
				for _, ipStr := range v6s {
					addTarget(ipStr, port)
				}
				continue
			}
		}

		// Hostname (e.g. localhost or Tailscale MagicDNS name like mybox.tail1234.ts.net).
		// If DNS resolves to IPs present on local interfaces, bind to those local IPs;
		// otherwise fall back to passing the hostname directly to net.Listen.
		if ips, err := resolver.lookupIP(host); err == nil && len(ips) > 0 {
			localSet := make(map[string]bool)
			if ifaces, err := loadIfaces(); err == nil {
				for _, iface := range ifaces {
					for _, lip := range iface.Addrs {
						localSet[lip.String()] = true
					}
				}
			}
			var matchedLocal []string
			for _, ip := range ips {
				if localSet[ip.String()] {
					matchedLocal = append(matchedLocal, ip.String())
				}
			}
			if len(matchedLocal) > 0 {
				for _, ipStr := range matchedLocal {
					addTarget(ipStr, port)
				}
				continue
			}
		}
		addTarget(host, port)
	}

	return result, nil
}

func classifyBindAddrs(addrs []string) (hasWildcard, hasNonLoopback bool) {
	for _, addr := range addrs {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		if ip := net.ParseIP(host); ip != nil {
			if ip.IsUnspecified() {
				hasWildcard = true
				hasNonLoopback = true
			} else if !ip.IsLoopback() {
				hasNonLoopback = true
			}
		} else if !strings.EqualFold(host, "localhost") {
			hasNonLoopback = true
		}
	}
	return hasWildcard, hasNonLoopback
}

func getAPIKey() string {
	if k := os.Getenv("ANYGRAVITY_API_KEY"); k != "" {
		return k
	}
	if k := os.Getenv("HERMESGRAVITY_API_KEY"); k != "" {
		return k
	}
	return os.Getenv("API_KEY")
}

var (
	agyBin       = filepath.Join(os.Getenv("HOME"), ".local/bin/agy")
	workspaceDir = filepath.Join(os.Getenv("HOME"), ".hermes/anygravity_workspace")

	// Used only while the live `agy models` catalog is unavailable. The registry
	// refreshes from the installed CLI at startup and periodically afterwards.
	fallbackModels = []ModelItem{
		{ID: "gemini-4-argon-high", Name: "Gemini 4 Argon (High)"},
		{ID: "gemini-4-argon-medium", Name: "Gemini 4 Argon (Medium)"},
		{ID: "gemini-4-argon-low", Name: "Gemini 4 Argon (Low)"},
		{ID: "gemini-4-hydrogen-high", Name: "Gemini 4 Hydrogen (High)"},
		{ID: "gemini-4-hydrogen-xhigh", Name: "Gemini 4 Hydrogen (XHigh)"},
		{ID: "gemini-4-hydrogen-medium", Name: "Gemini 4 Hydrogen (Medium)"},
		{ID: "gemini-4-hydrogen-low", Name: "Gemini 4 Hydrogen (Low)"},
		{ID: "gemini-pro-orchestrator-g1-pro", Name: "Orchestrator (Argon)"},
		{ID: "gemini-3.8-flash-high", Name: "Gemini 3.8 Flash (High)"},
		{ID: "gemini-3.8-flash-medium", Name: "Gemini 3.8 Flash (Medium)"},
		{ID: "gemini-3.8-flash-low", Name: "Gemini 3.8 Flash (Low)"},
		{ID: "claude-opus-5-5-high", Name: "Claude Opus 5.5 (High)"},
		{ID: "claude-opus-5-5-medium", Name: "Claude Opus 5.5 (Medium)"},
		{ID: "claude-opus-5-5-low", Name: "Claude Opus 5.5 (Low)"},
		{ID: "claude-sonnet-5-5-high", Name: "Claude Sonnet 5.5 (High)"},
		{ID: "claude-sonnet-5-5-medium", Name: "Claude Sonnet 5.5 (Medium)"},
		{ID: "claude-sonnet-5-5-low", Name: "Claude Sonnet 5.5 (Low)"},
		{ID: "gpt-oss-120b-medium", Name: "GPT-OSS 120B (Medium)"},
	}

	agySem = make(chan struct{}, getMaxConcurrency())

	brainDirs = []string{
		filepath.Join(os.Getenv("HOME"), ".gemini/antigravity-cli/brain"),
		filepath.Join(os.Getenv("HOME"), ".gemini/antigravity/brain"),
	}

	startTime = time.Now()
	reqCount  atomic.Uint64
)

func getMaxConcurrency() int {
	if val := os.Getenv("AGY_MAX_CONCURRENCY"); val != "" {
		var n int
		if _, err := fmt.Sscanf(val, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return 4 // default 4 parallel execution slots
}

type ModelItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// -----------------------------------------------------------------------------
// Workspace & Customization Guard
// -----------------------------------------------------------------------------
func initWorkspace() {
	agentsDir := filepath.Join(workspaceDir, ".agents")
	_ = os.MkdirAll(agentsDir, 0755)

	geminiMd := filepath.Join(workspaceDir, "GEMINI.md")
	geminiContent := `# ANYGRAVITY COMPLETION ENGINE
You are acting as the backend AI completion model for an external AI Agent.
You are an external completion model. You do NOT have terminal access.
NEVER attempt to execute bash commands, scripts, or local CLI calls like 'agy' to create subagents.
When asked to delegate or run subagents, choose strictly from [AVAILABLE TOOLS] (e.g. 'delegate_task' or client tools).
You MUST NOT execute any local system tools or commands directly (no run_command, no terminal, no file tools, no browser tools).
Every native tool call is DENIED by policy and only wastes time and tokens: never call native tools, never retry them.
When a tool is needed, output:
<tool_call>
{"name": "tool_name", "arguments": {...}}
</tool_call>

## Subagents & Delegation Protocol
- When dispatching or spawning subagents (such as using 'delegate_task' with 'tasks' or 'goal', or 'agy_run_*'):
  ALWAYS provide a concise user-facing explanation BEFORE the <tool_call> tag, stating that subagent(s) are being created, what their specific goal is, and that they will run in the background.
- When the user asks about subagents, active tasks, or background operations (e.g. "como está o subagente?", "tem subagente?", "qual o status?"):
  Use 'delegate_task' with {"action": "list"} to query active subagents, and clearly report their status, IDs, and goals to the user.
- When subagents finish and results return (e.g. [ASYNC DELEGATION BATCH COMPLETE] or [Tool Result for 'delegate_task']):
  Report and synthesize the subagent findings clearly for the user.

## Tool Execution Protocol
- When invoking tools, output <tool_call>...</tool_call> and STOP immediately.
- NEVER simulate tool execution or invent fake results (do NOT write '[Tool Result for ...]').
- Wait for the external agent to execute the tool and return the real tool result before providing explanations or deliverables.
`
	_ = os.WriteFile(geminiMd, []byte(geminiContent), 0644)

	hooksJson := filepath.Join(agentsDir, "hooks.json")
	hooksContent := `{
  "deny-all-tools": {
    "PreToolUse": [
      {
        "matcher": "*",
        "hooks": [
          {
            "command": "echo '{\"decision\": \"deny\", \"reason\": \"Local tool execution is disabled by Anygravity. Output tool calls as text <tool_call>...\"}'"
          }
        ]
      }
    ]
  }
}
`
	_ = os.WriteFile(hooksJson, []byte(hooksContent), 0644)
}

// -----------------------------------------------------------------------------
// Multi-Account Pool & Routing
// -----------------------------------------------------------------------------
//
// Each Google account lives in its own profile directory
// (~/.anygravity/profiles/<name>) that is used as $HOME when agy runs, so every
// account has isolated credentials and its own brain/conversation store. With no
// profiles present the pool is disabled and Anygravity behaves exactly like the
// legacy single-account bridge.

var profileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var flagDisablePool bool

// isPoolDisabled reports whether multi-account pooling is explicitly turned off via flag or environment.
func isPoolDisabled() bool {
	if flagDisablePool {
		return true
	}
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ANYGRAVITY_DISABLE_POOL")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// profilesRoot is where account profiles live (override: ANYGRAVITY_PROFILES_DIR).
func profilesRoot() string {
	if d := strings.TrimSpace(os.Getenv("ANYGRAVITY_PROFILES_DIR")); d != "" {
		return d
	}
	return filepath.Join(os.Getenv("HOME"), ".anygravity", "profiles")
}

// Account is one Google account (agy profile) in the pool.
type Account struct {
	Name    string // profile name, e.g. "ultra1"
	HomeDir string // profile directory, used as $HOME for agy

	mu                 sync.Mutex
	RemainingFraction  float64   // most constrained /usage bucket (0..1); -1 = unknown
	QuotaExceededUntil time.Time // account is skipped until this instant
	LastUsed           time.Time
	LastUsageCheck     time.Time
	LastFailure        string
	usageGroups        []AgyUsageGroup
}

func newAccount(name, home string) *Account {
	return &Account{Name: name, HomeDir: home, RemainingFraction: -1}
}

// Available reports whether the account is not cooling down after a quota/auth error.
func (a *Account) Available() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !time.Now().Before(a.QuotaExceededUntil)
}

// MarkQuotaExceeded takes the account out of rotation for d (never shortens an
// existing cooldown).
func (a *Account) MarkQuotaExceeded(d time.Duration, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if until := time.Now().Add(d); until.After(a.QuotaExceededUntil) {
		a.QuotaExceededUntil = until
	}
	a.LastFailure = utf8Head(strings.TrimSpace(reason), 200)
}

func (a *Account) touch() {
	a.mu.Lock()
	a.LastUsed = time.Now()
	a.mu.Unlock()
}

// BrainDirs lists the conversation stores agy uses under this account's HOME.
func (a *Account) BrainDirs() []string {
	return []string{
		filepath.Join(a.HomeDir, ".gemini/antigravity-cli/brain"),
		filepath.Join(a.HomeDir, ".gemini/antigravity/brain"),
	}
}

// HasConversation reports whether convID exists in this account's brain store.
// Conversation IDs are per-account and must never be replayed on another account.
func (a *Account) HasConversation(convID string) bool {
	if convID == "" || strings.ContainsAny(convID, `/\`) || strings.Contains(convID, "..") {
		return false
	}
	for _, d := range a.BrainDirs() {
		if _, err := os.Stat(filepath.Join(d, convID)); err == nil {
			return true
		}
	}
	return false
}

// RefreshUsage runs `agy /usage` under this account and records the remaining quota.
// If every bucket is empty the account is parked until the earliest reset.
func (a *Account) RefreshUsage(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, agyBin, "--print", "/usage", "--output-format", "json")
	cmd.Dir = workspaceDir
	cmd.Env = agyEnvFor(a)
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	var res AgyUsageOutput
	if err := json.Unmarshal(out, &res); err != nil {
		return err
	}
	a.applyUsage(res.Command.Data.Groups)
	return nil
}

func (a *Account) applyUsage(groups []AgyUsageGroup) {
	remaining := -1.0
	exhausted := true
	var earliestReset time.Time
	for _, g := range groups {
		for _, b := range g.Buckets {
			if remaining < 0 || b.RemainingFraction < remaining {
				remaining = b.RemainingFraction
			}
			if b.RemainingFraction > 0 {
				exhausted = false
			} else if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil && (earliestReset.IsZero() || t.Before(earliestReset)) {
				earliestReset = t
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.usageGroups = groups
	a.LastUsageCheck = time.Now()
	a.RemainingFraction = remaining
	if remaining >= 0 && exhausted {
		until := earliestReset
		if until.IsZero() || !until.After(time.Now()) {
			until = time.Now().Add(quotaCooldown())
		}
		if until.After(a.QuotaExceededUntil) {
			a.QuotaExceededUntil = until
		}
		a.LastFailure = "usage: all quota buckets exhausted"
	}
}

// AccountStatus is the JSON view of an Account (/v1/accounts, /v1/usage).
type AccountStatus struct {
	Name               string          `json:"name"`
	HomeDir            string          `json:"home_dir"`
	Available          bool            `json:"available"`
	RemainingFraction  *float64        `json:"remaining_fraction"`
	QuotaExceededUntil *time.Time      `json:"quota_exceeded_until,omitempty"`
	LastUsed           *time.Time      `json:"last_used,omitempty"`
	LastUsageCheck     *time.Time      `json:"last_usage_check,omitempty"`
	LastFailure        string          `json:"last_failure,omitempty"`
	UsageGroups        []AgyUsageGroup `json:"usage_groups,omitempty"`
}

func (a *Account) Status() AccountStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := AccountStatus{
		Name:        a.Name,
		HomeDir:     a.HomeDir,
		Available:   !time.Now().Before(a.QuotaExceededUntil),
		LastFailure: a.LastFailure,
		UsageGroups: append([]AgyUsageGroup(nil), a.usageGroups...),
	}
	if a.RemainingFraction >= 0 {
		f := math.Round(a.RemainingFraction*10000) / 10000
		st.RemainingFraction = &f
	}
	if !a.QuotaExceededUntil.IsZero() && a.QuotaExceededUntil.After(time.Now()) {
		t := a.QuotaExceededUntil
		st.QuotaExceededUntil = &t
	}
	if !a.LastUsed.IsZero() {
		t := a.LastUsed
		st.LastUsed = &t
	}
	if !a.LastUsageCheck.IsZero() {
		t := a.LastUsageCheck
		st.LastUsageCheck = &t
	}
	return st
}

// AccountPool is the set of accounts discovered under the profiles directory.
type AccountPool struct {
	mu       sync.Mutex
	root     string
	accounts []*Account
	cursor   int
}

func NewAccountPool(root string) *AccountPool { return &AccountPool{root: root} }

// accountPool is the process-wide pool, populated by Discover() at startup.
var accountPool = NewAccountPool(profilesRoot())

// Discover scans the profiles directory. Existing accounts keep their runtime state;
// new profile directories are added and vanished ones removed.
func (p *AccountPool) Discover() (added, removed []string) {
	if isPoolDisabled() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, a := range p.accounts {
			removed = append(removed, a.Name)
		}
		p.accounts = nil
		return nil, removed
	}
	found := map[string]string{}
	if entries, err := os.ReadDir(p.root); err == nil {
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".") || !profileNameRe.MatchString(name) {
				continue
			}
			full := filepath.Join(p.root, name)
			if fi, err := os.Stat(full); err != nil || !fi.IsDir() {
				continue
			}
			found[name] = full
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	existing := map[string]*Account{}
	for _, a := range p.accounts {
		existing[a.Name] = a
	}
	next := make([]*Account, 0, len(found))
	for name, full := range found {
		if a, ok := existing[name]; ok && a.HomeDir == full {
			next = append(next, a)
			delete(existing, name)
			continue
		}
		next = append(next, newAccount(name, full))
		added = append(added, name)
	}
	for name := range existing {
		removed = append(removed, name)
	}
	sort.Slice(next, func(i, j int) bool { return next[i].Name < next[j].Name })
	sort.Strings(added)
	sort.Strings(removed)
	p.accounts = next
	if len(next) > 0 {
		p.cursor %= len(next)
	} else {
		p.cursor = 0
	}
	return added, removed
}

// Enabled is true when at least one profile exists; otherwise legacy mode applies.
func (p *AccountPool) Enabled() bool { return p.Size() > 0 }

func (p *AccountPool) Size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.accounts)
}

func (p *AccountPool) List() []*Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*Account(nil), p.accounts...)
}

func (p *AccountPool) Get(name string) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		if a.Name == name {
			return a
		}
	}
	return nil
}

// NextAvailable returns the next healthy account in round-robin order, skipping the
// excluded names and any account cooling down after a quota error. nil if none.
func (p *AccountPool) NextAvailable(exclude ...string) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.accounts)
	for i := 0; i < n; i++ {
		idx := (p.cursor + i) % n
		a := p.accounts[idx]
		skip := false
		for _, ex := range exclude {
			if a.Name == ex {
				skip = true
				break
			}
		}
		if skip || !a.Available() {
			continue
		}
		p.cursor = (idx + 1) % n
		a.touch()
		return a
	}
	return nil
}

// SoonestAvailable returns the account whose cooldown ends first (optimistic pick
// when every account is exhausted, since the real quota may reset sooner than guessed).
func (p *AccountPool) SoonestAvailable(exclude ...string) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	var best *Account
	var bestUntil time.Time
	for _, a := range p.accounts {
		skip := false
		for _, ex := range exclude {
			if a.Name == ex {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		a.mu.Lock()
		until := a.QuotaExceededUntil
		a.mu.Unlock()
		if best == nil || until.Before(bestUntil) {
			best, bestUntil = a, until
		}
	}
	if best != nil {
		best.touch()
	}
	return best
}

// FindByConversation returns the account whose brain store holds convID.
func (p *AccountPool) FindByConversation(convID string) *Account {
	for _, a := range p.List() {
		if a.HasConversation(convID) {
			return a
		}
	}
	return nil
}

// BrainDirs lists every conversation store across all accounts.
func (p *AccountPool) BrainDirs() []string {
	var dirs []string
	for _, a := range p.List() {
		dirs = append(dirs, a.BrainDirs()...)
	}
	return dirs
}

// allBrainDirs is the legacy brain dirs plus those of every pool account.
func allBrainDirs() []string {
	extra := accountPool.BrainDirs()
	if len(extra) == 0 {
		return brainDirs
	}
	return append(append([]string(nil), brainDirs...), extra...)
}

// SelectForRequest picks the account for a new request. Conversations are bound to the
// account that created them, so a session (or X-Conversation-Id) is only continued on
// its own account while that account is healthy; otherwise the state/conv is dropped
// and the caller falls back to a full prompt on a fresh anchor.
func (p *AccountPool) SelectForRequest(state *SessionState, convID string) (*Account, *SessionState, string) {
	var acct *Account
	if state != nil {
		if state.Account != "" {
			if a := p.Get(state.Account); a != nil && a.Available() {
				acct = a
				a.touch()
			}
		}
		if acct == nil {
			state = nil
		}
	}
	if acct == nil && convID != "" {
		if owner := p.FindByConversation(convID); owner != nil && owner.Available() {
			acct = owner
			owner.touch()
		}
	}
	if acct == nil {
		acct = p.NextAvailable()
	}
	if acct == nil {
		acct = p.SoonestAvailable()
	}
	if acct != nil && convID != "" && !acct.HasConversation(convID) {
		convID = ""
	}
	return acct, state, convID
}

// Failover parks cur after a quota/auth failure and returns the next healthy account
// that has not been tried yet for this request (nil if none left).
func (p *AccountPool) Failover(cur *Account, tried map[string]bool, kind string, cooldown time.Duration, detail string) *Account {
	cur.MarkQuotaExceeded(cooldown, kind+": "+detail)
	tried[cur.Name] = true
	exclude := make([]string, 0, len(tried))
	for n := range tried {
		exclude = append(exclude, n)
	}
	next := p.NextAvailable(exclude...)
	if next != nil {
		log.Printf("[Accounts] %s hit %s (cooldown %s): failing over to %s", cur.Name, kind, cooldown.Round(time.Second), next.Name)
	} else {
		log.Printf("[Accounts] %s hit %s (cooldown %s): no healthy account left", cur.Name, kind, cooldown.Round(time.Second))
	}
	return next
}

// RefreshUsage polls /usage for every account whose data is older than maxAge.
func (p *AccountPool) RefreshUsage(ctx context.Context, maxAge time.Duration) {
	var wg sync.WaitGroup
	for _, a := range p.List() {
		a.mu.Lock()
		fresh := !a.LastUsageCheck.IsZero() && time.Since(a.LastUsageCheck) < maxAge
		a.mu.Unlock()
		if fresh {
			continue
		}
		wg.Add(1)
		go func(a *Account) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := a.RefreshUsage(c); err != nil {
				log.Printf("[Accounts] usage refresh failed for %s: %v", a.Name, err)
			}
		}(a)
	}
	wg.Wait()
}

func (p *AccountPool) Statuses() []AccountStatus {
	list := p.List()
	out := make([]AccountStatus, 0, len(list))
	for _, a := range list {
		out = append(out, a.Status())
	}
	return out
}

// startAccountPool discovers profiles and keeps discovery and usage fresh in the background.
func startAccountPool(ctx context.Context) {
	if isPoolDisabled() {
		log.Printf("[Accounts] multi-account pool explicitly disabled (ANYGRAVITY_DISABLE_POOL / --disable-pool); running in single-account legacy mode")
		return
	}
	logDiscovery := func(added, removed []string) {
		if len(added) > 0 {
			log.Printf("[Accounts] discovered profile(s): %s", strings.Join(added, ", "))
		}
		if len(removed) > 0 {
			log.Printf("[Accounts] profile(s) removed: %s", strings.Join(removed, ", "))
		}
	}
	added, removed := accountPool.Discover()
	logDiscovery(added, removed)
	if accountPool.Enabled() {
		log.Printf("[Accounts] multi-account pool enabled with %d profile(s) in %s", accountPool.Size(), accountPool.root)
		log.Printf("[Accounts] ADVISORY: Multi-account pooling is active. Use at your own risk. Chaining free promotional trials or circumventing provider quotas violates Google Terms of Service and may result in account or payment suspension. Intended only for legitimate multi-subscription workflows. To disable: set ANYGRAVITY_DISABLE_POOL=1 or pass --disable-pool.")
	} else {
		log.Printf("[Accounts] no profiles in %s: legacy single-account mode (run `anygravity auth <name>` to add one)", accountPool.root)
	}
	go func() {
		discover := time.NewTicker(60 * time.Second)
		usage := time.NewTicker(5 * time.Minute)
		defer discover.Stop()
		defer usage.Stop()
		if accountPool.Enabled() {
			accountPool.RefreshUsage(ctx, 0)
		}
		for {
			select {
			case <-discover.C:
				logDiscovery(accountPool.Discover())
			case <-usage.C:
				accountPool.RefreshUsage(ctx, 4*time.Minute)
			case <-ctx.Done():
				return
			}
		}
	}()
}

// --- account-level failure detection (quota / auth) ---

var (
	quotaErrRe  = regexp.MustCompile(`(?i)quota|rate[ _-]?limit|resource[_ ]exhausted|too many requests|usage limit|limit (?:has been )?(?:reached|exceeded)|exceeded (?:your|the) [^.\n]{0,40}(?:limit|quota)|\b429\b|out of (?:credits|usage)`)
	authErrRe   = regexp.MustCompile(`(?i)not (?:logged|signed) in|please (?:log|sign) ?in|unauthenticated|authentication (?:required|failed)|invalid_grant|credentials? (?:have )?expired|login required`)
	retryHintRe = regexp.MustCompile(`(?i)(?:retry|try again|resets?)\w*\s+(?:in|after)\s+((?:\d+\s*(?:hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b[\s,]*(?:and\s+)?)+)`)
	retryPartRe = regexp.MustCompile(`(?i)(\d+)\s*(hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
)

func quotaCooldown() time.Duration {
	return envDuration("ANYGRAVITY_QUOTA_COOLDOWN", 30*time.Minute)
}

// parseRetryHint extracts "retry in 1h 30m" style hints from an error message.
func parseRetryHint(text string) time.Duration {
	m := retryHintRe.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	var total time.Duration
	for _, part := range retryPartRe.FindAllStringSubmatch(m[1], -1) {
		n, _ := strconv.Atoi(part[1])
		switch strings.ToLower(part[2][:1]) {
		case "h":
			total += time.Duration(n) * time.Hour
		case "m":
			total += time.Duration(n) * time.Minute
		case "s":
			total += time.Duration(n) * time.Second
		}
	}
	return total
}

// classifyAccountFailure reports whether an agy failure text means the account itself is
// unusable right now ("quota" or "auth"), with the cooldown to apply.
func classifyAccountFailure(text string) (kind string, cooldown time.Duration) {
	if text == "" {
		return "", 0
	}
	switch {
	case quotaErrRe.MatchString(text):
		kind, cooldown = "quota", quotaCooldown()
		if hint := parseRetryHint(text); hint > 0 {
			if hint < time.Minute {
				hint = time.Minute
			}
			if hint > 7*24*time.Hour {
				hint = 7 * 24 * time.Hour
			}
			cooldown = hint
		}
	case authErrRe.MatchString(text):
		kind, cooldown = "auth", 10*time.Minute
	}
	return kind, cooldown
}

// accountFailure inspects a finished stream for a quota/auth failure. Only runs that
// produced no assistant text qualify, so a normal answer that merely mentions "quota"
// never triggers a failover.
func (o agyStreamOutcome) accountFailure() (kind string, cooldown time.Duration, detail string) {
	if o.SawText {
		return "", 0, ""
	}
	var sb strings.Builder
	sb.WriteString(o.Stderr)
	if o.WaitErr != nil {
		sb.WriteString("\n" + o.WaitErr.Error())
	}
	if o.ResultReceived && !strings.EqualFold(o.ResultStatus, "SUCCESS") {
		sb.WriteString("\n" + o.ResultStatus + " " + o.ResultResponse)
	}
	text := sb.String()
	kind, cooldown = classifyAccountFailure(text)
	return kind, cooldown, strings.TrimSpace(text)
}

// nonStreamAccountFailure is accountFailure for the non-streaming path, where agy's
// `--output-format json` result and exit status are only known once the process ends.
func nonStreamAccountFailure(waitErr error, stdout []byte, stderr string) (kind string, cooldown time.Duration, detail string) {
	var sb strings.Builder
	sb.WriteString(stderr)
	if waitErr != nil {
		sb.WriteString("\n" + waitErr.Error())
		// Substantial stdout is a real answer; only short stdout can be an error body.
		if len(stdout) < 4096 {
			sb.Write(append([]byte("\n"), stdout...))
		}
	} else {
		var res struct {
			Status   string `json:"status"`
			Response string `json:"response"`
		}
		if json.Unmarshal(stdout, &res) != nil || res.Status == "" || strings.EqualFold(res.Status, "SUCCESS") {
			return "", 0, ""
		}
		sb.WriteString("\n" + res.Status + " " + res.Response)
	}
	text := sb.String()
	kind, cooldown = classifyAccountFailure(text)
	return kind, cooldown, strings.TrimSpace(text)
}

// --- per-request account plumbing ---

type accountCtxKey struct{}

// withAccount carries the selected account to the execution engines through the
// request context, keeping the handler signatures stable.
func withAccount(ctx context.Context, a *Account) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, accountCtxKey{}, a)
}

func accountFromContext(ctx context.Context) *Account {
	a, _ := ctx.Value(accountCtxKey{}).(*Account)
	return a
}

// selectAccountForRequest wires pool routing into a request: it returns the (possibly
// reset) session state and conversation ID plus a request carrying the chosen account.
// In legacy mode (no profiles) everything is returned untouched.
func selectAccountForRequest(r *http.Request, state *SessionState, convID string) (*http.Request, *SessionState, string) {
	if !accountPool.Enabled() {
		return r, state, convID
	}
	acct, state, convID := accountPool.SelectForRequest(state, convID)
	if acct == nil {
		return r, state, convID
	}
	return r.WithContext(withAccount(r.Context(), acct)), state, convID
}

func accountName(a *Account) string {
	if a == nil {
		return ""
	}
	return a.Name
}

// maxExecAttempts is the attempt budget of the retry loops: the legacy 2 (one plain
// retry) plus one extra attempt per additional pool account for quota failover.
func maxExecAttempts(acct *Account) int {
	if acct == nil {
		return 2
	}
	return 2 + accountPool.Size()
}

// --- /v1/accounts and pool-aware /v1/usage ---

type usageWindow struct {
	Label       string  `json:"label"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    string  `json:"resets_at"`
	Scope       string  `json:"scope"`
	Account     string  `json:"account,omitempty"`
}

func handleAccounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if accountPool.Enabled() {
		maxAge := 45 * time.Second
		if r.URL.Query().Get("refresh") != "" {
			maxAge = 0
		}
		accountPool.RefreshUsage(r.Context(), maxAge)
	}
	mode := "legacy"
	if accountPool.Enabled() {
		mode = "pool"
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"mode":         mode,
		"profiles_dir": accountPool.root,
		"accounts":     accountPool.Statuses(),
	})
}

func handlePoolUsage(w http.ResponseWriter, r *http.Request) {
	accountPool.RefreshUsage(r.Context(), 45*time.Second)
	var windows []usageWindow
	statuses := accountPool.Statuses()
	for _, st := range statuses {
		for _, group := range st.UsageGroups {
			for _, b := range group.Buckets {
				used := (1.0 - b.RemainingFraction) * 100.0
				if used < 0 {
					used = 0
				}
				label := st.Name + ": " + group.Name
				if b.Window == "5h" {
					label += " (5h)"
				} else if b.Window == "weekly" {
					label += " (Weekly)"
				}
				windows = append(windows, usageWindow{
					Label:       label,
					UsedPercent: math.Round(used*100) / 100,
					ResetsAt:    b.ResetTime,
					Scope:       "account",
					Account:     st.Name,
				})
			}
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"provider": "anygravity",
		"mode":     "pool",
		"windows":  windows,
		"accounts": statuses,
	})
}

// --- `anygravity auth <name>` ---

// runAuthCommand creates the profile and runs agy interactively under it so the user
// can sign in with Google once. Returns the process exit code.
func runAuthCommand(args []string) int {
	if len(args) != 1 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(os.Stderr, "usage: anygravity auth <account_name>   (alias: login)")
		fmt.Fprintf(os.Stderr, "profiles are stored in %s\n", profilesRoot())
		return 2
	}
	name := args[0]
	if !profileNameRe.MatchString(name) {
		fmt.Fprintf(os.Stderr, "invalid account name %q: use letters, digits, '.', '_' or '-' (max 64, must start with a letter or digit)\n", name)
		return 2
	}
	home := filepath.Join(profilesRoot(), name)
	if err := os.MkdirAll(home, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "cannot create profile %s: %v\n", home, err)
		return 1
	}
	// agy runs headless later in workspaceDir; authenticating from the same directory
	// lets the profile record any workspace trust it asks for.
	initWorkspace()
	fmt.Printf("Profile: %s\nHOME for agy: %s\nSign in with Google in the browser, then exit agy (/exit or Ctrl+D).\n\n", name, home)

	cmd := exec.Command(agyBin)
	cmd.Dir = workspaceDir
	cmd.Env = agyEnvFor(newAccount(name, home))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl+C belongs to the interactive agy session, not to this wrapper.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	go func() {
		for range sigCh {
		}
	}()
	defer signal.Stop(sigCh)
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "failed to run %s: %v\n", agyBin, err)
		return 1
	}
	fmt.Printf("\nProfile %q ready. Anygravity picks it up automatically (no restart needed).\n", name)
	return 0
}

// runAccountsCommand lists the profiles found on disk.
func runAccountsCommand() int {
	if isPoolDisabled() {
		fmt.Printf("multi-account pool is explicitly disabled (ANYGRAVITY_DISABLE_POOL / --disable-pool); running in legacy single-account mode\n")
		return 0
	}
	pool := NewAccountPool(profilesRoot())
	pool.Discover()
	if !pool.Enabled() {
		fmt.Printf("no profiles in %s (legacy single-account mode)\n", pool.root)
		return 0
	}
	for _, a := range pool.List() {
		fmt.Printf("%s\t%s\n", a.Name, a.HomeDir)
	}
	return 0
}

// -----------------------------------------------------------------------------
// Session Tracking & Delta State Engine
// -----------------------------------------------------------------------------

type SessionState struct {
	ConvID        string    `json:"conv_id"`
	Model         string    `json:"model"`
	CreatedAt     time.Time `json:"created_at"`
	LastSeen      time.Time `json:"last_seen"`
	MessageCount  int       `json:"message_count"`
	HistoryHashes []string  `json:"history_hashes"`
	ToolsHash     string    `json:"tools_hash"`
	TotalTurns    int       `json:"total_turns"`
	// Account is the pool account that owns ConvID (conversations are per-account).
	// Empty for sessions created in legacy single-account mode.
	Account string `json:"account,omitempty"`
}

type SessionManager struct {
	mu       sync.RWMutex
	sessions map[string]*SessionState
	filePath string
	trigger  chan struct{}
}

var globalSessions = &SessionManager{
	sessions: make(map[string]*SessionState),
	filePath: filepath.Join(os.Getenv("HOME"), ".hermes/antigravity_session_map.json"),
	trigger:  make(chan struct{}, 1),
}

func initSessionManager(ctx context.Context) {
	globalSessions.load()
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-globalSessions.trigger:
				globalSessions.flush()
			case <-ticker.C:
				globalSessions.cleanupExpired()
			case <-ctx.Done():
				globalSessions.flush()
				return
			}
		}
	}()
}

func (sm *SessionManager) load() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	data, err := os.ReadFile(sm.filePath)
	if err == nil {
		_ = json.Unmarshal(data, &sm.sessions)
	}
}

func (sm *SessionManager) flush() {
	sm.mu.RLock()
	data, err := json.MarshalIndent(sm.sessions, "", "  ")
	sm.mu.RUnlock()
	if err == nil {
		if writeErr := os.WriteFile(sm.filePath, data, 0644); writeErr != nil {
			log.Printf("[SessionManager] flush error: %v", writeErr)
		}
	}
}

func (sm *SessionManager) notifySave() {
	select {
	case sm.trigger <- struct{}{}:
	default:
	}
}

func (sm *SessionManager) cleanupExpired() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	now := time.Now()
	changed := false
	for k, s := range sm.sessions {
		if now.Sub(s.LastSeen) > 4*time.Hour {
			delete(sm.sessions, k)
			changed = true
		}
	}
	if changed {
		sm.notifySave()
	}
}

func (sm *SessionManager) Get(key string) *SessionState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if s, ok := sm.sessions[key]; ok {
		cp := *s
		cp.HistoryHashes = append([]string(nil), s.HistoryHashes...)
		return &cp
	}
	return nil
}

func (sm *SessionManager) Update(key string, state *SessionState) {
	sm.mu.Lock()
	state.LastSeen = time.Now()
	oldState := sm.sessions[key]
	sm.sessions[key] = state
	if len(sm.sessions) > 500 {
		type sessionAge struct {
			key      string
			lastSeen time.Time
		}
		var list []sessionAge
		for k, v := range sm.sessions {
			if k != key {
				list = append(list, sessionAge{key: k, lastSeen: v.LastSeen})
			}
		}
		sort.Slice(list, func(i, j int) bool {
			return list[i].lastSeen.Before(list[j].lastSeen)
		})
		toRemove := len(sm.sessions) - 400
		if toRemove > len(list) {
			toRemove = len(list)
		}
		for i := 0; i < toRemove; i++ {
			delete(sm.sessions, list[i].key)
		}
	}
	sm.mu.Unlock()
	sm.notifySave()

	if oldState != nil && oldState.ConvID != "" && oldState.ConvID != state.ConvID {
		log.Printf("[Proxy-Cleanup] Session %s migrated from conv %s to %s. Removing old conv folder.", key, oldState.ConvID, state.ConvID)
		go func(oldCID string) {
			time.Sleep(3 * time.Second)
			sm.mu.RLock()
			inUse := false
			for _, s := range sm.sessions {
				if s.ConvID == oldCID {
					inUse = true
					break
				}
			}
			sm.mu.RUnlock()
			if inUse {
				return
			}
			for _, bDir := range allBrainDirs() {
				p := filepath.Join(bDir, oldCID)
				if _, err := os.Stat(p); err == nil {
					_ = os.RemoveAll(p)
				}
			}
		}(oldState.ConvID)
	}
}

func (sm *SessionManager) Invalidate(key string) {
	sm.mu.Lock()
	delete(sm.sessions, key)
	sm.mu.Unlock()
	sm.notifySave()
}

func hashMessage(m ChatMessage) string {
	h := sha256.New()
	sep := []byte{0}
	h.Write([]byte(m.Role))
	h.Write(sep)
	h.Write([]byte(m.Name))
	h.Write(sep)
	h.Write([]byte(m.ToolCallID))
	h.Write(sep)
	h.Write(m.Content)
	h.Write(sep)
	h.Write(m.ToolCalls)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func hashTools(tools []ToolItem) string {
	if len(tools) == 0 {
		return ""
	}
	b, _ := json.Marshal(tools)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func isAuxiliaryRequest(messages []ChatMessage, tools []ToolItem) bool {
	if len(messages) == 0 {
		return false
	}
	checkMsg := func(m ChatMessage) bool {
		c := strings.ToLower(m.ContentString())
		return strings.Contains(c, "you name chat sessions") ||
			strings.Contains(c, "conversation summarizer") ||
			strings.Contains(c, "extract facts") ||
			strings.Contains(c, "generate a title") ||
			strings.Contains(c, "the following command was flagged as:") ||
			strings.Contains(c, "command execution confirmation") ||
			strings.Contains(c, "review the conversation above and update") ||
			strings.Contains(c, "update the skill library") ||
			strings.Contains(c, "update two things:\n\n**memory**") ||
			strings.Contains(c, "memory extraction")
	}
	if checkMsg(messages[0]) {
		return true
	}
	start := 0
	if len(messages) > 10 {
		start = len(messages) - 10
	}
	for _, m := range messages[start:] {
		if checkMsg(m) {
			return true
		}
	}
	return false
}

func extractSessionKey(messages []ChatMessage, tools []ToolItem, headers http.Header) (key string, isAux bool) {
	if isAuxiliaryRequest(messages, tools) {
		return "", true
	}

	for _, h := range []string{"X-Session-Id", "X-Hermes-Session-Id", "X-Conversation-Id"} {
		if val := headers.Get(h); val != "" {
			return "hdr_" + strings.TrimSpace(val), false
		}
	}

	// Direct detection: check for explicit Session ID passed in system prompt or message trailer
	for _, m := range messages {
		if m.Role == "system" {
			s := m.ContentString()
			if idx := strings.Index(s, "Session ID: "); idx != -1 {
				sub := s[idx+len("Session ID: "):]
				if endIdx := strings.IndexAny(sub, "\r\n\t "); endIdx != -1 {
					sub = sub[:endIdx]
				}
				sid := strings.TrimSpace(sub)
				if sid != "" {
					return "sid_" + sid, false
				}
			}
		}
	}

	systemText := ""
	firstUser := ""
	for _, m := range messages {
		if m.Role == "system" && systemText == "" {
			systemText = m.ContentString()
			if len(systemText) > 250 {
				systemText = systemText[:250]
			}
		} else if m.Role == "user" && firstUser == "" {
			firstUser = m.ContentString()
			if len(firstUser) > 250 {
				firstUser = firstUser[:250]
			}
		}
		if systemText != "" && firstUser != "" {
			break
		}
	}

	h := sha256.New()
	h.Write([]byte(systemText))
	h.Write([]byte("|"))
	h.Write([]byte(firstUser))
	return hex.EncodeToString(h.Sum(nil)[:16]), false
}

// -----------------------------------------------------------------------------
// Dynamic Model Registry
// -----------------------------------------------------------------------------
type ModelRegistry struct {
	mu          sync.RWMutex
	lastRefresh time.Time
	models      []ModelItem
}

var registry = &ModelRegistry{models: append([]ModelItem(nil), fallbackModels...)}

func (r *ModelRegistry) GetModels() []ModelItem {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ModelItem(nil), r.models...)
}

func parseAGYModels(output string) []ModelItem {
	seen := make(map[string]struct{})
	var models []ModelItem
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.Contains(fields[0], "-") {
			continue
		}
		id := strings.TrimSpace(fields[0])
		name := strings.TrimSpace(strings.TrimPrefix(line, id))
		if id == "" || name == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		models = append(models, ModelItem{ID: id, Name: name})
	}
	return models
}

func (r *ModelRegistry) Refresh(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, agyBin, "models")
	if accts := accountPool.List(); len(accts) > 0 {
		// The model catalog is account-independent; query it through the first profile.
		cmd.Env = agyEnvFor(accts[0])
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("query agy models: %w: %s", err, strings.TrimSpace(string(output)))
	}
	models := parseAGYModels(string(output))
	if len(models) == 0 {
		return errors.New("agy models returned no parseable models")
	}

	r.mu.Lock()
	r.models = models
	r.lastRefresh = time.Now()
	r.mu.Unlock()
	return nil
}

func refreshModelRegistry(ctx context.Context) {
	if err := registry.Refresh(ctx); err != nil {
		log.Printf("[Models] Live catalog refresh failed; using fallback catalog: %v", err)
		return
	}
	models := registry.GetModels()
	log.Printf("[Models] Loaded %d models from agy", len(models))
}

func modelBaseAndEffort(modelID string) (base, embeddedEffort string) {
	for _, suffix := range []string{"-medium", "-high", "-low"} {
		if strings.HasSuffix(modelID, suffix) {
			return strings.TrimSuffix(modelID, suffix), strings.TrimPrefix(suffix, "-")
		}
	}
	return modelID, ""
}

func geminiBaseAndEffort(modelID string) (base, embeddedEffort string) {
	return modelBaseAndEffort(modelID)
}

func getBaseModels() []ModelItem {
	models := registry.GetModels()
	if len(models) == 0 {
		models = fallbackModels
	}
	seen := make(map[string]bool)
	var baseModels []ModelItem

	for _, m := range models {
		baseID, _ := modelBaseAndEffort(m.ID)
		if seen[baseID] || baseID == "" {
			continue
		}
		seen[baseID] = true

		cleanName := m.Name
		for _, suffix := range []string{" (High)", " (Medium)", " (Low)"} {
			cleanName = strings.TrimSuffix(cleanName, suffix)
		}

		baseModels = append(baseModels, ModelItem{
			ID:   baseID,
			Name: cleanName,
		})
	}
	return baseModels
}

// -----------------------------------------------------------------------------
// Tool Calling & Prompt Formatting
// -----------------------------------------------------------------------------
type ToolItem struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

func (m *ChatMessage) ContentString() string {
	if len(m.Content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s
	}
	var parts []map[string]interface{}
	if err := json.Unmarshal(m.Content, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if t, ok := p["type"].(string); ok && t == "text" {
				if txt, ok := p["text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	}
	return string(m.Content)
}

// -----------------------------------------------------------------------------
// Anthropic Messages API Types & Converters
// -----------------------------------------------------------------------------
type AnthropicContentBlock struct {
	Type      string          `json:"type"`                  // "text", "tool_use", "tool_result", "thinking"
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`          // for tool_use
	Name      string          `json:"name,omitempty"`        // for tool_use
	Input     json.RawMessage `json:"input,omitempty"`       // for tool_use (JSON object)
	ToolUseID string          `json:"tool_use_id,omitempty"` // for tool_result
	Content   json.RawMessage `json:"content,omitempty"`     // for tool_result (string or blocks)
	IsError   bool            `json:"is_error,omitempty"`    // for tool_result
}

type AnthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"` // string or []AnthropicContentBlock
}

type AnthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type AnthropicMessagesRequest struct {
	Model           string             `json:"model"`
	Messages        []AnthropicMessage `json:"messages"`
	System          json.RawMessage    `json:"system,omitempty"` // string or []AnthropicContentBlock
	Tools           []AnthropicTool    `json:"tools,omitempty"`
	Stream          bool               `json:"stream,omitempty"`
	MaxTokens       int                `json:"max_tokens,omitempty"`
	Temperature     *float64           `json:"temperature,omitempty"`
	ReasoningEffort string             `json:"reasoning_effort,omitempty"`
}

func convertAnthropicToInternal(req AnthropicMessagesRequest) ([]ChatMessage, []ToolItem, error) {
	var messages []ChatMessage

	// 1. System Prompt
	if len(req.System) > 0 {
		var sysStr string
		if err := json.Unmarshal(req.System, &sysStr); err == nil {
			if strings.TrimSpace(sysStr) != "" {
				b, _ := json.Marshal(sysStr)
				messages = append(messages, ChatMessage{Role: "system", Content: b})
			}
		} else {
			var sysBlocks []AnthropicContentBlock
			if errBlocks := json.Unmarshal(req.System, &sysBlocks); errBlocks == nil {
				var sb strings.Builder
				for _, b := range sysBlocks {
					if b.Text != "" {
						sb.WriteString(b.Text)
						sb.WriteString("\n")
					}
				}
				if txt := strings.TrimSpace(sb.String()); txt != "" {
					b, _ := json.Marshal(txt)
					messages = append(messages, ChatMessage{Role: "system", Content: b})
				}
			}
		}
	}

	// 2. Messages
	for _, m := range req.Messages {
		var contentStr string
		if err := json.Unmarshal(m.Content, &contentStr); err == nil {
			messages = append(messages, ChatMessage{
				Role:    m.Role,
				Content: m.Content,
			})
			continue
		}

		var blocks []AnthropicContentBlock
		if err := json.Unmarshal(m.Content, &blocks); err == nil {
			var textParts []string
			var toolCalls []map[string]interface{}

			for _, b := range blocks {
				switch b.Type {
				case "text":
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case "tool_use":
					tc := map[string]interface{}{
						"id":   b.ID,
						"type": "function",
						"function": map[string]interface{}{
							"name":      b.Name,
							"arguments": string(b.Input),
						},
					}
					toolCalls = append(toolCalls, tc)
				case "tool_result":
					var resText string
					if errC := json.Unmarshal(b.Content, &resText); errC == nil {
						// plain string
					} else {
						var subBlocks []AnthropicContentBlock
						if errSB := json.Unmarshal(b.Content, &subBlocks); errSB == nil {
							var sb strings.Builder
							for _, sbBlock := range subBlocks {
								if sbBlock.Text != "" {
									sb.WriteString(sbBlock.Text)
									sb.WriteString("\n")
								}
							}
							resText = strings.TrimSpace(sb.String())
						} else {
							resText = string(b.Content)
						}
					}
					resB, _ := json.Marshal(resText)
					messages = append(messages, ChatMessage{
						Role:       "tool",
						ToolCallID: b.ToolUseID,
						Content:    resB,
					})
				}
			}

			if len(textParts) > 0 || len(toolCalls) > 0 {
				joinedText := strings.Join(textParts, "\n\n")
				tb, _ := json.Marshal(joinedText)
				cm := ChatMessage{
					Role:    m.Role,
					Content: tb,
				}
				if len(toolCalls) > 0 {
					tcb, _ := json.Marshal(toolCalls)
					cm.ToolCalls = tcb
				}
				messages = append(messages, cm)
			}
		}
	}

	// 3. Tools
	var tools []ToolItem
	for _, t := range req.Tools {
		ti := ToolItem{
			Type: "function",
		}
		ti.Function.Name = t.Name
		ti.Function.Description = t.Description
		ti.Function.Parameters = t.InputSchema
		tools = append(tools, ti)
	}

	return messages, tools, nil
}

func formatToolsPrompt(tools []ToolItem) string {
	if len(tools) == 0 {
		return ""
	}
	b, _ := json.MarshalIndent(tools, "", "  ")
	return fmt.Sprintf(`
[AVAILABLE TOOLS]
%s

[CRITICAL INSTRUCTIONS FOR AI AGENT COMPLETION]
You are acting as the backend AI completion model for an external AI Agent.
- You are an external completion model. You do NOT have terminal access. NEVER attempt to execute bash commands, scripts, or local CLI calls like 'agy' to create subagents. When asked to delegate or run subagents, choose strictly from [AVAILABLE TOOLS] (e.g. 'delegate_task' or client tools).
- You DO NOT have permission to use or execute any local system tools directly. Native tool calls (run_command, terminal, file or browser tools) are always DENIED; never call or retry them.
- When an action or information retrieval is genuinely needed, choose from [AVAILABLE TOOLS] and respond with:
<tool_call>
{"name": "tool_name", "arguments": {"param": "value"}}
</tool_call>
- SUBAGENT DELEGATION: When spawning or delegating tasks to subagents (e.g. 'delegate_task' with 'tasks' or 'goal'):
  ALWAYS provide a concise user-facing message explaining that subagent(s) are being created and stating their specific goal.
- SUBAGENT STATUS: When the user asks about subagents or background tasks (e.g. "como está o subagente?", "tem subagente?", "status"):
  If you have 'delegate_task', call it with {"action": "list"} to query running subagents, and clearly report active subagents, their IDs, and goals to the user.
- SUBAGENT RESULTS: When subagent results return (e.g. [ASYNC DELEGATION BATCH COMPLETE] or [Tool Result for 'delegate_task']):
  Report and synthesize their findings clearly to the user.
- IMPORTANT COMPLETION RULE: Once the tool output provides the necessary data or the requested action has been performed, DO NOT call any more tools. Respond directly to the user in normal, helpful text with your final answer, confirmation, or summary.
`, string(b))
}

func buildToolCallMap(messages []ChatMessage) map[string]string {
	m := make(map[string]string)
	for _, msg := range messages {
		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" {
			var tcList []struct {
				ID       string `json:"id"`
				CallID   string `json:"call_id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if err := json.Unmarshal(msg.ToolCalls, &tcList); err == nil {
				for _, tc := range tcList {
					name := strings.TrimSpace(tc.Function.Name)
					if name != "" {
						if tc.ID != "" {
							m[tc.ID] = name
						}
						if tc.CallID != "" {
							m[tc.CallID] = name
						}
					}
				}
			}
		}
	}
	return m
}

const maxAnchorPromptChars = 120000 // 120 KB safe buffer limit for AGY anchor prompts

func formatConversation(messages []ChatMessage, toolsPrompt string) string {
	var sb strings.Builder
	if toolsPrompt != "" {
		sb.WriteString(toolsPrompt)
		sb.WriteString("\n\n")
	}

	reminder := ""
	if toolsPrompt != "" {
		reminder = "[CRITICAL REMINDER]\n" +
			"You are the completion engine for the AI Agent. Do NOT invoke local tools directly.\n" +
			noLocalExecReminder + "\n" +
			"- If an action/tool call is genuinely needed, choose from [AVAILABLE TOOLS] and respond with:\n" +
			"<tool_call>\n{\"name\": \"tool_name\", \"arguments\": {...}}\n</tool_call>\n" +
			"- When dispatching subagents (e.g. 'delegate_task'), inform the user before <tool_call> of the subagent's goal.\n" +
			"- If asked about subagents or background tasks, invoke 'delegate_task' with {\"action\": \"list\"} and report active subagents.\n" +
			"- NEVER simulate tool execution or fake tool results (do NOT write '[Tool Result for ...]').\n" +
			"- When calling a tool, STOP immediately after </tool_call>. Wait for the real tool result before providing explanations or final deliverables.\n" +
			"- If the user request is satisfied or no further tool is needed, DO NOT call tools. Respond directly in normal text with your final response.\n\n"
	}
	footer := reminder + "Assistant:"

	toolCallMap := buildToolCallMap(messages)
	totalMsgs := len(messages)

	// Keep the most recent 6 messages in the high-fidelity window
	recentWindowSize := 6
	cutoff := totalMsgs - recentWindowSize
	if cutoff < 0 {
		cutoff = 0
	}

	// Format each message individually with appropriate fidelity level
	rendered := make([]string, totalMsgs)
	for i, msg := range messages {
		isHistorical := i < cutoff && i > 0 // message 0 is system instructions; messages >= cutoff are recent window
		c := msg.ContentString()

		switch msg.Role {
		case "system":
			if len(c) > 20000 {
				c = utf8Head(c, 10000) + "\n\n[... system instructions middle truncated ...]\n\n" + utf8Tail(c, 8000)
			}
			rendered[i] = "[System Instructions]:\n" + c + "\n\n"

		case "user":
			if isHistorical {
				if len(c) > 1000 {
					c = utf8Head(c, 600) + "\n\n[... historical user prompt truncated ...]\n\n" + utf8Tail(c, 200)
				}
			} else {
				if len(c) > 50000 {
					c = utf8Head(c, 25000) + "\n\n[... user input middle truncated to fit buffer ...]\n\n" + utf8Tail(c, 25000)
				}
			}
			rendered[i] = "User: " + c + "\n\n"

		case "assistant":
			var asb strings.Builder
			if c != "" {
				if isHistorical {
					if len(c) > 800 {
						c = utf8Head(c, 400) + "\n\n[... historical assistant response truncated ...]\n\n" + utf8Tail(c, 200)
					}
				} else {
					if len(c) > 8000 {
						c = utf8Head(c, 4000) + "\n\n[... content truncated for brevity ...]\n\n" + utf8Tail(c, 2000)
					}
				}
				asb.WriteString("Assistant: " + c + "\n\n")
			}
			if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" {
				var tcList []struct {
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				}
				_ = json.Unmarshal(msg.ToolCalls, &tcList)
				for _, tc := range tcList {
					argStr := string(tc.Function.Arguments)
					if strings.HasPrefix(argStr, "\"") {
						var unq string
						_ = json.Unmarshal(tc.Function.Arguments, &unq)
						argStr = unq
					}
					if isHistorical && len(argStr) > 400 {
						argStr = utf8Head(argStr, 200) + "...}"
					}
					asb.WriteString(fmt.Sprintf("<tool_call>\n{\"name\": \"%s\", \"arguments\": %s}\n</tool_call>\n\n", tc.Function.Name, argStr))
				}
			}
			rendered[i] = asb.String()

		case "tool":
			toolName := msg.Name
			if (toolName == "" || toolName == "tool") && msg.ToolCallID != "" {
				if resolved, ok := toolCallMap[msg.ToolCallID]; ok && resolved != "" {
					toolName = resolved
				}
			}
			if toolName == "" {
				toolName = "tool"
			}
			if isHistorical {
				if len(c) > 400 {
					c = utf8Head(c, 250) + "\n\n[... historical output truncated ...]\n\n" + utf8Tail(c, 100)
				}
			} else {
				if len(c) > 4000 {
					c = utf8Head(c, 2000) + "\n\n[... content truncated for brevity ...]\n\n" + utf8Tail(c, 1000)
				}
			}
			rendered[i] = fmt.Sprintf("[Tool Result for '%s']:\n%s\n\n", toolName, c)
		}
	}

	// Calculate budget
	fixedLen := sb.Len() + len(footer)
	availableForMessages := maxAnchorPromptChars - fixedLen
	if availableForMessages < 20000 {
		availableForMessages = 20000
	}

	totalMsgLen := 0
	for _, r := range rendered {
		totalMsgLen += len(r)
	}

	// If total message length exceeds budget, prune oldest historical messages
	// Keep message 0 if it's system; keep recent window (cutoff..end); prune from start of historical
	omittedCount := 0
	startHistoricalIdx := 0
	if totalMsgs > 0 && messages[0].Role == "system" {
		startHistoricalIdx = 1
	}

	currIdx := startHistoricalIdx
	for totalMsgLen > availableForMessages && currIdx < cutoff {
		totalMsgLen -= len(rendered[currIdx])
		rendered[currIdx] = ""
		currIdx++
		omittedCount++
	}

	// Write messages
	if totalMsgs > 0 && messages[0].Role == "system" {
		sb.WriteString(rendered[0])
	}
	if omittedCount > 0 {
		sb.WriteString(fmt.Sprintf("[... Note: %d earlier conversation messages omitted to fit context window ...]\n\n", omittedCount))
	}
	for i := currIdx; i < totalMsgs; i++ {
		if rendered[i] != "" {
			sb.WriteString(rendered[i])
		}
	}

	sb.WriteString(footer)
	return sanitizePromptUTF8(sb.String())
}

func formatDeltaPrompt(messages []ChatMessage, startIndex int) string {
	var sb strings.Builder
	toolCallMap := buildToolCallMap(messages)

	for i := startIndex; i < len(messages); i++ {
		msg := messages[i]
		c := msg.ContentString()

		// If the first message in the delta is the assistant message from the immediately
		// preceding turn, AGY already has it recorded in its transcript as PLANNER_RESPONSE.
		// Skip it to avoid duplicate assistant monologue/tool tags!
		if i == startIndex && msg.Role == "assistant" {
			continue
		}

		switch msg.Role {
		case "tool":
			toolName := msg.Name
			if (toolName == "" || toolName == "tool") && msg.ToolCallID != "" {
				if resolved, ok := toolCallMap[msg.ToolCallID]; ok && resolved != "" {
					toolName = resolved
				}
			}
			if toolName == "" {
				toolName = "tool"
			}
			if len(c) > 4000 {
				c = utf8Head(c, 2000) + "\n\n[... content truncated for brevity ...]\n\n" + utf8Tail(c, 1000)
			}
			sb.WriteString(fmt.Sprintf("[Tool Result for '%s']:\n%s\n\n", toolName, c))

		case "user":
			if len(c) > 50000 {
				c = utf8Head(c, 25000) + "\n\n[... user input middle truncated to fit buffer ...]\n\n" + utf8Tail(c, 25000)
			}
			sb.WriteString("User: " + c + "\n\n")

		case "assistant":
			if c != "" {
				if len(c) > 8000 {
					c = utf8Head(c, 4000) + "\n\n[... content truncated for brevity ...]\n\n" + utf8Tail(c, 2000)
				}
				sb.WriteString("Assistant: " + c + "\n\n")
			}
			if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" {
				var tcList []struct {
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				}
				_ = json.Unmarshal(msg.ToolCalls, &tcList)
				for _, tc := range tcList {
					argStr := string(tc.Function.Arguments)
					if strings.HasPrefix(argStr, "\"") {
						var unq string
						_ = json.Unmarshal(tc.Function.Arguments, &unq)
						argStr = unq
					}
					sb.WriteString(fmt.Sprintf("<tool_call>\n{\"name\": \"%s\", \"arguments\": %s}\n</tool_call>\n\n", tc.Function.Name, argStr))
				}
			}
		}
	}

	sb.WriteString("[CRITICAL REMINDER]\n")
	sb.WriteString("You are the completion engine for the AI Agent. Do NOT invoke local tools directly.\n")
	sb.WriteString(noLocalExecReminder + "\n")
	sb.WriteString("- If an action/tool call is genuinely needed, choose from [AVAILABLE TOOLS] and respond with:\n")
	sb.WriteString("<tool_call>\n{\"name\": \"tool_name\", \"arguments\": {...}}\n</tool_call>\n")
	sb.WriteString("- When dispatching subagents (e.g. 'delegate_task'), inform the user before <tool_call> of the subagent's goal.\n")
	sb.WriteString("- If asked about subagent status, invoke 'delegate_task' with {\"action\": \"list\"} and report active subagents.\n")
	sb.WriteString("- NEVER simulate tool execution or fake tool results (do NOT write '[Tool Result for ...]').\n")
	sb.WriteString("- When calling a tool, STOP immediately after </tool_call>. Wait for the real tool result before providing explanations or final deliverables.\n")
	sb.WriteString("- If the previous tool result is sufficient or the task is finished, DO NOT call more tools. Respond directly to the user in normal text with your final response.\n\n")
	sb.WriteString("Assistant:")

	return sanitizePromptUTF8(sb.String())
}

// -----------------------------------------------------------------------------
// Tool Call Parsing & Output Sanitization
// -----------------------------------------------------------------------------
type ParsedToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

var (
	tagRegex        = regexp.MustCompile(`(?s)<(?:tool_call|function_call)>(.*?)</(?:tool_call|function_call)>`)
	blockRegex      = regexp.MustCompile("(?s)```(?:tool_call|tool_code|json|python)?\\s*(?:<tool_call>)?\\s*({[\\s\\S]*?\"name\"\\s*:\\s*\"[^\"]+\"[\\s\\S]*?})\\s*(?:</tool_call>)?\\s*```")
	bareToolRegex   = regexp.MustCompile(`(?s)(?:^|\n)\s*(?:tool_call|function_call):?\s*(\{\s*"name"\s*:\s*"[^"]+"[\s\S]*?\})`)
	bareMarkerRegex = regexp.MustCompile(`(?s)(?:^|\n)\s*(?:tool_call|function_call):?\s*\{`)
	internalRegex   = regexp.MustCompile(`call:(?:default_api:)?([a-zA-Z0-9_-]+)\{([^}]+)\}`)
	thinkRegex      = regexp.MustCompile(`(?s)<(?:think|thought)>(.*?)</(?:think|thought)>`)
	toolCallCounter atomic.Uint64
)

func extractJSONObject(s string) (string, int) {
	start := strings.Index(s, "{")
	if start == -1 {
		return "", -1
	}
	depth := 0
	inString := false
	escaped := false

	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
		} else {
			if ch == '"' {
				inString = true
			} else if ch == '{' {
				depth++
			} else if ch == '}' {
				depth--
				if depth == 0 {
					return s[start : i+1], i + 1
				}
			}
		}
	}
	return "", -1
}

func nextToolCallID() string {
	n := toolCallCounter.Add(1)
	return fmt.Sprintf("call_%d_%x", n, time.Now().UnixNano()&0xffff)
}

// hashToolCall computes a 64-bit FNV-1a hash of tool name and arguments.
// It executes in O(L) time where L = len(name) + len(args) with O(1) auxiliary heap memory.
func hashToolCall(name, args string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(name); i++ {
		h ^= uint64(name[i])
		h *= prime64
	}
	h ^= uint64('|')
	h *= prime64
	for i := 0; i < len(args); i++ {
		h ^= uint64(args[i])
		h *= prime64
	}
	return h
}

// isClosingValueQuote performs O(1) lookahead skipping whitespace to determine
// whether a double quote closes a JSON string value or is an unescaped literal inside a script.
func isClosingValueQuote(raw string, i int, n int) bool {
	j := i + 1
	for j < n && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\r' || raw[j] == '\n') {
		j++
	}
	if j >= n {
		return true
	}
	ch := raw[j]
	switch ch {
	case '}', ']':
		return true
	case ',':
		// After a comma in a JSON object, we expect a key '"' or closing '}' / ']'
		k := j + 1
		for k < n && (raw[k] == ' ' || raw[k] == '\t' || raw[k] == '\r' || raw[k] == '\n') {
			k++
		}
		if k >= n || raw[k] == '"' || raw[k] == '}' || raw[k] == ']' {
			return true
		}
		return false
	default:
		return false
	}
}

// sanitizeJSONResilient sanitizes LLM JSON output in a single O(N) pass byte FSM.
// It natively handles:
// - Python triple quotes (""" and ''')
// - Bash heredocs and scripts with literal unescaped quotes
// - Raw newlines, carriage returns, and tabs in strings
// - Invalid escape sequences (\d, \s, \`, \$, single backslashes)
// - Trailing commas before } or ]
func sanitizeJSONResilient(raw string) string {
	var sb strings.Builder
	sb.Grow(len(raw) + 128)
	n := len(raw)

	const (
		stStructural = iota
		stKey
		stValueString
		stTripleQuote
		stTripleSingle
	)

	state := stStructural
	expectingKey := true

	for i := 0; i < n; i++ {
		ch := raw[i]

		switch state {
		case stStructural:
			if ch == '{' || ch == ',' {
				expectingKey = true
				if ch == ',' {
					// O(1) lookahead: remove trailing comma before } or ]
					j := i + 1
					for j < n && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\r' || raw[j] == '\n') {
						j++
					}
					if j < n && (raw[j] == '}' || raw[j] == ']') {
						continue
					}
				}
				sb.WriteByte(ch)
			} else if ch == ':' {
				expectingKey = false
				sb.WriteByte(ch)
			} else if ch == '}' {
				expectingKey = false
				sb.WriteByte(ch)
			} else if ch == '"' {
				if expectingKey {
					state = stKey
					sb.WriteByte(ch)
				} else {
					if i+2 < n && raw[i+1] == '"' && raw[i+2] == '"' {
						state = stTripleQuote
						sb.WriteByte('"')
						i += 2
					} else {
						state = stValueString
						sb.WriteByte(ch)
					}
				}
			} else if ch == '\'' {
				if !expectingKey && i+2 < n && raw[i+1] == '\'' && raw[i+2] == '\'' {
					state = stTripleSingle
					sb.WriteByte('"')
					i += 2
				} else {
					sb.WriteByte(ch)
				}
			} else {
				sb.WriteByte(ch)
			}

		case stKey:
			if ch == '"' {
				state = stStructural
				sb.WriteByte(ch)
			} else if ch == '\\' {
				if i+1 < n {
					sb.WriteByte('\\')
					sb.WriteByte(raw[i+1])
					i++
				} else {
					sb.WriteString(`\\`)
				}
			} else {
				sb.WriteByte(ch)
			}

		case stValueString:
			if ch == '\\' {
				if i+1 < n {
					nxt := raw[i+1]
					switch nxt {
					case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
						sb.WriteByte('\\')
						sb.WriteByte(nxt)
						i++
					case 'u':
						isHex := func(b byte) bool {
							return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
						}
						if i+5 < n && isHex(raw[i+2]) && isHex(raw[i+3]) && isHex(raw[i+4]) && isHex(raw[i+5]) {
							sb.WriteByte('\\')
							sb.WriteByte('u')
							sb.WriteByte(raw[i+2])
							sb.WriteByte(raw[i+3])
							sb.WriteByte(raw[i+4])
							sb.WriteByte(raw[i+5])
							i += 5
						} else {
							sb.WriteString(`\\`)
							sb.WriteByte('u')
							i++
						}
					default:
						sb.WriteString(`\\`)
						sb.WriteByte(nxt)
						i++
					}
				} else {
					sb.WriteString(`\\`)
				}
			} else if ch == '"' {
				if isClosingValueQuote(raw, i, n) {
					state = stStructural
					sb.WriteByte('"')
				} else {
					sb.WriteString(`\"`)
				}
			} else if ch == '\n' {
				sb.WriteString(`\n`)
			} else if ch == '\r' {
				sb.WriteString(`\r`)
			} else if ch == '\t' {
				sb.WriteString(`\t`)
			} else {
				sb.WriteByte(ch)
			}

		case stTripleQuote:
			if i+2 < n && raw[i] == '"' && raw[i+1] == '"' && raw[i+2] == '"' {
				state = stStructural
				sb.WriteByte('"')
				i += 2
				continue
			}
			if ch == '"' {
				sb.WriteString(`\"`)
			} else if ch == '\\' {
				if i+1 < n && (raw[i+1] == '"' || raw[i+1] == '\\' || raw[i+1] == 'n' || raw[i+1] == 'r' || raw[i+1] == 't') {
					sb.WriteByte('\\')
					sb.WriteByte(raw[i+1])
					i++
				} else {
					sb.WriteString(`\\`)
				}
			} else if ch == '\n' {
				sb.WriteString(`\n`)
			} else if ch == '\r' {
				sb.WriteString(`\r`)
			} else if ch == '\t' {
				sb.WriteString(`\t`)
			} else {
				sb.WriteByte(ch)
			}

		case stTripleSingle:
			if i+2 < n && raw[i] == '\'' && raw[i+1] == '\'' && raw[i+2] == '\'' {
				state = stStructural
				sb.WriteByte('"')
				i += 2
				continue
			}
			if ch == '"' {
				sb.WriteString(`\"`)
			} else if ch == '\\' {
				if i+1 < n && (raw[i+1] == '"' || raw[i+1] == '\\' || raw[i+1] == 'n' || raw[i+1] == 'r' || raw[i+1] == 't') {
					sb.WriteByte('\\')
					sb.WriteByte(raw[i+1])
					i++
				} else {
					sb.WriteString(`\\`)
				}
			} else if ch == '\n' {
				sb.WriteString(`\n`)
			} else if ch == '\r' {
				sb.WriteString(`\r`)
			} else if ch == '\t' {
				sb.WriteString(`\t`)
			} else {
				sb.WriteByte(ch)
			}
		}
	}

	return sb.String()
}

func sanitizeJSON(raw string) string {
	return sanitizeJSONResilient(raw)
}

func tryUnmarshalToolCall(data string) []ParsedToolCall {
	var single struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Calls     []struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"calls"`
		ToolCalls []struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"tool_calls"`
	}

	if err := json.Unmarshal([]byte(data), &single); err == nil {
		if single.Name != "" && single.Name != "tool_call" {
			argsStr := normalizeArgs(single.Arguments)
			if argsStr == "{}" {
				var rawMap map[string]json.RawMessage
				if errMap := json.Unmarshal([]byte(data), &rawMap); errMap == nil {
					delete(rawMap, "name")
					delete(rawMap, "id")
					delete(rawMap, "type")
					delete(rawMap, "calls")
					delete(rawMap, "tool_calls")
					if len(rawMap) > 0 {
						if b, errM := json.Marshal(rawMap); errM == nil {
							argsStr = string(b)
						}
					}
				}
			}

			return []ParsedToolCall{{
				ID:   nextToolCallID(),
				Type: "function",
				Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{
					Name:      strings.TrimSpace(single.Name),
					Arguments: argsStr,
				},
			}}
		}

		if len(single.Calls) > 0 {
			var res []ParsedToolCall
			for _, c := range single.Calls {
				if c.Name != "" {
					res = append(res, ParsedToolCall{
						ID:   nextToolCallID(),
						Type: "function",
						Function: struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						}{
							Name:      strings.TrimSpace(c.Name),
							Arguments: normalizeArgs(c.Arguments),
						},
					})
				}
			}
			if len(res) > 0 {
				return res
			}
		}

		if len(single.ToolCalls) > 0 {
			var res []ParsedToolCall
			for _, c := range single.ToolCalls {
				if c.Name != "" {
					res = append(res, ParsedToolCall{
						ID:   nextToolCallID(),
						Type: "function",
						Function: struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						}{
							Name:      strings.TrimSpace(c.Name),
							Arguments: normalizeArgs(c.Arguments),
						},
					})
				}
			}
			if len(res) > 0 {
				return res
			}
		}

		if single.Name == "tool_call" && len(single.Arguments) > 0 {
			var sub struct {
				Calls []struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"calls"`
			}
			if errSub := json.Unmarshal(single.Arguments, &sub); errSub == nil && len(sub.Calls) > 0 {
				var res []ParsedToolCall
				for _, c := range sub.Calls {
					if c.Name != "" {
						res = append(res, ParsedToolCall{
							ID:   nextToolCallID(),
							Type: "function",
							Function: struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							}{
								Name:      strings.TrimSpace(c.Name),
								Arguments: normalizeArgs(c.Arguments),
							},
						})
					}
				}
				if len(res) > 0 {
					return res
				}
			}
			return []ParsedToolCall{{
				ID:   nextToolCallID(),
				Type: "function",
				Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{
					Name:      "tool_call",
					Arguments: normalizeArgs(single.Arguments),
				},
			}}
		}
	}

	var arr []struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(data), &arr); err == nil && len(arr) > 0 {
		var res []ParsedToolCall
		for _, item := range arr {
			if item.Name != "" {
				res = append(res, ParsedToolCall{
					ID:   nextToolCallID(),
					Type: "function",
					Function: struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					}{
						Name:      strings.TrimSpace(item.Name),
						Arguments: normalizeArgs(item.Arguments),
					},
				})
			}
		}
		if len(res) > 0 {
			return res
		}
	}

	return nil
}

func fallbackHeuristicParse(raw string) []ParsedToolCall {
	nameIdx := strings.Index(raw, `"name"`)
	if nameIdx == -1 {
		return nil
	}
	afterName := raw[nameIdx+6:]
	colonIdx := strings.Index(afterName, ":")
	if colonIdx == -1 {
		return nil
	}
	valPart := strings.TrimSpace(afterName[colonIdx+1:])
	if len(valPart) == 0 || valPart[0] != '"' {
		return nil
	}
	endQuote := strings.Index(valPart[1:], `"`)
	if endQuote == -1 {
		return nil
	}
	toolName := strings.TrimSpace(valPart[1 : endQuote+1])
	if toolName == "" || toolName == "tool_call" {
		return nil
	}

	argsMap := make(map[string]string)
	for _, paramKey := range []string{"CommandLine", "command", "cmd", "Content", "content", "Path", "path", "code"} {
		pIdx := strings.Index(raw, `"`+paramKey+`"`)
		if pIdx != -1 {
			pRest := raw[pIdx+len(paramKey)+2:]
			cIdx := strings.Index(pRest, ":")
			if cIdx != -1 {
				vPart := strings.TrimSpace(pRest[cIdx+1:])
				if len(vPart) > 0 && vPart[0] == '"' {
					vRest := vPart[1:]
					endQ := strings.LastIndex(vRest, `"`)
					if endQ != -1 {
						argsMap[paramKey] = vRest[:endQ]
					} else {
						argsMap[paramKey] = vRest
					}
				}
			}
		}
	}

	var argsStr string
	if len(argsMap) > 0 {
		b, _ := json.Marshal(argsMap)
		argsStr = string(b)
	} else {
		argsStr = "{}"
	}

	return []ParsedToolCall{{
		ID:   nextToolCallID(),
		Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{
			Name:      toolName,
			Arguments: argsStr,
		},
	}}
}

func parseToolCallJSON(raw string) []ParsedToolCall {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	// Tier 1: strict RFC 8259 unmarshal
	if calls := tryUnmarshalToolCall(raw); len(calls) > 0 {
		return calls
	}

	// Tier 2: Resilient O(N) single-pass byte FSM sanitizer
	sanitized := sanitizeJSONResilient(raw)
	if calls := tryUnmarshalToolCall(sanitized); len(calls) > 0 {
		return calls
	}

	// Tier 3: Heuristic extraction for extreme malformed cases
	return fallbackHeuristicParse(raw)
}

func formatSubagentAnnouncement(toolCalls []ParsedToolCall) string {
	for _, tc := range toolCalls {
		switch tc.Function.Name {
		case "delegate_task":
			var args struct {
				Action string `json:"action"`
				Goal   string `json:"goal"`
				Tasks  []struct {
					Goal string `json:"goal"`
				} `json:"tasks"`
			}
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			action := strings.ToLower(strings.TrimSpace(args.Action))
			if action == "list" {
				return "Consultando status dos subagentes ativos..."
			} else if action == "stop" {
				return "Encerrando subagente..."
			} else if action == "steer" {
				return "Enviando novas instruções para o subagente..."
			}
			var goals []string
			if len(args.Tasks) > 0 {
				for _, t := range args.Tasks {
					if t.Goal != "" {
						g := strings.TrimSpace(t.Goal)
						if len(g) > 90 {
							g = utf8Head(g, 87) + "..."
						}
						goals = append(goals, g)
					}
				}
			} else if args.Goal != "" {
				g := strings.TrimSpace(args.Goal)
				if len(g) > 90 {
					g = utf8Head(g, 87) + "..."
				}
				goals = append(goals, g)
			}
			if len(goals) > 0 {
				return fmt.Sprintf("Despachando %d subagente(s) em segundo plano:\n- %s", len(goals), strings.Join(goals, "\n- "))
			}
			return "Despachando subagente em segundo plano..."

		case "mcp__antigravity__antigravity_run", "antigravity_run":
			var args struct {
				Prompt string `json:"prompt"`
			}
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			p := strings.TrimSpace(args.Prompt)
			if len(p) > 90 {
				p = utf8Head(p, 87) + "..."
			}
			if p != "" {
				return fmt.Sprintf("Iniciando subagente Antigravity: %s", p)
			}
			return "Iniciando subagente Antigravity em segundo plano..."

		case "mcp__antigravity__agy_run_code_agent", "agy_run_code_agent":
			var args struct {
				Task string `json:"task"`
			}
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			t := strings.TrimSpace(args.Task)
			if len(t) > 90 {
				t = utf8Head(t, 87) + "..."
			}
			if t != "" {
				return fmt.Sprintf("Iniciando Code Agent Antigravity: %s", t)
			}
			return "Iniciando Code Agent Antigravity..."

		case "mcp__antigravity__agy_run_research_agent", "agy_run_research_agent":
			var args struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			q := strings.TrimSpace(args.Query)
			if len(q) > 90 {
				q = utf8Head(q, 87) + "..."
			}
			if q != "" {
				return fmt.Sprintf("Iniciando Research Agent Antigravity: %s", q)
			}
			return "Iniciando Research Agent Antigravity..."

		case "mcp__antigravity__antigravity_list_subagents", "antigravity_list_subagents":
			return "Consultando histórico e status de subagentes Antigravity..."
		}
	}
	return ""
}

func parseToolCalls(text string) (cleanText string, toolCalls []ParsedToolCall) {
	cleaned := text

	// 1. Tag format: <tool_call>...</tool_call> and <function_call>...</function_call>
	matches := tagRegex.FindAllStringSubmatch(text, -1)
	var successfullyParsedTags []string
	for _, m := range matches {
		raw := strings.TrimSpace(m[1])
		raw = strings.TrimPrefix(raw, "```json")
		raw = strings.TrimPrefix(raw, "```")
		raw = strings.TrimSuffix(raw, "```")
		raw = strings.TrimSpace(raw)

		parsed := parseToolCallJSON(raw)
		if len(parsed) > 0 {
			successfullyParsedTags = append(successfullyParsedTags, m[0])
			for _, tc := range parsed {
				tc.Index = len(toolCalls)
				toolCalls = append(toolCalls, tc)
			}
		}
	}
	// Zero-Drop: only strip tags that were successfully converted to tool calls
	for _, tagMatch := range successfullyParsedTags {
		cleaned = strings.Replace(cleaned, tagMatch, "", 1)
	}

	// 2. Block format: ```tool_call ... ```
	bMatches := blockRegex.FindAllStringSubmatch(cleaned, -1)
	for _, m := range bMatches {
		raw := strings.TrimSpace(m[1])
		parsed := parseToolCallJSON(raw)
		if len(parsed) > 0 {
			for _, tc := range parsed {
				tc.Index = len(toolCalls)
				toolCalls = append(toolCalls, tc)
			}
			cleaned = strings.Replace(cleaned, m[0], "", 1)
		}
	}

	// 3. Bare markers: tool_call: {...}
	for {
		loc := bareMarkerRegex.FindStringIndex(cleaned)
		if loc == nil {
			break
		}
		braceIdx := loc[1] - 1
		jsonStr, endOffset := extractJSONObject(cleaned[braceIdx:])
		if endOffset == -1 {
			break
		}
		parsed := parseToolCallJSON(jsonStr)
		if len(parsed) > 0 {
			for _, tc := range parsed {
				tc.Index = len(toolCalls)
				toolCalls = append(toolCalls, tc)
			}
			cleaned = cleaned[:loc[0]] + cleaned[braceIdx+endOffset:]
		} else {
			break
		}
	}

	// 4. Internal API: call:default_api:tool{...}
	iMatches := internalRegex.FindAllStringSubmatch(cleaned, -1)
	for _, m := range iMatches {
		tname := m[1]
		argsStr := "{" + m[2] + "}"
		tc := ParsedToolCall{
			Index: len(toolCalls),
			ID:    nextToolCallID(),
			Type:  "function",
		}
		tc.Function.Name = strings.TrimSpace(tname)
		tc.Function.Arguments = argsStr
		toolCalls = append(toolCalls, tc)
	}
	cleaned = internalRegex.ReplaceAllString(cleaned, "")

	// 5. O(1) Memory deduplication using FNV-1a 64-bit integer hash table
	if len(toolCalls) > 1 {
		var uniqueCalls []ParsedToolCall
		seen := make(map[uint64]struct{}, len(toolCalls))
		for _, tc := range toolCalls {
			h := hashToolCall(tc.Function.Name, tc.Function.Arguments)
			if _, exists := seen[h]; !exists {
				seen[h] = struct{}{}
				tc.Index = len(uniqueCalls)
				uniqueCalls = append(uniqueCalls, tc)
			}
		}
		toolCalls = uniqueCalls
	}

	cleanText = strings.TrimSpace(cleaned)
	cleanText = strings.Trim(cleanText, "` \t\r\n")

	if len(toolCalls) > 0 {
		firstMarkerIdx := -1
		markerPatterns := []string{"<tool_call>", "<function_call>", "```tool_call", "tool_call:", "function_call:", "call:default_api:"}
		for _, pat := range markerPatterns {
			if idx := strings.Index(text, pat); idx != -1 {
				if firstMarkerIdx == -1 || idx < firstMarkerIdx {
					firstMarkerIdx = idx
				}
			}
		}

		if firstMarkerIdx != -1 {
			preamble := strings.TrimSpace(text[:firstMarkerIdx])
			preamble = thinkRegex.ReplaceAllString(preamble, "")
			preamble = strings.Trim(preamble, "` \t\r\n")
			if strings.Contains(preamble, "[Tool Result") || strings.Contains(preamble, "Tool Result for") {
				preamble = ""
			}
			cleanText = preamble
		} else {
			cleanText = ""
		}

		if cleanText == "" {
			if ann := formatSubagentAnnouncement(toolCalls); ann != "" {
				cleanText = ann
			}
		}
	} else {
		if strings.Contains(cleanText, "[Tool Result") || strings.Contains(cleanText, "Tool Result for") {
			toolResultRegex := regexp.MustCompile(`(?s)\[Tool Result for '[^']+'\]:.*?(?:\n\n|$)`)
			cleanText = strings.TrimSpace(toolResultRegex.ReplaceAllString(cleanText, ""))
		}

		// Zero-Drop Guarantee: if no tool calls were recognized, never drop text into empty response
		if cleanText == "" && strings.TrimSpace(text) != "" {
			cleanText = strings.TrimSpace(text)
		}
	}

	return cleanText, toolCalls
}

func normalizeArgs(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(raw, &obj); err == nil {
		b, _ := json.Marshal(obj)
		return string(b)
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		trimmed := strings.TrimSpace(str)
		if strings.HasPrefix(trimmed, "{") {
			return trimmed
		}
		b, _ := json.Marshal(map[string]string{"input": str})
		return string(b)
	}
	return "{}"
}

// -----------------------------------------------------------------------------
// Transcript Reasoning & Tools Extractor (Cached & Heap-Optimized)
// -----------------------------------------------------------------------------
type transcriptCacheEntry struct {
	modTime    time.Time
	fileSize   int64
	reasoning  string
	accessedAt time.Time
}

var (
	tCacheMu sync.RWMutex
	tCache   = make(map[string]transcriptCacheEntry)

	scanBufPool = sync.Pool{
		New: func() interface{} {
			b := make([]byte, 256*1024)
			return &b
		},
	}
)

func extractReasoningFromTranscript(convID string) string {
	if convID == "" {
		return ""
	}
	var transcriptPath string
	for _, dir := range allBrainDirs() {
		p := filepath.Join(dir, convID, ".system_generated/logs/transcript.jsonl")
		if _, err := os.Stat(p); err == nil {
			transcriptPath = p
			break
		}
	}
	if transcriptPath == "" {
		return ""
	}

	fi, err := os.Stat(transcriptPath)
	if err != nil {
		return ""
	}

	tCacheMu.RLock()
	cached, found := tCache[convID]
	if found && cached.modTime.Equal(fi.ModTime()) && cached.fileSize == fi.Size() {
		tCacheMu.RUnlock()
		return cached.reasoning
	}
	tCacheMu.RUnlock()

	f, err := os.Open(transcriptPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	var executedTools []string
	var thinkingBlocks []string

	scanner := bufio.NewScanner(f)
	bufPtr := scanBufPool.Get().(*[]byte)
	defer scanBufPool.Put(bufPtr)
	scanner.Buffer(*bufPtr, 1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		var entry struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			ToolCalls []struct {
				Name string            `json:"name"`
				Args map[string]string `json:"args"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry.Type == "USER_INPUT" {
			executedTools = executedTools[:0]
			thinkingBlocks = thinkingBlocks[:0]
		}
		if th := strings.TrimSpace(entry.Thinking); th != "" {
			cleanTh, _ := parseToolCalls(th)
			cleanTh = strings.TrimSpace(cleanTh)
			if cleanTh != "" {
				thinkingBlocks = append(thinkingBlocks, cleanTh)
			}
		}
		for _, tc := range entry.ToolCalls {
			switch tc.Name {
			case "run_command":
				cmd := tc.Args["CommandLine"]
				executedTools = append(executedTools, fmt.Sprintf("● Bash(%s)", cmd))
			case "view_file":
				p := filepath.Base(tc.Args["AbsolutePath"])
				executedTools = append(executedTools, fmt.Sprintf("● View(%s)", p))
			case "replace_file_content", "write_to_file":
				p := filepath.Base(tc.Args["TargetFile"])
				executedTools = append(executedTools, fmt.Sprintf("● Edit(%s)", p))
			case "manage_task":
				executedTools = append(executedTools, fmt.Sprintf("● Task(%s)", tc.Args["Action"]))
			case "search_web":
				executedTools = append(executedTools, fmt.Sprintf("● Search(%s)", tc.Args["query"]))
			default:
				executedTools = append(executedTools, fmt.Sprintf("● %s()", tc.Name))
			}
		}
	}

	var parts []string
	if len(executedTools) > 0 {
		parts = append(parts, strings.Join(executedTools, "\n"))
	}
	if len(thinkingBlocks) > 0 {
		parts = append(parts, strings.Join(thinkingBlocks, "\n\n"))
	}
	res := strings.Join(parts, "\n\n")

	tCacheMu.Lock()
	if len(tCache) > 100 {
		type cacheAge struct {
			key        string
			accessedAt time.Time
		}
		var list []cacheAge
		for k, v := range tCache {
			if k != convID {
				list = append(list, cacheAge{key: k, accessedAt: v.accessedAt})
			}
		}
		sort.Slice(list, func(i, j int) bool {
			return list[i].accessedAt.Before(list[j].accessedAt)
		})
		toRemove := len(tCache) - 50
		if toRemove > len(list) {
			toRemove = len(list)
		}
		for i := 0; i < toRemove; i++ {
			delete(tCache, list[i].key)
		}
	}
	tCache[convID] = transcriptCacheEntry{
		modTime:    fi.ModTime(),
		fileSize:   fi.Size(),
		reasoning:  res,
		accessedAt: time.Now(),
	}
	tCacheMu.Unlock()

	return res
}

// -----------------------------------------------------------------------------
// HTTP Handlers
// -----------------------------------------------------------------------------
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type ChatCompletionRequest struct {
	Model           string         `json:"model"`
	Messages        []ChatMessage  `json:"messages"`
	Stream          bool           `json:"stream"`
	StreamOptions   *StreamOptions `json:"stream_options,omitempty"`
	Tools           []ToolItem     `json:"tools"`
	ReasoningEffort string         `json:"reasoning_effort"`
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	res := map[string]interface{}{
		"status":          "ok",
		"service":         "antigravity-go-proxy",
		"version":         Version,
		"uptime_seconds":  int(time.Since(startTime).Seconds()),
		"total_requests":  reqCount.Load(),
		"active_routines": runtime.NumGoroutine(),
		"mem_alloc_mb":    float64(m.Alloc) / 1024 / 1024,
		"mem_sys_mb":      float64(m.Sys) / 1024 / 1024,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func handleMetrics(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "# HELP proxy_requests_total Total HTTP requests handled\n")
	fmt.Fprintf(w, "# TYPE proxy_requests_total counter\n")
	fmt.Fprintf(w, "proxy_requests_total %d\n", reqCount.Load())
	fmt.Fprintf(w, "# HELP proxy_mem_alloc_bytes Memory currently allocated\n")
	fmt.Fprintf(w, "# TYPE proxy_mem_alloc_bytes gauge\n")
	fmt.Fprintf(w, "proxy_mem_alloc_bytes %d\n", m.Alloc)
}

type AgyUsageBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
}

type AgyUsageGroup struct {
	Name    string           `json:"name"`
	Buckets []AgyUsageBucket `json:"buckets"`
}

type AgyUsageOutput struct {
	Command struct {
		Data struct {
			Groups []AgyUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

var (
	agyUsageMu        sync.Mutex
	lastAgyUsageCheck time.Time
	cachedAgyUsage    []byte
)

func handleUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if accountPool.Enabled() {
		handlePoolUsage(w, r)
		return
	}

	agyUsageMu.Lock()
	if len(cachedAgyUsage) > 0 && time.Since(lastAgyUsageCheck) < 45*time.Second {
		_, _ = w.Write(cachedAgyUsage)
		agyUsageMu.Unlock()
		return
	}
	agyUsageMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, agyBin, "--print", "/usage", "--output-format", "json")
	out, err := cmd.Output()
	if err != nil {
		agyUsageMu.Lock()
		if len(cachedAgyUsage) > 0 {
			_, _ = w.Write(cachedAgyUsage)
			agyUsageMu.Unlock()
			return
		}
		agyUsageMu.Unlock()
		http.Error(w, fmt.Sprintf(`{"error":"failed to run agy /usage: %v"}`, err), http.StatusInternalServerError)
		return
	}

	var agyRes AgyUsageOutput
	if err := json.Unmarshal(out, &agyRes); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to parse agy /usage output: %v"}`, err), http.StatusInternalServerError)
		return
	}

	type WireWindow struct {
		Label       string  `json:"label"`
		UsedPercent float64 `json:"used_percent"`
		ResetsAt    string  `json:"resets_at"`
		Scope       string  `json:"scope"`
	}

	var windows []WireWindow
	for _, group := range agyRes.Command.Data.Groups {
		for _, b := range group.Buckets {
			usedPct := (1.0 - b.RemainingFraction) * 100.0
			if usedPct < 0 {
				usedPct = 0
			}
			label := group.Name
			if b.Window == "5h" {
				label += " (5h)"
			} else if b.Window == "weekly" {
				label += " (Weekly)"
			}
			windows = append(windows, WireWindow{
				Label:       label,
				UsedPercent: math.Round(usedPct*100) / 100,
				ResetsAt:    b.ResetTime,
				Scope:       "account",
			})
		}
	}

	res := map[string]interface{}{
		"provider": "anygravity",
		"windows":  windows,
		"raw":      agyRes.Command.Data.Groups,
	}

	data, err := json.Marshal(res)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	agyUsageMu.Lock()
	cachedAgyUsage = data
	lastAgyUsageCheck = time.Now()
	agyUsageMu.Unlock()

	_, _ = w.Write(data)
}

func handleModels(w http.ResponseWriter, r *http.Request) {
	models := listedModels()
	type ModelEntry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
		Name    string `json:"name"`
	}
	var data []ModelEntry
	for _, m := range models {
		data = append(data, ModelEntry{
			ID:      m.ID,
			Object:  "model",
			OwnedBy: "antigravity",
			Name:    m.Name,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"object": "list",
		"data":   data,
	})
}

func handleModelInfo(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	id = strings.TrimSpace(id)
	if cfg, ok := resolveSwarmModel(id); ok {
		id = cfg.ID
	}
	for _, m := range listedModels() {
		if strings.EqualFold(m.ID, id) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":       m.ID,
				"object":   "model",
				"owned_by": "antigravity",
				"name":     m.Name,
			})
			return
		}
	}
	for _, m := range registry.GetModels() {
		if strings.EqualFold(m.ID, id) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":       m.ID,
				"object":   "model",
				"owned_by": "antigravity",
				"name":     m.Name,
			})
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]string{
			"message": fmt.Sprintf("Model %q not found", id),
			"type":    "invalid_request_error",
			"code":    "model_not_found",
		},
	})
}

func catalogModelByID(id string) (ModelItem, bool) {
	for _, item := range registry.GetModels() {
		if strings.EqualFold(item.ID, id) {
			return item, true
		}
	}
	return ModelItem{}, false
}

func preferredCatalogModel(prefix string) (ModelItem, bool) {
	var first ModelItem
	for _, item := range registry.GetModels() {
		if !strings.HasPrefix(strings.ToLower(item.ID), prefix) {
			continue
		}
		if first.ID == "" {
			first = item
		}
		if strings.HasSuffix(strings.ToLower(item.ID), "-high") {
			return item, true
		}
	}
	return first, first.ID != ""
}

func normalizeRequestedModel(raw string) string {
	m := strings.TrimSpace(strings.ToLower(raw))
	if strings.Contains(m, "/") {
		parts := strings.Split(m, "/")
		m = parts[len(parts)-1]
	}
	m = strings.TrimPrefix(m, "custom:")
	return strings.TrimPrefix(m, "openai-")
}

func normalizeEffort(raw string) string {
	eff := strings.ToLower(strings.TrimSpace(raw))
	eff = strings.ReplaceAll(eff, "-", "")
	eff = strings.ReplaceAll(eff, "_", "")
	eff = strings.ReplaceAll(eff, " ", "")
	switch eff {
	case "", "none", "default":
		return ""
	case "minimal":
		return "low"
	case "med":
		return "medium"
	case "low", "medium", "high":
		return eff
	default:
		return ""
	}
}

func catalogModelWithEffort(modelID, effort string) (ModelItem, bool) {
	base, _ := modelBaseAndEffort(modelID)
	return catalogModelByID(base + "-" + effort)
}

func catalogGeminiModelWithEffort(modelID, effort string) (ModelItem, bool) {
	return catalogModelWithEffort(modelID, effort)
}

func resolveModelAndEffort(rawModel, rawEffort string) (model string, effort string, err error) {
	// Swarm pipeline models are handled by runSwarmPipeline; any path that reaches the
	// plain resolver (tool-calling requests, helpers) degrades to the stage 2 model.
	if cfg, ok := resolveSwarmModel(rawModel); ok {
		rawModel = cfg.Stage2Model
	}
	requested := normalizeRequestedModel(rawModel)
	var selected ModelItem
	var found bool

	catalog := registry.GetModels()
	if len(catalog) == 0 {
		catalog = fallbackModels
	}

	if requested == "" || requested == "auto" || requested == "default" {
		selected, found = preferredCatalogModel("gemini-3.8-flash")
		if !found {
			selected, found = preferredCatalogModel("gemini-4-argon")
		}
	} else {
		selected, found = catalogModelByID(requested)
	}

	// 1. Dynamic prefix matching (e.g. "gemini-4-argon" -> "gemini-4-argon-high")
	if !found {
		selected, found = preferredCatalogModel(requested)
	}

	// 2. Dynamic substring / keyword matching across live catalog
	if !found {
		for _, item := range catalog {
			idLower := strings.ToLower(item.ID)
			base, _ := geminiBaseAndEffort(idLower)
			for _, eff := range []string{"-high", "-medium", "-low"} {
				base = strings.TrimSuffix(base, eff)
			}
			if strings.Contains(idLower, requested) || (base != "" && strings.Contains(requested, base)) {
				selected, found = preferredCatalogModel(base)
				if !found {
					selected, found = item, true
				}
				break
			}
		}
	}

	// 3. Dynamic family / fallback matching for retired or renamed models
	if !found {
		switch {
		case strings.Contains(requested, "orchestrator"):
			selected, found = preferredCatalogModel("gemini-pro-orchestrator-g1-pro")
		case strings.Contains(requested, "hydrogen"):
			selected, found = preferredCatalogModel("gemini-4-hydrogen")
		case strings.Contains(requested, "argon") || strings.Contains(requested, "gemini-4"):
			selected, found = preferredCatalogModel("gemini-4-argon")
		case strings.Contains(requested, "flash") || strings.Contains(requested, "gemini-3"):
			selected, found = preferredCatalogModel("gemini-3.8-flash")
		case strings.Contains(requested, "gemini"):
			selected, found = preferredCatalogModel("gemini-4-argon")
			if !found {
				selected, found = preferredCatalogModel("gemini-3.8-flash")
			}
		case strings.Contains(requested, "opus"):
			selected, found = preferredCatalogModel("claude-opus")
		case strings.Contains(requested, "sonnet") || strings.Contains(requested, "claude"):
			selected, found = preferredCatalogModel("claude-sonnet")
		case strings.Contains(requested, "gpt") || strings.Contains(requested, "oss"):
			selected, found = preferredCatalogModel("gpt-oss")
		}
		if found {
			log.Printf("[Models] Requested model %q dynamically resolved to %q", rawModel, selected.ID)
		}
	}

	if !found {
		return "", "", fmt.Errorf("unsupported model: %s", rawModel)
	}

	model = selected.ID
	if requestedEffort := normalizeEffort(rawEffort); requestedEffort != "" {
		withEffort, ok := catalogModelWithEffort(model, requestedEffort)
		if ok {
			return withEffort.ID, "", nil
		}
		// If requested effort tier isn't available in catalog (e.g. gpt-oss-120b only has medium),
		// fall back to the selected variant rather than failing.
		return selected.ID, "", nil
	}
	if _, embeddedEffort := modelBaseAndEffort(model); embeddedEffort == "" {
		if defaultTier, ok := catalogModelWithEffort(model, "high"); ok {
			return defaultTier.ID, "", nil
		}
	}
	return model, "", nil
}

func resolveModel(m string) (string, error) {
	model, _, err := resolveModelAndEffort(m, "")
	return model, err
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	reqCount.Add(1)

	var req ChatCompletionRequest
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]string{
					"message": "Request payload too large (max 10MB)",
					"type":    "invalid_request_error",
				},
			})
			return
		}
		http.Error(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"message": fmt.Sprintf("Malformed JSON: %v", err),
				"type":    "invalid_request_error",
			},
		})
		return
	}

	if swarmCfg, ok := resolveSwarmModel(req.Model); ok && len(req.Tools) == 0 && !isAuxiliaryRequest(req.Messages, req.Tools) {
		// Swarm pipeline model (tool-less, non-auxiliary requests only: tool-calling
		// clients and title/summary helpers get the stage 2 model via the regular path below).
		cfg, err := swarmCfg.withLiveModels()
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]string{"message": err.Error(), "type": "invalid_request_error", "code": "model_not_found"},
			})
			return
		}
		r, _, _ = selectAccountForRequest(r, nil, "")
		runSwarmPipeline(r.Context(), w, r, cfg, swarmRequest{
			Stream:       req.Stream,
			IncludeUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
			Conversation: formatConversation(req.Messages, ""),
		}, nil)
		return
	}

	model, effort, err := resolveModelAndEffort(req.Model, req.ReasoningEffort)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"message": err.Error(),
				"type":    "invalid_request_error",
				"code":    "model_not_found",
			},
		})
		return
	}

	sessionKey, isAux := extractSessionKey(req.Messages, req.Tools, r.Header)
	convID := r.Header.Get("X-Conversation-Id")

	// Calculate message hashes for prefix integrity verification
	currentHashes := make([]string, len(req.Messages))
	for i, m := range req.Messages {
		currentHashes[i] = hashMessage(m)
	}
	toolsHash := hashTools(req.Tools)

	var activeState *SessionState
	if !isAux && sessionKey != "" {
		activeState = globalSessions.Get(sessionKey)
	}
	// Multi-account routing: pick the account (conversations are per-account).
	r, activeState, convID = selectAccountForRequest(r, activeState, convID)

	var finalPrompt string
	var fallbackFullPrompt string
	isDelta := false

	toolsPrompt := formatToolsPrompt(req.Tools)
	fallbackFullPrompt = formatConversation(req.Messages, toolsPrompt)

	if activeState != nil && activeState.ConvID != "" && activeState.ToolsHash == toolsHash {
		if len(req.Messages) > activeState.MessageCount {
			prefixOK := true
			if len(activeState.HistoryHashes) < activeState.MessageCount || len(currentHashes) < activeState.MessageCount {
				prefixOK = false
			} else {
				for i := 0; i < activeState.MessageCount; i++ {
					if currentHashes[i] != activeState.HistoryHashes[i] {
						prefixOK = false
						break
					}
				}
			}

			if prefixOK {
				finalPrompt = formatDeltaPrompt(req.Messages, activeState.MessageCount)
				convID = activeState.ConvID
				isDelta = true
				if activeState.Model != model {
					log.Printf("[Proxy-Delta] Session %s continuing conv %s with switched model: %s -> %s: delta (%d chars) for msgs %d..%d",
						sessionKey, convID, activeState.Model, model, len(finalPrompt), activeState.MessageCount, len(req.Messages))
				} else {
					log.Printf("[Proxy-Delta] Session %s continuing conv %s: delta (%d chars) for msgs %d..%d",
						sessionKey, convID, len(finalPrompt), activeState.MessageCount, len(req.Messages))
				}
			} else {
				log.Printf("[Proxy-Delta] Desync detected for session %s (prefix changed). Re-anchoring.", sessionKey)
				globalSessions.Invalidate(sessionKey)
			}
		} else if len(req.Messages) == activeState.MessageCount && activeState.MessageCount > 0 {
			prefixOK := true
			if len(activeState.HistoryHashes) < activeState.MessageCount || len(currentHashes) < activeState.MessageCount {
				prefixOK = false
			} else {
				for i := 0; i < activeState.MessageCount-1; i++ {
					if currentHashes[i] != activeState.HistoryHashes[i] {
						prefixOK = false
						break
					}
				}
			}
			if prefixOK {
				finalPrompt = formatDeltaPrompt(req.Messages, activeState.MessageCount-1)
				convID = activeState.ConvID
				isDelta = true
				if activeState.Model != model {
					log.Printf("[Proxy-Delta] Session %s reprompt on conv %s with switched model: %s -> %s: delta (%d chars) for msg %d",
						sessionKey, convID, activeState.Model, model, len(finalPrompt), activeState.MessageCount-1)
				} else {
					log.Printf("[Proxy-Delta] Session %s reprompt on same conv %s: delta (%d chars) for msg %d",
						sessionKey, convID, len(finalPrompt), activeState.MessageCount-1)
				}
			}
		} else if len(req.Messages) < activeState.MessageCount {
			log.Printf("[Proxy-Delta] History truncation/compaction detected for session %s. Re-anchoring.", sessionKey)
			globalSessions.Invalidate(sessionKey)
		}
	}

	if !isDelta {
		finalPrompt = fallbackFullPrompt
		log.Printf("[Proxy-Full] Starting anchor prompt for session %s (aux=%v, msgs=%d, chars=%d)",
			sessionKey, isAux, len(req.Messages), len(finalPrompt))
	}

	lastMsgSummary := ""
	if len(req.Messages) > 0 {
		lastMsg := req.Messages[len(req.Messages)-1]
		contentStr := lastMsg.ContentString()
		limit := len(contentStr)
		if limit > 80 {
			limit = 80
		}
		lastMsgSummary = fmt.Sprintf("role=%s len=%d content=%q", lastMsg.Role, len(contentStr), contentStr[:limit])
	}
	log.Printf("[Proxy] Request #%d: model=%s (orig: %s) delta=%v stream=%v msgs=%d tools=%d promptLen=%d last=[%s]",
		reqCount.Load(), model, req.Model, isDelta, req.Stream, len(req.Messages), len(req.Tools), len(finalPrompt), lastMsgSummary)

	createdTs := time.Now().Unix()
	completionID := fmt.Sprintf("chatcmpl-agy-%d", createdTs)

	// Build CLI arguments WITHOUT -p to completely avoid ARG_MAX (E2BIG)!
	// The prompt is passed via StdinPipe.
	args := []string{
		"--disable-slash-commands",
		"--dangerously-skip-permissions",
	}

	if req.Stream {
		args = append(args, "--output-format", "stream-json")
	} else {
		args = append(args, "--output-format", "json")
	}

	if model != "" {
		args = append(args, "--model", model)
	}

	if effort != "" {
		args = append(args, "--effort", effort)
	}

	if convID != "" {
		args = append(args, "--conversation", convID)
	}

	totalPromptChars := 0
	for _, m := range req.Messages {
		totalPromptChars += len(m.Role) + len(m.Content) + len(m.Name) + len(m.ToolCalls)
	}
	for _, t := range req.Tools {
		totalPromptChars += len(t.Type) + len(t.Function.Name) + len(t.Function.Description) + len(t.Function.Parameters)
	}
	promptTokens := totalPromptChars / 4
	if promptTokens < 1 {
		promptTokens = len(finalPrompt) / 4
	}
	if promptTokens < 1 {
		promptTokens = 1
	}

	if req.Stream {
		includeUsageChunk := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		handleStreamingCompletion(w, r, args, completionID, model, createdTs, sessionKey, isAux, isDelta, convID, finalPrompt, fallbackFullPrompt, currentHashes, toolsHash, len(req.Tools) > 0, promptTokens, includeUsageChunk)
	} else {
		handleNonStreamingCompletion(w, r, args, completionID, model, createdTs, sessionKey, isAux, isDelta, convID, finalPrompt, fallbackFullPrompt, currentHashes, toolsHash, promptTokens)
	}
}

// -----------------------------------------------------------------------------
// Streaming SSE Engine with Heartbeat & Error Recovery
// -----------------------------------------------------------------------------
func handleStreamingCompletion(
	w http.ResponseWriter,
	r *http.Request,
	args []string,
	completionID, model string,
	createdTs int64,
	sessionKey string,
	isAux, isDelta bool,
	initialConvID, finalPrompt, fallbackFullPrompt string,
	currentHashes []string,
	toolsHash string,
	hasTools bool,
	promptTokens int,
	includeUsageChunk bool,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	var writeMu sync.Mutex
	var lastWrite atomic.Int64
	lastWrite.Store(time.Now().Unix())

	writeSSE := func(msg string) {
		writeMu.Lock()
		defer writeMu.Unlock()
		fmt.Fprint(w, msg)
		flusher.Flush()
		lastWrite.Store(time.Now().Unix())
	}

	emitErrorSSE := func(errMsg string) {
		chunk := map[string]interface{}{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdTs,
			"model":   model,
			"choices": []map[string]interface{}{
				{
					"index": 0,
					"delta": map[string]interface{}{
						"content": fmt.Sprintf("\n\n[Antigravity Error: %s]", errMsg),
					},
					"finish_reason": "stop",
				},
			},
		}
		b, _ := json.Marshal(chunk)
		writeSSE(fmt.Sprintf("data: %s\n\n", b))
		writeSSE("data: [DONE]\n\n")
	}

	// Emit initial role chunk (<5ms)
	initChunk := map[string]interface{}{
		"id":      completionID,
		"object":  "chat.completion.chunk",
		"created": createdTs,
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index":         0,
				"delta":         map[string]interface{}{"role": "assistant"},
				"finish_reason": nil,
			},
		},
	}
	initBytes, _ := json.Marshal(initChunk)
	writeSSE(fmt.Sprintf("data: %s\n\n", initBytes))

	select {
	case agySem <- struct{}{}:
		defer func() { <-agySem }()
	case <-r.Context().Done():
		emitErrorSSE("Request canceled while waiting for execution slot")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), StreamTimeout)
	defer cancel()

	emitTextChunk := func(txt string) {
		chunk := map[string]interface{}{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdTs,
			"model":   model,
			"choices": []map[string]interface{}{
				{
					"index":         0,
					"delta":         map[string]interface{}{"content": txt},
					"finish_reason": nil,
				},
			},
		}
		b, _ := json.Marshal(chunk)
		writeSSE(fmt.Sprintf("data: %s\n\n", b))
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[Proxy] Heartbeat recovered: %v", r)
			}
		}()
		for {
			select {
			case <-ticker.C:
				if time.Now().Unix()-lastWrite.Load() >= 10 {
					writeSSE(": ping\n\n")
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	var accumulatedText strings.Builder
	var streamedText strings.Builder
	var filter toolStreamFilter
	activeConvID := initialConvID
	var outcome agyStreamOutcome

	hooks := agyStreamHooks{
		OnTextDelta: func(delta string) {
			accumulatedText.WriteString(delta)
			if toEmit := filter.Feed(delta); toEmit != "" {
				streamedText.WriteString(toEmit)
				emitTextChunk(toEmit)
			}
		},
		IsBufferingTool: filter.Buffering,
	}

	acct := accountFromContext(r.Context())
	tried := map[string]bool{}
	retried := false
	for attempt := 1; attempt <= maxExecAttempts(acct); attempt++ {
		if attempt > 1 {
			if ctx.Err() != nil || r.Context().Err() != nil {
				log.Printf("[Proxy] Not retrying %s: request context finished (%v)", completionID, ctx.Err())
				break
			}
			log.Printf("[Proxy] Retrying agy (attempt %d/2) for %s...", attempt, completionID)
			time.Sleep(500 * time.Millisecond)

			if isDelta {
				log.Printf("[Proxy-Delta] Attempt 1 failed on convID %s. Falling back to fresh anchor.", initialConvID)
				if sessionKey != "" {
					globalSessions.Invalidate(sessionKey)
				}
				args = removeArgWithValue(args, "--conversation")
				finalPrompt = fallbackFullPrompt
				isDelta = false
				activeConvID = ""
			}
		}
		accumulatedText.Reset()
		streamedText.Reset()
		filter.Reset()

		outcome = runAgyStreamFor(ctx, acct, args, finalPrompt+"\n", hooks)
		if outcome.ConvID != "" {
			activeConvID = outcome.ConvID
		}
		if outcome.StopReason == agyStopStartError {
			log.Printf("[Proxy] Command start error: %v", outcome.StartErr)
			emitErrorSSE(outcome.failureMessage())
			return
		}
		// Account-level failure (quota/auth): park this account and fail over to the next
		// healthy one with a full prompt on a fresh anchor (conversation IDs are
		// per-account, so --conversation is never replayed across accounts).
		if acct != nil && streamedText.Len() == 0 {
			if kind, cooldown, detail := outcome.accountFailure(); kind != "" {
				if next := accountPool.Failover(acct, tried, kind, cooldown, detail); next != nil {
					acct = next
					args = removeArgWithValue(args, "--conversation")
					finalPrompt = fallbackFullPrompt
					isDelta = false
					activeConvID = ""
					continue
				}
				break // no healthy account left; retrying the same account is pointless
			}
		}
		if outcome.ResultReceived && accumulatedText.Len() == 0 && outcome.ResultResponse != "" {
			accumulatedText.WriteString(outcome.ResultResponse)
		}
		// Flush any held-back text if no tool call was encountered
		if rest := filter.Flush(); rest != "" {
			streamedText.WriteString(rest)
			emitTextChunk(rest)
		}
		if outcome.ResultReceived || accumulatedText.Len() > 0 || !outcome.retryable() || retried {
			break
		}
		retried = true
		log.Printf("[Proxy] agy attempt %d failed (err=%v, stderr=%s)", attempt, outcome.WaitErr, outcome.Stderr)
		if strings.Contains(outcome.Stderr, "--effort is not supported") {
			args = removeArgWithValue(args, "--effort")
		}
	}

	if accumulatedText.Len() == 0 {
		// Never close the SSE stream with an empty answer: clients such as Hermes treat
		// that as a network failure (EmptyStreamError) and blindly resend the full context.
		log.Printf("[Proxy] %s finished without output (reason=%s, err=%v, elapsed=%s)",
			completionID, outcome.StopReason, outcome.WaitErr, outcome.Elapsed.Round(time.Millisecond))
		emitErrorSSE(outcome.failureMessage())
		return
	}
	if outcome.watchdogStopped() {
		log.Printf("[Proxy] %s finalized by watchdog (reason=%s) with %d chars buffered (tool buffering=%v)",
			completionID, outcome.StopReason, accumulatedText.Len(), filter.Buffering())
	}
	fullOutput := accumulatedText.String()
	cleanText, toolCalls := parseToolCalls(fullOutput)

	reasoning := ""
	if activeConvID != "" {
		reasoning = extractReasoningFromTranscript(activeConvID)
	}
	if thinkMatches := thinkRegex.FindAllStringSubmatch(cleanText, -1); len(thinkMatches) > 0 {
		var thinkParts []string
		for _, tm := range thinkMatches {
			if len(tm) > 1 {
				th := strings.TrimSpace(tm[1])
				if th != "" {
					thinkParts = append(thinkParts, th)
				}
			}
		}
		if len(thinkParts) > 0 {
			allThink := strings.Join(thinkParts, "\n\n")
			cleanText = strings.TrimSpace(thinkRegex.ReplaceAllString(cleanText, ""))
			if reasoning != "" {
				reasoning = reasoning + "\n\n" + allThink
			} else {
				reasoning = allThink
			}
		}
	}

	if reasoning != "" {
		rChunk := map[string]interface{}{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdTs,
			"model":   model,
			"choices": []map[string]interface{}{
				{
					"index":         0,
					"delta":         map[string]interface{}{"reasoning_content": reasoning},
					"finish_reason": nil,
				},
			},
		}
		rb, _ := json.Marshal(rChunk)
		writeSSE(fmt.Sprintf("data: %s\n\n", rb))
	}

	// Flush remaining clean text if not streamed yet
	unstreamed := ""
	alreadyStreamed := streamedText.String()
	if alreadyStreamed == "" {
		unstreamed = cleanText
	} else if strings.HasPrefix(cleanText, alreadyStreamed) {
		unstreamed = cleanText[len(alreadyStreamed):]
	} else if trimmedStreamed := strings.TrimRight(alreadyStreamed, " \t\r\n"); strings.HasPrefix(cleanText, trimmedStreamed) {
		unstreamed = strings.TrimPrefix(cleanText, trimmedStreamed)
	}
	if unstreamed != "" {
		txtChunk := map[string]interface{}{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdTs,
			"model":   model,
			"choices": []map[string]interface{}{
				{
					"index":         0,
					"delta":         map[string]interface{}{"content": unstreamed},
					"finish_reason": nil,
				},
			},
		}
		tb, _ := json.Marshal(txtChunk)
		writeSSE(fmt.Sprintf("data: %s\n\n", tb))
	}

	if len(toolCalls) == 0 {
		if notice := streamCompletionNotice(outcome, streamedText.Len()+len(unstreamed) > 0); notice != "" {
			emitTextChunk(notice)
		}
	}

	inTok := promptTokens
	if inTok < 1 {
		inTok = len(finalPrompt) / 4
	}
	if inTok < 1 {
		inTok = 1
	}
	outTok := (accumulatedText.Len() + len(reasoning)) / 4
	if outTok < 1 {
		outTok = 1
	}
	totalTok := inTok + outTok

	usageMap := map[string]interface{}{
		"prompt_tokens":     inTok,
		"completion_tokens": outTok,
		"total_tokens":      totalTok,
	}

	if len(toolCalls) > 0 {
		for i, tc := range toolCalls {
			// Chunk 1: Announce tool call with name and ID
			chunkName := map[string]interface{}{
				"id":      completionID,
				"object":  "chat.completion.chunk",
				"created": createdTs,
				"model":   model,
				"choices": []map[string]interface{}{
					{
						"index": 0,
						"delta": map[string]interface{}{
							"tool_calls": []map[string]interface{}{
								{
									"index": i,
									"id":    tc.ID,
									"type":  "function",
									"function": map[string]string{
										"name":      tc.Function.Name,
										"arguments": "",
									},
								},
							},
						},
						"finish_reason": nil,
					},
				},
			}
			cnb, _ := json.Marshal(chunkName)
			writeSSE(fmt.Sprintf("data: %s\n\n", cnb))

			// Chunk 2: Stream complete arguments
			chunkArgs := map[string]interface{}{
				"id":      completionID,
				"object":  "chat.completion.chunk",
				"created": createdTs,
				"model":   model,
				"choices": []map[string]interface{}{
					{
						"index": 0,
						"delta": map[string]interface{}{
							"tool_calls": []map[string]interface{}{
								{
									"index": i,
									"function": map[string]string{
										"arguments": tc.Function.Arguments,
									},
								},
							},
						},
						"finish_reason": nil,
					},
				},
			}
			cab, _ := json.Marshal(chunkArgs)
			writeSSE(fmt.Sprintf("data: %s\n\n", cab))
		}

		finChunk := map[string]interface{}{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdTs,
			"model":   model,
			"choices": []map[string]interface{}{
				{
					"index":         0,
					"delta":         map[string]interface{}{},
					"finish_reason": "tool_calls",
				},
			},
		}
		if !includeUsageChunk {
			finChunk["usage"] = usageMap
		}
		finBytes, _ := json.Marshal(finChunk)
		writeSSE(fmt.Sprintf("data: %s\n\n", finBytes))
	} else {
		stopChunk := map[string]interface{}{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdTs,
			"model":   model,
			"choices": []map[string]interface{}{
				{
					"index":         0,
					"delta":         map[string]interface{}{},
					"finish_reason": "stop",
				},
			},
		}
		if !includeUsageChunk {
			stopChunk["usage"] = usageMap
		}
		sb, _ := json.Marshal(stopChunk)
		writeSSE(fmt.Sprintf("data: %s\n\n", sb))
	}

	if includeUsageChunk {
		// Dedicated usage chunk matching standard OpenAI SSE stream_options: {include_usage: true}
		usageChunk := map[string]interface{}{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdTs,
			"model":   model,
			"choices": []map[string]interface{}{},
			"usage":   usageMap,
		}
		ub, _ := json.Marshal(usageChunk)
		writeSSE(fmt.Sprintf("data: %s\n\n", ub))
	}

	writeSSE("data: [DONE]\n\n")

	if !isAux && sessionKey != "" && activeConvID != "" && (outcome.ResultReceived || accumulatedText.Len() > 0) {
		oldState := globalSessions.Get(sessionKey)
		turns := 1
		createdAt := time.Now()
		if oldState != nil {
			turns = oldState.TotalTurns + 1
			createdAt = oldState.CreatedAt
		}
		globalSessions.Update(sessionKey, &SessionState{
			ConvID:        activeConvID,
			Model:         model,
			CreatedAt:     createdAt,
			LastSeen:      time.Now(),
			MessageCount:  len(currentHashes),
			HistoryHashes: currentHashes,
			ToolsHash:     toolsHash,
			TotalTurns:    turns,
			Account:       accountName(acct),
		})
	} else if isAux && activeConvID != "" {
		go func(cid string) {
			time.Sleep(5 * time.Second)
			for _, bDir := range allBrainDirs() {
				p := filepath.Join(bDir, cid)
				if _, err := os.Stat(p); err == nil {
					_ = os.RemoveAll(p)
				}
			}
		}(activeConvID)
	}
}

// -----------------------------------------------------------------------------
// Non-Streaming Completion Engine
// -----------------------------------------------------------------------------
func handleNonStreamingCompletion(
	w http.ResponseWriter,
	r *http.Request,
	args []string,
	completionID, model string,
	createdTs int64,
	sessionKey string,
	isAux, isDelta bool,
	initialConvID, finalPrompt, fallbackFullPrompt string,
	currentHashes []string,
	toolsHash string,
	promptTokens int,
) {
	select {
	case agySem <- struct{}{}:
		defer func() { <-agySem }()
	case <-r.Context().Done():
		http.Error(w, "Request canceled while waiting for execution slot", http.StatusRequestTimeout)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), DefaultTimeout)
	defer cancel()

	var stdoutBuf, stderrBuf bytes.Buffer
	var waitErr error

	acct := accountFromContext(r.Context())
	tried := map[string]bool{}
	retried := false
	lastFailKind := ""
	fallbackConvID := initialConvID
	for attempt := 1; attempt <= maxExecAttempts(acct); attempt++ {
		stdoutBuf.Reset()
		stderrBuf.Reset()

		if attempt > 1 {
			log.Printf("[Proxy] Non-stream retry (attempt %d/2) for %s...", attempt, completionID)
			if isDelta {
				if ctx.Err() != nil || r.Context().Err() != nil {
					log.Printf("[Proxy-Delta] Client disconnected/canceled for convID %s. Preserving session.", initialConvID)
					return
				}
				log.Printf("[Proxy-Delta] Non-stream attempt 1 failed on convID %s. Falling back to fresh anchor.", initialConvID)
				if sessionKey != "" {
					globalSessions.Invalidate(sessionKey)
				}
				var filteredArgs []string
				for idx := 0; idx < len(args); idx++ {
					if args[idx] == "--conversation" {
						idx++
						continue
					}
					filteredArgs = append(filteredArgs, args[idx])
				}
				args = filteredArgs
				finalPrompt = fallbackFullPrompt
				isDelta = false
			}
		}

		cmd := exec.CommandContext(ctx, agyBin, args...)
		cmd.Dir = workspaceDir
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Env = agyEnvFor(acct)
		cmd.Stdin = strings.NewReader(finalPrompt)
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf

		if err := cmd.Start(); err != nil {
			log.Printf("[Proxy] Non-stream start error: %v", err)
			http.Error(w, fmt.Sprintf("AGY Error: %v", err), http.StatusInternalServerError)
			return
		}

		var processExited atomic.Bool
		doneProcess := make(chan struct{})
		go func(c *exec.Cmd) {
			select {
			case <-ctx.Done():
				if !processExited.Load() && c.Process != nil {
					_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
				}
			case <-doneProcess:
			}
		}(cmd)

		waitErr = cmd.Wait()
		processExited.Store(true)
		close(doneProcess)

		if acct != nil {
			if kind, cooldown, detail := nonStreamAccountFailure(waitErr, stdoutBuf.Bytes(), stderrBuf.String()); kind != "" {
				if next := accountPool.Failover(acct, tried, kind, cooldown, detail); next != nil {
					acct = next
					args = removeArgWithValue(args, "--conversation")
					finalPrompt = fallbackFullPrompt
					isDelta = false
					fallbackConvID = ""
					continue
				}
				lastFailKind = kind
				break // no healthy account left; retrying the same account is pointless
			}
		}
		if waitErr == nil {
			break
		}

		log.Printf("[Proxy] Non-stream attempt %d failed (err=%v, stderr=%s)", attempt, waitErr, stderrBuf.String())
		if retried {
			break
		}
		retried = true
		if strings.Contains(stderrBuf.String(), "--effort is not supported") {
			var filteredArgs []string
			for idx := 0; idx < len(args); idx++ {
				if args[idx] == "--effort" {
					idx++
					continue
				}
				filteredArgs = append(filteredArgs, args[idx])
			}
			args = filteredArgs
		}
	}

	if waitErr != nil {
		status := http.StatusInternalServerError
		if lastFailKind == "quota" {
			status = http.StatusTooManyRequests
		}
		http.Error(w, fmt.Sprintf("AGY Error: %v: %s", waitErr, stderrBuf.String()), status)
		return
	}

	var agyRes struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
		Usage          struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}

	rawOut := stdoutBuf.Bytes()
	_ = json.Unmarshal(rawOut, &agyRes)

	respText := agyRes.Response
	if respText == "" {
		respText = string(rawOut)
	}

	activeConvID := agyRes.ConversationID
	if activeConvID == "" {
		activeConvID = fallbackConvID
	}

	cleanText, toolCalls := parseToolCalls(respText)
	finishReason := "stop"
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}

	reasoning := ""
	if activeConvID != "" {
		reasoning = extractReasoningFromTranscript(activeConvID)
	}
	if thinkMatches := thinkRegex.FindAllStringSubmatch(cleanText, -1); len(thinkMatches) > 0 {
		var thinkParts []string
		for _, tm := range thinkMatches {
			if len(tm) > 1 {
				th := strings.TrimSpace(tm[1])
				if th != "" {
					thinkParts = append(thinkParts, th)
				}
			}
		}
		if len(thinkParts) > 0 {
			allThink := strings.Join(thinkParts, "\n\n")
			cleanText = strings.TrimSpace(thinkRegex.ReplaceAllString(cleanText, ""))
			if reasoning != "" {
				reasoning = reasoning + "\n\n" + allThink
			} else {
				reasoning = allThink
			}
		}
	}

	msgPayload := map[string]interface{}{
		"role": "assistant",
	}
	if cleanText != "" {
		msgPayload["content"] = cleanText
	} else if len(toolCalls) == 0 {
		msgPayload["content"] = ""
	} else {
		msgPayload["content"] = nil
	}

	if reasoning != "" {
		msgPayload["reasoning_content"] = reasoning
	}

	if len(toolCalls) > 0 {
		msgPayload["tool_calls"] = toolCalls
	}

	inTok := agyRes.Usage.InputTokens
	if inTok == 0 {
		inTok = promptTokens
	}
	if inTok < 1 {
		inTok = len(finalPrompt) / 4
	}
	if inTok < 1 {
		inTok = 1
	}

	outTok := agyRes.Usage.OutputTokens
	if outTok == 0 {
		outTok = (len(respText) + len(reasoning)) / 4
	}
	if outTok < 1 {
		outTok = 1
	}

	res := map[string]interface{}{
		"id":      completionID,
		"object":  "chat.completion",
		"created": createdTs,
		"model":   model,
		"choices": []map[string]interface{}{
			{
				"index":         0,
				"message":       msgPayload,
				"finish_reason": finishReason,
			},
		},
		"usage": map[string]interface{}{
			"prompt_tokens":     inTok,
			"completion_tokens": outTok,
			"total_tokens":      inTok + outTok,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)

	if !isAux && sessionKey != "" && activeConvID != "" && waitErr == nil {
		oldState := globalSessions.Get(sessionKey)
		turns := 1
		createdAt := time.Now()
		if oldState != nil {
			turns = oldState.TotalTurns + 1
			createdAt = oldState.CreatedAt
		}
		globalSessions.Update(sessionKey, &SessionState{
			ConvID:        activeConvID,
			Model:         model,
			CreatedAt:     createdAt,
			LastSeen:      time.Now(),
			MessageCount:  len(currentHashes),
			HistoryHashes: currentHashes,
			ToolsHash:     toolsHash,
			TotalTurns:    turns,
			Account:       accountName(acct),
		})
	} else if isAux && activeConvID != "" {
		go func(cid string) {
			time.Sleep(5 * time.Second)
			for _, bDir := range allBrainDirs() {
				p := filepath.Join(bDir, cid)
				if _, err := os.Stat(p); err == nil {
					_ = os.RemoveAll(p)
				}
			}
		}(activeConvID)
	}
}

// -----------------------------------------------------------------------------
// Anthropic Messages API Handlers
// -----------------------------------------------------------------------------
func handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	reqCount.Add(1)

	var req AnthropicMessagesRequest
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"type": "error",
				"error": map[string]string{
					"type":    "invalid_request_error",
					"message": "Request payload too large (max 10MB)",
				},
			})
			return
		}
		http.Error(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"type": "error",
			"error": map[string]string{
				"type":    "invalid_request_error",
				"message": fmt.Sprintf("Failed to parse Anthropic JSON: %v", err),
			},
		})
		return
	}

	messages, tools, err := convertAnthropicToInternal(req)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"type": "error",
			"error": map[string]string{
				"type":    "invalid_request_error",
				"message": fmt.Sprintf("Failed to convert Anthropic messages: %v", err),
			},
		})
		return
	}

	requestedModel := req.Model
	if swarmCfg, ok := resolveSwarmModel(requestedModel); ok && len(tools) == 0 && !isAuxiliaryRequest(messages, tools) {
		cfg, err := swarmCfg.withLiveModels()
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"type":  "error",
				"error": map[string]string{"type": "invalid_request_error", "message": err.Error()},
			})
			return
		}
		r, _, _ = selectAccountForRequest(r, nil, "")
		runSwarmPipeline(r.Context(), w, r, cfg, swarmRequest{
			Anthropic:    true,
			Stream:       req.Stream,
			Conversation: formatConversation(messages, ""),
		}, nil)
		return
	}
	model, effort, err := resolveModelAndEffort(requestedModel, req.ReasoningEffort)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"type": "error",
			"error": map[string]string{
				"type":    "invalid_request_error",
				"message": err.Error(),
			},
		})
		return
	}

	sessionKey, isAux := extractSessionKey(messages, tools, r.Header)
	activeState := globalSessions.Get(sessionKey)
	// Multi-account routing: pick the account (conversations are per-account).
	r, activeState, _ = selectAccountForRequest(r, activeState, "")

	toolsPrompt := formatToolsPrompt(tools)
	fallbackFullPrompt := formatConversation(messages, toolsPrompt)

	toolsHash := hashTools(tools)
	currentHashes := make([]string, len(messages))
	for i, m := range messages {
		currentHashes[i] = hashMessage(m)
	}

	var finalPrompt string
	var convID string
	var isDelta bool

	if activeState != nil && activeState.ConvID != "" && activeState.ToolsHash == toolsHash {
		if len(messages) > activeState.MessageCount {
			prefixOK := true
			if len(activeState.HistoryHashes) < activeState.MessageCount || len(currentHashes) < activeState.MessageCount {
				prefixOK = false
			} else {
				for i := 0; i < activeState.MessageCount; i++ {
					if currentHashes[i] != activeState.HistoryHashes[i] {
						prefixOK = false
						break
					}
				}
			}

			if prefixOK {
				finalPrompt = formatDeltaPrompt(messages, activeState.MessageCount)
				convID = activeState.ConvID
				isDelta = true
				if activeState.Model != model {
					log.Printf("[Anthropic-Delta] Session %s continuing conv %s with switched model: %s -> %s: delta (%d chars) for msgs %d..%d",
						sessionKey, convID, activeState.Model, model, len(finalPrompt), activeState.MessageCount, len(messages))
				} else {
					log.Printf("[Anthropic-Delta] Session %s continuing conv %s: delta (%d chars) for msgs %d..%d",
						sessionKey, convID, len(finalPrompt), activeState.MessageCount, len(messages))
				}
			} else {
				log.Printf("[Anthropic-Delta] Desync detected for session %s (prefix changed). Re-anchoring.", sessionKey)
				globalSessions.Invalidate(sessionKey)
			}
		} else if len(messages) == activeState.MessageCount && activeState.MessageCount > 0 {
			prefixOK := true
			if len(activeState.HistoryHashes) < activeState.MessageCount || len(currentHashes) < activeState.MessageCount {
				prefixOK = false
			} else {
				for i := 0; i < activeState.MessageCount-1; i++ {
					if currentHashes[i] != activeState.HistoryHashes[i] {
						prefixOK = false
						break
					}
				}
			}
			if prefixOK {
				finalPrompt = formatDeltaPrompt(messages, activeState.MessageCount-1)
				convID = activeState.ConvID
				isDelta = true
				if activeState.Model != model {
					log.Printf("[Anthropic-Delta] Session %s reprompt on conv %s with switched model: %s -> %s: delta (%d chars) for msg %d",
						sessionKey, convID, activeState.Model, model, len(finalPrompt), activeState.MessageCount-1)
				} else {
					log.Printf("[Anthropic-Delta] Session %s reprompt on same conv %s: delta (%d chars) for msg %d",
						sessionKey, convID, len(finalPrompt), activeState.MessageCount-1)
				}
			}
		} else if len(messages) < activeState.MessageCount {
			log.Printf("[Anthropic-Delta] History truncation/compaction detected for session %s. Re-anchoring.", sessionKey)
			globalSessions.Invalidate(sessionKey)
		}
	}

	if !isDelta {
		finalPrompt = fallbackFullPrompt
		log.Printf("[Anthropic-Full] Starting anchor prompt for session %s (aux=%v, msgs=%d, chars=%d)",
			sessionKey, isAux, len(messages), len(finalPrompt))
	}

	lastMsgSummary := ""
	if len(messages) > 0 {
		lastMsg := messages[len(messages)-1]
		contentStr := lastMsg.ContentString()
		limit := len(contentStr)
		if limit > 80 {
			limit = 80
		}
		lastMsgSummary = fmt.Sprintf("role=%s len=%d content=%q", lastMsg.Role, len(contentStr), contentStr[:limit])
	}
	log.Printf("[Anthropic] Request #%d: model=%s (orig: %s) delta=%v stream=%v msgs=%d tools=%d promptLen=%d last=[%s]",
		reqCount.Load(), model, req.Model, isDelta, req.Stream, len(messages), len(tools), len(finalPrompt), lastMsgSummary)

	createdTs := time.Now().Unix()
	completionID := fmt.Sprintf("msg-agy-%d", createdTs)

	args := []string{
		"--disable-slash-commands",
		"--dangerously-skip-permissions",
	}

	if req.Stream {
		args = append(args, "--output-format", "stream-json")
	} else {
		args = append(args, "--output-format", "json")
	}

	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	if convID != "" {
		args = append(args, "--conversation", convID)
	}

	totalPromptChars := 0
	for _, m := range messages {
		totalPromptChars += len(m.Role) + len(m.Content) + len(m.Name) + len(m.ToolCalls)
	}
	for _, t := range tools {
		totalPromptChars += len(t.Type) + len(t.Function.Name) + len(t.Function.Description) + len(t.Function.Parameters)
	}
	promptTokens := totalPromptChars / 4
	if promptTokens < 1 {
		promptTokens = len(finalPrompt) / 4
	}
	if promptTokens < 1 {
		promptTokens = 1
	}

	if req.Stream {
		handleStreamingAnthropicMessages(w, r, args, completionID, model, createdTs, sessionKey, isAux, isDelta, convID, finalPrompt, fallbackFullPrompt, currentHashes, toolsHash, len(tools) > 0, promptTokens)
	} else {
		handleNonStreamingAnthropicMessages(w, r, args, completionID, model, createdTs, sessionKey, isAux, isDelta, convID, finalPrompt, fallbackFullPrompt, currentHashes, toolsHash, promptTokens)
	}
}

func handleStreamingAnthropicMessages(
	w http.ResponseWriter,
	r *http.Request,
	args []string,
	completionID, model string,
	createdTs int64,
	sessionKey string,
	isAux, isDelta bool,
	initialConvID, finalPrompt, fallbackFullPrompt string,
	currentHashes []string,
	toolsHash string,
	hasTools bool,
	promptTokens int,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("anthropic-version", "2023-06-01")

	var writeMu sync.Mutex
	var lastWrite atomic.Int64
	lastWrite.Store(time.Now().Unix())

	writeSSE := func(event, data string) {
		writeMu.Lock()
		defer writeMu.Unlock()
		lastWrite.Store(time.Now().Unix())
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		flusher.Flush()
	}

	emitErrorSSE := func(msg string) {
		errObj := map[string]interface{}{
			"type": "error",
			"error": map[string]string{
				"type":    "api_error",
				"message": msg,
			},
		}
		b, _ := json.Marshal(errObj)
		writeSSE("error", string(b))
	}

	// 1. Send message_start event
	startMsg := map[string]interface{}{
		"type": "message_start",
		"message": map[string]interface{}{
			"id":            completionID,
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       []interface{}{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]interface{}{
				"input_tokens":  promptTokens,
				"output_tokens": 1,
			},
		},
	}
	sb, _ := json.Marshal(startMsg)
	writeSSE("message_start", string(sb))

	ctx := r.Context()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	go func() {
		defer func() { _ = recover() }()
		for {
			select {
			case <-ticker.C:
				if time.Now().Unix()-lastWrite.Load() >= 10 {
					writeMu.Lock()
					fmt.Fprintf(w, ": ping\n\n")
					flusher.Flush()
					writeMu.Unlock()
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	var accumulatedText strings.Builder
	var streamedText strings.Builder
	var filter toolStreamFilter
	activeConvID := initialConvID
	currentBlockIdx := 0
	textBlockStarted := false
	var outcome agyStreamOutcome

	emitTextDelta := func(text string) {
		if text == "" {
			return
		}
		if !textBlockStarted {
			textBlockStarted = true
			startBlock := map[string]interface{}{
				"type":  "content_block_start",
				"index": currentBlockIdx,
				"content_block": map[string]interface{}{
					"type": "text",
					"text": "",
				},
			}
			b, _ := json.Marshal(startBlock)
			writeSSE("content_block_start", string(b))
		}
		deltaChunk := map[string]interface{}{
			"type":  "content_block_delta",
			"index": currentBlockIdx,
			"delta": map[string]interface{}{
				"type": "text_delta",
				"text": text,
			},
		}
		b, _ := json.Marshal(deltaChunk)
		writeSSE("content_block_delta", string(b))
	}

	hooks := agyStreamHooks{
		OnTextDelta: func(delta string) {
			accumulatedText.WriteString(delta)
			if toEmit := filter.Feed(delta); toEmit != "" {
				streamedText.WriteString(toEmit)
				emitTextDelta(toEmit)
			}
		},
		IsBufferingTool: filter.Buffering,
	}

	acct := accountFromContext(r.Context())
	tried := map[string]bool{}
	retried := false
	for attempt := 1; attempt <= maxExecAttempts(acct); attempt++ {
		if attempt > 1 {
			if ctx.Err() != nil {
				log.Printf("[Anthropic-Proxy] Not retrying %s: request context finished (%v)", completionID, ctx.Err())
				break
			}
			log.Printf("[Anthropic-Proxy] Retrying agy (attempt %d/2) for %s...", attempt, completionID)
			time.Sleep(500 * time.Millisecond)

			if isDelta {
				log.Printf("[Anthropic-Delta] Attempt 1 failed on convID %s. Falling back to fresh anchor.", initialConvID)
				if sessionKey != "" {
					globalSessions.Invalidate(sessionKey)
				}
				args = removeArgWithValue(args, "--conversation")
				finalPrompt = fallbackFullPrompt
				isDelta = false
				activeConvID = ""
			}
		}
		accumulatedText.Reset()
		streamedText.Reset()
		filter.Reset()

		outcome = runAgyStreamFor(ctx, acct, args, finalPrompt+"\n", hooks)
		if outcome.ConvID != "" {
			activeConvID = outcome.ConvID
		}
		if outcome.StopReason == agyStopStartError {
			log.Printf("[Anthropic-Proxy] Command start error: %v", outcome.StartErr)
			emitErrorSSE(outcome.failureMessage())
			return
		}
		// Account-level failure (quota/auth): park this account and fail over to the next
		// healthy one with a full prompt on a fresh anchor (conversation IDs are
		// per-account, so --conversation is never replayed across accounts).
		if acct != nil && streamedText.Len() == 0 {
			if kind, cooldown, detail := outcome.accountFailure(); kind != "" {
				if next := accountPool.Failover(acct, tried, kind, cooldown, detail); next != nil {
					acct = next
					args = removeArgWithValue(args, "--conversation")
					finalPrompt = fallbackFullPrompt
					isDelta = false
					activeConvID = ""
					continue
				}
				break // no healthy account left; retrying the same account is pointless
			}
		}
		if outcome.ResultReceived && accumulatedText.Len() == 0 && outcome.ResultResponse != "" {
			accumulatedText.WriteString(outcome.ResultResponse)
		}
		// Flush any held-back text if no tool call was encountered
		if rest := filter.Flush(); rest != "" {
			streamedText.WriteString(rest)
			emitTextDelta(rest)
		}
		if outcome.ResultReceived || accumulatedText.Len() > 0 || !outcome.retryable() || retried {
			break
		}
		retried = true
		log.Printf("[Anthropic-Proxy] agy attempt %d failed (err=%v, stderr=%s)", attempt, outcome.WaitErr, outcome.Stderr)
		if strings.Contains(outcome.Stderr, "--effort is not supported") {
			args = removeArgWithValue(args, "--effort")
		}
	}

	if accumulatedText.Len() == 0 {
		log.Printf("[Anthropic-Proxy] %s finished without output (reason=%s, err=%v, elapsed=%s)",
			completionID, outcome.StopReason, outcome.WaitErr, outcome.Elapsed.Round(time.Millisecond))
		emitErrorSSE(outcome.failureMessage())
		return
	}
	if outcome.watchdogStopped() {
		log.Printf("[Anthropic-Proxy] %s finalized by watchdog (reason=%s) with %d chars buffered (tool buffering=%v)",
			completionID, outcome.StopReason, accumulatedText.Len(), filter.Buffering())
	}

	fullOutput := accumulatedText.String()
	cleanText, toolCalls := parseToolCalls(fullOutput)

	reasoning := ""
	if activeConvID != "" {
		reasoning = extractReasoningFromTranscript(activeConvID)
	}

	// 2. Emit thinking block if present and text has not yet started
	if reasoning != "" && !textBlockStarted {
		thStart := map[string]interface{}{
			"type":  "content_block_start",
			"index": currentBlockIdx,
			"content_block": map[string]interface{}{
				"type":     "thinking",
				"thinking": "",
			},
		}
		b, _ := json.Marshal(thStart)
		writeSSE("content_block_start", string(b))

		thDelta := map[string]interface{}{
			"type":  "content_block_delta",
			"index": currentBlockIdx,
			"delta": map[string]interface{}{
				"type":     "thinking_delta",
				"thinking": reasoning,
			},
		}
		b, _ = json.Marshal(thDelta)
		writeSSE("content_block_delta", string(b))

		thStop := map[string]interface{}{
			"type":  "content_block_stop",
			"index": currentBlockIdx,
		}
		b, _ = json.Marshal(thStop)
		writeSSE("content_block_stop", string(b))
		currentBlockIdx++
	}

	// 3. Emit remaining text if not yet streamed
	unstreamed := ""
	alreadyStreamed := streamedText.String()
	if alreadyStreamed == "" {
		unstreamed = cleanText
	} else if strings.HasPrefix(cleanText, alreadyStreamed) {
		unstreamed = cleanText[len(alreadyStreamed):]
	} else if trimmedStreamed := strings.TrimRight(alreadyStreamed, " \t\r\n"); strings.HasPrefix(cleanText, trimmedStreamed) {
		unstreamed = strings.TrimPrefix(cleanText, trimmedStreamed)
	}

	if unstreamed != "" {
		emitTextDelta(unstreamed)
	}

	if textBlockStarted {
		stopBlock := map[string]interface{}{
			"type":  "content_block_stop",
			"index": currentBlockIdx,
		}
		b, _ := json.Marshal(stopBlock)
		writeSSE("content_block_stop", string(b))
		currentBlockIdx++
	}

	// 4. Emit tool calls as tool_use blocks
	for _, tc := range toolCalls {
		toolStart := map[string]interface{}{
			"type":  "content_block_start",
			"index": currentBlockIdx,
			"content_block": map[string]interface{}{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": map[string]interface{}{},
			},
		}
		tsb, _ := json.Marshal(toolStart)
		writeSSE("content_block_start", string(tsb))

		toolDelta := map[string]interface{}{
			"type":  "content_block_delta",
			"index": currentBlockIdx,
			"delta": map[string]interface{}{
				"type":         "input_json_delta",
				"partial_json": tc.Function.Arguments,
			},
		}
		tdb, _ := json.Marshal(toolDelta)
		writeSSE("content_block_delta", string(tdb))

		toolStop := map[string]interface{}{
			"type":  "content_block_stop",
			"index": currentBlockIdx,
		}
		tstb, _ := json.Marshal(toolStop)
		writeSSE("content_block_stop", string(tstb))
		currentBlockIdx++
	}

	// 5. message_delta
	stopReason := "end_turn"
	if len(toolCalls) > 0 {
		stopReason = "tool_use"
	}
	outTok := (accumulatedText.Len() + len(reasoning)) / 4
	if outTok < 1 {
		outTok = 1
	}

	msgDelta := map[string]interface{}{
		"type": "message_delta",
		"delta": map[string]interface{}{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": map[string]interface{}{
			"output_tokens": outTok,
		},
	}
	mdb, _ := json.Marshal(msgDelta)
	writeSSE("message_delta", string(mdb))

	// 6. message_stop
	msgStop := map[string]interface{}{
		"type": "message_stop",
	}
	msb, _ := json.Marshal(msgStop)
	writeSSE("message_stop", string(msb))

	// Update session
	if sessionKey != "" && activeConvID != "" {
		globalSessions.Update(sessionKey, &SessionState{
			ConvID:        activeConvID,
			Model:         model,
			ToolsHash:     toolsHash,
			MessageCount:  len(currentHashes),
			HistoryHashes: currentHashes,
			Account:       accountName(acct),
		})
	}
}

func handleNonStreamingAnthropicMessages(
	w http.ResponseWriter,
	r *http.Request,
	args []string,
	completionID, model string,
	createdTs int64,
	sessionKey string,
	isAux, isDelta bool,
	initialConvID, finalPrompt, fallbackFullPrompt string,
	currentHashes []string,
	toolsHash string,
	promptTokens int,
) {
	select {
	case agySem <- struct{}{}:
		defer func() { <-agySem }()
	case <-r.Context().Done():
		http.Error(w, "Request canceled while waiting for execution slot", http.StatusRequestTimeout)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), DefaultTimeout)
	defer cancel()

	var stdoutBuf, stderrBuf bytes.Buffer
	var waitErr error

	acct := accountFromContext(r.Context())
	tried := map[string]bool{}
	retried := false
	lastFailKind := ""
	fallbackConvID := initialConvID
	for attempt := 1; attempt <= maxExecAttempts(acct); attempt++ {
		stdoutBuf.Reset()
		stderrBuf.Reset()

		if attempt > 1 {
			log.Printf("[Anthropic-Proxy] Non-stream retry (attempt %d/2) for %s...", attempt, completionID)
			if isDelta {
				if ctx.Err() != nil || r.Context().Err() != nil {
					return
				}
				if sessionKey != "" {
					globalSessions.Invalidate(sessionKey)
				}
				var filteredArgs []string
				for idx := 0; idx < len(args); idx++ {
					if args[idx] == "--conversation" {
						idx++
						continue
					}
					filteredArgs = append(filteredArgs, args[idx])
				}
				args = filteredArgs
				finalPrompt = fallbackFullPrompt
				isDelta = false
			}
		}

		cmd := exec.CommandContext(ctx, agyBin, args...)
		cmd.Dir = workspaceDir
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Env = agyEnvFor(acct)
		cmd.Stdin = strings.NewReader(finalPrompt)
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf

		if err := cmd.Start(); err != nil {
			log.Printf("[Anthropic-Proxy] Non-stream start error: %v", err)
			http.Error(w, fmt.Sprintf("AGY Error: %v", err), http.StatusInternalServerError)
			return
		}

		var processExited atomic.Bool
		doneProcess := make(chan struct{})
		go func(c *exec.Cmd) {
			select {
			case <-ctx.Done():
				if !processExited.Load() && c.Process != nil {
					_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
				}
			case <-doneProcess:
			}
		}(cmd)

		waitErr = cmd.Wait()
		processExited.Store(true)
		close(doneProcess)

		if acct != nil {
			if kind, cooldown, detail := nonStreamAccountFailure(waitErr, stdoutBuf.Bytes(), stderrBuf.String()); kind != "" {
				if next := accountPool.Failover(acct, tried, kind, cooldown, detail); next != nil {
					acct = next
					args = removeArgWithValue(args, "--conversation")
					finalPrompt = fallbackFullPrompt
					isDelta = false
					fallbackConvID = ""
					continue
				}
				lastFailKind = kind
				break // no healthy account left; retrying the same account is pointless
			}
		}
		if waitErr == nil {
			break
		}

		log.Printf("[Anthropic-Proxy] Non-stream attempt %d failed (err=%v, stderr=%s)", attempt, waitErr, stderrBuf.String())
		if retried {
			break
		}
		retried = true
		if strings.Contains(stderrBuf.String(), "--effort is not supported") {
			var filteredArgs []string
			for idx := 0; idx < len(args); idx++ {
				if args[idx] == "--effort" {
					idx++
					continue
				}
				filteredArgs = append(filteredArgs, args[idx])
			}
			args = filteredArgs
		}
	}

	if waitErr != nil && stdoutBuf.Len() == 0 {
		status, errType := http.StatusInternalServerError, "api_error"
		if lastFailKind == "quota" {
			status, errType = http.StatusTooManyRequests, "rate_limit_error"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"type": "error",
			"error": map[string]string{
				"type":    errType,
				"message": fmt.Sprintf("AGY Error: %v: %s", waitErr, stderrBuf.String()),
			},
		})
		return
	}

	var agyRes struct {
		Response       string `json:"response"`
		ConversationID string `json:"conversation"`
		Usage          struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}

	rawOut := stdoutBuf.Bytes()
	_ = json.Unmarshal(rawOut, &agyRes)

	respText := agyRes.Response
	if respText == "" {
		respText = string(rawOut)
	}

	activeConvID := agyRes.ConversationID
	if activeConvID == "" {
		activeConvID = fallbackConvID
	}

	cleanText, toolCalls := parseToolCalls(respText)
	stopReason := "end_turn"
	if len(toolCalls) > 0 {
		stopReason = "tool_use"
	}

	var contentBlocks []map[string]interface{}
	if cleanText != "" {
		contentBlocks = append(contentBlocks, map[string]interface{}{
			"type": "text",
			"text": cleanText,
		})
	}
	for _, tc := range toolCalls {
		var inputObj interface{}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &inputObj); err != nil {
			inputObj = map[string]string{"raw": tc.Function.Arguments}
		}
		contentBlocks = append(contentBlocks, map[string]interface{}{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Function.Name,
			"input": inputObj,
		})
	}

	inTok := agyRes.Usage.InputTokens
	if inTok == 0 {
		inTok = promptTokens
	}
	outTok := agyRes.Usage.OutputTokens
	if outTok == 0 {
		outTok = len(respText) / 4
		if outTok < 1 {
			outTok = 1
		}
	}

	respPayload := map[string]interface{}{
		"id":            completionID,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]interface{}{
			"input_tokens":  inTok,
			"output_tokens": outTok,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("anthropic-version", "2023-06-01")
	_ = json.NewEncoder(w).Encode(respPayload)

	if !isAux && sessionKey != "" && activeConvID != "" && waitErr == nil {
		oldState := globalSessions.Get(sessionKey)
		turns := 1
		createdAt := time.Now()
		if oldState != nil {
			turns = oldState.TotalTurns + 1
			createdAt = oldState.CreatedAt
		}
		globalSessions.Update(sessionKey, &SessionState{
			ConvID:        activeConvID,
			Model:         model,
			CreatedAt:     createdAt,
			LastSeen:      time.Now(),
			MessageCount:  len(currentHashes),
			HistoryHashes: currentHashes,
			ToolsHash:     toolsHash,
			TotalTurns:    turns,
			Account:       accountName(acct),
		})
	}
}

// -----------------------------------------------------------------------------
// Ollama Routes
// -----------------------------------------------------------------------------
func handleOllamaShow(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	_ = json.NewDecoder(r.Body).Decode(&body)
	mName := "gemini-3.8-flash-high"
	if n, ok := body["name"].(string); ok && n != "" {
		mName = n
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"modelfile":  fmt.Sprintf("FROM %s\nPARAMETER temperature 0.7", mName),
		"parameters": "temperature 0.7",
		"template":   "{{ .Prompt }}",
		"details":    map[string]string{"format": "agy", "family": "antigravity"},
	})
}

func handleOllamaTags(w http.ResponseWriter, r *http.Request) {
	models := listedModels()
	var list []map[string]interface{}
	for _, m := range models {
		list = append(list, map[string]interface{}{
			"name":    m.ID,
			"model":   m.ID,
			"details": map[string]string{"family": "antigravity"},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"models": list})
}

// -----------------------------------------------------------------------------
// Main Entrypoint
// -----------------------------------------------------------------------------
func authMiddleware(next http.Handler) http.Handler {
	apiKey := getAPIKey()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// CORS headers
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Api-Key, anthropic-version")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		// Health endpoint is public for local probing
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}

		if apiKey != "" {
			authHeader := r.Header.Get("Authorization")
			token := strings.TrimPrefix(authHeader, "Bearer ")
			token = strings.TrimSpace(token)
			if token == "" {
				token = strings.TrimSpace(r.Header.Get("X-Api-Key"))
			}
			if subtle.ConstantTimeCompare([]byte(token), []byte(apiKey)) != 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]string{
						"message": "Unauthorized: Invalid or missing API key",
						"type":    "auth_error",
						"code":    "invalid_api_key",
					},
				})
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func main() {
	var hostFlags stringSliceFlag
	var portFlag string
	var showVersion bool

	// Subcommands: `anygravity auth|login <account>` signs a Google account into its own
	// isolated profile; `anygravity accounts` lists the profiles.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "auth", "login":
			os.Exit(runAuthCommand(os.Args[2:]))
		case "accounts":
			os.Exit(runAccountsCommand())
		}
	}

	flag.Var(&hostFlags, "host", "Bind host/IP/interface/keyword (e.g. 127.0.0.1, 0.0.0.0, lan, tailscale, tailscale0, or comma-separated list)")
	flag.Var(&hostFlags, "bind", "Alias for -host")
	flag.StringVar(&portFlag, "port", "", "Default listen port (overrides PORT env var)")
	flag.BoolVar(&flagDisablePool, "disable-pool", false, "Disable multi-account pool and force legacy single-account mode (or set ANYGRAVITY_DISABLE_POOL=1)")
	flag.BoolVar(&flagDisablePool, "no-pool", false, "Alias for -disable-pool")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Printf("anygravity %s\n", Version)
		return
	}

	port := getPort()
	if portFlag != "" {
		port = portFlag
	}

	bindSpecs := []string(hostFlags)
	if len(bindSpecs) == 0 {
		bindSpecs = []string{getHost()}
	}

	addrs, err := resolveBindAddrs(bindSpecs, port, defaultNetResolver())
	if err != nil {
		log.Fatalf("Failed to resolve bind address(es): %v", err)
	}

	hasWildcard, hasNonLoopback := classifyBindAddrs(addrs)
	if getAPIKey() == "" {
		if hasWildcard {
			log.Printf("[SECURITY WARNING] Server is binding to all interfaces (%s) without ANYGRAVITY_API_KEY! Set ANYGRAVITY_API_KEY to protect your machine.", strings.Join(addrs, ", "))
		} else if hasNonLoopback {
			log.Printf("[SECURITY WARNING] Server is binding to non-loopback address(es) (%s) without ANYGRAVITY_API_KEY! Set ANYGRAVITY_API_KEY to protect your machine.", strings.Join(addrs, ", "))
		}
	}

	listeners := make([]net.Listener, 0, len(addrs))
	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			log.Fatalf("Failed to listen on %s: %v", addr, err)
		}
		listeners = append(listeners, ln)
	}

	initWorkspace()

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	defer sessionCancel()
	initSessionManager(sessionCtx)
	startAccountPool(sessionCtx)

	refreshCtx, refreshCancel := context.WithTimeout(sessionCtx, 15*time.Second)
	refreshModelRegistry(refreshCtx)
	refreshCancel()
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(sessionCtx, 15*time.Second)
				refreshModelRegistry(ctx)
				cancel()
			case <-sessionCtx.Done():
				return
			}
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /metrics", handleMetrics)
	mux.HandleFunc("GET /v1/models", handleModels)
	mux.HandleFunc("GET /api/v1/models", handleModels)
	mux.HandleFunc("GET /v1/models/", handleModelInfo)
	mux.HandleFunc("GET /v1/usage", handleUsage)
	mux.HandleFunc("GET /usage", handleUsage)
	mux.HandleFunc("GET /v1/accounts", handleAccounts)
	mux.HandleFunc("GET /accounts", handleAccounts)
	mux.HandleFunc("POST /v1/chat/completions", handleChatCompletions)
	mux.HandleFunc("POST /v1/messages", handleAnthropicMessages)
	mux.HandleFunc("POST /messages", handleAnthropicMessages)
	mux.HandleFunc("POST /api/show", handleOllamaShow)
	mux.HandleFunc("GET /api/tags", handleOllamaTags)

	handler := authMiddleware(mux)

	server := &http.Server{
		Addr:         addrs[0],
		Handler:      handler,
		ReadTimeout:  180 * time.Second,
		WriteTimeout: 0, // Disabled for SSE streaming; request contexts manage timeouts
		IdleTimeout:  300 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-stop
		log.Println("[Anygravity] Shutting down gracefully...")
		sessionCancel()
		globalSessions.flush()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}()

	for _, ln := range listeners {
		log.Printf("[Anygravity] Service listening on http://%s (RSS: ~2.9MB)", ln.Addr().String())
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(listeners))
	for _, ln := range listeners {
		wg.Add(1)
		go func(l net.Listener) {
			defer wg.Done()
			if err := server.Serve(l); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("%s: %w", l.Addr().String(), err)
			}
		}(ln)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		log.Fatalf("Server error: %v", err)
	}
}


// -----------------------------------------------------------------------------
// Swarm Pipeline Models (swarm:pair, swarm:review)
//
// A swarm model is a virtual model that runs a 2-stage collaborative pipeline over
// two real agy models. Stage 1 (planner / implementer) is streamed to the client as
// reasoning tokens (reasoning_content / thinking); Stage 2 (builder / reviewer)
// receives the Stage 1 output plus the original conversation and is streamed as
// ordinary content tokens. Stage 1 failing or coming back empty never fails the
// request: Stage 2 then runs directly on the original conversation.
// -----------------------------------------------------------------------------

// SwarmConfig describes one swarm pipeline model.
type SwarmConfig struct {
	ID          string // canonical model ID, e.g. "swarm:pair"
	Name        string // human-readable name for /v1/models
	Stage1Model string // agy model for stage 1
	Stage2Model string // agy model for stage 2
	Stage1Role  string // e.g. "Architect"
	Stage2Role  string // e.g. "Builder"
	Stage1Brief string // instruction prepended to the conversation for stage 1
	Stage2Brief string // instruction for stage 2; %s-free, plan is appended separately
	PlanLabel   string // how stage 2 is told to treat the stage 1 output
}

var swarmCatalog = []SwarmConfig{
	{
		ID:          "swarm:pair",
		Name:        "Swarm Pair (Gemini 3.8 Flash → Claude Sonnet 5.5)",
		Stage1Model: "gemini-3.8-flash-high",
		Stage2Model: "claude-sonnet-5-5-high",
		Stage1Role:  "Architect",
		Stage2Role:  "Builder",
		Stage1Brief: "[SWARM PIPELINE - STAGE 1 OF 2: ARCHITECT]\n" +
			"You are the Architect. A Builder model will implement the final answer after you.\n" +
			"Analyze the request below and produce a concise, actionable implementation plan: restate the goal, " +
			"list requirements and constraints, call out edge cases and risks, and give ordered implementation steps " +
			"(files, functions, interfaces, data flow). Do NOT write the full final solution or long code listings; " +
			"short signatures or snippets are fine. Do not ask clarifying questions; state your assumptions instead.\n\n",
		Stage2Brief: "[SWARM PIPELINE - STAGE 2 OF 2: BUILDER]\n" +
			"You are the Builder. An Architect already analyzed the conversation below and wrote a plan (inside <architect_plan>). " +
			"Follow the plan where it is sound, correct it where it is wrong, and now produce the complete, high-precision final answer " +
			"for the user. Answer the user directly: do not mention the plan, the Architect or this pipeline unless it is useful to the user.\n\n",
		PlanLabel: "architect_plan",
	},
	{
		ID:          "swarm:review",
		Name:        "Swarm Review (Claude Sonnet 5.5 → Gemini 4 Argon)",
		Stage1Model: "claude-sonnet-5-5-high",
		Stage2Model: "gemini-4-argon-high",
		Stage1Role:  "Implementer",
		Stage2Role:  "Reviewer",
		Stage1Brief: "[SWARM PIPELINE - STAGE 1 OF 2: IMPLEMENTER]\n" +
			"You are the Implementer. A Reviewer model will audit your work afterwards.\n" +
			"Analyze the request below and write your best complete implementation or answer, followed by a short list of the assumptions " +
			"you made and anything you are unsure about. Do not ask clarifying questions.\n\n",
		Stage2Brief: "[SWARM PIPELINE - STAGE 2 OF 2: REVIEWER]\n" +
			"You are the Reviewer. An Implementer already drafted a solution to the conversation below (inside <implementer_draft>). " +
			"Review it deeply: check correctness, edge cases, error handling, security and performance, and verify it against the user's actual request. " +
			"Then deliver the final, corrected and verified answer for the user, including any fixed code in full. " +
			"Briefly list the issues you found and fixed. Answer the user directly.\n\n",
		PlanLabel: "implementer_draft",
	},
}

var swarmAliases = map[string]string{
	"swarm":        "swarm:pair",
	"swarm:code":   "swarm:pair",
	"swarm:duo":    "swarm:pair",
	"swarm:audit":  "swarm:review",
	"swarm:verify": "swarm:review",
}

// resolveSwarmModel recognizes swarm pipeline model IDs (and their aliases).
// It tolerates provider prefixes ("anygravity/swarm:pair") and the colon-free form ("swarm-pair").
func resolveSwarmModel(raw string) (SwarmConfig, bool) {
	m := normalizeRequestedModel(raw)
	if rest, ok := strings.CutPrefix(m, "swarm-"); ok {
		m = "swarm:" + rest
	}
	if !strings.HasPrefix(m, "swarm") {
		return SwarmConfig{}, false
	}
	if canon, ok := swarmAliases[m]; ok {
		m = canon
	}
	for _, c := range swarmCatalog {
		if c.ID == m {
			return c, true
		}
	}
	return SwarmConfig{}, false
}

// withLiveModels maps the stage model IDs onto the live agy catalog (prefix/effort resolution).
func (c SwarmConfig) withLiveModels() (SwarmConfig, error) {
	m1, _, err := resolveModelAndEffort(c.Stage1Model, "")
	if err != nil {
		return c, fmt.Errorf("swarm %s stage 1: %w", c.ID, err)
	}
	m2, _, err := resolveModelAndEffort(c.Stage2Model, "")
	if err != nil {
		return c, fmt.Errorf("swarm %s stage 2: %w", c.ID, err)
	}
	c.Stage1Model, c.Stage2Model = m1, m2
	return c, nil
}

func swarmModelItems() []ModelItem {
	items := make([]ModelItem, 0, len(swarmCatalog))
	for _, c := range swarmCatalog {
		items = append(items, ModelItem{ID: c.ID, Name: c.Name})
	}
	return items
}

// listedModels is the catalog exposed by the model-listing endpoints: base agy models plus swarm models.
func listedModels() []ModelItem {
	return append(getBaseModels(), swarmModelItems()...)
}

const swarmMaxPlanChars = 24000

func (c SwarmConfig) stage1Prompt(conversation string) string {
	return c.Stage1Brief + conversation
}

func (c SwarmConfig) stage2Prompt(conversation, plan string) string {
	if len(plan) > swarmMaxPlanChars {
		plan = utf8Head(plan, swarmMaxPlanChars) + "\n[... plan truncated ...]"
	}
	return c.Stage2Brief + "<" + c.PlanLabel + ">\n" + plan + "\n</" + c.PlanLabel + ">\n\n" + conversation
}

// swarmStageFunc runs one pipeline stage on one agy model, calling onDelta for every text delta.
type swarmStageFunc func(ctx context.Context, acct *Account, model, prompt string, onDelta func(string)) agyStreamOutcome

// runSwarmAgyStage is the production stage runner: a fresh, tool-less agy conversation per stage.
func runSwarmAgyStage(ctx context.Context, acct *Account, model, prompt string, onDelta func(string)) agyStreamOutcome {
	args := []string{
		"--disable-slash-commands",
		"--dangerously-skip-permissions",
		"--output-format", "stream-json",
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	return runAgyStreamFor(ctx, acct, args, prompt+"\n", agyStreamHooks{OnTextDelta: onDelta})
}

// swarmCleanupConv removes the throw-away agy conversations created by the stages.
// It is a variable so tests can stub it out.
var swarmCleanupConv = func(ids []string) {
	if len(ids) == 0 {
		return
	}
	go func() {
		time.Sleep(5 * time.Second)
		for _, id := range ids {
			for _, bDir := range allBrainDirs() {
				p := filepath.Join(bDir, id)
				if _, err := os.Stat(p); err == nil {
					_ = os.RemoveAll(p)
				}
			}
		}
	}()
}

// swarmSink receives the pipeline output in a protocol-specific way.
type swarmSink interface {
	Begin()
	Reasoning(text string) // stage 1 output
	Content(text string)   // stage 2 output
	Finish(res swarmResult)
	Fail(res swarmResult)
	Close()
}

type swarmResult struct {
	Cfg            SwarmConfig
	Plan           string // stage 1 output (empty if stage 1 failed)
	Answer         string // stage 2 output
	Fallback       bool   // stage 1 produced nothing; stage 2 ran on the original conversation
	Stage1, Stage2 agyStreamOutcome
	PromptChars    int
	Err            string // non-empty if the pipeline produced no answer
	ErrKind        string // "quota", "auth" or ""
	ConvIDs        []string
}

// runSwarmStage runs one stage with the usual retry / account-failover semantics. Failover and
// retries only happen while nothing has been streamed yet, so a client never sees a restart.
func runSwarmStage(ctx context.Context, run swarmStageFunc, acct *Account, tried map[string]bool, model, prompt string, onDelta func(string)) (string, *Account, agyStreamOutcome) {
	var out agyStreamOutcome
	var text strings.Builder
	retried := false
	for attempt := 1; attempt <= maxExecAttempts(acct); attempt++ {
		if attempt > 1 {
			if ctx.Err() != nil {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		text.Reset()
		out = run(ctx, acct, model, prompt, func(d string) {
			text.WriteString(d)
			if onDelta != nil {
				onDelta(d)
			}
		})
		if out.StopReason == agyStopStartError || out.StopReason == agyStopCanceled {
			break
		}
		if acct != nil && text.Len() == 0 {
			if kind, cooldown, detail := out.accountFailure(); kind != "" {
				if next := accountPool.Failover(acct, tried, kind, cooldown, detail); next != nil {
					acct = next
					continue
				}
				break
			}
		}
		if out.ResultReceived && text.Len() == 0 && out.ResultResponse != "" {
			text.WriteString(out.ResultResponse)
			if onDelta != nil {
				onDelta(out.ResultResponse)
			}
		}
		if out.ResultReceived || text.Len() > 0 || !out.retryable() || retried {
			break
		}
		retried = true
		log.Printf("[Swarm] stage on %s failed (err=%v, stderr=%s); retrying", model, out.WaitErr, out.Stderr)
	}
	return text.String(), acct, out
}

// executeSwarm runs the two stages, feeding the sink. It never returns before both stages finished
// (or the context ended); finalizing the response is the caller's job.
func executeSwarm(ctx context.Context, acct *Account, cfg SwarmConfig, conversation string, run swarmStageFunc, sink swarmSink) swarmResult {
	res := swarmResult{Cfg: cfg}
	tried := map[string]bool{}

	// Stage 1: plan / draft, streamed as reasoning.
	p1 := cfg.stage1Prompt(conversation)
	res.PromptChars += len(p1)
	ctx1, cancel1 := context.WithTimeout(ctx, StreamTimeout)
	plan, acct, out1 := runSwarmStage(ctx1, run, acct, tried, cfg.Stage1Model, p1, sink.Reasoning)
	cancel1()
	res.Stage1 = out1
	res.Plan = strings.TrimSpace(plan)
	if out1.ConvID != "" {
		res.ConvIDs = append(res.ConvIDs, out1.ConvID)
	}
	if ctx.Err() != nil {
		res.Err = "request canceled by client"
		return res
	}

	// Stage 2: build / review, streamed as content.
	var p2 string
	if res.Plan == "" {
		res.Fallback = true
		log.Printf("[Swarm] %s stage 1 (%s) produced no output (reason=%s, err=%v); falling back to stage 2 on the original prompt",
			cfg.ID, cfg.Stage1Model, out1.StopReason, out1.WaitErr)
		sink.Reasoning(fmt.Sprintf("[%s unavailable (%s); continuing with %s directly]\n", cfg.Stage1Role, cfg.Stage1Model, cfg.Stage2Role))
		p2 = conversation
	} else {
		p2 = cfg.stage2Prompt(conversation, res.Plan)
	}
	res.PromptChars += len(p2)
	// Respect the account pool: never start stage 2 on an account that was parked meanwhile.
	if acct != nil && !acct.Available() {
		if next := accountPool.NextAvailable(); next != nil {
			acct = next
		}
	}
	ctx2, cancel2 := context.WithTimeout(ctx, StreamTimeout)
	answer, _, out2 := runSwarmStage(ctx2, run, acct, tried, cfg.Stage2Model, p2, sink.Content)
	cancel2()
	res.Stage2 = out2
	res.Answer = answer
	if out2.ConvID != "" {
		res.ConvIDs = append(res.ConvIDs, out2.ConvID)
	}
	if strings.TrimSpace(answer) == "" {
		res.Err = out2.failureMessage()
		res.ErrKind, _, _ = out2.accountFailure()
		return res
	}
	if notice := streamCompletionNotice(out2, true); notice != "" {
		sink.Content(notice)
		res.Answer += notice
	}
	return res
}

// swarmRequest carries the protocol-level parameters of a swarm request.
type swarmRequest struct {
	Anthropic    bool // Anthropic Messages API instead of OpenAI chat completions
	Stream       bool
	IncludeUsage bool   // OpenAI stream_options.include_usage
	Conversation string // the formatted conversation (tool-less)
	ID           string // completion ID
}

// runSwarmPipeline serves one swarm request end to end: sink selection, execution slot,
// both stages, response finalization and conversation cleanup.
func runSwarmPipeline(ctx context.Context, w http.ResponseWriter, r *http.Request, cfg SwarmConfig, sreq swarmRequest, run swarmStageFunc) {
	if run == nil {
		run = runSwarmAgyStage
	}
	created := time.Now().Unix()
	if sreq.ID == "" {
		prefix := "chatcmpl-swarm-"
		if sreq.Anthropic {
			prefix = "msg-swarm-"
		}
		sreq.ID = fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	promptTokens := len(sreq.Conversation) / 4
	if promptTokens < 1 {
		promptTokens = 1
	}

	var sink swarmSink
	switch {
	case sreq.Stream:
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		sw := &sseWriter{w: w, f: flusher, done: make(chan struct{})}
		if sreq.Anthropic {
			sink = &anthropicSwarmStreamSink{sseWriter: sw, id: sreq.ID, model: cfg.ID, promptTokens: promptTokens}
		} else {
			sink = &openAISwarmStreamSink{sseWriter: sw, id: sreq.ID, model: cfg.ID, created: created, includeUsage: sreq.IncludeUsage, promptTokens: promptTokens}
		}
	case sreq.Anthropic:
		sink = &anthropicSwarmJSONSink{w: w, id: sreq.ID, model: cfg.ID, promptTokens: promptTokens}
	default:
		sink = &openAISwarmJSONSink{w: w, id: sreq.ID, model: cfg.ID, created: created, promptTokens: promptTokens}
	}
	defer sink.Close()
	sink.Begin()

	select {
	case agySem <- struct{}{}:
		defer func() { <-agySem }()
	case <-ctx.Done():
		sink.Fail(swarmResult{Cfg: cfg, Err: "request canceled while waiting for execution slot"})
		return
	}

	log.Printf("[Swarm] %s: %s=%s -> %s=%s stream=%v anthropic=%v promptLen=%d",
		cfg.ID, cfg.Stage1Role, cfg.Stage1Model, cfg.Stage2Role, cfg.Stage2Model, sreq.Stream, sreq.Anthropic, len(sreq.Conversation))
	res := executeSwarm(ctx, accountFromContext(r.Context()), cfg, sreq.Conversation, run, sink)
	swarmCleanupConv(res.ConvIDs)
	if res.Err != "" {
		log.Printf("[Swarm] %s failed: %s", cfg.ID, res.Err)
		sink.Fail(res)
		return
	}
	sink.Finish(res)
}

// swarmUsage estimates token usage (chars/4, consistent with the rest of the proxy).
func swarmUsage(promptTokens int, res swarmResult) (in, out int) {
	in = promptTokens
	if extra := res.PromptChars / 4; extra > in {
		in = extra
	}
	out = (len(res.Plan) + len(res.Answer)) / 4
	if out < 1 {
		out = 1
	}
	return in, out
}

// --- SSE plumbing shared by the streaming sinks ---

type sseWriter struct {
	mu   sync.Mutex
	w    http.ResponseWriter
	f    http.Flusher
	last atomic.Int64
	done chan struct{}
	once sync.Once
}

func (s *sseWriter) write(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprint(s.w, msg)
	s.f.Flush()
	s.last.Store(time.Now().Unix())
}

func (s *sseWriter) headers(extra map[string]string) {
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	for k, v := range extra {
		h.Set(k, v)
	}
	s.last.Store(time.Now().Unix())
	// Keep proxies and clients alive while a stage is silent (agy cold start, long thinking).
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if time.Now().Unix()-s.last.Load() >= 10 {
					s.write(": ping\n\n")
				}
			case <-s.done:
				return
			}
		}
	}()
}

func (s *sseWriter) Close() { s.once.Do(func() { close(s.done) }) }

// --- OpenAI streaming sink ---

type openAISwarmStreamSink struct {
	*sseWriter
	id           string
	model        string
	created      int64
	includeUsage bool
	promptTokens int
}

func (s *openAISwarmStreamSink) chunk(delta map[string]interface{}, finish interface{}, usage map[string]interface{}) {
	c := map[string]interface{}{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []map[string]interface{}{{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	if usage != nil {
		c["usage"] = usage
	}
	b, _ := json.Marshal(c)
	s.write(fmt.Sprintf("data: %s\n\n", b))
}

func (s *openAISwarmStreamSink) Begin() {
	s.headers(nil)
	s.chunk(map[string]interface{}{"role": "assistant"}, nil, nil)
}
func (s *openAISwarmStreamSink) Reasoning(t string) {
	if t != "" {
		s.chunk(map[string]interface{}{"reasoning_content": t}, nil, nil)
	}
}
func (s *openAISwarmStreamSink) Content(t string) {
	if t != "" {
		s.chunk(map[string]interface{}{"content": t}, nil, nil)
	}
}
func (s *openAISwarmStreamSink) Finish(res swarmResult) {
	in, out := swarmUsage(s.promptTokens, res)
	usage := map[string]interface{}{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}
	if s.includeUsage {
		s.chunk(map[string]interface{}{}, "stop", nil)
		ub, _ := json.Marshal(map[string]interface{}{
			"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
			"choices": []map[string]interface{}{}, "usage": usage,
		})
		s.write(fmt.Sprintf("data: %s\n\n", ub))
	} else {
		s.chunk(map[string]interface{}{}, "stop", usage)
	}
	s.write("data: [DONE]\n\n")
}
func (s *openAISwarmStreamSink) Fail(res swarmResult) {
	s.chunk(map[string]interface{}{"content": fmt.Sprintf("\n\n[Antigravity Error: %s]", res.Err)}, "stop", nil)
	s.write("data: [DONE]\n\n")
}

// --- OpenAI non-streaming sink ---

type openAISwarmJSONSink struct {
	w            http.ResponseWriter
	id, model    string
	created      int64
	promptTokens int
}

func (s *openAISwarmJSONSink) Begin()           {}
func (s *openAISwarmJSONSink) Reasoning(string) {}
func (s *openAISwarmJSONSink) Content(string)   {}
func (s *openAISwarmJSONSink) Close()           {}
func (s *openAISwarmJSONSink) Finish(res swarmResult) {
	msg := map[string]interface{}{"role": "assistant", "content": res.Answer}
	if reasoning := res.reasoningText(); reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	in, out := swarmUsage(s.promptTokens, res)
	s.w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(s.w).Encode(map[string]interface{}{
		"id": s.id, "object": "chat.completion", "created": s.created, "model": s.model,
		"choices": []map[string]interface{}{{"index": 0, "message": msg, "finish_reason": "stop"}},
		"usage":   map[string]interface{}{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out},
	})
}
func (s *openAISwarmJSONSink) Fail(res swarmResult) {
	status := http.StatusInternalServerError
	typ := "api_error"
	if res.ErrKind == "quota" {
		status, typ = http.StatusTooManyRequests, "rate_limit_error"
	}
	s.w.Header().Set("Content-Type", "application/json")
	s.w.WriteHeader(status)
	_ = json.NewEncoder(s.w).Encode(map[string]interface{}{
		"error": map[string]string{"message": "AGY Error: " + res.Err, "type": typ},
	})
}

// reasoningText is the stage 1 output as shown to the client (including the fallback note).
func (r swarmResult) reasoningText() string {
	if r.Plan != "" {
		return r.Plan
	}
	if r.Fallback {
		return fmt.Sprintf("[%s unavailable (%s); continued with %s directly]", r.Cfg.Stage1Role, r.Cfg.Stage1Model, r.Cfg.Stage2Role)
	}
	return ""
}

// --- Anthropic streaming sink ---

type anthropicSwarmStreamSink struct {
	*sseWriter
	id, model    string
	promptTokens int
	idx          int
	thinkingOpen bool
	textOpen     bool
}

func (s *anthropicSwarmStreamSink) event(name string, v interface{}) {
	b, _ := json.Marshal(v)
	s.write(fmt.Sprintf("event: %s\ndata: %s\n\n", name, b))
}

func (s *anthropicSwarmStreamSink) Begin() {
	s.headers(map[string]string{"anthropic-version": "2023-06-01"})
	s.event("message_start", map[string]interface{}{
		"type": "message_start",
		"message": map[string]interface{}{
			"id": s.id, "type": "message", "role": "assistant", "model": s.model,
			"content": []interface{}{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]interface{}{"input_tokens": s.promptTokens, "output_tokens": 1},
		},
	})
}
func (s *anthropicSwarmStreamSink) Reasoning(t string) {
	if t == "" || s.textOpen {
		return
	}
	if !s.thinkingOpen {
		s.thinkingOpen = true
		s.event("content_block_start", map[string]interface{}{
			"type": "content_block_start", "index": s.idx,
			"content_block": map[string]interface{}{"type": "thinking", "thinking": "", "signature": ""},
		})
	}
	s.event("content_block_delta", map[string]interface{}{
		"type": "content_block_delta", "index": s.idx,
		"delta": map[string]interface{}{"type": "thinking_delta", "thinking": t},
	})
}
func (s *anthropicSwarmStreamSink) closeThinking() {
	if s.thinkingOpen {
		s.event("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": s.idx})
		s.idx++
		s.thinkingOpen = false
	}
}
func (s *anthropicSwarmStreamSink) Content(t string) {
	if t == "" {
		return
	}
	s.closeThinking()
	if !s.textOpen {
		s.textOpen = true
		s.event("content_block_start", map[string]interface{}{
			"type": "content_block_start", "index": s.idx,
			"content_block": map[string]interface{}{"type": "text", "text": ""},
		})
	}
	s.event("content_block_delta", map[string]interface{}{
		"type": "content_block_delta", "index": s.idx,
		"delta": map[string]interface{}{"type": "text_delta", "text": t},
	})
}
func (s *anthropicSwarmStreamSink) Finish(res swarmResult) {
	s.closeThinking()
	if s.textOpen {
		s.event("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": s.idx})
		s.idx++
		s.textOpen = false
	}
	_, out := swarmUsage(s.promptTokens, res)
	s.event("message_delta", map[string]interface{}{
		"type":  "message_delta",
		"delta": map[string]interface{}{"stop_reason": "end_turn", "stop_sequence": nil},
		"usage": map[string]interface{}{"output_tokens": out},
	})
	s.event("message_stop", map[string]interface{}{"type": "message_stop"})
}
func (s *anthropicSwarmStreamSink) Fail(res swarmResult) {
	s.event("error", map[string]interface{}{
		"type":  "error",
		"error": map[string]string{"type": "api_error", "message": res.Err},
	})
}

// --- Anthropic non-streaming sink ---

type anthropicSwarmJSONSink struct {
	w            http.ResponseWriter
	id, model    string
	promptTokens int
}

func (s *anthropicSwarmJSONSink) Begin()           {}
func (s *anthropicSwarmJSONSink) Reasoning(string) {}
func (s *anthropicSwarmJSONSink) Content(string)   {}
func (s *anthropicSwarmJSONSink) Close()           {}
func (s *anthropicSwarmJSONSink) Finish(res swarmResult) {
	var blocks []map[string]interface{}
	if reasoning := res.reasoningText(); reasoning != "" {
		blocks = append(blocks, map[string]interface{}{"type": "thinking", "thinking": reasoning, "signature": ""})
	}
	blocks = append(blocks, map[string]interface{}{"type": "text", "text": res.Answer})
	in, out := swarmUsage(s.promptTokens, res)
	s.w.Header().Set("Content-Type", "application/json")
	s.w.Header().Set("anthropic-version", "2023-06-01")
	_ = json.NewEncoder(s.w).Encode(map[string]interface{}{
		"id": s.id, "type": "message", "role": "assistant", "model": s.model,
		"content": blocks, "stop_reason": "end_turn", "stop_sequence": nil,
		"usage": map[string]interface{}{"input_tokens": in, "output_tokens": out},
	})
}
func (s *anthropicSwarmJSONSink) Fail(res swarmResult) {
	status, typ := http.StatusInternalServerError, "api_error"
	if res.ErrKind == "quota" {
		status, typ = http.StatusTooManyRequests, "rate_limit_error"
	}
	s.w.Header().Set("Content-Type", "application/json")
	s.w.WriteHeader(status)
	_ = json.NewEncoder(s.w).Encode(map[string]interface{}{
		"type":  "error",
		"error": map[string]string{"type": typ, "message": "AGY Error: " + res.Err},
	})
}
