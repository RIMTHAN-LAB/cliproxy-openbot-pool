package pool

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

// setWindows replaces an account's reading.
func (p *Pool) setWindows(id, provider string, windows ...Window) {
	p.account(id, provider).windows = windows
}

func newTestPool(strategy string) (*Pool, *clock) {
	c := &clock{now: t0}
	p := New(c.Now)
	if err := p.SetStrategy(strategy); err != nil {
		panic(err)
	}
	return p, c
}

func window(used float64, minutes int, resetIn time.Duration) Window {
	return Window{UsedPercent: used, Minutes: minutes, ResetAt: t0.Add(resetIn)}
}

func TestUsableBuffers(t *testing.T) {
	tests := []struct {
		name   string
		window Window
		usable bool
	}{
		{"5h window below 85%", window(84.9, 300, time.Hour), true},
		{"5h window at 85%", window(85, 300, time.Hour), false},
		{"24h window at 85%", window(85, 1440, time.Hour), false},
		{"7d window below 99%", window(98.9, 10080, time.Hour), true},
		{"7d window at 99%", window(99, 10080, time.Hour), false},
		{"unknown window below 90%", window(89.9, 0, time.Hour), true},
		{"unknown window at 90%", window(90, 0, time.Hour), false},
		{"full window past its reset", window(100, 300, -time.Second), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := newTestPool(FillFirst)
			p.setWindows("a", "codex", tt.window)
			if got := p.accounts["a"].usable(t0); got != tt.usable {
				t.Fatalf("usable = %v, want %v", got, tt.usable)
			}
		})
	}
}

func TestFillFirstPicksAccountWhoseLongestWindowResetsFirst(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	p.setWindows("late", "codex", window(10, 300, time.Hour), window(10, 10080, 5*24*time.Hour))
	p.setWindows("early", "codex", window(50, 300, 4*time.Hour), window(50, 10080, 2*24*time.Hour))

	if got := p.Pick("codex", "", []string{"late", "early"}); got != "early" {
		t.Fatalf("pick = %q, want early", got)
	}
}

func TestFillFirstKeepsCurrentAccountNearTheBestReset(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	p.setWindows("a", "codex", window(10, 10080, 2*24*time.Hour+10*time.Minute))
	p.setWindows("b", "codex", window(10, 10080, 2*24*time.Hour))
	p.current["codex"] = "a"

	if got := p.Pick("codex", "", []string{"a", "b"}); got != "a" {
		t.Fatalf("pick = %q, want current a within 600 s", got)
	}

	p.setWindows("a", "codex", window(10, 10080, 2*24*time.Hour+11*time.Minute))
	if got := p.Pick("codex", "", []string{"a", "b"}); got != "b" {
		t.Fatalf("pick = %q, want b once a resets more than 600 s later", got)
	}
}

func TestFillFirstMovesOnWhenCurrentIsNearItsLimit(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	p.setWindows("a", "codex", window(86, 300, time.Hour), window(10, 10080, time.Hour))
	p.setWindows("b", "codex", window(0, 300, time.Hour), window(0, 10080, 6*24*time.Hour))
	p.current["codex"] = "a"

	if got := p.Pick("codex", "", []string{"a", "b"}); got != "b" {
		t.Fatalf("pick = %q, want b", got)
	}
}

func TestNoUsableAccountPicksLeastUsed(t *testing.T) {
	for _, strategy := range []string{FillFirst, Spread} {
		t.Run(strategy, func(t *testing.T) {
			p, _ := newTestPool(strategy)
			p.setWindows("a", "claude", window(99, 300, time.Hour))
			p.setWindows("b", "claude", window(91, 300, time.Hour), window(20, 10080, time.Hour))
			p.setWindows("c", "claude", window(100, 300, time.Hour))

			if got := p.Pick("claude", "", []string{"a", "b", "c"}); got != "b" {
				t.Fatalf("pick = %q, want least used b", got)
			}
		})
	}
}

func TestSpreadPicksLargestShare(t *testing.T) {
	p, c := newTestPool(Spread)
	p.setWindows("a", "codex", window(25, 300, time.Hour)) // room 60
	p.setWindows("b", "codex", window(55, 300, time.Hour)) // room 30
	p.sessions["s1"] = &session{authID: "a", lastSeen: c.now}
	p.sessions["s2"] = &session{authID: "a", lastSeen: c.now}

	// a: 60 / (2 + 1) = 20, b: 30 / (0 + 1) = 30.
	if got := p.Pick("codex", "new", []string{"a", "b"}); got != "b" {
		t.Fatalf("pick = %q, want b", got)
	}
}

