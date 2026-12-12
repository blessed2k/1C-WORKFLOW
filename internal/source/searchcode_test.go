package source

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/blessed2k/1C-WORKFLOW/internal/workspace"
)

// oracleSearchCode is SearchCode as it was before the parallel scan (v0.3.0),
// kept as the reference the parallel one must equal: one filepath.WalkDir per
// root, every module read and split into lines in turn. The only change is
// that a module is read through s.readModule, so a test can fail a read.
func oracleSearchCode(ctx context.Context, s *XMLSource, params SearchParams) (*SearchResult, error) {
	if strings.TrimSpace(params.Query) == "" {
		return nil, fmt.Errorf("empty search query")
	}
	limit := params.MaxResults
	if limit <= 0 {
		limit = defaultMaxResults
	}

	matcher, err := oracleMatcher(params)
	if err != nil {
		return nil, err
	}

	result := &SearchResult{Query: params.Query, Scope: params.Scope, Matches: []SearchMatch{}}
	scope := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(params.Scope), "\\", "/"))
	total := 0

	roots := append(s.otherComponents(), ComponentRoot{Dir: s.root})
	for _, root := range roots {
		name := strings.ToLower(root.Name)
		if name != "" && (scope == name || strings.HasPrefix(scope, name+"/")) {
			roots = []ComponentRoot{root}
			break
		}
	}

	var walkErr error
	for _, root := range roots {
		walkErr = oracleSearchRoot(ctx, s, root, scope, matcher, limit, params.Total, result, &total)
		if walkErr != nil {
			break
		}
	}
	if walkErr != nil && walkErr != errStopWalk {
		return nil, walkErr
	}
	result.Shown = len(result.Matches)
	if params.Total {
		result.TotalMatches = total
		if result.Truncated {
			result.Note = fmt.Sprintf("показано %d из %d совпадений — сузьте scope или поднимите maxResults", result.Shown, total)
		}
	} else if result.Truncated {
		result.Note = fmt.Sprintf("показаны первые %d совпадений, поиск остановлен на лимите; точное число — total=true, меньше шума — scope=<путь>", result.Shown)
	}
	return result, nil
}

func oracleSearchRoot(ctx context.Context, s *XMLSource, root ComponentRoot, scope string, matcher func(string) bool, limit int, countAll bool, result *SearchResult, total *int) error {
	return filepath.WalkDir(root.Dir, func(path string, d fs.DirEntry, err error) error {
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
			scoped = strings.Join([]string{root.Name, rel}, "/")
		}
		if scope != "" && !strings.Contains(strings.ToLower(scoped), scope) {
			return nil
		}

		data, err := s.readModule(path)
		if err != nil {
			return err
		}

		text := string(stripBOM(data))
		procedure := ""
		for i, line := range strings.Split(text, "\n") {
			line = strings.TrimRight(line, "\r")
			if name := oracleDeclaredRoutine(line); name != "" {
				procedure = name
			}
			if matcher(line) {
				*total++
				if len(result.Matches) < limit {
					result.Matches = append(result.Matches, SearchMatch{
						File: rel, Line: i + 1, Text: line, Procedure: procedure, Component: root.Name,
					})
					continue
				}
				result.Truncated = true
				if !countAll {
					return errStopWalk
				}
			}
		}
		return nil
	})
}

// readModule reads a module for the oracle as v0.3.0 did, with os.ReadFile,
// unless the test fails reads through s.readFile.
func (s *XMLSource) readModule(path string) ([]byte, error) {
	if s.readFile != nil {
		return s.readFile(path)
	}
	return os.ReadFile(path)
}

var oracleRoutineDecl = regexp.MustCompile(`(?i)^\s*(?:Процедура|Функция|Procedure|Function)\s+([\p{L}\p{N}_]+)`)

