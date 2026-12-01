package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// контрактыЗаписи: the write tools exist only under --tools=write, so they are
// pinned apart from контрактыИнструментов, with the same strictness: exact
// required inputs and outputs, typed input fields.
var контрактыЗаписи = []контрактИнструмента{
	{
		имя:              "create_object",
		входОбязательные: []string{"type", "ref"},
		входПоля: map[string]string{"base": "string", "type": "string", "ref": "string", "attributes": "object",
			"tabular_sections": "object", "mode": "string", "dry_run": "boolean", "is_folder": "boolean",
			"movements": "string", "based_on": "object", "fill_data": "object", "copy_from": "object",
			"fill_accounts": "boolean", "tag": "string"},
	},
	{
		имя:              "update_object",
		входОбязательные: []string{"type", "ref"},
		входПоля: map[string]string{"base": "string", "type": "string", "ref": "string", "attributes": "object",
			"tabular_sections": "object", "mode": "string", "dry_run": "boolean", "movements": "string",
			"fill_accounts": "boolean"},
	},
	{
		имя:              "post_document",
		входОбязательные: []string{"type", "ref"},
		входПоля: map[string]string{"base": "string", "type": "string", "ref": "string", "dry_run": "boolean",
			"movements": "string"},
	},
	{
		имя:              "unpost_document",
		входОбязательные: []string{"type", "ref"},
		входПоля: map[string]string{"base": "string", "type": "string", "ref": "string", "dry_run": "boolean",
			"movements": "string"},
	},
	{
		имя:              "set_deletion_mark",
		входОбязательные: []string{"type", "ref", "value"},
		входПоля: map[string]string{"base": "string", "type": "string", "ref": "string", "value": "boolean",
			"dry_run": "boolean"},
	},
	{
		имя:              "set_constant",
		входОбязательные: []string{"name", "value"},
		входПоля:         map[string]string{"base": "string", "name": "string", "dry_run": "boolean"},
	},
	{
		имя:              "write_register_record",
		входОбязательные: []string{"type"},
		входПоля: map[string]string{"base": "string", "type": "string", "period": "string", "dimensions": "object",
			"resources": "object", "attributes": "object", "dry_run": "boolean"},
	},
	{
		имя:              "delete_register_record",
		входОбязательные: []string{"type"},
		входПоля: map[string]string{"base": "string", "type": "string", "period": "string", "dimensions": "object",
			"dry_run": "boolean"},
	},
	{
		имя:               "read_object",
		входОбязательные:  []string{"type", "ref"},
		входПоля:          map[string]string{"base": "string", "type": "string", "ref": "string"},
		выходОбязательные: []string{"base", "type", "ref"},
	},
	{
		имя:               "write_batch",
		входОбязательные:  []string{"actions"},
		входПоля:          map[string]string{"base": "string", "actions": "array", "dry_run": "boolean", "tag": "string"},
		выходОбязательные: []string{"base", "ok", "written", "dry_run", "results"},
	},
	{
		имя:               "list_created",
		входПоля:          map[string]string{"base": "string", "tag": "string", "since": "string"},
		выходОбязательные: []string{"base", "items"},
	},
	{
		имя:               "cleanup_created",
		входОбязательные:  []string{"tag"},
		входПоля:          map[string]string{"base": "string", "tag": "string", "dry_run": "boolean"},
		выходОбязательные: []string{"base", "ok", "dry_run", "items"},
	},
	{
		имя:               "run_scheduled_job",
		входОбязательные:  []string{"name"},
		входПоля:          map[string]string{"base": "string", "name": "string", "wait_seconds": "integer"},
		выходОбязательные: []string{"base", "name", "job_id", "state"},
	},
	{
		имя:               "scheduled_job_status",
		входОбязательные:  []string{"job_id"},
		входПоля:          map[string]string{"base": "string", "job_id": "string"},
		выходОбязательные: []string{"base", "name", "job_id", "state"},
	},
	{
		имя:               "set_scheduled_job",
		входОбязательные:  []string{"name"},
		входПоля:          map[string]string{"base": "string", "name": "string", "use": "boolean", "period_seconds": "integer"},
		выходОбязательные: []string{"base", "name", "use"},
	},
}

// выходЗаписиОбязательные is the answer shape the write actions share; a
// contract with its own выходОбязательные (reads, batch, jobs) overrides it.
var выходЗаписиОбязательные = []string{"base", "ok", "written", "dry_run"}

// fakeWriteService stands in for the MCPЗапись extension: it records each call
// and answers with the body the test sets for the path.
type fakeWriteService struct {
	mu      sync.Mutex
	paths   []string
	bodies  []map[string]any
	headers []http.Header
	users   []string
	answer  map[string]any
}

