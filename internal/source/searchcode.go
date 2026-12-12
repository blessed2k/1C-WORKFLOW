package source

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// searchWorkers is how many goroutines one search uses for each of its two
// jobs: reading directory listings and scanning modules.
func searchWorkers() int {
	return min(max(runtime.NumCPU(), 2), 16)
}

// keptBuffer is the largest buffer a scan worker keeps for its next module.
// Most modules are far smaller; a worker that kept the buffers of a 5 MB
// module would hold them, twice over with ignoreCase, for the whole search.
const keptBuffer = 1 << 20

// scanBuffers are the buffers one scan worker reuses from module to module:
// the module text and its lower case. Without them a search allocated the
// whole export anew and left the garbage collector a gigabyte to chase.
type scanBuffers struct {
	read []byte
	fold []byte
}

// moduleJob is one module of a search, in walk order. out receives its
// matches exactly once.
type moduleJob struct {
	path      string
	rel       string
	component string
	out       chan moduleHits
}

// moduleHits are the matching lines of one module: the first of them as
// matches, and how many there are. A read error leaves both empty.
type moduleHits struct {
	matches []SearchMatch
	count   int
	err     error
}

// searchRoots scans the modules under roots into result in the order a
// sequential scan has: roots one after another, each in filepath.WalkDir
// order. Directory listings are read ahead and modules are scanned in
// parallel, while the matches are applied strictly in that order, so the
// matches, the limit, the count and the first error are those of the
// sequential scan. A named root is a component next to the main export: its
// matches carry the name, and scope sees its modules as <name>/<path>. It
// returns errStopWalk when the limit stopped the scan; the work still in
// flight is cancelled and waited for before it returns.
func (s *XMLSource) searchRoots(ctx context.Context, roots []ComponentRoot, scope string, matcher *lineMatcher, limit int, countAll bool, result *SearchResult, total *int) error {
	ctx, cancel := context.WithCancel(ctx)
	workers := searchWorkers()
	jobs := make(chan *moduleJob)
	// order bounds how far the scan runs ahead of the matches applied.
	order := make(chan *moduleJob, 4*workers)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	// A module never needs to give more than limit+1 lines: with them the
	// limit is exceeded whatever came before.
	keep := limit
	if keep < math.MaxInt {
		keep++
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buffers scanBuffers
			for j := range jobs {
				if err := ctx.Err(); err != nil {
					j.out <- moduleHits{err: err}
					continue
				}
				j.out <- s.scanModule(j, matcher, keep, countAll, &buffers)
			}
		}()
	}

	// walkErr is written by the walker before it closes order.
	var walkErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(order)
		defer close(jobs)
		for _, root := range roots {
			walkErr = walkOrdered(root.Dir, workers, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".bsl") {
					return nil
				}
				if err := ctx.Err(); err != nil {
					return err
				}

				rel, _ := filepath.Rel(root.Dir, path)
				rel = filepath.ToSlash(rel)
				scoped := rel
				if root.Name != "" {
					// A label for the scope filter, not a path on disk: always slashes.
					scoped = strings.Join([]string{root.Name, rel}, "/")
				}
				if scope != "" && !strings.Contains(strings.ToLower(scoped), scope) {
					return nil
				}

				// A job goes to order only once a worker holds it, so every
				// job in order gets its out.
				j := &moduleJob{path: path, rel: rel, component: root.Name, out: make(chan moduleHits, 1)}
				select {
				case jobs <- j:
				case <-ctx.Done():
					return ctx.Err()
				}
				select {
				case order <- j:
				case <-ctx.Done():
					return ctx.Err()
				}
				return nil
			})
			if walkErr != nil {
				return
			}
		}
	}()

	for j := range order {
		h := <-j.out
		if h.err != nil {
			return h.err
		}
		for _, m := range h.matches {
			*total++
			if len(result.Matches) < limit {
				result.Matches = append(result.Matches, m)
				continue
			}
			result.Truncated = true
			if !countAll {
				// Without total=true the walk stops at the limit, so the
				// count would be a lie; say so instead of implying a number.
				return errStopWalk
			}
		}
		*total += h.count - len(h.matches)
	}
	// The walk error comes after every module walked before it.
	return walkErr
}