func oracleDeclaredRoutine(line string) string {
	m := oracleRoutineDecl.FindStringSubmatch(line)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func oracleMatcher(params SearchParams) (func(string) bool, error) {
	if params.Regex {
		expr := params.Query
		if params.IgnoreCase {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("invalid regular expression: %w", err)
		}
		return re.MatchString, nil
	}
	if params.IgnoreCase {
		needle := strings.ToLower(params.Query)
		return func(line string) bool {
			return strings.Contains(strings.ToLower(line), needle)
		}, nil
	}
	needle := params.Query
	return func(line string) bool {
		return strings.Contains(line, needle)
	}, nil
}

// Runes the fixtures name by code point: they read as their look-alikes.
const (
	kelvin      = string(rune(0x212A)) // KELVIN SIGN, lowers to ASCII k
	replacement = string(utf8.RuneError)
)

// searchLines are the lines generated modules are made of: declarations in
// every case and with indentation, Cyrillic upper and lower case including
// Ё/ё and U+0400-U+045F, ASCII, comments that look like declarations.
var searchLines = []string{
	"Процедура ЗаполнитьТаблицу(Параметры) Экспорт",
	"Функция СуммаДокумента() Экспорт",
	"  процедура ВнутренняяПроцедура()",
	"\tФУНКЦИЯ ВЕРХНИЙРЕГИСТР()",
	"Procedure DoWork()",
	"function lower_case()",
	"КонецПроцедуры",
	"КонецФункции",
	"EndProcedure",
	"\t// маркер раздела",
	"\tМаркер = 1; // МАРКЕР",
	"\tмаркер2 = маркер1;",
	"\tЁлка = \"ёлка\"; // Ёж",
	"\tЗначение = Ѐ + ѐ + Џ + џ; // Ђ ђ Ї ї",
	"\tВозврат Истина;",
	"\tВозврат Неопределено;",
	"\tTEXT = \"Mixed ASCII and Кириллица\"; // kilo",
	"",
	"   ",
	"\tЗапрос.Текст = \"ВЫБРАТЬ * ИЗ Справочник.Номенклатура\";",
	"// Процедура в комментарии",
	"\t\tмаркер маркер маркер",
}

// searchCorpus builds a main export and two extension roots. Next to the
// export layout lie files no export has, named so that walk order differs from
// a sort of full paths (a directory "Mod" before "Mod-1.bsl" before
// "Mod.bsl"). Special modules cover a BOM, CRLF, trailing "\r\r", no final
// newline, an empty module, invalid UTF-8 and runes strings.ToLower changes
// outside ASCII and Cyrillic (Ä, Kelvin sign).
func searchCorpus(t *testing.T) *XMLSource {
	t.Helper()
	base, addon, ext2 := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir, rel, text string) {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	generated := func() string {
		eol := "\n"
		if rng.IntN(2) == 0 {
			eol = "\r\n"
		}
		var b strings.Builder
		if rng.IntN(4) == 0 {
			b.WriteString(bom)
		}
		n := 3 + rng.IntN(25)
		for i := 0; i < n; i++ {
			b.WriteString(searchLines[rng.IntN(len(searchLines))])
			if i < n-1 || rng.IntN(3) > 0 {
				b.WriteString(eol)
			}
		}
		return b.String()
	}

	common := func(name string) string {
		return workspace.DumpModulePath("CommonModule", name, workspace.ModuleCommon)
	}
	document := func(i int) string {
		return workspace.DumpModulePath("Document", fmt.Sprintf("Док%02d", i), workspace.ModuleObject)
	}

	write(base, common("Общий"), "Процедура Базовая()\n\t// маркер\nКонецПроцедуры\n")
	write(base, workspace.DumpDeclarationPath("CommonModule", "Общий"), "<маркер/>")
	write(base, workspace.DumpModulePath("Catalog", "Mod", workspace.ModuleObject), generated())
	// Not an export layout: entries whose walk order is not the path order,
	// an upper-case extension, a directory named like a module.
	for _, rel := range []string{
		"Catalogs/Mod.bsl", "Catalogs/Mod-1.bsl", "Catalogs/mod.bsl", "Catalogs/Мод.bsl", "Catalogs/МОД.bsl",
		"Catalogs/x.BSL", "Catalogs/dir.bsl/Inner.bsl",
	} {
		write(base, rel, generated())
	}
	write(base, "Catalogs/y.bsl.txt", "Процедура НеМодуль()\n\t// маркер\n")
	for i := 0; i < 40; i++ {
		write(base, document(i), generated())
	}
	write(base, common("Особый_BOM"), bom+"Процедура СМеткой()\r\n\t// маркер\r\n\t"+bom+"маркер\r\nКонецПроцедуры\r\n")
	write(base, common("Особый_CR"), "Функция Возвраты()\r\r\n\tВозврат Истина;\r\r\r\n\tа = \"\r\"; // маркер\rвнутри\r\nКонецФункции")
	write(base, common("Особый_Кириллица"), "Процедура Кириллица()\n\tЀЁЂЃЄЅІЇЈЉЊЋЌЍЎЏ = ѐёђѓєѕіїјљњћќѝўџ;\n\tАБВГДЕЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯ = абвгдежзийклмнопрстуфхцчшщъыьэюя;\n\tЁЛКА ёлка Ёлка\nКонецПроцедуры\n")
	write(base, common("Особый_Пустой"), "")
	write(base, common("Особый_Латиница"), "Процедура Ärger()\n\tKelvin = \""+kelvin+"\"; // "+kelvin+"илограмм\n\tМаркер = \"Ä\"; // ä\nКонецПроцедуры\n")
	write(base, common("Особый_Битый"), "Процедура Битая()\n\tМаркер = \"\xD0\";\n\tТекст = \"\xFF\xFE\";\n\t\xD0\x9F\xD0 маркер\nКонецПроцедуры\n")
	write(base, common("Особый_Хвост"), "Процедура Хвост()\n\tмаркер\nКонецПроцедуры\n\n")
	write(base, common("Особый_Прочее"), "Процедура Прочее()\n\tСтрока = \"中文 ѡ ä ß "+replacement+"\"; // маркер\nКонецПроцедуры\n")

	write(addon, common("Расш_Сервис"), "Процедура Расш_Своя()\n\t// маркер\n\tмаркер\nКонецПроцедуры\n")
	for i := 0; i < 6; i++ {
		write(addon, document(i), generated())
	}
	for i := 0; i < 4; i++ {
		write(ext2, common(fmt.Sprintf("Модуль%d", i)), generated())
	}

	s := NewXMLSource(base)
	s.OtherComponents = func() []ComponentRoot {
		return []ComponentRoot{{Name: "addon", Dir: addon}, {Name: "ext2", Dir: ext2}}
	}
	return s
}

// sameSearch runs both scans and reports any difference; it returns the
// result, nil on an error or a difference. It is safe for concurrent use.
func sameSearch(t *testing.T, ctx context.Context, s *XMLSource, p SearchParams) *SearchResult {
	t.Helper()
	want, wantErr := oracleSearchCode(ctx, s, p)
	got, gotErr := s.SearchCode(ctx, p)
	if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
		t.Errorf("%+v: error %v, want %v", p, gotErr, wantErr)
		return nil
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v: result differs\n got: %+v\nwant: %+v", p, got, want)
		return nil
	}
	return got
}