// fakeWriteRoot is the published root of the fake service, as in a real
// bases file of the write profile.
const fakeWriteRoot = "/base/hs/mcp-write"

func newFakeWriteService(t *testing.T) (*fakeWriteService, *httptest.Server) {
	t.Helper()
	f := &fakeWriteService{answer: map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		user, _, _ := r.BasicAuth()
		f.mu.Lock()
		path := strings.TrimPrefix(r.URL.Path, fakeWriteRoot)
		f.paths = append(f.paths, path)
		f.bodies = append(f.bodies, body)
		f.headers = append(f.headers, r.Header.Clone())
		f.users = append(f.users, user)
		answer := f.answer[path]
		f.mu.Unlock()
		if answer == nil {
			answer = map[string]any{"ok": true, "written": true, "dry_run": false}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeWriteService) last(t *testing.T) (string, map[string]any, http.Header, string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) == 0 {
		t.Fatal("the write service was not called")
	}
	i := len(f.paths) - 1
	return f.paths[i], f.bodies[i], f.headers[i], f.users[i]
}

func (f *fakeWriteService) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.paths)
}

func writeOptions(baseURL string) options {
	return options{toolsProfile: profileWrite, baseURL: baseURL, user: "агент"}
}

func callWrite(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, writeOutput) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var out writeOutput
	if res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s: decode output: %v", name, err)
		}
	}
	return res, out
}

// TestWriteProfileSurface: the write server registers server_info, the base
// switching and the write tools, nothing else, in live and offline start.
func TestWriteProfileSurface(t *testing.T) {
	want := append([]string{"server_info", "list_bases", "set_base"}, writeToolNames...)
	sort.Strings(want)
	for _, v := range []struct {
		name string
		opts options
	}{
		{"live", writeOptions("http://localhost/base/hs/mcp-write")},
		{"no-base", options{toolsProfile: profileWrite}},
		{"with-projects-root", options{toolsProfile: profileWrite, projectsRoot: t.TempDir()}},
	} {
		t.Run(v.name, func(t *testing.T) {
			got := registeredToolNames(t, v.opts)
			if !slices.Equal(got, want) {
				t.Errorf("tools = %v, want %v", got, want)
			}
		})
	}
}

// TestWriteToolsNotInReadProfiles: full and core never expose a write tool.
func TestWriteToolsNotInReadProfiles(t *testing.T) {
	for _, режим := range []режимИнструмента{режимОффлайн, режимLive} {
		for _, профиль := range []toolsProfile{profileFull, profileCore} {
			for _, имя := range registeredToolNames(t, optionsFor(t, режим, профиль, реестрОткрыт)) {
				if slices.Contains(writeToolNames, имя) {
					t.Errorf("profile %s registers write tool %q", профиль, имя)
				}
			}
		}
	}
}

// TestКонтрактИнструментовЗаписи pins input and output schemas of the write tools.
func TestКонтрактИнструментовЗаписи(t *testing.T) {
	список, err := сессияКлиента(t, writeOptions("http://localhost/base/hs/mcp-write")).
		ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	объявленные := map[string]*mcp.Tool{}
	for _, инструмент := range список.Tools {
		объявленные[инструмент.Name] = инструмент
	}
	if len(контрактыЗаписи) != len(writeToolNames) {
		t.Fatalf("контрактов %d, инструментов записи %d", len(контрактыЗаписи), len(writeToolNames))
	}
	for _, контракт := range контрактыЗаписи {
		инструмент := объявленные[контракт.имя]
		if инструмент == nil {
			t.Errorf("%s не зарегистрирован", контракт.имя)
			continue
		}
		обязательные, поля := схемаЗаписи(t, инструмент.InputSchema)
		сверитьОбязательные(t, "вход", контракт.имя, контракт.входОбязательные, обязательные)
		for имя, тип := range контракт.входПоля {
			тело, есть := поля[имя]
			if !есть {
				t.Errorf("%s: нет входного поля %q", контракт.имя, имя)
				continue
			}
			if фактический := типПоля(t, тело); фактический != тип {
				t.Errorf("%s: входное поле %q: тип %q, ожидается %q", контракт.имя, имя, фактический, тип)
			}
		}
		if инструмент.OutputSchema == nil {
			t.Fatalf("%s: нет выходной схемы", контракт.имя)
		}
		выходОбязательные, _ := схемаЗаписи(t, инструмент.OutputSchema)
		ожидаемыйВыход := выходЗаписиОбязательные
		if контракт.выходОбязательные != nil {
			ожидаемыйВыход = контракт.выходОбязательные
		}
		сверитьОбязательные(t, "выход", контракт.имя, ожидаемыйВыход, выходОбязательные)
		if len([]rune(инструмент.Description)) < 40 {
			t.Errorf("%s: короткое описание", контракт.имя)
		}
	}
}

