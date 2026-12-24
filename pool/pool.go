// Package pool picks a subscription account for each request, from the usage
// windows that the providers report in their response headers.
package pool

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
	"time"
)

const (
	FillFirst = "fillFirst"
	Spread    = "spread"

	// keepCurrentWithin keeps fill-first on the current account while it resets
	// at most this long after the best account, so near ties do not move agents.
	keepCurrentWithin = 600 * time.Second
	// spreadMoveFactor is how much larger another share must be to move a session.
	spreadMoveFactor = 1.25
	// defaultUnreadRoom is the room of an unread account when no candidate has a reading.
	defaultUnreadRoom = 50.0
	// activeSessionAge is how recent a request must be for its session to count in spread.
	activeSessionAge = 10 * time.Minute
	// sessionTTL is how long a session keeps its account (the prompt cache lifetime).
	sessionTTL = 24 * time.Hour
	// defaultBench is how long a usage limit without Retry-After benches an account.
	defaultBench = 5 * time.Minute
)

// Window is one usage window of an account, such as 5 hours or 7 days.
type Window struct {
	UsedPercent float64   `json:"usedPercent"`
	Minutes     int       `json:"minutes"` // 0 when the provider did not say
	ResetAt     time.Time `json:"resetAt,omitzero"`
}

// used is the window's used percent at now: a window past its reset is empty.
func (w Window) used(now time.Time) float64 {
	if !w.ResetAt.IsZero() && !now.Before(w.ResetAt) {
		return 0
	}
	return w.UsedPercent
}

// buffer is the room kept free: 15% of a window of a day or less, 1% of a
// longer window, and 10% when the length is unknown. The owner can reset a weekly
// limit by hand only above 98%, so an account stays open until 99%.
func (w Window) buffer() float64 {
	switch {
	case w.Minutes <= 0:
		return 10
	case w.Minutes <= 1440:
		return 15
	default:
		return 1
	}
}

func (w Window) room(now time.Time) float64 {
	return 100 - w.buffer() - w.used(now)
}

type account struct {
	id, provider string
	windows      []Window
	benchedUntil time.Time
}

func (a *account) read() bool { return a != nil && len(a.windows) > 0 }

// room is the smallest room of the account's windows.
func (a *account) room(now time.Time) float64 {
	room := math.Inf(1)
	for _, w := range a.windows {
		room = math.Min(room, w.room(now))
	}
	return room
}

func (a *account) usable(now time.Time) bool {
	if now.Before(a.benchedUntil) {
		return false
	}
	for _, w := range a.windows {
		if w.room(now) <= 0 {
			return false
		}
	}
	return true
}

// mostUsed is the largest used percent of the account's windows; a benched account counts as full.
func (a *account) mostUsed(now time.Time) float64 {
	if now.Before(a.benchedUntil) {
		return 100
	}
	most := 0.0
	for _, w := range a.windows {
		most = math.Max(most, w.used(now))
	}
	return most
}

// longestReset is the reset time of the account's longest window. It is
// unknown (zero) when there is no reading or that reset has passed.
func (a *account) longestReset(now time.Time) time.Time {
	var longest *Window
	for i := range a.windows {
		if longest == nil || a.windows[i].Minutes > longest.Minutes {
			longest = &a.windows[i]
		}
	}
	if longest == nil || !now.Before(longest.ResetAt) {
		return time.Time{}
	}
	return longest.ResetAt
}

type session struct {
	authID   string
	lastSeen time.Time
}

// Pool keeps usage readings, sessions and the strategy. It is safe for concurrent use.
type Pool struct {
	mu       sync.Mutex
	now      func() time.Time
	strategy string
	accounts map[string]*account
	sessions map[string]*session
	current  map[string]string // provider -> account that fill-first uses
}

func New(now func() time.Time) *Pool {
	if now == nil {
		now = time.Now
	}
	return &Pool{
		now:      now,
		strategy: FillFirst,
		accounts: map[string]*account{},
		sessions: map[string]*session{},
		current:  map[string]string{},
	}
}

// SetStrategy sets fillFirst or spread; an empty value means fillFirst.
func (p *Pool) SetStrategy(strategy string) error {
	if strategy == "" {
		strategy = FillFirst
	}
	if strategy != FillFirst && strategy != Spread {
		return fmt.Errorf("unknown strategy %q: use %s or %s", strategy, FillFirst, Spread)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.strategy = strategy
	return nil
}

func (p *Pool) Strategy() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.strategy
}

// Pick returns the account for one request, or "" when there is no candidate.
func (p *Pool) Pick(provider, sessionKey string, candidates []string) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.expireSessions(now)
	if len(candidates) == 0 {
		return ""
	}

	var usable []string
	for _, id := range candidates {
		if p.account(id, provider).usable(now) {
			usable = append(usable, id)
		}
	}

	var picked string
	switch {
	case len(usable) == 0:
		picked = p.leastUsed(candidates, now)
	case p.strategy == Spread:
		picked = p.pickSpread(usable, sessionKey, now)
	default:
		picked = p.pickFillFirst(provider, usable, now)
	}

	p.current[provider] = picked
	if sessionKey != "" {
		p.sessions[sessionKey] = &session{authID: picked, lastSeen: now}
	}
	return picked
}

