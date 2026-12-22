// statusline — Claude Code status line renderer (native, single-process).
//
// Replaces the bash statusline.sh that caused repeated CPU-lag: a per-tick
// bash script on Windows forks ~9 children and its `tail`/`cat` reads of the
// live transcript could block (or spin) inside cygwin1.dll and get orphaned.
// This is one compiled Go binary: no child processes, no MSYS layer, native
// file I/O, garbage-collected (nothing to leak), and it always exits — an
// orphaned process is impossible.
//
// Build:
//   go build -ldflags "-s -w" -o "$HOME/.claude/statusline.exe" statusline.go
//
// Wired up in ~/.claude/settings.json → "statusLine": { "type": "command",
// "command": "C:/Users/<you>/.claude/statusline.exe" }.
//
// Output (2-3 lines), matching the prior bash layout:
//   L1  Wed Aug 19 17:56:49 you@HOST: cd C:\...cwd ; claude --resume    <session-id right-justified>
//   L2  Opus 4.8 [auto-compact … ctx%] [cache 1h: 47m hit 116k] [5h: NN%tok/HhMm ratio: R] [7d: …]
//   L3  [sn name]                        last: 8/19 5:56p   (last colored by age)

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiRed    = "\x1b[31m"
	ansiCyan   = "\x1b[36m"
	ansiBlink  = "\x1b[5m"
	ansiDim    = "\x1b[2m"
)

// statuslineVersion stamps the build so the two machines can be compared without
// diffing binaries: `statusline.exe --version`. Bump it in the same change that
// alters behaviour.
const statuslineVersion = "2026-12-22.2"

// Prompt-cache countdown thresholds (see cacheInfo).
const (
	cacheWarnSecs  = 15 * 60 // yellow below this
	cacheAlarmSecs = 5 * 60  // red + blink + terminal alert below this
)

// EpochOrISO accepts a rate-limit resets_at that may be a Unix epoch (number)
// or an ISO-8601 string — the API has used both.
type EpochOrISO float64

func (e *EpochOrISO) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	// null / empty means "no value yet", not a malformed payload. Returning an error here
	// fails the WHOLE unmarshal and the statusline prints nothing: that is exactly how
	// build 2026-09-18.4 blanked the line on a session whose cache had not missed yet.
	if s == "null" || s == "" {
		*e = 0
		return nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		*e = EpochOrISO(f)
		return nil
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			*e = EpochOrISO(t.Unix())
			return nil
		}
	}
	return fmt.Errorf("cannot parse resets_at %q", s)
}

type statuslineInput struct {
	Cwd         string `json:"cwd"`
	SessionName string `json:"session_name"`
	Transcript  string `json:"transcript_path"`
	SessionID   string `json:"session_id"`
	Model       struct {
		DisplayName string `json:"display_name"`
		ID          string `json:"id"`
	} `json:"model"`
	// Thinking and effort: Claude Code sends thinking.enabled always and
	// effort.level only when the model supports effort (low..max).
	Thinking *struct {
		Enabled bool `json:"enabled"`
	} `json:"thinking"`
	Effort *struct {
		Level string `json:"level"`
	} `json:"effort"`
	Workspace struct {
		CurrentDir string `json:"current_dir"`
	} `json:"workspace"`
	ContextWindow struct {
		UsedPercentage    float64 `json:"used_percentage"`
		ContextWindowSize int64   `json:"context_window_size"`
		TotalInputTokens  int64   `json:"total_input_tokens"`
	} `json:"context_window"`
	PromptCache struct {
		Warm                bool       `json:"warm"`
		CachingObserved     bool       `json:"caching_observed"`
		TTL                 string     `json:"ttl"`
		ExpiresAt           EpochOrISO `json:"expires_at"`
		Requests            int64      `json:"requests"`
		Misses              int64      `json:"misses"`
		HitRatio            float64    `json:"hit_ratio"`
		RecacheTokensIfCold int64      `json:"recache_tokens_if_cold"`
		LastMissAt          EpochOrISO `json:"last_miss_at"`
	} `json:"prompt_cache"`
	RateLimits struct {
		FiveHour struct {
			UsedPercentage float64    `json:"used_percentage"`
			ResetsAt       EpochOrISO `json:"resets_at"`
		} `json:"five_hour"`
		SevenDay struct {
			UsedPercentage float64    `json:"used_percentage"`
			ResetsAt       EpochOrISO `json:"resets_at"`
		} `json:"seven_day"`
	} `json:"rate_limits"`
}