// TestWriteDryRunToolNames: a write tool is in writeDryRunToolNames (and gets
// "dry_run=true first" in the instructions) exactly when its input has dry_run.
func TestWriteDryRunToolNames(t *testing.T) {
	список, err := сессияКлиента(t, writeOptions("http://localhost/base/hs/mcp-write")).
		ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, инструмент := range список.Tools {
		if !slices.Contains(writeToolNames, инструмент.Name) {
			continue
		}
		_, поля := схемаЗаписи(t, инструмент.InputSchema)
		_, естьDryRun := поля["dry_run"]
		if вСписке := slices.Contains(writeDryRunToolNames, инструмент.Name); вСписке != естьDryRun {
			t.Errorf("%s: dry_run во входе %v, в writeDryRunToolNames %v", инструмент.Name, естьDryRun, вСписке)
		}
	}
}

// TestCleanupCreatedRequiresTag: cleanup without tag never reaches the
// extension (it would refuse it with 400 anyway).
func TestCleanupCreatedRequiresTag(t *testing.T) {
	f, srv := newFakeWriteService(t)
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "cleanup_created",
		Arguments: map[string]any{"dry_run": true}})
	if err == nil && !res.IsError {
		t.Fatalf("cleanup without tag must be refused: %s", contentText(res))
	}
	if f.count() != 0 {
		t.Errorf("the service was called %d times", f.count())
	}
}