// readModuleInto is os.ReadFile for SearchCode into *buf, which it keeps for
// the next module unless it grew past keptBuffer. The text is valid until the
// next call with the same buf.
func (s *XMLSource) readModuleInto(path string, buf *[]byte) ([]byte, error) {
	if s.readFile != nil {
		return s.readFile(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// As os.ReadFile: room for the whole file plus one byte, so that the read
	// that meets EOF needs no growth; a failed Stat only loses the hint.
	size := 512
	if info, err := f.Stat(); err == nil && info.Size() < math.MaxInt-1 {
		size = max(size, int(info.Size())+1)
	}
	data := (*buf)[:0]
	if cap(data) < size {
		data = make([]byte, 0, size)
	}
	for {
		n, err := f.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			if cap(data) <= keptBuffer {
				*buf = data
			}
			return data, err
		}
		if len(data) == cap(data) {
			data = append(data, 0)[:len(data)]
		}
	}
}

// scanModule reads one module and describes its first keep matching lines.
func (s *XMLSource) scanModule(j *moduleJob, m *lineMatcher, keep int, countAll bool, buffers *scanBuffers) moduleHits {
	data, err := s.readModuleInto(j.path, &buffers.read)
	if err != nil {
		return moduleHits{err: err}
	}
	data = stripBOM(data)
	starts, count := m.matchingLines(data, keep, countAll, &buffers.fold)
	if len(starts) == 0 {
		return moduleHits{count: count}
	}
	return moduleHits{matches: describeLines(data, starts, j.rel, j.component), count: count}
}

// lineMatcher decides which lines of a module a search reports. The answer is
// always that of line applied to every line of the module, the text split on
// "\n" with the trailing "\r" trimmed, as the sequential scan did; the other
// fields only make it cheaper to get.
type lineMatcher struct {
	line func(string) bool

	// re is the regexp of a regex query, matched against each line. prefix is
	// a literal every match of re begins with: a module without it has no
	// matching line and is not split at all.
	re     *regexp.Regexp
	prefix []byte

	// needle is a plain query without "\r" and "\n", lower-cased when fold
	// is set. It is searched for in the whole module (folded by foldLower),
	// and a line matches when an occurrence falls in it.
	needle []byte
	fold   bool
}

// matchingLines returns the start offsets of the first keep matching lines of
// data and the number of matching lines: all of them with countAll, otherwise
// no more than keep.
func (m *lineMatcher) matchingLines(data []byte, keep int, countAll bool, fold *[]byte) ([]int, int) {
	switch {
	case m.needle != nil && !m.fold:
		return indexLines(data, m.needle, keep, countAll)
	case m.needle != nil:
		folded, ok := foldLower(*fold, data)
		if cap(folded) <= keptBuffer {
			*fold = folded
		}
		if ok {
			return indexLines(folded, m.needle, keep, countAll)
		}
		// A text foldLower cannot lower byte for byte goes line by line.
	case m.re != nil:
		if m.prefix != nil && !bytes.Contains(data, m.prefix) {
			return nil, 0
		}
		return eachLine(data, m.re.Match, keep, countAll)
	}
	return eachLine(data, func(line []byte) bool { return m.line(string(line)) }, keep, countAll)
}

// indexLines finds the lines of hay that contain needle. The needle holds no
// "\r" or "\n", so an occurrence lies inside one line and clear of its
// trailing "\r": a line matches exactly when an occurrence starts in it.
func indexLines(hay, needle []byte, keep int, countAll bool) (starts []int, count int) {
	for from := 0; from < len(hay); {
		i := bytes.Index(hay[from:], needle)
		if i < 0 {
			break
		}
		i += from
		// from is always the start of a line.
		start := from + bytes.LastIndexByte(hay[from:i], '\n') + 1
		count++
		if len(starts) < keep {
			starts = append(starts, start)
		}
		if !countAll && count == keep {
			break
		}
		end := bytes.IndexByte(hay[i:], '\n')
		if end < 0 {
			break
		}
		from = i + end + 1
	}
	return starts, count
}

// eachLine tests every line of data, the lines strings.Split(data, "\n") gives
// with the trailing "\r" trimmed.
func eachLine(data []byte, match func([]byte) bool, keep int, countAll bool) (starts []int, count int) {
	for pos := 0; ; {
		end := len(data)
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl >= 0 {
			end = pos + nl
		}
		if match(trimCR(data[pos:end])) {
			count++
			if len(starts) < keep {
				starts = append(starts, pos)
			}
			if !countAll && count == keep {
				break
			}
		}
		if nl < 0 {
			break
		}
		pos = end + 1
	}
	return starts, count
}

// describeLines turns the start offsets of matching lines into matches: line
// number, text and the enclosing routine. Routine declarations are looked
// for only up to the last of these lines.
func describeLines(data []byte, starts []int, rel, component string) []SearchMatch {
	out := make([]SearchMatch, 0, len(starts))
	procedure := ""
	for pos, line, next := 0, 1, 0; next < len(starts); line++ {
		end := len(data)
		if nl := bytes.IndexByte(data[pos:], '\n'); nl >= 0 {
			end = pos + nl
		}
		text := trimCR(data[pos:end])
		if mayDeclareRoutine(text) {
			if name := declaredRoutine(string(text)); name != "" {
				procedure = name
			}
		}
		if starts[next] == pos {
			out = append(out, SearchMatch{
				File: rel, Line: line, Text: string(text), Procedure: procedure, Component: component,
			})
			next++
		}
		pos = end + 1
	}
	return out
}

// trimCR is strings.TrimRight(line, "\r") on bytes.
func trimCR(line []byte) []byte {
	for len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return line
}

// mayDeclareRoutine is a cheap necessary condition for declaredRoutine: after
// the leading \s of routineDecl ([\t\n\f\r ] in RE2) the line starts with the
// first letter of one of its keywords, П, Ф, P or F in either case. Under
// simple case folding, which (?i) uses, these letters have no other forms.
func mayDeclareRoutine(line []byte) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\n' || line[i] == '\f' || line[i] == '\r') {
		i++
	}
	if i == len(line) {
		return false
	}
	switch line[i] {
	case 'P', 'p', 'F', 'f':
		return true
	case 0xD0: // П D0 9F, п D0 BF, Ф D0 A4
		return i+1 < len(line) && (line[i+1] == 0x9F || line[i+1] == 0xBF || line[i+1] == 0xA4)
	case 0xD1: // ф D1 84
		return i+1 < len(line) && line[i+1] == 0x84
	}
	return false
}