// TestSearchCodeMatchesSequentialScan: the parallel scan answers byte for byte
// as the sequential scan it replaced: matches and their order, line, text,
// procedure, component, the limit, the count and the note.
func TestSearchCodeMatchesSequentialScan(t *testing.T) {
	s := searchCorpus(t)
	ctx := context.Background()

	plain := []string{
		"Процедура", "процедура", "ПРОЦЕДУРА", "маркер", "МАРКЕР", "Маркер", "ё", "Ё", "ЁЛКА",
		"Ѐ", "џ", "Ђ", "ЀЁЂЃЄЅІЇЈЉЊЋЌЍЎЏ", "абвгдежзийклмнопрстуфхцчшщъыьэюя", "k", kelvin, "ä", "Ä",
		"ВОЗВРАТ", "Возврат Истина", ";", " ", "Mixed", "mixed ascii", "\r", "Истина;\r", "\r\r",
		"\n", "маркер\nВозврат", replacement, "\xD0", bom, "КонецПроцедуры", "Нет такой строки",
		"ВЫБРАТЬ * ИЗ", "внутри", "中文", "SS",
	}
	regexes := []string{
		`Процедура\s+\p{L}+`, `^\s*Функция`, `^$`, `маркер\d+`, `Ё|Ѐ`, `\x{FFFD}`, `К.нец`,
		`^Процедура`, `Возврат`, `Mixed`, `(?s)Истина;.`, `\r`,
	}
	type query struct {
		text  string
		regex bool
	}
	var queries []query
	for _, q := range plain {
		queries = append(queries, query{q, false})
	}
	for _, q := range regexes {
		queries = append(queries, query{q, true})
	}

	var cases []SearchParams
	for _, q := range queries {
		for _, ignoreCase := range []bool{false, true} {
			for _, total := range []bool{false, true} {
				cases = append(cases, SearchParams{Query: q.text, Regex: q.regex, IgnoreCase: ignoreCase, Total: total})
			}
		}
	}
	// The limit falls inside a module, between modules and across roots.
	for _, p := range []SearchParams{
		{Query: "процедура", IgnoreCase: true},
		{Query: "маркер", IgnoreCase: true},
		{Query: "Возврат"},
		{Query: `^$`, Regex: true},
		{Query: `маркер`, Regex: true, IgnoreCase: true},
	} {
		for _, limit := range []int{1, 2, 3, 4, 6, 9} {
			for _, total := range []bool{false, true} {
				p.MaxResults, p.Total = limit, total
				cases = append(cases, p)
			}
		}
	}
	for _, scope := range []string{
		"CommonModules", "addon", "addon/", "Addon/CommonModules", "ext2", "catalogs/mod",
		`CommonModules\Особый`, "documents/док0", "нет-такого",
	} {
		for _, p := range []SearchParams{{Query: "маркер", IgnoreCase: true}, {Query: "Процедура"}} {
			for _, total := range []bool{false, true} {
				p.Scope, p.MaxResults, p.Total = scope, 5, total
				cases = append(cases, p)
			}
		}
	}
	// The limit is exceeded inside the last module with matches: nothing
	// after it would set Truncated.
	for _, scope := range []string{"Расш_Сервис", "Особый_BOM", "Особый_Кириллица"} {
		for _, p := range []SearchParams{{Query: "маркер", IgnoreCase: true}, {Query: "ё", IgnoreCase: true}} {
			for _, total := range []bool{false, true} {
				p.Scope, p.MaxResults, p.Total = scope, 1, total
				cases = append(cases, p)
			}
		}
	}

	// Several searches at once: faster on Windows, where opening files and
	// directories dominates, and SearchCode is called concurrently by a server.
	var matched, truncated atomic.Int64
	next := make(chan SearchParams)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range next {
				// A blank query is an error in both, compared by sameSearch.
				if res := sameSearch(t, ctx, s, p); res != nil {
					if len(res.Matches) > 0 {
						matched.Add(1)
					}
					if res.Truncated {
						truncated.Add(1)
					}
				}
			}
		}()
	}
	for _, p := range cases {
		next <- p
	}
	close(next)
	wg.Wait()
	// Guard against a corpus that exercises nothing.
	if matched.Load() < int64(len(cases)/2) || truncated.Load() < 40 {
		t.Errorf("weak corpus: %d of %d cases matched, %d truncated", matched.Load(), len(cases), truncated.Load())
	}
}

