package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// maxResponseBytes caps how much of a connector response is read.
const maxResponseBytes = 128 << 20 // 128 MiB

// HTTPSource talks to the MCPService HTTP-service of the connector extension (see connector/)
// (RootURL mcp-1c) and adapts its protocol to the normalized ConfigSource /
// LiveSource types, so live and offline tools return the same shapes. Module
// source code and form layout are not available live; those methods return an
// error pointing at offline (--dump) mode.
type HTTPSource struct {
	base string
	user string
	pass string
	// authorize, when set, authenticates every request instead of Basic auth
	// with user and pass: the gateway puts there a JWT signed for its user.
	authorize func(*http.Request)
	client    *http.Client
}

// NewHTTPSource returns a source talking to the connector at base (the published
// HTTP-service root, e.g. http://host/base/hs/mcp-1c).
func NewHTTPSource(base, user, pass string) *HTTPSource {
	return &HTTPSource{
		base:   strings.TrimRight(base, "/"),
		user:   user,
		pass:   pass,
		client: &http.Client{Timeout: 300 * time.Second},
	}
}

// NewHTTPSourceAuth returns a source whose requests authorize authenticates (for
// example with a bearer token) instead of a 1C user and password.
func NewHTTPSourceAuth(base string, authorize func(*http.Request)) *HTTPSource {
	s := NewHTTPSource(base, "", "")
	s.authorize = authorize
	return s
}

// Close implements ConfigSource.
func (s *HTTPSource) Close() error { return nil }

func (s *HTTPSource) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return err
	}
	return s.do(req, out)
}

func (s *HTTPSource) post(ctx context.Context, path string, body, out any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+path, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return s.do(req, out)
}

// ConnectorError is a failure reported by the connector: the HTTP status it meant,
// a machine-readable code (empty for connectors older than the error envelope) and the
// text, which for a failed query is the text of the 1C exception.
type ConnectorError struct {
	Path    string
	Status  int
	Code    string
	Message string
}