func main() {
	// `statusline.exe --version` prints the build stamp and exits, so a sync check
	// never has to guess which build a machine is running.
	for _, a := range os.Args[1:] {
		if a == "--version" || a == "-V" {
			fmt.Println("statusline " + statuslineVersion)
			return
		}
	}

	// Read stdin with a 5s cap. Claude Code pipes the JSON and closes it; the
	// timeout only guards the pathological "pipe left open on crash" case. If we
	// time out, exit cleanly — never linger.
	input, ok := readStdin(5 * time.Second)
	if !ok || len(input) == 0 {
		return
	}

	var in statuslineInput
	if err := json.Unmarshal(input, &in); err != nil {
		// Degrade, never blank. A strict-parse failure must not cost the user their whole
		// status line; print what can be read leniently and carry on.
		fmt.Println(fallbackLine(input, err))
		return
	}

	home, _ := os.UserHomeDir()
	now := time.Now()
	width := terminalWidth()

	cwd := in.Workspace.CurrentDir
	if cwd == "" {
		cwd = in.Cwd
	}

	// ---- Line 1: clock, user@host, resume command (cd cwd ; claude --resume id) -----------
	user := os.Getenv("USERNAME")
	if user == "" {
		user = "?"
	}
	host := os.Getenv("COMPUTERNAME")
	if host == "" {
		if h, err := os.Hostname(); err == nil {
			host = h
		} else {
			host = "?"
		}
	}
	// The cwd and session id form one copy-paste command that reopens this chat after the
	// terminal dies: `cd <cwd> ; claude --resume`, then the id right-justified. Quoted only when
	// the path has a space.
	dir := cwd
	if strings.ContainsAny(dir, " '") {
		dir = "'" + strings.ReplaceAll(dir, "'", "''") + "'"
	}
	line1 := fmt.Sprintf("%s %s@%s: cd %s ; claude --resume", now.Format("Mon Jan 02 15:04:05"), user, host, dir)
	if in.SessionID != "" {
		gap := width - 5 - len(line1) - len(in.SessionID)
		if gap >= 2 {
			line1 += strings.Repeat(" ", gap) + in.SessionID
		} else {
			line1 += "  |  " + in.SessionID
		}
	}

	// ---- Line 2: model + auto-compact + rate limits --------------------------
	model := in.Model.DisplayName
	if model == "" {
		model = in.Model.ID
	}
	modelColored := colorizeModel(model) + thinkingInfo(&in)

	ctxInfo := ""
	if in.ContextWindow.ContextWindowSize > 0 {
		ctxInfo = autoCompactInfo(home, in.ContextWindow.ContextWindowSize,
			in.ContextWindow.UsedPercentage, in.ContextWindow.TotalInputTokens)
	}

	fiveHour := rateLimitInfo("5h", in.RateLimits.FiveHour.UsedPercentage,
		in.RateLimits.FiveHour.ResetsAt, 5*3600, true, now)
	sevenDay := rateLimitInfo("7d", in.RateLimits.SevenDay.UsedPercentage,
		in.RateLimits.SevenDay.ResetsAt, 7*86400, false, now)

	// Prompt-cache countdown. The cache lifetime restarts on every API request, so
	// cacheInfo keys off the last real response, not the last transcript line.
	lastMsg, haveLast := lastMessageTime(in.Transcript)
	cacheSeg := cacheInfo(home, &in, now)

	line2 := modelColored + ctxInfo + cacheSeg + fiveHour + sevenDay

	// ---- Line 3: [sn name] left, "last:" right-justified ---------------------
	lastPlain := ""
	lastColor := ansiYellow
	if t, ok := lastMsg, haveLast; ok {
		// "1/2 3:04pm" → "8/19 6:17pm"; trim the trailing 'm' so am/pm read as
		// single letters ("6:17p"), matching the requested slim format.
		lastPlain = strings.TrimSuffix(t.Local().Format("1/2 3:04pm"), "m")
		age := int64(now.Sub(t).Seconds())
		switch {
		case age < 900:
			lastColor = ansiGreen
		case age < 7200:
			lastColor = ansiYellow
		default:
			lastColor = ansiRed
		}
	}

	name := in.SessionName
	line3 := buildLine3(name, lastPlain, lastColor, width, menuLink(home, in.SessionID))

	// ---- Emit ----------------------------------------------------------------
	fmt.Println(line1)
	fmt.Println(line2)
	if line3 != "" {
		fmt.Println(line3)
	}

	// Persist the snapshot so the out-of-band rate-limit notifier (scheduled
	// task) still has fresh data. Atomic write (tmp + rename), best-effort.
	writeSnapshot(home, input)
}

// fallbackLine renders a minimal status line from a lenient parse, used when the strict
// unmarshal fails. It keeps the clock and cwd visible and names the parse error so the
// cause is obvious instead of the line simply vanishing.
func fallbackLine(input []byte, parseErr error) string {
	var m map[string]interface{}
	cwd := ""
	if json.Unmarshal(input, &m) == nil {
		if ws, ok := m["workspace"].(map[string]interface{}); ok {
			if v, ok := ws["current_dir"].(string); ok {
				cwd = v
			}
		}
		if cwd == "" {
			if v, ok := m["cwd"].(string); ok {
				cwd = v
			}
		}
	}
	user := os.Getenv("USERNAME")
	host := os.Getenv("COMPUTERNAME")
	return fmt.Sprintf("%s %s@%s: %s %s[statusline: payload parse failed: %v]%s",
		time.Now().Format("Mon Jan 02 15:04:05"), user, host, cwd, ansiRed, parseErr, ansiReset)
}

// readStdin reads all of stdin, returning (data, false) on timeout.
func readStdin(timeout time.Duration) ([]byte, bool) {
	ch := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(os.Stdin)
		ch <- b
	}()
	select {
	case b := <-ch:
		return b, true
	case <-time.After(timeout):
		return nil, false
	}
}

func terminalWidth() int {
	if v := os.Getenv("COLUMNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 40 && n <= 600 {
			return n
		}
	}
	return 120
}

// thinkingInfo renders the thinking mode after the model name, kept short: the
// effort level ("high"), "on" when there is no level, or dim "off".
// Empty when the payload has neither field (older Claude Code).
func thinkingInfo(in *statuslineInput) string {
	level := ""
	if in.Effort != nil {
		level = in.Effort.Level
	}
	switch {
	case in.Thinking != nil && !in.Thinking.Enabled:
		return " " + ansiDim + "off" + ansiReset
	case level != "":
		return " " + ansiCyan + level + ansiReset
	case in.Thinking != nil:
		return " " + ansiCyan + "on" + ansiReset
	}
	return ""
}

func colorizeModel(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "opus"):
		return ansiGreen + model + ansiReset
	case strings.Contains(m, "sonnet"):
		return ansiYellow + model + ansiReset
	case strings.Contains(m, "haiku"):
		return ansiRed + model + ansiReset
	default:
		return model
	}
}