// foldLower writes the lower case of src into dst (reused when large enough)
// byte for byte: ASCII A-Z and Cyrillic U+0400-U+042F are lowered, every
// other rune is copied. Lowering U+0400-U+040F and U+0420-U+042F changes the
// lead byte D0 to D1 but keeps two bytes, so every byte keeps its offset and
// a line of the result is the lower case of the same line of src. ok is false
// when src holds invalid UTF-8 or a rune outside ASCII and U+0400-U+045F that
// unicode.ToLower changes; then the result is incomplete. Otherwise it equals
// strings.ToLower(string(src)).
func foldLower(dst, src []byte) (folded []byte, ok bool) {
	n := len(src)
	if cap(dst) < n {
		dst = make([]byte, n)
	}
	dst = dst[:n]
	for i := 0; i < n; {
		c := src[i]
		if c < utf8.RuneSelf {
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			dst[i] = c
			i++
			continue
		}
		if i+1 < n {
			c2 := src[i+1]
			switch {
			case c == 0xD0 && c2 >= 0x80 && c2 < 0xC0: // U+0400-U+043F
				switch {
				case c2 < 0x90: // U+0400-U+040F (Ѐ-Џ) to U+0450-U+045F
					c, c2 = 0xD1, c2+0x10
				case c2 < 0xA0: // U+0410-U+041F (А-П) to U+0430-U+043F
					c2 += 0x20
				case c2 < 0xB0: // U+0420-U+042F (Р-Я) to U+0440-U+044F
					c, c2 = 0xD1, c2-0x20
				}
				dst[i], dst[i+1] = c, c2
				i += 2
				continue
			case c == 0xD1 && c2 >= 0x80 && c2 < 0xA0: // U+0440-U+045F, lower already
				dst[i], dst[i+1] = c, c2
				i += 2
				continue
			}
		}
		r, size := utf8.DecodeRune(src[i:])
		if (r == utf8.RuneError && size == 1) || unicode.ToLower(r) != r {
			return dst, false
		}
		copy(dst[i:i+size], src[i:i+size])
		i += size
	}
	return dst, true
}