// TestSearchCodeErrorsMatchSequentialScan: an error surfaces exactly when the
// sequential scan reached it before the limit stopped the scan.
func TestSearchCodeErrorsMatchSequentialScan(t *testing.T) {
	ctx := context.Background()
	s := searchCorpus(t)
	broken := filepath.Join(s.root, filepath.FromSlash(workspace.DumpModulePath("Document", "Док20", workspace.ModuleObject)))
	readErr := errors.New("read failed")
	s.readFile = func(name string) ([]byte, error) {
		if name == broken {
			return nil, readErr
		}
		return os.ReadFile(name)
	}
	for _, p := range []SearchParams{
		{Query: "маркер", IgnoreCase: true, MaxResults: 1},
		{Query: "маркер", IgnoreCase: true, MaxResults: 1, Total: true},
		{Query: "маркер", IgnoreCase: true, MaxResults: 1000},
		{Query: "маркер", IgnoreCase: true, Scope: "documents", MaxResults: 3},
		{Query: "маркер", IgnoreCase: true, Scope: "documents", MaxResults: 200},
		{Query: "Нет такой строки"},
		{Query: "маркер", Scope: "Док19"},
		{Query: "маркер", Scope: "Док20"},
	} {
		sameSearch(t, ctx, s, p)
	}
	if _, err := s.SearchCode(ctx, SearchParams{Query: "Нет такой строки"}); !errors.Is(err, readErr) {
		t.Errorf("read error = %v, want %v", err, readErr)
	}

	// A missing extension root fails the walk where the sequential scan
	// reached it: after the first root, unless the limit stopped it there.
	s = searchCorpus(t)
	addon := s.otherComponents()[0]
	gone := filepath.Join(t.TempDir(), "gone")
	s.OtherComponents = func() []ComponentRoot {
		return []ComponentRoot{addon, {Name: "gone", Dir: gone}}
	}
	for _, p := range []SearchParams{
		{Query: "маркер", MaxResults: 1},
		{Query: "маркер", MaxResults: 1, Total: true},
		{Query: "маркер"},
		{Query: "Нет такой строки"},
		{Query: "маркер", Scope: "gone"},
	} {
		sameSearch(t, ctx, s, p)
	}

	for _, p := range []SearchParams{
		{Query: "  "},
		{Query: "[", Regex: true},
	} {
		sameSearch(t, ctx, s, p)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.SearchCode(cancelled, SearchParams{Query: "маркер"}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled search: err = %v, want context.Canceled", err)
	}
}

// TestFoldLowerEqualsToLower: for every rune foldLower either lowers it as
// strings.ToLower does, byte for byte, or reports the text as one it cannot
// lower in place; it never gets a rune wrong.
func TestFoldLowerEqualsToLower(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		s := "Ж" + string(r) + "q"
		got, ok := foldLower(nil, []byte(s))
		inTable := r < utf8.RuneSelf || (r >= 0x400 && r <= 0x45F)
		switch {
		case inTable || unicode.ToLower(r) == r:
			if !ok || string(got) != strings.ToLower(s) {
				t.Fatalf("U+%04X: foldLower = %q, %v; want %q, true", r, got, ok, strings.ToLower(s))
			}
		case ok:
			t.Fatalf("U+%04X: lowered by ToLower to U+%04X but not reported", r, unicode.ToLower(r))
		}
	}

	for _, tc := range []struct {
		name string
		text string
		ok   bool
	}{
		{"cyrillic table", "ЀЏАЯабяѐџ Ёё Ђђ", true},
		{"ascii", "AZaz09[]`{}@", true},
		{"lower outside table", "ѡ ä ß 中文 " + replacement + " 😀", true},
		{"latin capital", "Ärger", false},
		{"kelvin sign", kelvin, false},
		{"dotted capital I", string(rune(0x0130)), false},
		{"cyrillic omega", string(rune(0x0460)), false},
		{"cyrillic ghe with upturn", string(rune(0x0490)), false},
		{"greek sigma", string(rune(0x03A3)), false},
		{"titlecase dz", string(rune(0x01C5)), false},
		{"fullwidth A", string(rune(0xFF21)), false},
		{"deseret", "\U00010400", false},
		{"lone D0 at end", "абв\xD0", false},
		{"D0 before ASCII", "\xD0a", false},
		{"D1 before ASCII", "\xD1 ", false},
		{"overlong", "\xC0\x80", false},
		{"surrogate", "\xED\xA0\x80", false},
		{"invalid lead", "\xFF", false},
		{"truncated three bytes", "\xE4\xB8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := foldLower(nil, []byte(tc.text))
			if ok != tc.ok {
				t.Fatalf("foldLower(%q) ok = %v, want %v", tc.text, ok, tc.ok)
			}
			if ok && string(got) != strings.ToLower(tc.text) {
				t.Fatalf("foldLower(%q) = %q, want %q", tc.text, got, strings.ToLower(tc.text))
			}
		})
	}

	// Random texts over the table, ASCII, other runes and broken bytes: a text
	// reported as lowered equals strings.ToLower, and the buffer is reused.
	alphabet := []string{"А", "я", "Ё", "ё", "Ѐ", "џ", "Ђ", "Z", "z", "\r", "\n", " ", "ä", "Ä", kelvin, "中", "\xD0", "\xD1", "\xFF", string(rune(0x0460)), "ѡ"}
	rng := rand.New(rand.NewPCG(3, 4))
	var buf []byte
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		for n := rng.IntN(12); n > 0; n-- {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		s := b.String()
		var ok bool
		buf, ok = foldLower(buf, []byte(s))
		if ok && string(buf) != strings.ToLower(s) {
			t.Fatalf("foldLower(%q) = %q, want %q", s, buf, strings.ToLower(s))
		}
	}
}