// compactLimit works out what used_percentage is measured against. Claude Code divides by the auto-compact
// limit (400k on a 1M model), not by context_window_size, and does not send the limit itself. The percentage is a
// whole number, so the roundest limit that fits it wins. 0 = not known yet.
func compactLimit(ctxSize int64, used float64, tokens int64) int64 {
	if tokens <= 0 || used < 1 {
		return 0
	}
	t := float64(tokens) * 100
	lo, hi := t/(used+0.5), t/(used-0.5)
	if c := float64(ctxSize); c >= lo && c <= hi {
		return ctxSize
	}
	for _, step := range []float64{100_000, 50_000, 25_000, 10_000, 5_000} {
		if m := math.Round(t/used/step) * step; m > 0 && m >= lo && m <= hi {
			return int64(m)
		}
	}
	return int64(math.Round(t/used/1000) * 1000)
}

// autoCompactInfo shows how full the context is against the limit where Claude Code compacts by itself:
// "ctx  60% 240k/400k". Numbers are padded so the line keeps its width; yellow = compacts soon. Reaching the limit is normal, so it is never red while auto-compact is on.
func autoCompactInfo(home string, ctxSize int64, used float64, tokens int64) string {
	autoOn := true
	if _, err := os.Stat(filepath.Join(home, ".claude", "auto-compact.disabled")); err == nil {
		autoOn = false
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "auto-compact.enabled")); err == nil {
		autoOn = true
	}

	usedInt := int(math.Round(used))
	ctx := fmt.Sprintf("ctx %3d%%", usedInt)
	if limit := compactLimit(ctxSize, used, tokens); limit > 0 {
		ctx = fmt.Sprintf("ctx %3d%% %3dk/%dk", usedInt, tokens/1000, limit/1000)
	}
	switch {
	case !autoOn && usedInt >= 80:
		return fmt.Sprintf(" [%s!! COMPACT NOW !! %s%s]", ansiRed, ctx, ansiReset)
	case !autoOn:
		return fmt.Sprintf(" [%s%s (auto off)%s]", ansiGreen, ctx, ansiReset)
	case usedInt >= 75:
		return fmt.Sprintf(" [%s%s%s]", ansiYellow, ctx, ansiReset)
	default:
		return fmt.Sprintf(" [%s%s%s]", ansiGreen, ctx, ansiReset)
	}
}

// rateLimitInfo builds one "[5h: 46%tok/1h51m ratio: 1.23]" block. Empty string
// when the window has no data or has already elapsed.
func rateLimitInfo(label string, usedPct float64, resetsAt EpochOrISO, windowSecs int64, hm bool, now time.Time) string {
	if resetsAt <= 0 {
		return ""
	}
	secsRemaining := int64(resetsAt) - now.Unix()
	if secsRemaining <= 0 {
		return ""
	}

	usedRound := int(math.Round(usedPct))
	remainingTok := 100 - usedRound

	var timefmt string
	if hm {
		timefmt = fmt.Sprintf("%dh%02dm", secsRemaining/3600, (secsRemaining%3600)/60)
	} else {
		timefmt = fmt.Sprintf("%dd%02dh", secsRemaining/86400, (secsRemaining%86400)/3600)
	}

	timePct := float64(secsRemaining) / float64(windowSecs) * 100
	ratio := math.NaN()
	if timePct > 0 {
		ratio = float64(remainingTok) / timePct
	}

	ratioColor := ansiRed
	ratioStr := "N/A"
	if !math.IsNaN(ratio) {
		ratioStr = fmt.Sprintf("%.2f", ratio)
		if ratio > 1 {
			ratioColor = ansiGreen
		}
	}

	return fmt.Sprintf(" [%s: %3d%%tok/%s ratio: %s%s%s]", label, remainingTok, timefmt, ratioColor, ratioStr, ansiReset)
}

// lastMessageTime reads the tail of the transcript and returns the timestamp of
// the most recent user/assistant message (falling back to the most recent line
// of any type). Native seek+read of the last 64KB — no external `tail`.
func lastMessageTime(path string) (time.Time, bool) {
	if path == "" {
		return time.Time{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, false
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return time.Time{}, false
	}
	size := st.Size()
	const window = 64 * 1024
	off := size - window
	if off < 0 {
		off = 0
	}
	buf := make([]byte, size-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return time.Time{}, false
	}

	lines := strings.Split(string(buf), "\n")
	const tsKey = `"timestamp":"`
	var fallback time.Time
	var haveFallback bool
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		idx := strings.Index(line, tsKey)
		if idx < 0 {
			continue
		}
		rest := line[idx+len(tsKey):]
		end := strings.IndexByte(rest, '"')
		if end < 0 {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, rest[:end])
		if err != nil {
			continue
		}
		if !haveFallback {
			fallback, haveFallback = t, true
		}
		if strings.Contains(line, `"type":"user"`) || strings.Contains(line, `"type":"assistant"`) {
			return t, true
		}
	}
	if haveFallback {
		return fallback, true
	}
	return time.Time{}, false
}