// TestSetScheduledJobRefusesEmptyChange: neither use nor period_seconds is a
// tool error before any request.
func TestSetScheduledJobRefusesEmptyChange(t *testing.T) {
	f, srv := newFakeWriteService(t)
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "set_scheduled_job",
		Arguments: map[string]any{"name": "Задание"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(contentText(res), "use или period_seconds") {
		t.Errorf("want a refusal naming use and period_seconds, got %s", contentText(res))
	}
	if f.count() != 0 {
		t.Errorf("the service was called %d times", f.count())
	}
}

// схемаЗаписи is разобратьСхему without typing every field: a value of any JSON
// type (set_constant.value, number, code) has the boolean schema true, which
// типПоля cannot read and the contract does not pin.
func схемаЗаписи(t *testing.T, схема any) (map[string]bool, map[string]json.RawMessage) {
	t.Helper()
	сырая, err := json.Marshal(схема)
	if err != nil {
		t.Fatal(err)
	}
	var разобранная struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(сырая, &разобранная); err != nil {
		t.Fatal(err)
	}
	обязательные := map[string]bool{}
	for _, поле := range разобранная.Required {
		обязательные[поле] = true
	}
	return обязательные, разобранная.Properties
}

// TestWriteToolsPostBodyToTheirAction: each tool posts to its path, with the
// input minus base as the body, basic auth and the error envelope header.
func TestWriteToolsPostBodyToTheirAction(t *testing.T) {
	f, srv := newFakeWriteService(t)
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))
	ref := "6f1c3e9a-1111-4222-8333-944455556666"
	for _, tc := range []struct {
		tool string
		args map[string]any
		path string
		body map[string]any
	}{
		{"create_object", map[string]any{"type": "Справочник.Контрагенты", "ref": ref,
			"attributes": map[string]any{"Наименование": "Ромашка"}, "dry_run": true},
			"/create", map[string]any{"type": "Справочник.Контрагенты", "ref": ref,
				"attributes": map[string]any{"Наименование": "Ромашка"}, "dry_run": true}},
		{"update_object", map[string]any{"type": "Документ.Заказ", "ref": ref, "mode": "post",
			"tabular_sections": map[string]any{"Товары": []any{map[string]any{"Количество": 2}}}},
			"/update", map[string]any{"type": "Документ.Заказ", "ref": ref, "mode": "post",
				"tabular_sections": map[string]any{"Товары": []any{map[string]any{"Количество": float64(2)}}}}},
		{"create_object", map[string]any{"type": "Справочник.Номенклатура", "ref": ref, "is_folder": true,
			"attributes": map[string]any{"Родитель": map[string]any{"type": "Справочник.Номенклатура", "name": "Услуги"}}},
			"/create", map[string]any{"type": "Справочник.Номенклатура", "ref": ref,
				"attributes": map[string]any{"Родитель": map[string]any{"type": "Справочник.Номенклатура", "name": "Услуги"}},
				"is_folder":  true}},
		{"update_object", map[string]any{"type": "Документ.Заказ", "ref": ref, "movements": "full"},
			"/update", map[string]any{"type": "Документ.Заказ", "ref": ref, "movements": "full"}},
		{"post_document", map[string]any{"type": "Документ.Заказ", "ref": ref},
			"/post", map[string]any{"type": "Документ.Заказ", "ref": ref}},
		{"post_document", map[string]any{"type": "Документ.Заказ", "ref": ref, "movements": "none"},
			"/post", map[string]any{"type": "Документ.Заказ", "ref": ref, "movements": "none"}},
		{"unpost_document", map[string]any{"type": "Документ.Заказ", "ref": ref, "movements": "compact"},
			"/unpost", map[string]any{"type": "Документ.Заказ", "ref": ref, "movements": "compact"}},
		{"unpost_document", map[string]any{"type": "Документ.Заказ", "ref": ref, "dry_run": true},
			"/unpost", map[string]any{"type": "Документ.Заказ", "ref": ref, "dry_run": true}},
		{"set_deletion_mark", map[string]any{"type": "Документ.Заказ", "ref": ref, "value": false},
			"/deletion-mark", map[string]any{"type": "Документ.Заказ", "ref": ref, "value": false}},
		{"set_constant", map[string]any{"name": "ЗаголовокСистемы", "value": nil},
			"/constant", map[string]any{"name": "ЗаголовокСистемы", "value": nil}},
		{"write_register_record", map[string]any{"type": "РегистрСведений.Курсы", "period": "2026-10-27",
			"dimensions": map[string]any{"Валюта": map[string]any{"type": "Справочник.Валюты", "ref": ref}},
			"resources":  map[string]any{"Курс": 95.5}},
			"/register-write", map[string]any{"type": "РегистрСведений.Курсы", "period": "2026-10-27",
				"dimensions": map[string]any{"Валюта": map[string]any{"type": "Справочник.Валюты", "ref": ref}},
				"resources":  map[string]any{"Курс": 95.5}}},
		{"delete_register_record", map[string]any{"type": "РегистрСведений.Курсы", "period": "2026-10-27"},
			"/register-delete", map[string]any{"type": "РегистрСведений.Курсы", "period": "2026-10-27"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			res, out := callWrite(t, cs, tc.tool, tc.args)
			if res.IsError {
				t.Fatalf("tool error: %s", contentText(res))
			}
			path, body, header, user := f.last(t)
			if path != tc.path {
				t.Errorf("path = %s, want %s", path, tc.path)
			}
			gotBody, _ := json.Marshal(body)
			wantBody, _ := json.Marshal(tc.body)
			if string(gotBody) != string(wantBody) {
				t.Errorf("body = %s, want %s", gotBody, wantBody)
			}
			if header.Get("X-MCP-Errors") != "envelope" {
				t.Errorf("no error envelope header")
			}
			if user != "агент" {
				t.Errorf("basic auth user = %q", user)
			}
			if out.Base != "default" || !out.OK {
				t.Errorf("output = %+v", out)
			}
		})
	}
}

