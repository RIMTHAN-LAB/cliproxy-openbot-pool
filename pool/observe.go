package pool

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Observe records the usage windows from one response of an account. A
// response without usage headers keeps the last reading. A usage limit
// (429) benches the account until Retry-After, or for 5 minutes.
func (p *Pool) Observe(authID, provider string, headers http.Header, failed bool, status int) {
	if authID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	a := p.account(authID, provider)
	if windows := codexWindows(headers, now); len(windows) > 0 {
		a.windows = windows
	} else if windows := claudeWindows(headers); len(windows) > 0 {
		a.windows = windows
	}
	if failed && status == http.StatusTooManyRequests {
		a.benchedUntil = now.Add(retryAfter(headers, now))
	}
}

// codexWindows reads X-Codex-Primary-* and X-Codex-Secondary-*.
func codexWindows(headers http.Header, now time.Time) []Window {
	var windows []Window
	for _, prefix := range []string{"X-Codex-Primary-", "X-Codex-Secondary-"} {
		used, ok := number(headers, prefix+"Used-Percent")
		if !ok {
			continue
		}
		w := Window{UsedPercent: used}
		if minutes, ok := number(headers, prefix+"Window-Minutes"); ok {
			w.Minutes = int(minutes)
		}
		if after, ok := number(headers, prefix+"Reset-After-Seconds"); ok {
			w.ResetAt = now.Add(time.Duration(after) * time.Second)
		} else if at, ok := number(headers, prefix+"Reset-At"); ok {
			w.ResetAt = time.Unix(int64(at), 0).UTC()
		}
		windows = append(windows, w)
	}
	return windows
}

// claudeWindows reads Anthropic-Ratelimit-Unified-5h-* and -7d-*; utilization is 0 to 1.
func claudeWindows(headers http.Header) []Window {
	var windows []Window
	for _, window := range []struct {
		name    string
		minutes int
	}{{"5h", 300}, {"7d", 10080}} {
		prefix := "Anthropic-Ratelimit-Unified-" + window.name + "-"
		utilization, ok := number(headers, prefix+"Utilization")
		if !ok {
			continue
		}
		w := Window{UsedPercent: utilization * 100, Minutes: window.minutes}
		if at, ok := number(headers, prefix+"Reset"); ok {
			w.ResetAt = time.Unix(int64(at), 0).UTC()
		}
		windows = append(windows, w)
	}
	return windows
}

// retryAfter reads Retry-After as seconds or as an HTTP date.
func retryAfter(headers http.Header, now time.Time) time.Duration {
	if seconds, ok := number(headers, "Retry-After"); ok && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(Header(headers, "Retry-After")); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return defaultBench
}

// Header returns a header value by name in any letter case: the host may
// forward header maps whose keys are not in canonical form.
func Header(headers http.Header, name string) string {
	if value := headers.Get(name); value != "" {
		return strings.TrimSpace(value)
	}
	for key, values := range headers {
		if len(values) > 0 && strings.EqualFold(key, name) {
			return strings.TrimSpace(values[0])
		}
	}
	return ""
}

func number(headers http.Header, name string) (float64, bool) {
	value := Header(headers, name)
	if value == "" {
		return 0, false
	}
	n, err := strconv.ParseFloat(value, 64)
	return n, err == nil
}
