package gateway

import (
	"context"
	"strings"
	"sync"
	"time"
)

// loginFailFloor is the least time a refused sign-in takes: a name outside the
// allowlist is refused without asking 1C, and without the floor the quick
// answer would tell it from a wrong password of a listed name. A check that
// takes 1C longer than the floor still shows; the floor covers the usual one.
const loginFailFloor = 2 * time.Second

// Limits of the sign-in page against password guessing.
const (
	// maxLoginFailures tries under one name with a wrong name or password in a
	// row start a pause.
	maxLoginFailures = 5
	// loginPause is how long the name is then refused without asking 1C; tries
	// older than this are forgotten.
	loginPause = 15 * time.Minute
	// maxChecksPerMinute caps the passwords 1C is asked about, all names
	// together: guessing spread over many names stops here. Only listed names
	// reach 1C, so the cap is not felt by names outside the allowlist; telling
	// the list by it takes six listed names at once, which is no way to find one.
	maxChecksPerMinute = 30
	// maxTrackedNames caps the names whose tries are remembered: names
	// outside the allowlist are counted as well, and anyone can make them up.
	maxTrackedNames = 10000
	// maxTrackedNameLen caps the length of a remembered name.
	maxTrackedNameLen = 256
)

// loginGuard counts sign-in tries per name. Names outside the allowlist are
// counted like listed ones: a pause only for listed names would tell who is
// on the list.
type loginGuard struct {
	mu     sync.Mutex
	names  map[string]*nameTries
	checks []time.Time // password checks of the last minute
}

type nameTries struct {
	count int       // tries counted against the name
	last  time.Time // of the latest counted try
}

func newLoginGuard() *loginGuard {
	return &loginGuard{names: make(map[string]*nameTries)}
}

// guardKey is the name tries are counted under: a listed user is passed by
// the spelling of the allowlist, so the case typed on the page does not matter.
func guardKey(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if len(name) > maxTrackedNameLen {
		name = name[:maxTrackedNameLen]
	}
	return name
}

// begin counts a sign-in try of the name before it is checked: tries sent at
// once would otherwise all reach 1C before the first of them is refused. It
// returns how long the name is still paused; zero lets the try go on. A try
// that ends otherwise than with a wrong name or password is taken back with
// succeeded or forgive. The pause runs from the fifth counted try; tries made
// during it are not counted and do not prolong it.
func (g *loginGuard) begin(key string, now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.names[key]
	if f != nil && now.Sub(f.last) >= loginPause {
		delete(g.names, key) // the earlier tries are forgotten
		f = nil
	}
	if f != nil && f.count >= maxLoginFailures {
		return f.last.Add(loginPause).Sub(now)
	}
	if f == nil {
		if len(g.names) >= maxTrackedNames {
			g.sweepLocked(now)
		}
		if len(g.names) >= maxTrackedNames {
			return 0 // full of live counts: this name goes uncounted
		}
		f = &nameTries{}
		g.names[key] = f
	}
	f.count++
	f.last = now
	return 0
}

// forgive takes back a try that was refused for another cause than a wrong
// name or password (1C did not answer, the cap of checks).
func (g *loginGuard) forgive(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := g.names[key]; f != nil && f.count > 0 {
		f.count--
	}
}

// succeeded forgets the tries of a name whose password was right.
func (g *loginGuard) succeeded(key string) {
	g.mu.Lock()
	delete(g.names, key)
	g.mu.Unlock()
}

// allowCheck tells whether 1C may be asked about one more password now, and
// counts the check if so.
func (g *loginGuard) allowCheck(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	fresh := g.checks[:0]
	for _, t := range g.checks {
		if now.Sub(t) < time.Minute {
			fresh = append(fresh, t)
		}
	}
	g.checks = fresh
	if len(g.checks) >= maxChecksPerMinute {
		return false
	}
	g.checks = append(g.checks, now)
	return true
}

func (g *loginGuard) sweepLocked(now time.Time) {
	for k, f := range g.names {
		if now.Sub(f.last) >= loginPause {
			delete(g.names, k)
		}
	}
}

// sleepCtx waits for d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