// TestWriteWave2ToolsPostBodyToTheirAction: the second-wave tools and the new
// create fields reach their paths with the keys the extension reads; a field
// that is not sent stays out of the body (fill_accounts=false is sent).
func TestWriteWave2ToolsPostBodyToTheirAction(t *testing.T) {
	f, srv := newFakeWriteService(t)
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))
	ref := "6f1c3e9a-1111-4222-8333-944455556666"
	basis := map[string]any{"type": "Документ.СчетНаОплатуПокупателю", "ref": "0a0b0c0d-1111-4222-8333-944455556666"}
	createAction := map[string]any{"action": "create", "type": "Справочник.Контрагенты", "ref": ref,
		"attributes": map[string]any{"Наименование": "Ромашка"}}
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
		path string
		body map[string]any
	}{
		{"create based_on", "create_object", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref,
			"based_on": basis, "tag": "tl843", "dry_run": true},
			"/create", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref, "dry_run": true,
				"based_on": basis, "tag": "tl843"}},
		{"create fill_data", "create_object", map[string]any{"type": "Документ.ПоступлениеТоваровУслуг", "ref": ref,
			"fill_data":     map[string]any{"ВидОперации": map[string]any{"type": "Перечисление.ВидыОперацийПоступлениеТоваровУслуг", "value": "Услуги"}},
			"fill_accounts": false},
			"/create", map[string]any{"type": "Документ.ПоступлениеТоваровУслуг", "ref": ref,
				"fill_data":     map[string]any{"ВидОперации": map[string]any{"type": "Перечисление.ВидыОперацийПоступлениеТоваровУслуг", "value": "Услуги"}},
				"fill_accounts": false}},
		{"create based_on by code", "create_object", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref,
			"based_on": map[string]any{"type": "Документ.СчетНаОплатуПокупателю", "code": "00БП-000001"}},
			"/create", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref,
				"based_on": map[string]any{"type": "Документ.СчетНаОплатуПокупателю", "code": "00БП-000001"}}},
		{"create copy_from by name and owner", "create_object", map[string]any{"type": "Справочник.ДоговорыКонтрагентов", "ref": ref,
			"copy_from": map[string]any{"type": "Справочник.ДоговорыКонтрагентов", "name": "Основной",
				"owner": map[string]any{"type": "Справочник.Контрагенты", "code": 15}}},
			"/create", map[string]any{"type": "Справочник.ДоговорыКонтрагентов", "ref": ref,
				"copy_from": map[string]any{"type": "Справочник.ДоговорыКонтрагентов", "name": "Основной",
					"owner": map[string]any{"type": "Справочник.Контрагенты", "code": float64(15)}}}},
		{"create copy_from predefined", "create_object", map[string]any{"type": "Справочник.ВидыНоменклатуры", "ref": ref,
			"copy_from": map[string]any{"type": "Справочник.ВидыНоменклатуры", "predefined": "Услуги"}},
			"/create", map[string]any{"type": "Справочник.ВидыНоменклатуры", "ref": ref,
				"copy_from": map[string]any{"type": "Справочник.ВидыНоменклатуры", "predefined": "Услуги"}}},
		{"create copy_from", "create_object", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref,
			"copy_from": basis},
			"/create", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref, "copy_from": basis}},
		{"update fill_accounts", "update_object", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref,
			"fill_accounts": true},
			"/update", map[string]any{"type": "Документ.РеализацияТоваровУслуг", "ref": ref, "fill_accounts": true}},
		{"read", "read_object", map[string]any{"type": "Документ.Заказ", "ref": ref, "base": "default"},
			"/read", map[string]any{"type": "Документ.Заказ", "ref": ref}},
		{"batch", "write_batch", map[string]any{"actions": []any{createAction,
			map[string]any{"action": "post", "type": "Документ.Заказ", "ref": ref}}, "dry_run": true, "tag": "tl843"},
			"/batch", map[string]any{"actions": []any{createAction,
				map[string]any{"action": "post", "type": "Документ.Заказ", "ref": ref}}, "dry_run": true, "tag": "tl843"}},
		{"created all", "list_created", map[string]any{},
			"/created", map[string]any{}},
		{"created by tag", "list_created", map[string]any{"tag": "tl843", "since": "2026-12-01"},
			"/created", map[string]any{"tag": "tl843", "since": "2026-12-01"}},
		{"cleanup", "cleanup_created", map[string]any{"tag": "tl843", "dry_run": true},
			"/cleanup", map[string]any{"tag": "tl843", "dry_run": true}},
		{"job run default wait", "run_scheduled_job", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию"},
			"/job-run", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию"}},
		{"job run wait", "run_scheduled_job", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию", "wait_seconds": 120},
			"/job-run", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию", "wait_seconds": float64(120)}},
		{"job status", "scheduled_job_status", map[string]any{"job_id": "b1"},
			"/job-status", map[string]any{"job_id": "b1"}},
		{"job set off", "set_scheduled_job", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию", "use": false},
			"/job-set", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию", "use": false}},
		{"job set period", "set_scheduled_job", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию", "period_seconds": 3600},
			"/job-set", map[string]any{"name": "кубик_адаптация_ВыпискиПоРасписанию", "period_seconds": float64(3600)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError {
				t.Fatalf("tool error: %s", contentText(res))
			}
			path, body, _, _ := f.last(t)
			if path != tc.path {
				t.Errorf("path = %s, want %s", path, tc.path)
			}
			gotBody, _ := json.Marshal(body)
			wantBody, _ := json.Marshal(tc.body)
			if string(gotBody) != string(wantBody) {
				t.Errorf("body = %s, want %s", gotBody, wantBody)
			}
			if out, _ := res.StructuredContent.(map[string]any); out["base"] != "default" {
				t.Errorf("output = %v", res.StructuredContent)
			}
		})
	}
}

// TestWriteWave2ToolsPassTheAnswerThrough: the answers of the read, batch,
// cleanup and job actions reach the agent in their own shapes.
func TestWriteWave2ToolsPassTheAnswerThrough(t *testing.T) {
	f, srv := newFakeWriteService(t)
	f.answer["/read"] = map[string]any{"type": "Документ.Заказ", "ref": "r1", "presentation": "Заказ 1",
		"deletion_mark": false, "number": "00-1", "date": "2026-12-01T10:00:00", "posted": true,
		"attributes":       map[string]any{"Контрагент": map[string]any{"type": "Справочник.Контрагенты", "ref": "r2"}},
		"tabular_sections": map[string]any{"Товары": []any{map[string]any{"Количество": 2}}}}
	f.answer["/batch"] = map[string]any{"ok": false, "written": false, "dry_run": false, "failed_index": 1,
		"results": []any{map[string]any{"type": "Справочник.Контрагенты", "ref": "r2", "ok": true},
			map[string]any{"ok": false, "written": false, "error": map[string]any{
				"status": 404, "code": "not_found", "message": "Объект Документ.Заказ со ссылкой r9 не найден."}}}}
	f.answer["/created"] = map[string]any{"items": []any{map[string]any{"type": "Справочник.Контрагенты", "ref": "r2",
		"presentation": "Ромашка", "tag": "tl843", "created": "2026-12-01T10:00:00", "deletion_mark": false},
		map[string]any{"type": "Документ.Заказ", "ref": "r3", "presentation": "<объект удален>", "tag": "tl843",
			"created": "2026-12-01T10:05:00", "deletion_mark": nil}}}
	f.answer["/cleanup"] = map[string]any{"ok": false, "dry_run": true, "items": []any{
		map[string]any{"type": "Справочник.Контрагенты", "ref": "r2", "presentation": "Ромашка", "deletion_mark": true, "ok": true},
		map[string]any{"type": "Документ.Заказ", "ref": "r1", "deletion_mark": false, "ok": false, "error": "Объект заблокирован"}}}
	f.answer["/job-run"] = map[string]any{"name": "Задание", "job_id": "b1", "state": "Активно",
		"messages": []any{map[string]any{"text": "Загружено 3 выписки"}}, "error": nil, "started": "2026-12-01T10:00:00", "finished": nil}
	f.answer["/job-status"] = map[string]any{"name": "Задание", "job_id": "b1", "state": "Завершено",
		"messages": []any{}, "error": "", "started": "2026-12-01T10:00:00", "finished": "2026-12-01T10:00:40"}
	f.answer["/job-set"] = map[string]any{"name": "Задание", "use": false, "period_seconds": 3600}
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))

	for _, tc := range []struct {
		tool  string
		args  map[string]any
		check func(t *testing.T, raw []byte)
	}{
		{"read_object", map[string]any{"type": "Документ.Заказ", "ref": "r1"}, func(t *testing.T, raw []byte) {
			var out readOutput
			_ = json.Unmarshal(raw, &out)
			if out.Base != "default" || out.Posted == nil || !*out.Posted || out.Number != "00-1" ||
				len(out.TabularSections["Товары"]) != 1 || out.Attributes["Контрагент"] == nil {
				t.Errorf("read output = %s", raw)
			}
		}},
		{"write_batch", map[string]any{"actions": []any{map[string]any{"action": "create"}}}, func(t *testing.T, raw []byte) {
			var out batchOutput
			_ = json.Unmarshal(raw, &out)
			failed, _ := out.Results[len(out.Results)-1]["error"].(map[string]any)
			if out.OK || out.FailedIndex == nil || *out.FailedIndex != 1 || len(out.Results) != 2 || failed["code"] != "not_found" {
				t.Errorf("batch output = %s", raw)
			}
		}},
		{"list_created", map[string]any{"tag": "tl843"}, func(t *testing.T, raw []byte) {
			var out createdOutput
			_ = json.Unmarshal(raw, &out)
			if len(out.Items) != 2 || out.Items[0].Tag != "tl843" || out.Items[0].Created == "" ||
				out.Items[0].DeletionMark == nil || *out.Items[0].DeletionMark || out.Items[1].DeletionMark != nil {
				t.Errorf("created output = %s", raw)
			}
		}},
		{"cleanup_created", map[string]any{"tag": "tl843", "dry_run": true}, func(t *testing.T, raw []byte) {
			var out cleanupOutput
			_ = json.Unmarshal(raw, &out)
			if out.OK || !out.DryRun || len(out.Items) != 2 || !out.Items[0].DeletionMark || out.Items[1].Error == "" {
				t.Errorf("cleanup output = %s", raw)
			}
		}},
		{"run_scheduled_job", map[string]any{"name": "Задание"}, func(t *testing.T, raw []byte) {
			var out jobOutput
			_ = json.Unmarshal(raw, &out)
			if out.JobID != "b1" || out.State != "Активно" || len(out.Messages) != 1 || out.Finished != "" {
				t.Errorf("job output = %s", raw)
			}
		}},
		{"scheduled_job_status", map[string]any{"job_id": "b1"}, func(t *testing.T, raw []byte) {
			var out jobOutput
			_ = json.Unmarshal(raw, &out)
			if out.Base != "default" || out.Name != "Задание" || out.State != "Завершено" || out.Finished == "" {
				t.Errorf("job status output = %s", raw)
			}
		}},
		{"set_scheduled_job", map[string]any{"name": "Задание", "use": false}, func(t *testing.T, raw []byte) {
			var out jobSetOutput
			_ = json.Unmarshal(raw, &out)
			if out.Use || out.PeriodSeconds == nil || *out.PeriodSeconds != 3600 {
				t.Errorf("job set output = %s", raw)
			}
		}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError {
				t.Fatalf("tool error: %s", contentText(res))
			}
			raw, _ := json.Marshal(res.StructuredContent)
			tc.check(t, raw)
		})
	}
}