func TestSpreadGivesUnreadAccountsTheMeanRoom(t *testing.T) {
	p, c := newTestPool(Spread)
	p.setWindows("a", "codex", window(25, 300, time.Hour)) // room 60
	p.setWindows("b", "codex", window(65, 300, time.Hour)) // room 20
	p.sessions["s1"] = &session{authID: "unread", lastSeen: c.now}

	// unread: mean 40 / (1 + 1) = 20, a: 60, b: 20.
	if got := p.Pick("codex", "", []string{"unread", "a", "b"}); got != "a" {
		t.Fatalf("pick = %q, want a", got)
	}
	if got := p.unreadRoom([]string{"unread", "a", "b"}, t0); got != 40 {
		t.Fatalf("unread room = %v, want 40", got)
	}
}

func TestSpreadUnreadMeanUsesOnlyUsableCandidates(t *testing.T) {
	p, _ := newTestPool(Spread)
	p.setWindows("codex", "codex", window(0, 300, time.Hour))  // room 85, other provider
	p.setWindows("full", "claude", window(95, 300, time.Hour)) // room -10, not usable
	p.setWindows("read", "claude", window(55, 300, time.Hour)) // room 30

	if got := p.unreadRoom([]string{"read", "unread"}, t0); got != 30 {
		t.Fatalf("unread room = %v, want 30 from usable candidates only", got)
	}
	if got := p.unreadRoom([]string{"unread"}, t0); got != 50 {
		t.Fatalf("unread room with no read candidate = %v, want 50", got)
	}
}

func TestFillFirstTreatsAPassedResetAsUnknown(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	p.setWindows("a", "codex", window(10, 10080, 2*24*time.Hour))
	p.setWindows("idle", "codex", window(80, 10080, -time.Hour)) // reset an hour ago
	p.current["codex"] = "a"

	if got := p.Pick("codex", "", []string{"idle", "a"}); got != "a" {
		t.Fatalf("pick = %q, want current a: idle's next reset is unknown", got)
	}
}

func TestFillFirstKeepsCurrentWhenNoResetIsKnown(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	p.current["codex"] = "b"

	if got := p.Pick("codex", "", []string{"a", "b"}); got != "b" {
		t.Fatalf("pick = %q, want current b among unread accounts", got)
	}
}

func TestSpreadKeepsSessionUntilAnotherShareIsMuchLarger(t *testing.T) {
	p, c := newTestPool(Spread)
	p.setWindows("a", "codex", window(15, 300, time.Hour)) // room 70
	p.setWindows("b", "codex", window(0, 300, time.Hour))  // room 85
	p.sessions["s"] = &session{authID: "a", lastSeen: c.now}

	// a keeps s: 70 / 1 = 70, b: 85; 85 < 1.25 x 70.
	if got := p.Pick("codex", "s", []string{"a", "b"}); got != "a" {
		t.Fatalf("pick = %q, want sticky a", got)
	}

	p.setWindows("a", "codex", window(25, 300, time.Hour)) // room 60; 85 > 75
	if got := p.Pick("codex", "s", []string{"a", "b"}); got != "b" {
		t.Fatalf("pick = %q, want b once its share is 1.25 x larger", got)
	}
}

func TestSpreadCountsOnlyActiveSessions(t *testing.T) {
	p, c := newTestPool(Spread)
	p.setWindows("a", "codex", window(25, 300, time.Hour)) // room 60
	p.setWindows("b", "codex", window(55, 300, time.Hour)) // room 30
	p.sessions["old1"] = &session{authID: "a", lastSeen: c.now.Add(-11 * time.Minute)}
	p.sessions["old2"] = &session{authID: "a", lastSeen: c.now.Add(-11 * time.Minute)}

	if got := p.Pick("codex", "new", []string{"a", "b"}); got != "a" {
		t.Fatalf("pick = %q, want a: idle sessions do not count", got)
	}
}

func TestSessionsExpireAfterADay(t *testing.T) {
	p, c := newTestPool(Spread)
	p.Pick("codex", "s", []string{"a"})
	c.now = c.now.Add(24*time.Hour + time.Second)
	p.Pick("codex", "other", []string{"a"})

	if _, ok := p.sessions["s"]; ok {
		t.Fatal("session older than 24 h was kept")
	}
}

func TestPickIgnoresStateOfAccountsThatAreNotCandidates(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	p.setWindows("gone", "codex", window(0, 10080, time.Hour))
	p.setWindows("a", "codex", window(0, 10080, 3*24*time.Hour))
	p.current["codex"] = "gone"

	if got := p.Pick("codex", "", []string{"a"}); got != "a" {
		t.Fatalf("pick = %q, want a", got)
	}
	if got := p.Pick("codex", "", nil); got != "" {
		t.Fatalf("pick with no candidates = %q, want empty", got)
	}
}