// buildLine3 composes "[sn name]   …   last: M/D h:mma" with the name on the
// left (truncated with … only if it would collide with the right-justified
// "last:") and "last:" right-justified to the terminal edge. Empty when there's
// nothing to show.
//
// menu is the "[menu]" link (menuLink) or "". It sits right after the name and only uses room the gap has.
func buildLine3(name, lastPlain, lastColor string, width int, menu string) string {
	if name == "" && lastPlain == "" {
		return menu
	}

	// Reserved room on the right for "last:" plus a 2-space gutter and the ~5
	// cells Claude Code clips at the edge.
	lastVis := len("last: " + lastPlain)
	avail := width - 5 - lastVis - 2
	menuVis := 0
	if menu != "" {
		menuVis = len(menuLabel) + 1
		avail -= menuVis
	}

	nameDisp := name
	if nameDisp != "" && len(nameDisp)+2 > avail {
		keep := avail - 2 - 1 // brackets + ellipsis
		if keep >= 1 {
			nameDisp = nameDisp[:keep] + "…"
		} else {
			nameDisp = ""
		}
	}

	var leftPlain, leftColored string
	if nameDisp != "" {
		leftPlain = "[" + nameDisp + "]"
		leftColored = ansiBold + ansiCyan + leftPlain + ansiReset
	}
	if menu != "" {
		if leftPlain == "" {
			leftPlain, leftColored = menuLabel, menu
		} else {
			leftPlain += " " + menuLabel
			leftColored += " " + menu
		}
	}

	var lastColored string
	if lastPlain != "" {
		lastColored = lastColor + "last: " + lastPlain + ansiReset
	}

	if lastColored == "" {
		return leftColored
	}
	if leftColored == "" {
		return strings.Repeat(" ", width-5-lastVis) + lastColored
	}

	gap := width - 5 - len(leftPlain) - lastVis
	if gap >= 2 {
		return leftColored + strings.Repeat(" ", gap) + lastColored
	}
	return leftColored + "  " + lastColored
}

// menuFile is written by the ClaudeCode-Sessions dashboard while its quick card is on: one line, the address a chat's
// id is added to (http://127.0.0.1:7878/q/). No file, no link, so a PC without the dashboard never shows a dead one.
const (
	menuFile  = ".ccs-quick-url"
	menuLabel = "[menu]"
)

var (
	menuBase = regexp.MustCompile(`^http://127\.0\.0\.1:\d{2,5}/q/$`)
	fullSid  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// menuLink is a clickable "[menu]" (an OSC 8 hyperlink, Ctrl+click in Windows Terminal) that opens the dashboard's quick
// card for this chat: done, later, a note, without a Claude turn. "" when the dashboard does not offer it.
func menuLink(home, sessionID string) string {
	if !fullSid.MatchString(sessionID) {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(home, ".claude", menuFile))
	if err != nil || len(b) > 200 {
		return ""
	}
	base := strings.TrimSpace(string(b))
	if !menuBase.MatchString(base) {
		return ""
	}
	return "\x1b]8;;" + base + sessionID + "\x1b\\" + ansiDim + menuLabel + ansiReset + "\x1b]8;;\x1b\\"
}

// writeSnapshot persists the input JSON to ~/.claude/last-rate-limits.json so
// the rate-limit Telegram notifier (scheduled task) has fresh data even when
// Claude is idle. Atomic, best-effort.
func writeSnapshot(home string, input []byte) {
	dir := filepath.Join(home, ".claude")
	tmp := filepath.Join(dir, "last-rate-limits.json.tmp")
	dst := filepath.Join(dir, "last-rate-limits.json")
	if err := os.WriteFile(tmp, input, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, dst)
}

// ---------------------------------------------------------------------------
// Prompt-cache countdown
//
// Anthropic keeps two cache lifetimes: 5 minutes and 1 hour. The lifetime
// restarts on every request, so "time left" = (last message + TTL) - now. When
// it runs out, the next request re-writes the whole context at the cache-write
// rate (1.25x / 2x input) instead of reading it at 0.1x. That re-write is what
// drains the 5-hour window during long tool calls and long idles.
//
// TTLs come from ~/.claude/settings.json: "promptCacheTtl" (this conversation)
// and "subagentPromptCacheTtl" (sub-agents). Both default to 1h here, which is
// what this machine pins them to; an explicit "5m" is honoured.
// ---------------------------------------------------------------------------

type cacheSettings struct {
	PromptCacheTTL         string `json:"promptCacheTtl"`
	SubagentPromptCacheTTL string `json:"subagentPromptCacheTtl"`
}

func parseTTL(s string, def time.Duration) time.Duration {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case "5m":
		return 5 * time.Minute
	case "1h":
		return time.Hour
	case "":
		return def
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return def
}

// cacheTTLs reads the configured lifetimes. Best-effort: on any error both fall
// back to 1 hour.
func cacheTTLs(home string) (time.Duration, time.Duration) {
	b, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		return time.Hour, time.Hour
	}
	var cs cacheSettings
	if json.Unmarshal(b, &cs) != nil {
		return time.Hour, time.Hour
	}
	return parseTTL(cs.PromptCacheTTL, time.Hour), parseTTL(cs.SubagentPromptCacheTTL, time.Hour)
}

// subagentCaches counts this session's sub-agents whose cache is still live and
// returns the soonest expiry among them. Sub-agent transcripts live next to the
// session transcript in <session-id>/subagents/agent-*.jsonl; the file mtime is
// the last time that agent made a request, i.e. its last cache write.
func subagentCaches(transcript string, ttl time.Duration, now time.Time) (int, time.Duration) {
	if transcript == "" {
		return 0, 0
	}
	dir := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	live := 0
	var soonest time.Duration
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		left := ttl - now.Sub(fi.ModTime())
		if left <= 0 {
			continue // cache already gone; that agent re-writes whenever it resumes
		}
		live++
		if soonest == 0 || left < soonest {
			soonest = left
		}
	}
	return live, soonest
}

// humanLeft renders a duration as "1h02m" / "47m" / "3m12s".
func humanLeft(d time.Duration) string {
	secs := int64(d.Seconds())
	if secs < 0 {
		secs = -secs
	}
	switch {
	case secs >= 3600:
		return fmt.Sprintf("%dh%02dm", secs/3600, (secs%3600)/60)
	case secs >= 600:
		return fmt.Sprintf("%dm", secs/60)
	default:
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	}
}