func (p *Pool) pickFillFirst(provider string, usable []string, now time.Time) string {
	best := usable[0]
	for _, id := range usable[1:] {
		if resetsBefore(p.accounts[id].longestReset(now), p.accounts[best].longestReset(now)) {
			best = id
		}
	}
	current := p.current[provider]
	if current == "" || current == best || !slices.Contains(usable, current) {
		return best
	}
	// No known reset among the candidates: stay put rather than follow candidate order.
	currentReset, bestReset := p.accounts[current].longestReset(now), p.accounts[best].longestReset(now)
	if bestReset.IsZero() || (!currentReset.IsZero() && currentReset.Sub(bestReset) <= keepCurrentWithin) {
		return current
	}
	return best
}

// resetsBefore orders reset times; an unknown reset sorts last.
func resetsBefore(a, b time.Time) bool {
	if a.IsZero() {
		return false
	}
	return b.IsZero() || a.Before(b)
}

func (p *Pool) pickSpread(usable []string, sessionKey string, now time.Time) string {
	current := ""
	if s := p.sessions[sessionKey]; sessionKey != "" && s != nil && slices.Contains(usable, s.authID) {
		current = s.authID
	}

	unread := p.unreadRoom(usable, now)
	best, bestShare := "", math.Inf(-1)
	for _, id := range usable {
		if id == current {
			continue
		}
		if share := p.share(id, sessionKey, now, unread); share > bestShare {
			best, bestShare = id, share
		}
	}
	if current == "" {
		return best
	}
	if best == "" || bestShare <= spreadMoveFactor*p.share(current, sessionKey, now, unread) {
		return current
	}
	return best
}

// share is the room left on an account divided by its other active sessions
// plus one. An account with no reading has the unread room.
func (p *Pool) share(id, sessionKey string, now time.Time, unread float64) float64 {
	sessions := 0
	for key, s := range p.sessions {
		if key != sessionKey && s.authID == id && now.Sub(s.lastSeen) <= activeSessionAge {
			sessions++
		}
	}
	room := unread
	if a := p.accounts[id]; a.read() {
		room = a.room(now)
	}
	return room / float64(sessions+1)
}

// unreadRoom is the mean room of the read accounts among the usable
// candidates, or 50 when none is read.
func (p *Pool) unreadRoom(usable []string, now time.Time) float64 {
	total, read := 0.0, 0
	for _, id := range usable {
		if a := p.accounts[id]; a != nil && a.read() {
			total += a.room(now)
			read++
		}
	}
	if read == 0 {
		return defaultUnreadRoom
	}
	return total / float64(read)
}

func (p *Pool) leastUsed(candidates []string, now time.Time) string {
	best := candidates[0]
	for _, id := range candidates[1:] {
		if p.accounts[id].mostUsed(now) < p.accounts[best].mostUsed(now) {
			best = id
		}
	}
	return best
}

func (p *Pool) expireSessions(now time.Time) {
	for key, s := range p.sessions {
		if now.Sub(s.lastSeen) > sessionTTL {
			delete(p.sessions, key)
		}
	}
}

// account returns the account, adding an unread one when it is new.
func (p *Pool) account(id, provider string) *account {
	a := p.accounts[id]
	if a == nil {
		a = &account{id: id, provider: provider}
		p.accounts[id] = a
	}
	if a.provider == "" {
		a.provider = provider
	}
	return a
}

// AccountState is one account in State.
type AccountState struct {
	ID             string    `json:"id"`
	Provider       string    `json:"provider"`
	Usable         bool      `json:"usable"`
	Current        bool      `json:"current"`
	ActiveSessions int       `json:"activeSessions"`
	BenchedUntil   time.Time `json:"benchedUntil,omitzero"`
	Windows        []Window  `json:"windows"`
}

// State is the pool as the management API shows it.
type State struct {
	Strategy string         `json:"strategy"`
	Accounts []AccountState `json:"accounts"`
}

func (p *Pool) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	state := State{Strategy: p.strategy, Accounts: []AccountState{}}
	for _, a := range p.accounts {
		active := 0
		for _, s := range p.sessions {
			if s.authID == a.id && now.Sub(s.lastSeen) <= activeSessionAge {
				active++
			}
		}
		windows := make([]Window, len(a.windows))
		for i, w := range a.windows {
			windows[i] = Window{UsedPercent: w.used(now), Minutes: w.Minutes, ResetAt: w.ResetAt}
		}
		var benched time.Time
		if now.Before(a.benchedUntil) {
			benched = a.benchedUntil
		}
		state.Accounts = append(state.Accounts, AccountState{
			ID:             a.id,
			Provider:       a.provider,
			Usable:         a.usable(now),
			Current:        p.current[a.provider] == a.id,
			ActiveSessions: active,
			BenchedUntil:   benched,
			Windows:        windows,
		})
	}
	sort.Slice(state.Accounts, func(i, j int) bool {
		if state.Accounts[i].Provider != state.Accounts[j].Provider {
			return state.Accounts[i].Provider < state.Accounts[j].Provider
		}
		return state.Accounts[i].ID < state.Accounts[j].ID
	})
	return state
}
