package gateway

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAllowlistLookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allow.txt")
	body := "\xEF\xBB\xBF# кто ходит через шлюз\r\nСмирнова Анна\r\n\r\n  Иванова Мария  \n#Петров Олег\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := NewAllowlist(path)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		login, want string
		ok          bool
	}{
		{login: "Смирнова Анна", want: "Смирнова Анна", ok: true},
		{login: "смирнова анна", want: "Смирнова Анна", ok: true},
		{login: " Иванова Мария ", want: "Иванова Мария", ok: true},
		{login: "Петров Олег", ok: false}, // commented out
		{login: "", ok: false},
		{login: "Смирнова", ok: false},
	}
	for _, c := range cases {
		got, ok := a.Lookup(c.login)
		if ok != c.ok || got != c.want {
			t.Errorf("Lookup(%q) = %q, %v; want %q, %v", c.login, got, ok, c.want, c.ok)
		}
	}
	if a.Len() != 2 {
		t.Errorf("Len = %d, want 2", a.Len())
	}

	// A change of the file is seen without a restart.
	if err := os.WriteFile(path, []byte("Петров Олег\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Lookup("Смирнова Анна"); ok {
		t.Error("removed name still let in")
	}
	if got, ok := a.Lookup("петров олег"); !ok || got != "Петров Олег" {
		t.Errorf("added name: %q, %v", got, ok)
	}

	// A list that cannot be read lets nobody in.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Lookup("Петров Олег"); ok || a.Err() == nil {
		t.Errorf("missing list let in, Err = %v", a.Err())
	}
	if _, err := NewAllowlist(path); err == nil {
		t.Error("NewAllowlist of a missing file did not fail")
	}
}

// TestAllowlistNotUTF8: a list saved in the ANSI code page would let nobody
// in without a word; it is refused with the reason instead.
func TestAllowlistNotUTF8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allow.txt")
	cp1251 := []byte{0xC8, 0xE2, 0xE0, 0xED, 0xEE, 0xE2, 0xE0, '\r', '\n'} // «Иванова» in windows-1251
	if err := os.WriteFile(path, cp1251, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAllowlist(path); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("NewAllowlist of a windows-1251 file: %v, want an error about UTF-8", err)
	}
}

func TestJournalCutsLongArguments(t *testing.T) {
	var buf bytes.Buffer
	j := NewJournal(&buf)
	query := strings.Repeat("ВЫБРАТЬ 1 ", maxJournalArgs)
	args, _ := json.Marshal(map[string]string{"query": query})
	j.Write(Entry{Event: EventToolCall, User: "Смирнова Анна", Tool: "execute_query", Args: args})
	j.Write(Entry{Event: EventToolCall, User: "Смирнова Анна", Tool: "get_metadata_tree", Args: json.RawMessage(`{}`)})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	for i, line := range lines {
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("line %d is not JSON: %v", i, err)
		}
		if e.Time.IsZero() || e.User != "Смирнова Анна" {
			t.Errorf("line %d: %+v", i, e)
		}
	}
	if len(lines[0]) > maxJournalArgs*2+500 {
		t.Errorf("long arguments not cut: %d bytes", len(lines[0]))
	}
	if !strings.Contains(lines[1], `"args":{}`) {
		t.Errorf("short arguments changed: %s", lines[1])
	}
}