// writeCacheState publishes Claude Code's own cache expiry for this chat to
// ~/.claude/.cache-state/<session_id>.json so the sessions dashboard shows the same
// countdown as this statusline. Claude Code makes requests that refresh the cache but
// never land in the transcript as assistant records with usage (away summary, prompt
// suggestions, titles), so a transcript-only dashboard runs out early. Only written
// when the payload is authoritative (expires_at set and requests > 0). Best effort:
// atomic tmp + rename, every error ignored, never slows the render.
func writeCacheState(home, sessionID string, expiresAt EpochOrISO, requests int64, ttl string, warm bool, recache int64, now time.Time) {
	if sessionID == "" || expiresAt <= 0 || requests <= 0 {
		return
	}
	for _, r := range sessionID {
		if !(r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return
		}
	}
	dir := filepath.Join(home, ".claude", ".cache-state")
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	b, err := json.Marshal(map[string]any{
		"expires_at":             int64(expiresAt),
		"ttl":                    ttl,
		"requests":               requests,
		"warm":                   warm,
		"recache_tokens_if_cold": recache,
		"written_at":             now.Unix(),
	})
	if err != nil {
		return
	}
	final := filepath.Join(dir, sessionID+".json")
	tmp := final + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if os.WriteFile(tmp, b, 0o644) != nil {
		return
	}
	if os.Rename(tmp, final) != nil {
		os.Remove(tmp)
	}
}

// cacheInfo builds the " [cache 1h: 47m]" block and fires the terminal alert
// when the soonest live cache is inside the alarm threshold.
func cacheInfo(home string, in *statuslineInput, now time.Time) string {
	transcript, sessionID := in.Transcript, in.SessionID
	mainTTL, subTTL := cacheTTLs(home)
	pc := in.PromptCache
	writeCacheState(home, sessionID, pc.ExpiresAt, pc.Requests, pc.TTL, pc.Warm, pc.RecacheTokensIfCold, now)

	// The cache is per model and only a real API response restarts it. Local commands
	// (/exit, /model, /clear) and a reopen write "type":"user" lines but never reach the
	// API, so the clock's zero point is the last genuine assistant response, never the
	// newest transcript line.
	api, haveAPI := lastAPIResponse(transcript)
	recache := pc.RecacheTokensIfCold
	if recache == 0 && haveAPI {
		recache = api.Context
	}

	// Compacted since the last response: the conversation now starts with a fresh summary
	// no cache holds, so the next message is a guaranteed miss, but it only writes the
	// post-compact context. Checked before the model switch, which this subsumes.
	if haveAPI && api.Compacted {
		body := "cache: reset by compact (next msg writes ctx)"
		if api.PostTokens > 0 {
			body = fmt.Sprintf("cache: reset by compact (next msg writes ~%dk)", api.PostTokens/1000)
		}
		return " [" + ansiYellow + body + ansiReset + warmProxyMarker() + keepWarmMarker(home, sessionID) + "]"
	}

	// Switched model since the last response: whatever that model cached is useless to
	// the new one, so the first message on the new model writes the whole context.
	if cur := normalizeModel(in.Model.ID); haveAPI && cur != "" && api.Model != "" && cur != api.Model {
		body := "cache: COLD, model switched (first msg writes ctx)"
		if recache > 0 {
			body = fmt.Sprintf("cache: COLD, model switched (first msg writes %dk)", recache/1000)
		}
		return " [" + ansiDim + ansiRed + body + ansiReset + warmProxyMarker() + keepWarmMarker(home, sessionID) + "]"
	}

	// Claude Code >= 2.1.251 reports the cache itself: expires_at, the lifetime in force,
	// and what a cold rebuild would cost. It is authoritative only once this process has
	// made a request (requests > 0); a freshly opened or resumed session has none, so the
	// countdown falls back to the last real API response in the transcript.
	var left time.Duration
	switch {
	case pc.ExpiresAt > 0 && pc.Requests > 0:
		left = time.Unix(int64(pc.ExpiresAt), 0).Sub(now)
	case haveAPI:
		left = api.At.Add(mainTTL).Sub(now)
	default:
		return ""
	}

	subLive, subSoonest := subagentCaches(transcript, subTTL, now)

	ttlLabel := "1h"
	switch {
	case pc.TTL != "":
		ttlLabel = pc.TTL
	case mainTTL != time.Hour:
		ttlLabel = humanLeft(mainTTL)
	}

	// What a lapse would actually cost: the payload's figure, else the last response's context.
	risk := ""
	if recache > 0 {
		risk = fmt.Sprintf(" %srisk %dk%s", ansiDim, recache/1000, ansiReset)
	}

	var body, color string
	if left <= 0 {
		color = ansiDim + ansiRed
		if recache > 0 {
			body = fmt.Sprintf("cache %s: EXPIRED %s ago (next msg re-writes %dk)", ttlLabel, humanLeft(-left), recache/1000)
			risk = ""
		} else {
			body = fmt.Sprintf("cache %s: EXPIRED %s ago (next msg re-writes ctx)", ttlLabel, humanLeft(-left))
		}
	} else {
		body = fmt.Sprintf("cache %s: %5s", ttlLabel, humanLeft(left))
		switch {
		case left <= cacheAlarmSecs*time.Second:
			color = ansiBlink + ansiRed
			body += " !! KEEP WARM"
		case left <= cacheWarnSecs*time.Second:
			color = ansiYellow
		default:
			color = ansiGreen
		}
	}

	if subLive > 0 {
		body += fmt.Sprintf(" +%dsub:%s", subLive, humanLeft(subSoonest))
	}

	// What has actually happened to this cache. The payload counts misses directly; on
	// older builds fall back to reading the last turn's usage block from the transcript.
	verdict := ""
	if pc.Requests > 0 {
		// Misses are cumulative for the session, so a raw count would sit there in red
		// forever. Only surface one that happened recently enough to act on.
		if pc.Misses > 0 && pc.LastMissAt > 0 {
			if since := now.Sub(time.Unix(int64(pc.LastMissAt), 0)); since < 30*time.Minute {
				verdict = fmt.Sprintf(" %smiss %s ago%s", ansiRed, humanLeft(since), ansiReset)
			}
		}
	} else {
		verdict = cacheVerdict(transcript)
	}
	verdict += risk

	// Alert on the soonest LIVE cache: a sub-agent about to expire usually costs
	// more than this conversation does, because its context is what re-writes.
	alarmAt := left
	if subLive > 0 && subSoonest < alarmAt {
		alarmAt = subSoonest
	}
	if alarmAt > 0 && alarmAt <= cacheAlarmSecs*time.Second {
		maybeAlert(home, sessionID, now.Add(alarmAt))
	}

	return " [" + color + body + ansiReset + verdict + warmProxyMarker() + keepWarmMarker(home, sessionID) + "]"
}

