package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Journal events.
const (
	EventLogin        = "login"         // a user signed in through the browser
	EventLoginDenied  = "login_denied"  // a sign-in was refused; Detail says why
	EventTokenRefresh = "token_refresh" // a client renewed its work token
	EventRevoke       = "revoke"        // a client gave its tokens up
	EventToolCall     = "tool_call"     // a tool was called; Tool and Args say which and with what
)

// maxJournalArgs caps the arguments of one call kept in the journal.
const maxJournalArgs = 8000

// Entry is one line of the journal. Passwords and tokens are never part of it.
type Entry struct {
	Time   time.Time       `json:"time"`
	Event  string          `json:"event"`
	User   string          `json:"user,omitempty"`
	Client string          `json:"client,omitempty"`
	Tool   string          `json:"tool,omitempty"`
	Args   json.RawMessage `json:"args,omitempty"`
	Detail string          `json:"detail,omitempty"`
}

// Journal appends entries to a file as JSON lines: who signed in, who was
// refused, who called which tool with which query.
type Journal struct {
	mu  sync.Mutex
	w   io.Writer
	now func() time.Time
}

// OpenJournal opens (creating if needed) the journal file for appending.
func OpenJournal(path string) (*Journal, io.Closer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("журнал шлюза: %w", err)
	}
	return NewJournal(f), f, nil
}

// NewJournal writes the journal to w.
func NewJournal(w io.Writer) *Journal {
	return &Journal{w: w, now: time.Now}
}

// Write adds e, stamping it with the current time. Arguments longer than
// maxJournalArgs are kept as a cut JSON string. A failed write is reported on
// standard error and does not stop the call it records.
func (j *Journal) Write(e Entry) {
	if j == nil {
		return
	}
	if len(e.Args) > maxJournalArgs {
		cut, _ := json.Marshal(string(e.Args[:maxJournalArgs]) + "…")
		e.Args = cut
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	e.Time = j.now()
	line, err := json.Marshal(e)
	if err == nil {
		_, err = j.w.Write(append(line, '\n'))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "mcp1c gateway: запись журнала: %v\n", err)
	}
}