// TestWriteToolPassesTheAnswerThrough: the fields of the extension answer reach
// the agent, including a refused write that is not a tool error.
func TestWriteToolPassesTheAnswerThrough(t *testing.T) {
	f, srv := newFakeWriteService(t)
	f.answer["/post"] = map[string]any{
		"type": "Документ.Заказ", "ref": "r1", "ok": true, "written": false, "dry_run": true, "posted": true,
		"movements": map[string]any{"РегистрНакопления.Товары": []any{map[string]any{"Количество": 2}}},
		"warnings":  []any{"Время документа изменено подпиской: 10:00:00 → 23:59:59."},
	}
	f.answer["/create"] = map[string]any{
		"type": "Справочник.Контрагенты", "ref": "r2", "created": true, "ok": false, "written": false,
		"dry_run": false, "messages": []any{map[string]any{"text": "Не заполнено наименование", "field": "Наименование"}},
	}
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))

	res, out := callWrite(t, cs, "post_document", map[string]any{"type": "Документ.Заказ", "ref": "r1", "dry_run": true})
	if res.IsError || out.Posted == nil || !*out.Posted || len(out.Movements["РегистрНакопления.Товары"]) != 1 {
		t.Errorf("post dry_run output = %+v (%s)", out, contentText(res))
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "подпиской") {
		t.Errorf("post warnings = %q", out.Warnings)
	}
	res, out = callWrite(t, cs, "create_object", map[string]any{"type": "Справочник.Контрагенты", "ref": "r2"})
	if res.IsError {
		t.Fatalf("a refused write must not be a tool error: %s", contentText(res))
	}
	if out.OK || len(out.Messages) != 1 || out.Messages[0].Field != "Наименование" || out.Created == nil || !*out.Created {
		t.Errorf("create output = %+v", out)
	}
	if out.Warnings != nil {
		t.Errorf("an answer without warnings must not get them: %q", out.Warnings)
	}
}