// warmProxyMarker reports whether this session is running behind a local
// cache-warming proxy. claude-thermos launches claude with ANTHROPIC_BASE_URL
// pointed at loopback, and the statusline inherits that env, so a loopback base
// URL means the warmer is in the request path for THIS session.
func warmProxyMarker() string {
	u := os.Getenv("ANTHROPIC_BASE_URL")
	if u == "" {
		return ""
	}
	if strings.Contains(u, "127.0.0.1") || strings.Contains(u, "localhost") || strings.Contains(u, "[::1]") {
		return " " + ansiCyan + "thermos" + ansiReset
	}
	return ""
}

// keepWarmMarker reports whether /keep-warm has in-session beats scheduled for THIS
// session. The cron jobs live in the claude process's memory where the statusline
// cannot see them, so the command drops a sentinel at
// ~/.claude/.keep-warm/<session-id>.json holding the beat gap, and removes it on stop.
// A sentinel left behind by a session that exited without stopping is cleared by
// running /keep-warm stop in that session (or deleting the file).
func keepWarmMarker(home, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	path := filepath.Join(home, ".claude", ".keep-warm", sessionID+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var sentinel struct {
		GapMinutes int    `json:"gap_minutes"`
		Cron       string `json:"cron"`
	}
	if json.Unmarshal(b, &sentinel) != nil {
		return " " + ansiCyan + "beat" + ansiReset
	}
	label := "beat"
	if sentinel.GapMinutes > 0 {
		label = fmt.Sprintf("beat %dm", sentinel.GapMinutes)
	}
	// Countdown to the next beat, when the sentinel recorded the cron expression.
	if d, ok := nextCronFire(sentinel.Cron, time.Now()); ok {
		label += fmt.Sprintf(" next %s", humanLeft(d))
	}
	return " " + ansiCyan + label + ansiReset
}

// nextCronFire returns the time until the next firing of the minute field of a 5-field
// cron expression, for the two shapes /keep-warm writes: "*/N * * * *" and a comma list
// like "8,53 * * * *". Anything else returns ok=false and the countdown is simply omitted.
// The scheduler adds jitter (recurring jobs fire up to 10% of their period late), so this
// is the earliest the beat can land, not a promise.
func nextCronFire(expr string, now time.Time) (time.Duration, bool) {
	fields := strings.Fields(expr)
	if len(fields) < 5 {
		return 0, false
	}
	minField := fields[0]
	cur := now.Minute()
	secs := now.Second()

	var marks []int
	switch {
	case strings.HasPrefix(minField, "*/"):
		step, err := strconv.Atoi(strings.TrimPrefix(minField, "*/"))
		if err != nil || step <= 0 || step > 59 {
			return 0, false
		}
		for m := 0; m < 60; m += step {
			marks = append(marks, m)
		}
	default:
		for _, part := range strings.Split(minField, ",") {
			m, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || m < 0 || m > 59 {
				return 0, false
			}
			marks = append(marks, m)
		}
	}
	if len(marks) == 0 {
		return 0, false
	}

	best := -1
	for _, m := range marks {
		if m > cur || (m == cur && secs == 0) {
			if best == -1 || m < best {
				best = m
			}
		}
	}
	if best == -1 {
		// Nothing left this hour: wrap to the smallest mark in the next hour.
		best = marks[0]
		for _, m := range marks {
			if m < best {
				best = m
			}
		}
		return time.Duration(60-cur+best)*time.Minute - time.Duration(secs)*time.Second, true
	}
	return time.Duration(best-cur)*time.Minute - time.Duration(secs)*time.Second, true
}

// ---------------------------------------------------------------------------
// Terminal alert: bell (tab flash) + desktop notification + taskbar flash, once
// per cache cycle. Disable by creating ~/.claude/cache-alert.disabled.
// ---------------------------------------------------------------------------

func maybeAlert(home, sessionID string, expiry time.Time) {
	dir := filepath.Join(home, ".claude")
	if _, err := os.Stat(filepath.Join(dir, "cache-alert.disabled")); err == nil {
		return
	}
	// One alert per (session, cache cycle). Bucket the expiry to the minute so
	// tick-to-tick drift does not re-fire it.
	stamp := fmt.Sprintf("%s %d", sessionID, expiry.Unix()/60)
	stateDir := filepath.Join(dir, ".cache-alert")
	if os.MkdirAll(stateDir, 0o755) != nil {
		return
	}
	sid := sessionID
	if sid == "" {
		sid = "unknown"
	}
	if len(sid) > 40 {
		sid = sid[:40]
	}
	state := filepath.Join(stateDir, sid+".state")
	if b, err := os.ReadFile(state); err == nil && strings.TrimSpace(string(b)) == stamp {
		return
	}
	_ = os.WriteFile(state, []byte(stamp), 0o644)

	// BEL makes WezTerm / Windows Terminal mark (flash) the tab; OSC 777 raises a
	// desktop notification where supported. Both go straight to the console:
	// Claude Code owns our stdout, so the terminal would never see them there.
	// Neither sequence occupies a cell, so the TUI is not disturbed.
	writeConsole("\a\x1b]777;notify;Claude Code;prompt cache expires in under 5 min, send something or the next request re-writes the whole context\x07")
	flashTerminalWindow()
}

func writeConsole(s string) {
	f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(s)
}

// flashTerminalWindow flashes the owning terminal's taskbar button. The console
// window under ConPTY is hidden, so walk up the parent-process chain (statusline
// -> claude/node -> shell -> wezterm-gui / WindowsTerminal) and flash the first
// ancestor that owns a visible top-level window. Entirely best-effort.
func flashTerminalWindow() {
	defer func() { _ = recover() }()

	debug := os.Getenv("STATUSLINE_CACHE_DEBUG") != ""
	for _, pid := range ancestorPIDs() {
		hwnd := mainWindowForPID(pid)
		if debug {
			fmt.Fprintf(os.Stderr, "[cache-alert] ancestor pid=%d hwnd=%#x\n", pid, hwnd)
		}
		if hwnd != 0 {
			flashWindow(hwnd)
			if debug {
				fmt.Fprintf(os.Stderr, "[cache-alert] flashed hwnd=%#x\n", hwnd)
			}
			return
		}
	}
}

const (
	th32csSnapProcess = 0x00000002
	flashwAll         = 0x00000003
	flashwTimerNoFG   = 0x0000000C
)

type processEntry32 struct {
	Size            uint32
	CntUsage        uint32
	ProcessID       uint32
	DefaultHeapID   uintptr
	ModuleID        uint32
	CntThreads      uint32
	ParentProcessID uint32
	PriClassBase    int32
	Flags           uint32
	ExeFile         [260]uint16
}

type flashWInfo struct {
	Size    uint32
	Hwnd    uintptr
	Flags   uint32
	Count   uint32
	Timeout uint32
}

var (
	kernel32            = syscall.NewLazyDLL("kernel32.dll")
	procCreateSnapshot  = kernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW = kernel32.NewProc("Process32FirstW")
	procProcess32NextW  = kernel32.NewProc("Process32NextW")

	user32           = syscall.NewLazyDLL("user32.dll")
	procEnumWindows  = user32.NewProc("EnumWindows")
	procGetWndPID    = user32.NewProc("GetWindowThreadProcessId")
	procIsWinVisible = user32.NewProc("IsWindowVisible")
	procGetClassName = user32.NewProc("GetClassNameW")
	procFlashWindow  = user32.NewProc("FlashWindowEx")
)

// ancestorPIDs returns this process's ancestors, nearest first (max 12 hops).
func ancestorPIDs() []uint32 {
	snap, _, _ := procCreateSnapshot.Call(uintptr(th32csSnapProcess), 0)
	if snap == 0 || snap == ^uintptr(0) {
		return nil
	}
	defer syscall.CloseHandle(syscall.Handle(snap))

	parent := map[uint32]uint32{}
	var pe processEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	ok, _, _ := procProcess32FirstW.Call(snap, uintptr(unsafe.Pointer(&pe)))
	for ok != 0 {
		parent[pe.ProcessID] = pe.ParentProcessID
		ok, _, _ = procProcess32NextW.Call(snap, uintptr(unsafe.Pointer(&pe)))
	}

	var out []uint32
	cur := uint32(os.Getpid())
	for i := 0; i < 12; i++ {
		p, found := parent[cur]
		if !found || p == 0 || p == cur {
			break
		}
		out = append(out, p)
		cur = p
	}
	return out
}

// mainWindowForPID finds a visible top-level window owned by pid.
func mainWindowForPID(pid uint32) uintptr {
	var found uintptr
	cb := syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
		var wpid uint32
		procGetWndPID.Call(hwnd, uintptr(unsafe.Pointer(&wpid)))
		if wpid != pid {
			return 1 // keep enumerating
		}
		if vis, _, _ := procIsWinVisible.Call(hwnd); vis == 0 {
			return 1
		}
		// Skip the console/ConPTY windows a shell owns — under a pty they are
		// not what the user sees; keep walking up to the real terminal (WezTerm,
		// Windows Terminal) whose taskbar button can actually flash.
		switch windowClass(hwnd) {
		// (CASCADIA_HOSTING_WINDOW_CLASS is Windows Terminal's real window — keep it.)
		case "ConsoleWindowClass", "PseudoConsoleWindow":
			return 1
		}
		found = hwnd
		return 0
	})
	procEnumWindows.Call(cb, 0)
	return found
}