func (e *ConnectorError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("connector %s: HTTP %d (%s): %s", e.Path, e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("connector %s: HTTP %d: %s", e.Path, e.Status, e.Message)
}

// errorEnvelopeHeader asks the connector to report a failure as HTTP 200 with an
// {"error": {...}} body. A web server in front of 1C (IIS) replaces the body of a
// 4xx/5xx answer with its own page, so the text of the 1C exception was lost on the way.
// A connector that does not know the header keeps answering with a status code.
const errorEnvelopeHeader = "X-MCP-Errors"

// errorEnvelope returns the error carried by a connector answer, or nil when the
// answer is an ordinary result.
func errorEnvelope(path string, data []byte) *ConnectorError {
	var w struct {
		Error *struct {
			Status  int    `json:"status"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &w); err != nil || w.Error == nil {
		return nil
	}
	return &ConnectorError{Path: path, Status: w.Error.Status, Code: w.Error.Code, Message: w.Error.Message}
}

// maxErrorBodyRunes caps the text of a failed answer that goes into an error.
const maxErrorBodyRunes = 500

var htmlTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// errorBodyText is the message of a non-200 answer. The connector sends plain
// text, which stays as is; a web server in front of 1C (IIS on 404, 401, 500)
// sends a whole HTML page, which would bury the one useful line under markup,
// so only its title is kept. Anything longer than maxErrorBodyRunes is cut.
func errorBodyText(contentType string, data []byte) string {
	text := strings.TrimSpace(string(data))
	if strings.Contains(strings.ToLower(contentType), "html") || strings.HasPrefix(text, "<") {
		if m := htmlTitle.FindStringSubmatch(text); m != nil && strings.TrimSpace(m[1]) != "" {
			text = strings.Join(strings.Fields(decodeWindows1251(m[1])), " ") + " (страница веб-сервера, разметка опущена)"
		} else {
			text = "страница веб-сервера без текста ошибки (разметка опущена)"
		}
	}
	if r := []rune(text); len(r) > maxErrorBodyRunes {
		text = string(r[:maxErrorBodyRunes]) + "…"
	}
	return text
}

// decodeWindows1251 reads s as windows-1251 when it is not valid UTF-8. IIS writes
// its error pages in the codepage of the server (charset=windows-1251 on a Russian
// Windows), and read as UTF-8 the title of such a page is a row of replacement
// characters. Only the Cyrillic letters and a few signs are mapped; the rest of
// the upper half becomes a space.
func decodeWindows1251(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c < 0x80:
			b.WriteByte(c)
		case c >= 0xC0:
			b.WriteRune('А' + rune(c-0xC0))
		case c == 0xA8:
			b.WriteRune('Ё')
		case c == 0xB8:
			b.WriteRune('ё')
		case c == 0xB9:
			b.WriteRune('№')
		case c == 0x96, c == 0x97:
			b.WriteRune('-')
		case c == 0xAB, c == 0xBB:
			b.WriteRune('"')
		default:
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// send is the transport every connector call shares: it authenticates the request,
// asks for the error envelope and reads at most limit bytes of the answer. A non-200
// answer comes back as a *ConnectorError together with the read body.
func (s *HTTPSource) send(req *http.Request, limit int64) (*http.Response, []byte, error) {
	switch {
	case s.authorize != nil:
		s.authorize(req)
	case s.user != "":
		req.SetBasicAuth(s.user, s.pass)
	}
	req.Header.Set(errorEnvelopeHeader, "envelope")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("connector request %s: %w", req.URL.Path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s response: %w", req.URL.Path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp, data, &ConnectorError{Path: req.URL.Path, Status: resp.StatusCode,
			Message: errorBodyText(resp.Header.Get("Content-Type"), data)}
	}
	return resp, data, nil
}

func (s *HTTPSource) do(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	_, data, err := s.send(req, maxResponseBytes)
	if err != nil {
		return err
	}
	if failure := errorEnvelope(req.URL.Path, data); failure != nil {
		return failure
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode %s response: %w", req.URL.Path, err)
		}
	}
	return nil
}

// ConfigurationInfo implements ConfigSource via GET /configuration. The connector
// does not return per-type object counts, so ObjectCounts is left empty in live
// mode (use get_metadata_tree for the object list).
func (s *HTTPSource) ConfigurationInfo(ctx context.Context) (*ConfigurationInfo, error) {
	var w struct {
		Name            string `json:"name"`
		Synonym         string `json:"synonym"`
		Version         string `json:"version"`
		Vendor          string `json:"vendor"`
		PlatformVersion string `json:"platform_version"`
		Mode            string `json:"mode"`
		Connector       *struct {
			Version  string   `json:"version"`
			Features []string `json:"features"`
		} `json:"connector"`
		Extensions []struct {
			Name     string `json:"name"`
			Synonym  string `json:"synonym"`
			Version  string `json:"version"`
			Active   bool   `json:"active"`
			SafeMode any    `json:"safe_mode"`
		} `json:"extensions"`
		ExtensionsError string `json:"extensions_error"`
	}
	if err := s.get(ctx, "/configuration", &w); err != nil {
		return nil, err
	}
	info := &ConfigurationInfo{
		Name:            w.Name,
		Synonym:         w.Synonym,
		Version:         w.Version,
		Vendor:          w.Vendor,
		PlatformVersion: w.PlatformVersion,
		Mode:            w.Mode,
		ObjectCounts:    map[string]int{},
		ExtensionsError: w.ExtensionsError,
	}
	if w.Connector != nil {
		info.Connector = &ConnectorInfo{Version: w.Connector.Version, Features: w.Connector.Features}
	}
	for _, e := range w.Extensions {
		info.Extensions = append(info.Extensions, ExtensionInfo{
			Name: e.Name, Synonym: e.Synonym, Version: e.Version, Active: e.Active, SafeMode: e.SafeMode,
		})
	}
	return info, nil
}

// ruCollectionToType maps the Russian collection keys returned by /metadata to
// English metadata type names.
var ruCollectionToType = map[string]string{
	"Справочники":             "Catalog",
	"Документы":               "Document",
	"Перечисления":            "Enum",
	"Обработки":               "DataProcessor",
	"Отчеты":                  "Report",
	"РегистрыСведений":        "InformationRegister",
	"РегистрыНакопления":      "AccumulationRegister",
	"РегистрыБухгалтерии":     "AccountingRegister",
	"РегистрыРасчета":         "CalculationRegister",
	"ПланыСчетов":             "ChartOfAccounts",
	"ПланыВидовХарактеристик": "ChartOfCharacteristicTypes",
	"ПланыВидовРасчета":       "ChartOfCalculationTypes",
	"ПланыОбмена":             "ExchangePlan",
	"БизнесПроцессы":          "BusinessProcess",
	"Задачи":                  "Task",
	"ЖурналыДокументов":       "DocumentJournal",
	"Константы":               "Constant",
	"ОбщиеМодули":             "CommonModule",
	"ОбщиеФормы":              "CommonForm",
	"ОбщиеКоманды":            "CommonCommand",
	"ОбщиеМакеты":             "CommonTemplate",
	"Роли":                    "Role",
	"Подсистемы":              "Subsystem",
	"РегулярныеЗадания":       "ScheduledJob",
	"ВебСервисы":              "WebService",
	"HTTPСервисы":             "HTTPService",
	// Типы, которые есть в XML-выгрузке: без них check_sync не сравнивает их вовсе
	// и отвечает «расхождений нет», просто не заглянув в эти коллекции.
	"ГруппыКоманд":                 "CommandGroup",
	"ОбщиеРеквизиты":               "CommonAttribute",
	"ОбщиеКартинки":                "CommonPicture",
	"ОпределяемыеТипы":             "DefinedType",
	"НумераторыДокументов":         "DocumentNumerator",
	"ПодпискиНаСобытия":            "EventSubscription",
	"КритерииОтбора":               "FilterCriterion",
	"ФункциональныеОпции":          "FunctionalOption",
	"ПараметрыФункциональныхОпций": "FunctionalOptionsParameter",
	"СервисыИнтеграции":            "IntegrationService",
	"Языки":                        "Language",
	"ПараметрыСеанса":              "SessionParameter",
	"ХранилищаНастроек":            "SettingsStorage",
	"ЭлементыСтиля":                "StyleItem",
	"WSСсылки":                     "WSReference",
	"ПакетыXDTO":                   "XDTOPackage",
}

// MetadataTree implements ConfigSource via GET /metadata, mapping the Russian
// collection keys to English type names.
func (s *HTTPSource) MetadataTree(ctx context.Context) (*MetadataTree, error) {
	var raw map[string][]string
	if err := s.get(ctx, "/metadata", &raw); err != nil {
		return nil, err
	}

	groups := make([]MetadataGroup, 0, len(raw))
	total := 0
	for ruKey, names := range raw {
		if len(names) == 0 {
			continue
		}
		typ := ruCollectionToType[ruKey]
		if typ == "" {
			typ = ruKey
		}
		sorted := append([]string(nil), names...)
		sort.Strings(sorted)
		groups = append(groups, MetadataGroup{Type: typ, Objects: sorted})
		total += len(names)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Type < groups[j].Type })

	info, err := s.ConfigurationInfo(ctx)
	name := ""
	if err == nil {
		name = info.Name
	}
	return &MetadataTree{Configuration: name, TotalObjects: total, Groups: groups}, nil
}

// flexTypes decodes a JSON field that may be either a single string or an array
// of strings (older vs 0.5.0+ connector) into a []string.
type flexTypes []string

func (t *flexTypes) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || string(data) == "null" {
		*t = nil
		return nil
	}
	if data[0] == '[' {
		var arr []string
		if err := json.Unmarshal(data, &arr); err != nil {
			return err
		}
		*t = arr
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s == "" {
		*t = nil
	} else {
		*t = []string{s}
	}
	return nil
}

// wireField accepts the connector's field description; type may be a single
// string (older connector) or an array (0.5.0+), handled by flexTypes.
type wireField struct {
	Name    string    `json:"name"`
	Synonym string    `json:"synonym"`
	Type    flexTypes `json:"type"`
}

func (f wireField) field(kind string) Field {
	return Field{Name: f.Name, Kind: kind, Type: []string(f.Type)}
}

// ObjectStructure implements ConfigSource via GET /object/{type}/{name}.
func (s *HTTPSource) ObjectStructure(ctx context.Context, objectType, name string) (*ObjectStructure, error) {
	if objectType == "" || name == "" {
		return nil, fmt.Errorf("object type and name are required")
	}
	path := "/object/" + url.PathEscape(objectType) + "/" + url.PathEscape(name)

	var w struct {
		Name         string      `json:"name"`
		Synonym      string      `json:"synonym"`
		Attributes   []wireField `json:"attributes"`
		TabularParts []struct {
			Name       string      `json:"name"`
			Attributes []wireField `json:"attributes"`
		} `json:"tabularParts"`
		Dimensions []wireField `json:"dimensions"`
		Resources  []wireField `json:"resources"`
		Values     []struct {
			Name string `json:"name"`
		} `json:"values"`
		Forms    []string `json:"forms"`
		Commands []string `json:"commands"`
	}
	if err := s.get(ctx, path, &w); err != nil {
		return nil, err
	}

	out := &ObjectStructure{Type: objectType, Name: w.Name, Synonym: w.Synonym}
	for _, a := range w.Attributes {
		out.Attributes = append(out.Attributes, a.field("Attribute"))
	}
	for _, d := range w.Dimensions {
		out.Attributes = append(out.Attributes, d.field("Dimension"))
	}
	for _, r := range w.Resources {
		out.Attributes = append(out.Attributes, r.field("Resource"))
	}
	for _, ts := range w.TabularParts {
		sec := TabularSection{Name: ts.Name}
		for _, a := range ts.Attributes {
			sec.Attributes = append(sec.Attributes, a.field("Attribute"))
		}
		out.TabularSections = append(out.TabularSections, sec)
	}
	out.Forms = w.Forms
	out.Commands = w.Commands
	if len(w.Values) > 0 {
		names := make([]string, len(w.Values))
		for i, v := range w.Values {
			names[i] = v.Name
		}
		out.Other = map[string][]string{"values": names}
	}
	return out, nil
}

// FormStructure implements ConfigSource; live form layout is unreliable (form
// items are not exposed at runtime), so it points at offline mode.
func (s *HTTPSource) FormStructure(_ context.Context, _, _, _ string) (*FormStructure, error) {
	return nil, errors.New("form structure is available only in offline mode (--dump); the live connector cannot enumerate form items at runtime")
}

// SearchCode implements ConfigSource; there is no live equivalent.
func (s *HTTPSource) SearchCode(_ context.Context, _ SearchParams) (*SearchResult, error) {
	return nil, errors.New("code search is available only in offline mode (--dump); the live connector does not expose module source")
}

// ExecuteQuery implements LiveSource via POST /query. Rows come back positional
// and are re-keyed by column. The SELECT guard here is defense in depth.
func (s *HTTPSource) ExecuteQuery(ctx context.Context, params QueryParams) (*QueryResult, error) {
	if err := ensureSelect(params.Text); err != nil {
		return nil, err
	}
	body := map[string]any{"query": params.Text}
	if len(params.Params) > 0 {
		body["parameters"] = params.Params
	}
	if params.Limit > 0 {
		body["limit"] = params.Limit
	}
	if seconds := queryTimeoutSeconds(); seconds > 0 {
		body["timeout"] = seconds
	}
	if params.Refs {
		body["refs"] = true
	}

	var w struct {
		Columns    []string `json:"columns"`
		Rows       [][]any  `json:"rows"`
		Total      int      `json:"total"`
		Truncated  bool     `json:"truncated"`
		DurationMS int      `json:"duration_ms"`
	}
	if err := s.post(ctx, "/query", body, &w); err != nil {
		return nil, s.explainBareQueryFailure(ctx, params.Text, err)
	}

	rows := make([]map[string]any, 0, len(w.Rows))
	for _, r := range w.Rows {
		m := make(map[string]any, len(w.Columns))
		for i, col := range w.Columns {
			if i < len(r) {
				m[col] = r[i]
			}
		}
		rows = append(rows, m)
	}
	res := &QueryResult{Columns: w.Columns, Rows: rows, Count: w.Total, Truncated: w.Truncated, DurationMS: w.DurationMS}
	if res.Truncated {
		res.Note = fmt.Sprintf("Показаны первые %d строк, строк в результате больше. Итог, количество и вывод «больше ничего нет» "+
			"по этой части делать нельзя: посчитайте в самом запросе (КОЛИЧЕСТВО, СУММА), добавьте отбор или поднимите limit.", len(rows))
	}
	return res, nil
}

// codeQueryFailed is the envelope code of a query 1C refused to run; a failure
// recovered by explainBareQueryFailure gets it too, so callers treat both alike.
const codeQueryFailed = "query_failed"

// explainBareQueryFailure recovers the text of a failed query from a connector
// older than the error envelope. Such a connector answers with a bare HTTP 400
// ("Неправильный запрос", about 180 times in the journals), the web server having
// dropped the 1C text, while its /validate-query still reports the compile error
// in the body. Any other failure, and a check that cannot run, keep the original.
func (s *HTTPSource) explainBareQueryFailure(ctx context.Context, text string, err error) error {
	var failure *ConnectorError
	if !errors.As(err, &failure) || failure.Status != http.StatusBadRequest || failure.Code != "" {
		return err
	}
	check, verr := s.ValidateQuery(ctx, text)
	if verr != nil {
		return err
	}
	if check.Valid {
		return fmt.Errorf("%w; запрос компилируется (проверка запроса), значит ошибка при выполнении: "+
			"чаще всего в params, даты этот коннектор параметром не принимает, пишите их в тексте ДАТАВРЕМЯ(2026, 9, 1). "+
			"Текст ошибки 1С этот коннектор не передаёт: он старше конверта ошибок, нужен MCPКоннектор 0.3.0.0 или новее", err)
	}
	if check.Error == "" {
		return err
	}
	return &ConnectorError{Path: failure.Path, Status: failure.Status, Code: codeQueryFailed,
		Message: check.Error + " (текст получен проверкой запроса: коннектор этой базы старше конверта ошибок и отвечает на ошибку голым HTTP 400)"}
}

// ValidateQuery implements LiveSource via POST /validate-query.
func (s *HTTPSource) ValidateQuery(ctx context.Context, text string) (*ValidateResult, error) {
	var w struct {
		Valid  bool     `json:"valid"`
		Errors []string `json:"errors"`
	}
	if err := s.post(ctx, "/validate-query", map[string]string{"query": text}, &w); err != nil {
		return nil, err
	}
	return &ValidateResult{Valid: w.Valid, Error: strings.Join(w.Errors, "; ")}, nil
}

// eventLevelToRussian maps English log levels to the Russian names the connector
// expects; unknown values pass through unchanged.
var eventLevelToRussian = map[string]string{
	"Error":       "Ошибка",
	"Warning":     "Предупреждение",
	"Information": "Информация",
	"Note":        "Примечание",
}

// DefaultEventLogMaxComment cuts each comment when the caller sets no limit. The
// connector's own default is 4000 characters: an error comment carries the whole
// call stack, and with it answers reached 79 KB in the journals. Twenty error
// entries cut at 1000 still made 43 KB on the test base; the message and the top
// frames of the stack fit in 500, and maxComment asks for more.
const DefaultEventLogMaxComment = 500

// EventLog implements LiveSource via POST /eventlog.
func (s *HTTPSource) EventLog(ctx context.Context, params EventLogParams) (*EventLogResult, error) {
	body := map[string]any{}
	if params.StartDate != "" {
		body["start_date"] = params.StartDate
	}
	if params.EndDate != "" {
		body["end_date"] = params.EndDate
	}
	if params.Level != "" {
		lvl := eventLevelToRussian[params.Level]
		if lvl == "" {
			lvl = params.Level
		}
		body["level"] = lvl
	}
	if params.User != "" {
		body["user"] = params.User
	}
	if params.Limit > 0 {
		body["limit"] = params.Limit
	}
	if seconds := queryTimeoutSeconds(); seconds > 0 {
		body["timeout"] = seconds
	}
	// Filters a connector learned together with reporting what it applied. An older
	// connector drops them silently, so each one sent is checked against the answer.
	var extended []string
	add := func(key string, value any, set bool) {
		if set {
			body[key] = value
			extended = append(extended, key)
		}
	}
	add("events", params.Events, len(params.Events) > 0)
	add("metadata", params.Metadata, len(params.Metadata) > 0)
	add("sessions", params.Sessions, len(params.Sessions) > 0)
	add("applications", params.Applications, len(params.Applications) > 0)
	add("computer", params.Computer, params.Computer != "")
	add("data", params.Data, len(params.Data) > 0)
	add("data_presentation", params.DataPresentation, params.DataPresentation != "")
	add("comment", params.Comment, params.Comment != "")
	add("transaction_status", params.TransactionStatus, params.TransactionStatus != "")
	add("transaction", params.Transaction, params.Transaction != "")
	add("order", params.Order, params.Order != "")
	add("offset", params.Offset, params.Offset > 0)
	maxComment := params.MaxComment
	if maxComment <= 0 {
		maxComment = DefaultEventLogMaxComment
	}
	body["max_comment"] = maxComment

	var w struct {
		Events []struct {
			Date              string `json:"date"`
			Level             string `json:"level"`
			Event             string `json:"event"`
			EventID           string `json:"event_id"`
			User              string `json:"user"`
			Computer          string `json:"computer"`
			Application       string `json:"application"`
			ApplicationID     string `json:"application_id"`
			Session           int    `json:"session"`
			Connection        int    `json:"connection"`
			Comment           string `json:"comment"`
			Metadata          string `json:"metadata"`
			MetadataID        string `json:"metadata_id"`
			Data              any    `json:"data"`
			DataPresentation  string `json:"data_presentation"`
			TransactionStatus string `json:"transaction_status"`
			Transaction       string `json:"transaction"`
		} `json:"events"`
		Total     int      `json:"total"`
		Truncated bool     `json:"truncated"`
		Applied   []string `json:"applied"`
	}
	if err := s.post(ctx, "/eventlog", body, &w); err != nil {
		return nil, err
	}
	if ignored := missingFrom(extended, w.Applied); len(ignored) > 0 {
		return nil, fmt.Errorf("the connector of this base ignored the event log filters %s: it is older than these filters, "+
			"and its answer is the whole window, not the filtered one; install the current connector extension",
			strings.Join(ignored, ", "))
	}

	entries := make([]EventLogEntry, len(w.Events))
	for i, e := range w.Events {
		entries[i] = EventLogEntry{
			Date:              e.Date,
			Level:             e.Level,
			User:              e.User,
			Event:             e.Event,
			Comment:           e.Comment,
			Metadata:          e.Metadata,
			EventID:           e.EventID,
			Computer:          e.Computer,
			Application:       e.Application,
			ApplicationID:     e.ApplicationID,
			Session:           e.Session,
			Connection:        e.Connection,
			MetadataID:        e.MetadataID,
			Data:              e.Data,
			DataPresentation:  e.DataPresentation,
			TransactionStatus: e.TransactionStatus,
			Transaction:       e.Transaction,
		}
	}
	// Обрезку определяет коннектор: он знает и свой потолок, и то, была ли следующая запись.
	res := &EventLogResult{Entries: entries, Count: w.Total, Truncated: w.Truncated}
	if res.Truncated {
		shown := "последние"
		if strings.EqualFold(params.Order, "asc") {
			shown = "первые"
		}
		res.Note = fmt.Sprintf("Показаны %s %d записей окна, под отбор попадает больше: это не весь период. "+
			"Вывод о том, чего в журнале нет или чем всё закончилось, по этой части делать нельзя. "+
			"Сузьте окно по времени, добавьте отбор (level, events, user, sessions) или читайте дальше через offset.",
			shown, len(entries))
	}
	return res, nil
}

// missingFrom returns the elements of want that are absent from have, in order.
func missingFrom(want, have []string) []string {
	present := make(map[string]bool, len(have))
	for _, h := range have {
		present[h] = true
	}
	var missing []string
	for _, w := range want {
		if !present[w] {
			missing = append(missing, w)
		}
	}
	return missing
}

// Subsystem implements LiveSource via GET /subsystem/{name}.
func (s *HTTPSource) Subsystem(ctx context.Context, name string) (*SubsystemInfo, error) {
	if name == "" {
		return nil, fmt.Errorf("subsystem name is required")
	}
	var out SubsystemInfo
	if err := s.get(ctx, "/subsystem/"+url.PathEscape(name), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Predefined implements LiveSource via GET /predefined/{type}/{name}.
func (s *HTTPSource) Predefined(ctx context.Context, objectType, name string) (*PredefinedList, error) {
	if objectType == "" || name == "" {
		return nil, fmt.Errorf("object type and name are required")
	}
	path := "/predefined/" + url.PathEscape(objectType) + "/" + url.PathEscape(name)
	var w struct {
		Items     []PredefinedItem `json:"items"`
		Total     int              `json:"total"`
		Truncated bool             `json:"truncated"`
	}
	if err := s.get(ctx, path, &w); err != nil {
		return nil, err
	}
	return &PredefinedList{Items: w.Items, Count: w.Total, Truncated: w.Truncated}, nil
}

// featureFileDownload is the connector feature that serves GET /file.
const featureFileDownload = "file_download"

// maxAttachedFileBytes caps a file read through GET /file. The connector refuses a
// file over 20 MiB by its stored size; the margin covers a size attribute that is
// out of step with the data.
const maxAttachedFileBytes = 32 << 20

// AttachedFile is the content of an attached file of the base (an item of a БСП
// attached-file catalog) read through GET /file.
type AttachedFile struct {
	// Name is the file name with extension as the base stores it; empty when the
	// connector did not send one.
	Name        string
	ContentType string
	Data        []byte
}

// AttachedFile reads an attached file via GET /file/{type}/{ref}. objectType is the
// full name of the attached-file catalog (Справочник.Файлы,
// Справочник.СчетНаОплатуПоставщикаПрисоединенныеФайлы) and ref the reference UUID,
// both as execute_query with refs=true returns them. The answer is the file itself,
// not JSON, so it does not go through do; a failure still comes as the error envelope.
func (s *HTTPSource) AttachedFile(ctx context.Context, objectType, ref string) (*AttachedFile, error) {
	if objectType == "" || ref == "" {
		return nil, fmt.Errorf("нужны type и ref файла")
	}
	path := "/file/" + url.PathEscape(objectType) + "/" + url.PathEscape(ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return nil, err
	}
	resp, data, err := s.send(req, maxAttachedFileBytes+1)
	if err != nil {
		// A connector without the endpoint has no handler to answer with an envelope:
		// 1C or the web server answers 404 for the unknown address.
		var failure *ConnectorError
		if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
			return nil, s.withoutFileDownload(ctx, failure)
		}
		return nil, err
	}
	contentType := resp.Header.Get("Content-Type")
	// The connector answers an error as JSON; a file is never sent as application/json.
	if strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		if failure := errorEnvelope(req.URL.Path, data); failure != nil {
			return nil, failure
		}
	}
	if len(data) > maxAttachedFileBytes {
		return nil, fmt.Errorf("connector %s: файл больше %d МБ, читать его целиком нельзя", req.URL.Path, maxAttachedFileBytes>>20)
	}
	return &AttachedFile{
		Name:        attachmentFileName(resp.Header.Get("Content-Disposition")),
		ContentType: contentType,
		Data:        data,
	}, nil
}

// withoutFileDownload tells a connector that has no GET /file from a missing file:
// it asks /configuration and, when the feature is absent, says the connector needs an
// upgrade. Any other outcome keeps the original 404.
func (s *HTTPSource) withoutFileDownload(ctx context.Context, failure *ConnectorError) error {
	info, err := s.ConfigurationInfo(ctx)
	if err != nil || info.Connector.Has(featureFileDownload) {
		return failure
	}
	version := "без номера версии"
	if info.Connector != nil && info.Connector.Version != "" {
		version = info.Connector.Version
	}
	return fmt.Errorf("коннектор этой базы (%s) не умеет отдавать файлы: нужен MCPКоннектор 0.4.0.0 или новее с признаком %s (%w)",
		version, featureFileDownload, failure)
}

// extFileName picks the filename* parameter (RFC 5987) out of a header that mime
// refused to parse; the connector puts it last.
var extFileName = regexp.MustCompile(`(?i)filename\*\s*=\s*UTF-8''(.+)$`)

// attachmentFileName is the file name from a Content-Disposition header. The
// connector sends the real name in filename* (RFC 5987, the name is usually
// Cyrillic) and an ASCII stand-in in filename; mime prefers the decoded filename*.
// 1C may leave characters such as ( ) ' unencoded, which mime rejects as a token;
// then filename* is decoded by hand, so a name like «Счет (1).pdf» keeps its extension.
func attachmentFileName(header string) string {
	if header == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(header); err == nil {
		return params["filename"]
	}
	if m := extFileName.FindStringSubmatch(strings.TrimSpace(header)); m != nil {
		if name, err := url.PathUnescape(strings.TrimSpace(m[1])); err == nil {
			return name
		}
	}
	return ""
}

// AnalyzeQuery implements LiveSource. The heavy-query rules are pure text
// analysis, so they run locally through the same code as the offline advisor
// instead of a connector endpoint: one implementation, no round trip. The index
// checks stay offline-only — they read the Indexing flag, which lives in the XML
// export and is not exposed at runtime.
func (s *HTTPSource) AnalyzeQuery(_ context.Context, text string) (*QueryAnalysis, error) {
	adv, _, _ := adviseQueryText(text)
	out := &QueryAnalysis{Warnings: make([]QueryWarning, 0, len(adv.Warnings))}
	for _, w := range adv.Warnings {
		message := w.Message
		if w.Suggestion != "" {
			message += " " + w.Suggestion
		}
		out.Warnings = append(out.Warnings, QueryWarning{Code: w.Code, Severity: w.Severity, Message: message})
	}
	out.Count = len(out.Warnings)
	return out, nil
}

// ensureSelect rejects anything that is not a SELECT (ВЫБРАТЬ) query, ignoring
// leading comments and whitespace.
func ensureSelect(text string) error {
	t := strings.TrimSpace(stripLeadingComments(text))
	up := strings.ToUpper(t)
	if startsWithKeyword(up, "ВЫБРАТЬ") || startsWithKeyword(up, "SELECT") {
		return nil
	}
	return errors.New("only SELECT (ВЫБРАТЬ) queries are allowed")
}

// startsWithKeyword reports whether text starts with the keyword as a whole word:
// a bare prefix check also accepts identifiers such as ВЫБРАТЬЧТОУГОДНО.
func startsWithKeyword(text, keyword string) bool {
	if !strings.HasPrefix(text, keyword) {
		return false
	}
	rest := text[len(keyword):]
	if rest == "" {
		return true
	}
	r := rune(rest[0])
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}

// stripLeadingComments drops leading blank and // comment lines.
func stripLeadingComments(text string) string {
	lines := strings.Split(text, "\n")
	for len(lines) > 0 {
		l := strings.TrimSpace(lines[0])
		if l == "" || strings.HasPrefix(l, "//") {
			lines = lines[1:]
			continue
		}
		break
	}
	return strings.Join(lines, "\n")
}