// TestWriteToolReportsTheEnvelope: an input error of the extension comes back
// as a tool error with its status, code and text, and the base it went to.
func TestWriteToolReportsTheEnvelope(t *testing.T) {
	f, srv := newFakeWriteService(t)
	f.answer["/update"] = map[string]any{"error": map[string]any{
		"status": 404, "code": "not_found", "message": "Объект Документ.Заказ со ссылкой r3 не найден."}}
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))
	res, _ := callWrite(t, cs, "update_object", map[string]any{"type": "Документ.Заказ", "ref": "r3"})
	if !res.IsError {
		t.Fatal("an envelope error must be a tool error")
	}
	text := contentText(res)
	for _, want := range []string{"base default", "404", "not_found", "не найден"} {
		if !strings.Contains(text, want) {
			t.Errorf("error %q does not name %q", text, want)
		}
	}
}

// TestWriteWave2ToolsReportTheEnvelope: a refusal of the new actions (a job off
// the whitelist, dry_run inside a batch action) is a tool error naming the
// base, status and the extension text, not an empty answer.
func TestWriteWave2ToolsReportTheEnvelope(t *testing.T) {
	f, srv := newFakeWriteService(t)
	f.answer["/job-run"] = map[string]any{"error": map[string]any{
		"status": 400, "code": "bad_request", "message": "Задание Прочее не входит в список разрешённых."}}
	f.answer["/batch"] = map[string]any{"error": map[string]any{
		"status": 400, "code": "bad_request", "message": "Действие 0: dry_run внутри пакета не принимается."}}
	cs := сессияКлиента(t, writeOptions(srv.URL+fakeWriteRoot))
	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"run_scheduled_job", map[string]any{"name": "Прочее"}, "не входит в список"},
		{"write_batch", map[string]any{"actions": []any{map[string]any{"action": "create", "dry_run": true}}}, "dry_run внутри пакета"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			if err != nil {
				t.Fatal(err)
			}
			text := contentText(res)
			if !res.IsError {
				t.Fatalf("an envelope error must be a tool error: %s", text)
			}
			for _, want := range []string{"base default", "400", "bad_request", tc.want} {
				if !strings.Contains(text, want) {
					t.Errorf("error %q does not name %q", text, want)
				}
			}
		})
	}
}