// TestMayDeclareRoutineCoversRoutineDecl: the cheap check never turns down a
// line routineDecl accepts, whatever its first rune or indentation.
func TestMayDeclareRoutineCoversRoutineDecl(t *testing.T) {
	tails := []string{"роцедура Имя()", "ункция Имя()", "rocedure Name()", "unction Name()"}
	for r := rune(0); r <= 0xFFFF; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		for _, tail := range tails {
			line := string(r) + tail
			if declaredRoutine(line) != "" && !mayDeclareRoutine([]byte(line)) {
				t.Fatalf("%q declares a routine but mayDeclareRoutine says no", line)
			}
		}
	}
	for c := 0; c < utf8.RuneSelf; c++ {
		for _, kw := range []string{"Процедура", "процедура", "ФУНКЦИЯ", "Function", "procedure"} {
			line := strings.Repeat(string(rune(c)), 2) + kw + " Имя()"
			if declaredRoutine(line) != "" && !mayDeclareRoutine([]byte(line)) {
				t.Fatalf("%q declares a routine but mayDeclareRoutine says no", line)
			}
		}
	}
	for _, tc := range []struct {
		line string
		want bool
	}{
		{"Процедура А()", true},
		{"\t \fфункция Б()", true},
		{"PROCEDURE C()", true},
		{"// Процедура", false},
		{"Возврат", false},
		{"", false},
		{"   ", false},
		{"\xD0", false},
	} {
		if got := mayDeclareRoutine([]byte(tc.line)); got != tc.want {
			t.Errorf("mayDeclareRoutine(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

// TestRealDumpSearchCodeMatchesSequentialScan compares the two scans on a real
// export (ONEC_REAL_DUMP) and logs how long each took.
func TestRealDumpSearchCodeMatchesSequentialScan(t *testing.T) {
	root := os.Getenv("ONEC_REAL_DUMP")
	if root == "" {
		t.Skip("set ONEC_REAL_DUMP to a 1C XML export directory to run this")
	}
	s := NewXMLSource(root)
	ctx := context.Background()
	for _, p := range []SearchParams{
		{Query: "НетТакойСтрокиНигде_7f3a"},
		{Query: "ВидыОперацийРеализацияТоваров", IgnoreCase: true},
		{Query: "Процедура", MaxResults: 50},
		{Query: "ОбщегоНазначения.СообщитьПользователю", IgnoreCase: true, Total: true},
		{Query: `Процедура\s+ОбработкаПроведения`, Regex: true, Total: true},
	} {
		start := time.Now()
		want, wantErr := oracleSearchCode(ctx, s, p)
		oldTime := time.Since(start)
		start = time.Now()
		got, gotErr := s.SearchCode(ctx, p)
		newTime := time.Since(start)
		if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || !reflect.DeepEqual(got, want) {
			t.Errorf("%+v: results differ (errors %v / %v)", p, gotErr, wantErr)
			continue
		}
		t.Logf("%+v: shown=%d total=%d sequential=%v parallel=%v", p, got.Shown, got.TotalMatches, oldTime.Round(time.Millisecond), newTime.Round(time.Millisecond))
	}
}