// windowClass returns a window's class name (used to skip ConPTY windows).
func windowClass(hwnd uintptr) string {
	buf := make([]uint16, 256)
	n, _, _ := procGetClassName.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

func flashWindow(hwnd uintptr) {
	fi := flashWInfo{
		Hwnd:    hwnd,
		Flags:   flashwAll | flashwTimerNoFG,
		Count:   6,
		Timeout: 0,
	}
	fi.Size = uint32(unsafe.Sizeof(fi))
	procFlashWindow.Call(uintptr(unsafe.Pointer(&fi)))
}

// apiResponse is the last genuine API response found in a transcript.
type apiResponse struct {
	At      time.Time
	Model   string // normalized, e.g. "claude-opus-5-5"
	Context int64  // input + cache read + cache write: what a cold rebuild re-sends
	// Compacted: a compact_boundary landed after this response. The compact request
	// itself already paid the pre-compact context (it is not logged as an assistant
	// line), so the next message only writes PostTokens, not Context.
	Compacted  bool
	PostTokens int64
}

// lastAPIResponse finds the newest assistant line that carries a usage block, i.e. a
// response that actually came back from the API and therefore restarted the cache.
// Local commands and reopen bookkeeping never produce one. Lines are JSON-decoded
// rather than substring-matched, because a user message can quote "type":"assistant".
// Scans backwards in widening windows, since a reopened session can pile up a lot of
// non-API lines after its last response.
func lastAPIResponse(path string) (apiResponse, bool) {
	if path == "" {
		return apiResponse{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return apiResponse{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return apiResponse{}, false
	}
	size := st.Size()
	for _, window := range []int64{128 << 10, 1 << 20, 8 << 20} {
		off := size - window
		if off < 0 {
			off = 0
		}
		buf := make([]byte, size-off)
		if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
			return apiResponse{}, false
		}
		lines := strings.Split(string(buf), "\n")
		compacted, postTokens := false, int64(0)
		for i := len(lines) - 1; i >= 0; i-- {
			line := lines[i]
			if !compacted && !(off > 0 && i == 0) && strings.Contains(line, `"compact_boundary"`) {
				var b struct {
					Type    string `json:"type"`
					Subtype string `json:"subtype"`
					Meta    struct {
						PostTokens int64 `json:"postTokens"`
					} `json:"compactMetadata"`
				}
				if json.Unmarshal([]byte(line), &b) == nil && b.Type == "system" && b.Subtype == "compact_boundary" {
					compacted, postTokens = true, b.Meta.PostTokens
				}
				continue
			}
			if (off > 0 && i == 0) || !strings.Contains(line, `"usage"`) || !strings.Contains(line, `"assistant"`) {
				continue // first line of a window may be cut mid-record
			}
			var rec struct {
				Type        string `json:"type"`
				Timestamp   string `json:"timestamp"`
				IsSidechain bool   `json:"isSidechain"`
				Message     struct {
					Model string `json:"model"`
					Usage *struct {
						Input  int64 `json:"input_tokens"`
						Read   int64 `json:"cache_read_input_tokens"`
						Create int64 `json:"cache_creation_input_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal([]byte(line), &rec) != nil || rec.Type != "assistant" || rec.IsSidechain ||
				rec.Message.Usage == nil || rec.Message.Model == "" || rec.Message.Model == "<synthetic>" {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, rec.Timestamp)
			if err != nil {
				continue
			}
			u := rec.Message.Usage
			return apiResponse{At: t, Model: normalizeModel(rec.Message.Model), Context: u.Input + u.Read + u.Create,
				Compacted: compacted, PostTokens: postTokens}, true
		}
		if off == 0 {
			break
		}
	}
	return apiResponse{}, false
}

// normalizeModel strips the context-window suffix ("claude-opus-5-5[1m]" -> "claude-opus-5-5")
// so the payload's model id compares equal to the transcript's.
func normalizeModel(id string) string {
	if i := strings.IndexByte(id, '['); i >= 0 {
		id = id[:i]
	}
	return strings.ToLower(strings.TrimSpace(id))
}

// lastCacheUsage reads the usage block of the most recent assistant message and
// returns (cache_read_input_tokens, cache_creation_input_tokens). This is the
// only *ground truth* about the cache: a turn that read is a hit (0.1x input),
// a turn whose creation count is large re-wrote the context (1.25x at 5m, 2x at
// 1h). The countdown predicts; this reports what actually happened.
func lastCacheUsage(path string) (read, create int64, ok bool) {
	if path == "" {
		return 0, 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, 0, false
	}
	const window = 96 * 1024
	off := st.Size() - window
	if off < 0 {
		off = 0
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return 0, 0, false
	}

	lines := strings.Split(string(buf), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !strings.Contains(line, `"cache_read_input_tokens"`) {
			continue
		}
		return jsonInt(line, "cache_read_input_tokens"), jsonInt(line, "cache_creation_input_tokens"), true
	}
	return 0, 0, false
}

// jsonInt pulls a bare integer field out of a JSON line without unmarshalling
// the whole (large) record.
func jsonInt(line, key string) int64 {
	k := `"` + key + `":`
	idx := strings.Index(line, k)
	if idx < 0 {
		return 0
	}
	rest := line[idx+len(k):]
	end := 0
	for end < len(rest) && (rest[end] >= '0' && rest[end] <= '9') {
		end++
	}
	if end == 0 {
		return 0
	}
	n, _ := strconv.ParseInt(rest[:end], 10, 64)
	return n
}

// cacheVerdict is the compact marker appended to the countdown: "hit" when the
// last turn read the cache, "RE-WROTE NNNk" when it paid for a fresh write.
func cacheVerdict(path string) string {
	read, create, ok := lastCacheUsage(path)
	if !ok {
		return ""
	}
	// Every turn writes a little (the new messages). Only a write that dwarfs
	// the read is an actual context re-write.
	if create > 50000 && create > read {
		return fmt.Sprintf(" %sRE-WROTE %dk%s", ansiRed, create/1000, ansiReset)
	}
	if read > 0 {
		return fmt.Sprintf(" %shit %dk%s", ansiDim, read/1000, ansiReset)
	}
	return ""
}