func TestObserveReadsCodexHeaders(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	h := http.Header{}
	h.Set("X-Codex-Primary-Used-Percent", "42")
	h.Set("X-Codex-Primary-Window-Minutes", "300")
	h.Set("X-Codex-Primary-Reset-After-Seconds", "600")
	h.Set("X-Codex-Secondary-Used-Percent", "7.5")
	h.Set("X-Codex-Secondary-Window-Minutes", "10080")
	h.Set("X-Codex-Secondary-Reset-At", strconv.FormatInt(t0.Add(48*time.Hour).Unix(), 10))
	p.Observe("a", "codex", h, false, 0)

	got := p.accounts["a"].windows
	want := []Window{window(42, 300, 10*time.Minute), window(7.5, 10080, 48*time.Hour)}
	assertWindows(t, got, want)
}

func TestObserveReadsClaudeHeaders(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.31")
	h.Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(t0.Add(time.Hour).Unix(), 10))
	h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.9")
	h.Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(t0.Add(72*time.Hour).Unix(), 10))
	p.Observe("a", "claude", h, false, 0)

	assertWindows(t, p.accounts["a"].windows, []Window{window(31, 300, time.Hour), window(90, 10080, 72*time.Hour)})
}

func TestObserveReadsHeadersInAnyCase(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	h := http.Header{"x-codex-primary-used-percent": {"42"}, "x-codex-primary-window-minutes": {"300"}}
	p.Observe("a", "codex", h, false, 0)

	assertWindows(t, p.accounts["a"].windows, []Window{{UsedPercent: 42, Minutes: 300}})
}

func TestObserveWithoutHeadersKeepsTheLastReading(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	p.setWindows("a", "codex", window(42, 300, time.Hour))
	p.Observe("a", "codex", http.Header{}, false, 0)

	assertWindows(t, p.accounts["a"].windows, []Window{window(42, 300, time.Hour)})
}

func TestObserveBenchesAnAccountOnUsageLimit(t *testing.T) {
	p, c := newTestPool(FillFirst)
	h := http.Header{}
	h.Set("Retry-After", "120")
	p.Observe("a", "codex", h, true, http.StatusTooManyRequests)

	if p.accounts["a"].usable(c.now) {
		t.Fatal("account is usable right after a usage limit")
	}
	if !p.accounts["a"].usable(c.now.Add(121 * time.Second)) {
		t.Fatal("account is still benched after Retry-After")
	}

	p.Observe("b", "codex", http.Header{}, true, http.StatusTooManyRequests)
	if p.accounts["b"].usable(c.now.Add(4 * time.Minute)) {
		t.Fatal("account without Retry-After is usable before 5 minutes")
	}

	date := http.Header{}
	date.Set("Retry-After", c.now.Add(time.Hour).Format(http.TimeFormat))
	p.Observe("d", "codex", date, true, http.StatusTooManyRequests)
	if p.accounts["d"].usable(c.now.Add(30 * time.Minute)) {
		t.Fatal("account with an HTTP-date Retry-After is usable before that date")
	}
}

func TestSetStrategyRejectsUnknownValues(t *testing.T) {
	p, _ := newTestPool(FillFirst)
	if err := p.SetStrategy("roundRobin"); err == nil {
		t.Fatal("unknown strategy accepted")
	}
	if p.Strategy() != FillFirst {
		t.Fatalf("strategy = %q, want fillFirst", p.Strategy())
	}
	if err := p.SetStrategy(""); err != nil || p.Strategy() != FillFirst {
		t.Fatalf("empty strategy: err %v, strategy %q", err, p.Strategy())
	}
}

func TestStateListsAccountsWithActiveSessions(t *testing.T) {
	p, _ := newTestPool(Spread)
	p.setWindows("a", "codex", window(10, 300, time.Hour))
	p.Pick("codex", "s", []string{"a"})

	state := p.State()
	if state.Strategy != Spread || len(state.Accounts) != 1 {
		t.Fatalf("state = %+v", state)
	}
	account := state.Accounts[0]
	if account.ID != "a" || account.Provider != "codex" || account.ActiveSessions != 1 || !account.Usable || !account.Current {
		t.Fatalf("account = %+v", account)
	}
}

func assertWindows(t *testing.T, got, want []Window) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Minutes != want[i].Minutes || got[i].UsedPercent != want[i].UsedPercent || !got[i].ResetAt.Equal(want[i].ResetAt) {
			t.Fatalf("window %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