// TestWriteToolBaseResolution: base= picks a base for one call, a call without
// it uses the active base, and with several bases and none active the error
// names the choice.
func TestWriteToolBaseResolution(t *testing.T) {
	fa, srvA := newFakeWriteService(t)
	fb, srvB := newFakeWriteService(t)
	file := filepath.Join(t.TempDir(), "bases.json")
	list, _ := json.Marshal([]baseConfig{{Name: "тест-а", URL: srvA.URL + fakeWriteRoot}, {Name: "тест-б", URL: srvB.URL + fakeWriteRoot}})
	if err := os.WriteFile(file, list, 0o600); err != nil {
		t.Fatal(err)
	}
	cs := сессияКлиента(t, options{toolsProfile: profileWrite, basesFile: file})
	args := map[string]any{"type": "Документ.Заказ", "ref": "r"}

	res, _ := callWrite(t, cs, "post_document", args)
	if !res.IsError || !strings.Contains(contentText(res), "тест-а") || !strings.Contains(contentText(res), "тест-б") {
		t.Fatalf("no active base: want an error naming the bases, got %s", contentText(res))
	}

	res, out := callWrite(t, cs, "post_document", map[string]any{"type": "Документ.Заказ", "ref": "r", "base": "тест-б"})
	if res.IsError || out.Base != "тест-б" || fb.count() != 1 || fa.count() != 0 {
		t.Fatalf("base=тест-б: %s %+v", contentText(res), out)
	}

	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "set_base",
		Arguments: map[string]any{"name": "тест-а"}}); err != nil {
		t.Fatal(err)
	}
	res, out = callWrite(t, cs, "post_document", args)
	if res.IsError || out.Base != "тест-а" || fa.count() != 1 {
		t.Fatalf("active тест-а: %s %+v", contentText(res), out)
	}

	res, _ = callWrite(t, cs, "post_document", map[string]any{"type": "Документ.Заказ", "ref": "r", "base": "прод"})
	if !res.IsError || !strings.Contains(contentText(res), "прод") {
		t.Fatalf("unknown base: %s", contentText(res))
	}
}

// TestWriteProfileRefusesReadServiceURL: a base whose URL is not the mcp-write
// service (a read bases file handed to the write server by mistake) is refused
// before any request is sent.
func TestWriteProfileRefusesReadServiceURL(t *testing.T) {
	f, srv := newFakeWriteService(t)
	for _, url := range []string{srv.URL + "/base/hs/mcp-1c", srv.URL} {
		cs := сессияКлиента(t, writeOptions(url))
		res, _ := callWrite(t, cs, "post_document", map[string]any{"type": "Документ.Заказ", "ref": "r"})
		if !res.IsError || !strings.Contains(contentText(res), "/hs/mcp-write") {
			t.Errorf("%s: want a refusal naming /hs/mcp-write, got %s", url, contentText(res))
		}
	}
	if f.count() != 0 {
		t.Errorf("the service was called %d times", f.count())
	}
}

// TestWriteInstructions: the write server routes its tools, names nothing it
// does not register and fits the client limit.
func TestWriteInstructions(t *testing.T) {
	cs := сессияКлиента(t, writeOptions("http://localhost/base/hs/mcp-write"))
	got := cs.InitializeResult().Instructions
	if n := len([]rune(got)); n > instructionsLimit {
		t.Fatalf("instructions are %d runes, limit %d", n, instructionsLimit)
	}
	for _, want := range append([]string{"WRITE DATA", "dry_run"}, writeToolNames...) {
		if !strings.Contains(got, want) {
			t.Errorf("instructions do not route %q:\n%s", want, got)
		}
	}
	for _, к := range контрактыИнструментов {
		if к.имя != "server_info" && к.имя != "set_base" && к.имя != "list_bases" && mentions(got, к.имя) {
			t.Errorf("write instructions name read tool %q", к.имя)
		}
	}
}
