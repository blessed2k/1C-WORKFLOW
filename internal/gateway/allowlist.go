package gateway

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Allowlist is the file of 1C user names that may use the gateway, one per
// line; empty lines and lines starting with # are skipped. The file is read
// again when it changes, so removing a name takes effect on that user's next
// request without restarting the gateway. A name is matched without regard to
// case, and the spelling of the file is the one the gateway signs into the
// JWT.
type Allowlist struct {
	path string

	mu      sync.Mutex
	stamp   time.Time
	size    int64
	names   []string
	lastErr error
}

// NewAllowlist reads the file at path; a file that cannot be read is an error.
func NewAllowlist(path string) (*Allowlist, error) {
	a := &Allowlist{path: path}
	if err := a.reload(); err != nil {
		return nil, err
	}
	return a, nil
}

// Lookup returns the name of the list that matches login, and whether there is
// one. A list that stopped being readable lets nobody in: the gateway fails
// closed, and the reason is kept for Err.
func (a *Allowlist) Lookup(login string) (string, bool) {
	login = strings.TrimSpace(login)
	if login == "" {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.refreshLocked(); err != nil {
		return "", false
	}
	for _, n := range a.names {
		if strings.EqualFold(n, login) {
			return n, true
		}
	}
	return "", false
}

// Len is the number of names in the list as read the last time.
func (a *Allowlist) Len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.names)
}

// Err is why the list could not be read the last time, nil if it was read.
func (a *Allowlist) Err() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErr
}

func (a *Allowlist) reload() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stamp = time.Time{}
	return a.refreshLocked()
}

// refreshLocked reads the file again when its time or size changed.
func (a *Allowlist) refreshLocked() error {
	st, err := os.Stat(a.path)
	if err != nil {
		a.names, a.lastErr = nil, fmt.Errorf("список допуска шлюза: %w", err)
		return a.lastErr
	}
	if !a.stamp.IsZero() && st.ModTime().Equal(a.stamp) && st.Size() == a.size && a.lastErr == nil {
		return nil
	}
	data, err := os.ReadFile(a.path)
	if err != nil {
		a.names, a.lastErr = nil, fmt.Errorf("список допуска шлюза: %w", err)
		return a.lastErr
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(data) {
		// A file saved in the ANSI code page reads without an error, but no
		// Russian name in it would ever match: say so instead.
		a.names, a.lastErr = nil, fmt.Errorf("список допуска шлюза %s не в кодировке UTF-8: пересохраните его в UTF-8", a.path)
		return a.lastErr
	}
	var names []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		names = append(names, line)
	}
	a.names, a.stamp, a.size, a.lastErr = names, st.ModTime(), st.Size(), nil
	return nil
}
