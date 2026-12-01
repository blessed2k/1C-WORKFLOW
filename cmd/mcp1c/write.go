package main

import (
	"context"
	"fmt"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blessed2k/1C-WORKFLOW/internal/source"
)

// Write profile (--tools=write): the server talks to the MCPЗапись extension
// (HTTP service mcp-write) of a TEST base and exposes only typed write actions
// with the reads they need (read_object, list_created, scheduled_job_status),
// plus server_info and base switching. It is meant to run as a separate MCP
// server with its own bases file that lists test bases only: read and write
// tools never share one process, so a session cannot mix a production base
// into a write call by switching the active base.

// newWriteServer builds the server for --tools=write. The base registry is the
// same as in live mode, but every URL in it points at /hs/mcp-write.
func newWriteServer(opts options, impl *mcp.Implementation) (*mcp.Server, io.Closer) {
	ls := liveStateFromOptions(opts)
	server := mcp.NewServer(impl, nil)
	surface := newToolSurface()
	surfaces.Store(server, surface)
	describe := func() (string, string) {
		_, name := ls.desc()
		return "write", name
	}
	registerServerInfo(server, describe, &serverInfoState{profile: profileWrite})
	registerBaseSwitching(server, ls)
	registerWriteTools(server, ls)
	server.AddReceivingMiddleware(surface.instructionsMiddleware)
	return server, surfaceCloser{server: server, next: noopCloser{}}
}

// writeProvider is what the write tools need from the base registry: a client
// for a named base or for the active one, and the names for error messages.
type writeProvider interface {
	writeFor(name string) (*source.WriteClient, error)
	currentName() string
	names() []string
}

// resolveWrite picks the client for one call; an explicit base wins over the
// active one, as in resolveLive.
func resolveWrite(wp writeProvider, base string) (*source.WriteClient, string, error) {
	name := base
	if name == "" {
		name = wp.currentName()
	}
	if name == "" {
		return nil, "", noBaseError(wp.names())
	}
	client, err := wp.writeFor(name)
	if err != nil {
		return nil, "", err
	}
	return client, name, nil
}

// writeInput is one write tool's input: the target base and the JSON body sent
// to the extension. The body is the input itself without base: the json tags of
// the input are the contract of the extension, and omitempty there leaves an
// optional field to the extension's default.
type writeInput interface {
	target() string
	body() any
}

type objectWriteInput struct {
	Base            string                      `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Type            string                      `json:"type" jsonschema:"full metadata name: Справочник.Контрагенты or Документ.РеализацияТоваровУслуг"`
	Ref             string                      `json:"ref" jsonschema:"UUID of the object; for create generate it yourself and send the same ref on a retry: a repeated create returns the existing object (created=false) instead of a duplicate"`
	Attributes      map[string]any              `json:"attributes,omitempty" jsonschema:"attribute values by name: a date as 2026-10-27 or 2026-10-27T10:00:00, an enum value as {type, value}, null for an empty value; a reference as {type, ref} (UUID), {type, code}, {type, name} (for a subordinate catalog with an optional owner, a reference in the same form) or {type, predefined}; when code or name matches several items the extension refuses with the list of candidates"`
	TabularSections map[string][]map[string]any `json:"tabular_sections,omitempty" jsonschema:"tabular sections by name, each an array of rows (field values as in attributes); a section that is sent replaces all its rows"`
	Mode            string                      `json:"mode,omitempty" jsonschema:"write or post (documents only); for update of a posted document omit it: it is reposted, as from its form"`
	DryRun          bool                        `json:"dry_run,omitempty" jsonschema:"write and roll back: the answer shows the result and, for a document, its movements, nothing stays in the base; number and code in it are provisional, the real write may get others"`
	IsFolder        bool                        `json:"is_folder,omitempty" jsonschema:"create only: create a group (folder) of a hierarchical catalog instead of an item"`
	Movements       string                      `json:"movements,omitempty" jsonschema:"document movements in the answer: compact (default), full or none; see the tool description"`
	BasedOn         *writeRef                   `json:"based_on,omitempty" jsonschema:"create only: fill the new document on the basis of this object, as Создать на основании does; a reference in any form of attributes; the extension refuses a basis type the document is not entered on; excludes fill_data and copy_from"`
	FillData        map[string]any              `json:"fill_data,omitempty" jsonschema:"create only: filling values by attribute name handed to the object filling (Заполнить), values as in attributes; excludes based_on and copy_from"`
	CopyFrom        *writeRef                   `json:"copy_from,omitempty" jsonschema:"create only: copy this object under the new ref, as Скопировать does; a reference in any form of attributes; attributes and tabular_sections you send are applied over the copy; excludes based_on and fill_data"`
	FillAccounts    *bool                       `json:"fill_accounts,omitempty" jsonschema:"documents only, a catalog refuses it: fill the empty accounting accounts (счета учёта) as the document form does, after your attributes; accounts you sent stay. create: on by default, false turns off only this form filling, not the filling BP itself does on write; update: only with true"`
	Tag             string                      `json:"tag,omitempty" jsonschema:"create only: record the created object under this tag (up to 50 characters) for list_created and cleanup_created; a dry_run records nothing"`
}

// writeRef is a reference to an existing object in one of the forms the
// attribute values take: {type, ref}, {type, code}, {type, name, owner} or
// {type, predefined}. The extension resolves it; the fields are only passed on.
type writeRef struct {
	Type       string `json:"type" jsonschema:"full metadata name: Документ.СчетНаОплатуПокупателю"`
	Ref        string `json:"ref,omitempty" jsonschema:"UUID of the object"`
	Code       any    `json:"code,omitempty" jsonschema:"code of a catalog item"`
	Name       string `json:"name,omitempty" jsonschema:"name (description) of a catalog item"`
	Owner      any    `json:"owner,omitempty" jsonschema:"owner of a subordinate catalog item, a reference in the same forms"`
	Predefined string `json:"predefined,omitempty" jsonschema:"name of a predefined item"`
}

func (in objectWriteInput) target() string { return in.Base }

func (in objectWriteInput) body() any {
	in.Base = ""
	return in
}

type documentStateInput struct {
	Base      string `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Type      string `json:"type" jsonschema:"full metadata name of the document: Документ.РеализацияТоваровУслуг"`
	Ref       string `json:"ref" jsonschema:"UUID of the document"`
	DryRun    bool   `json:"dry_run,omitempty" jsonschema:"write and roll back; for post the answer shows the movements"`
	Movements string `json:"movements,omitempty" jsonschema:"document movements in the answer of post_document: compact (default), full or none; see its description"`
}

func (in documentStateInput) target() string { return in.Base }

func (in documentStateInput) body() any {
	in.Base = ""
	return in
}

type deletionMarkInput struct {
	Base   string `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Type   string `json:"type" jsonschema:"full metadata name of a catalog or document"`
	Ref    string `json:"ref" jsonschema:"UUID of the object"`
	Value  bool   `json:"value" jsonschema:"true sets the deletion mark, false clears it"`
	DryRun bool   `json:"dry_run,omitempty" jsonschema:"write and roll back"`
}

func (in deletionMarkInput) target() string { return in.Base }

func (in deletionMarkInput) body() any {
	in.Base = ""
	return in
}

type constantInput struct {
	Base   string `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Name   string `json:"name" jsonschema:"constant name: ЗаголовокСистемы or Константа.ЗаголовокСистемы"`
	Value  any    `json:"value" jsonschema:"new value, written as an attribute value (date, {type, ref}, {type, value}); to clear a string constant send an empty string, JSON null gives the empty value of the type (never send the text null)"`
	DryRun bool   `json:"dry_run,omitempty" jsonschema:"write and roll back"`
}

func (in constantInput) target() string { return in.Base }

func (in constantInput) body() any {
	in.Base = ""
	return in
}

type registerWriteInput struct {
	Base       string         `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Type       string         `json:"type" jsonschema:"full name of an independent information register: РегистрСведений.КурсыВалют"`
	Period     string         `json:"period,omitempty" jsonschema:"period date of a periodic register (2026-10-27); it is moved to the start of the register period"`
	Dimensions map[string]any `json:"dimensions,omitempty" jsonschema:"dimension values by name; an omitted dimension is part of the key with an empty value"`
	Resources  map[string]any `json:"resources,omitempty" jsonschema:"resource values by name; the record is replaced whole, an omitted resource becomes empty"`
	Attributes map[string]any `json:"attributes,omitempty" jsonschema:"register attribute values by name"`
	DryRun     bool           `json:"dry_run,omitempty" jsonschema:"write and roll back"`
}

func (in registerWriteInput) target() string { return in.Base }

func (in registerWriteInput) body() any {
	in.Base = ""
	return in
}

type registerDeleteInput struct {
	Base       string         `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Type       string         `json:"type" jsonschema:"full name of an independent information register: РегистрСведений.КурсыВалют"`
	Period     string         `json:"period,omitempty" jsonschema:"period date of a periodic register (2026-10-27)"`
	Dimensions map[string]any `json:"dimensions,omitempty" jsonschema:"dimension values of the record key; an omitted dimension means an empty value"`
	DryRun     bool           `json:"dry_run,omitempty" jsonschema:"delete and roll back"`
}

func (in registerDeleteInput) target() string { return in.Base }

func (in registerDeleteInput) body() any {
	in.Base = ""
	return in
}

type readInput struct {
	Base string `json:"base,omitempty" jsonschema:"test base to read from (see list_bases); omit for the active one"`
	Type string `json:"type" jsonschema:"full metadata name of a catalog or document"`
	Ref  string `json:"ref" jsonschema:"UUID of the object"`
}

func (in readInput) target() string { return in.Base }

func (in readInput) body() any {
	in.Base = ""
	return in
}

type batchInput struct {
	Base    string           `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Actions []map[string]any `json:"actions" jsonschema:"up to 50 actions run in order, each {action, ...its body}: action is create, update, post, unpost, deletion_mark, constant, register_write or register_delete, the body has the fields of create_object, update_object, post_document, unpost_document, set_deletion_mark, set_constant, write_register_record or delete_register_record without base and dry_run"`
	DryRun  bool             `json:"dry_run,omitempty" jsonschema:"run the whole batch and roll all of it back"`
	Tag     string           `json:"tag,omitempty" jsonschema:"tag for every create of the batch, as tag of create_object"`
}

func (in batchInput) target() string { return in.Base }

func (in batchInput) body() any {
	in.Base = ""
	return in
}

type createdInput struct {
	Base  string `json:"base,omitempty" jsonschema:"test base to read from (see list_bases); omit for the active one"`
	Tag   string `json:"tag,omitempty" jsonschema:"only objects created with this tag; omit for all"`
	Since string `json:"since,omitempty" jsonschema:"only objects created at or after this time: 2026-12-01 or 2026-12-01T10:00:00"`
}

func (in createdInput) target() string { return in.Base }

func (in createdInput) body() any {
	in.Base = ""
	return in
}

type cleanupInput struct {
	Base   string `json:"base,omitempty" jsonschema:"test base to write to (see list_bases); omit for the active one"`
	Tag    string `json:"tag" jsonschema:"tag the objects were created with (as in list_created); required"`
	DryRun bool   `json:"dry_run,omitempty" jsonschema:"show what would be marked and roll back"`
}

func (in cleanupInput) target() string { return in.Base }

func (in cleanupInput) body() any {
	in.Base = ""
	return in
}

type jobRunInput struct {
	Base        string `json:"base,omitempty" jsonschema:"test base to run the job in (see list_bases); omit for the active one"`
	Name        string `json:"name" jsonschema:"scheduled job name from the metadata: кубик_адаптация_ВыпискиПоРасписанию"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"how long to wait for the end, seconds: 60 by default, 120 at most"`
}

func (in jobRunInput) target() string { return in.Base }

func (in jobRunInput) body() any {
	in.Base = ""
	return in
}

type jobStatusInput struct {
	Base  string `json:"base,omitempty" jsonschema:"test base the job runs in (see list_bases); omit for the active one"`
	JobID string `json:"job_id" jsonschema:"job_id from run_scheduled_job"`
}

func (in jobStatusInput) target() string { return in.Base }

func (in jobStatusInput) body() any {
	in.Base = ""
	return in
}

type jobSetInput struct {
	Base          string `json:"base,omitempty" jsonschema:"test base to change (see list_bases); omit for the active one"`
	Name          string `json:"name" jsonschema:"scheduled job name from the metadata"`
	Use           *bool  `json:"use,omitempty" jsonschema:"true turns the job on, false off; omit to keep it"`
	PeriodSeconds *int   `json:"period_seconds,omitempty" jsonschema:"repeat period within a day, seconds; omit to keep the schedule"`
}

// validate refuses a call that would change nothing.
func (in jobSetInput) validate() error {
	if in.Use == nil && in.PeriodSeconds == nil {
		return fmt.Errorf("set_scheduled_job: передайте use или period_seconds, иначе менять нечего")
	}
	return nil
}

func (in jobSetInput) target() string { return in.Base }

func (in jobSetInput) body() any {
	in.Base = ""
	return in
}

// writeMessage is one fill-check or write message of the extension.
type writeMessage struct {
	Text  string `json:"text"`
	Field string `json:"field,omitempty"`
}

// writeOutput is the answer of every write tool: the base it went to plus the
// result of the extension. ok=false with messages or write_error is a refused
// write the agent can fix, not a tool error. Warnings name what the base did on
// its own and the agent did not ask for (a BP subscription moved the document
// time).
type writeOutput struct {
	Base          string                      `json:"base"`
	Type          string                      `json:"type,omitempty"`
	Ref           string                      `json:"ref,omitempty"`
	Created       *bool                       `json:"created,omitempty"`
	OK            bool                        `json:"ok"`
	Written       bool                        `json:"written"`
	DryRun        bool                        `json:"dry_run"`
	Presentation  string                      `json:"presentation,omitempty"`
	Number        any                         `json:"number,omitempty"`
	Date          string                      `json:"date,omitempty"`
	Code          any                         `json:"code,omitempty"`
	Posted        *bool                       `json:"posted,omitempty"`
	DeletionMark  *bool                       `json:"deletion_mark,omitempty"`
	Messages      []writeMessage              `json:"messages,omitempty"`
	WriteError    string                      `json:"write_error,omitempty"`
	Movements     map[string][]map[string]any `json:"movements,omitempty"`
	Value         any                         `json:"value,omitempty"`
	PreviousValue any                         `json:"previous_value,omitempty"`
	Replaced      *bool                       `json:"replaced,omitempty"`
	Record        map[string]any              `json:"record,omitempty"`
	Deleted       *int                        `json:"deleted,omitempty"`
	Warnings      []string                    `json:"warnings,omitempty"`
}

// readOutput is the answer of read_object: the object in the shape of the
// update_object input plus its state.
type readOutput struct {
	Base            string                      `json:"base"`
	Type            string                      `json:"type"`
	Ref             string                      `json:"ref"`
	Presentation    string                      `json:"presentation,omitempty"`
	DeletionMark    *bool                       `json:"deletion_mark,omitempty"`
	Number          any                         `json:"number,omitempty"`
	Date            string                      `json:"date,omitempty"`
	Posted          *bool                       `json:"posted,omitempty"`
	Code            any                         `json:"code,omitempty"`
	IsFolder        *bool                       `json:"is_folder,omitempty"`
	Attributes      map[string]any              `json:"attributes,omitempty"`
	TabularSections map[string][]map[string]any `json:"tabular_sections,omitempty"`
}

// batchOutput is the answer of write_batch. results are the answers of the
// actions in order, as the single tools give them, up to the failed one.
type batchOutput struct {
	Base        string           `json:"base"`
	OK          bool             `json:"ok"`
	Written     bool             `json:"written"`
	DryRun      bool             `json:"dry_run"`
	Results     []map[string]any `json:"results"`
	FailedIndex *int             `json:"failed_index,omitempty"`
}

// createdItem is one object the extension recorded on a create with a tag.
type createdItem struct {
	Type         string `json:"type"`
	Ref          string `json:"ref"`
	Presentation string `json:"presentation,omitempty"`
	Tag          string `json:"tag,omitempty"`
	Created      string `json:"created,omitempty"`
	DeletionMark *bool  `json:"deletion_mark"`
}

type createdOutput struct {
	Base  string        `json:"base"`
	Items []createdItem `json:"items"`
}

// cleanupItem is the result of marking one recorded object.
type cleanupItem struct {
	Type         string `json:"type"`
	Ref          string `json:"ref"`
	Presentation string `json:"presentation,omitempty"`
	DeletionMark bool   `json:"deletion_mark"`
	OK           bool   `json:"ok"`
	Error        string `json:"error,omitempty"`
}

type cleanupOutput struct {
	Base   string        `json:"base"`
	OK     bool          `json:"ok"`
	DryRun bool          `json:"dry_run"`
	Items  []cleanupItem `json:"items"`
}

// jobOutput is the state of a background run of a scheduled job, the answer of
// run_scheduled_job and scheduled_job_status.
type jobOutput struct {
	Base     string         `json:"base"`
	Name     string         `json:"name"`
	JobID    string         `json:"job_id"`
	State    string         `json:"state"`
	Messages []writeMessage `json:"messages,omitempty"`
	Error    string         `json:"error,omitempty"`
	Started  string         `json:"started,omitempty"`
	Finished string         `json:"finished,omitempty"`
}

type jobSetOutput struct {
	Base          string `json:"base"`
	Name          string `json:"name"`
	Use           bool   `json:"use"`
	PeriodSeconds *int   `json:"period_seconds,omitempty"`
}

func (o *writeOutput) setBase(base string)   { o.Base = base }
func (o *readOutput) setBase(base string)    { o.Base = base }
func (o *batchOutput) setBase(base string)   { o.Base = base }
func (o *createdOutput) setBase(base string) { o.Base = base }
func (o *cleanupOutput) setBase(base string) { o.Base = base }
func (o *jobOutput) setBase(base string)     { o.Base = base }
func (o *jobSetOutput) setBase(base string)  { o.Base = base }

// baseSetter is an output type whose base field the tool fills.
type baseSetter[T any] interface {
	*T
	setBase(base string)
}

// addWriteTool registers one write tool that posts its input to path and
// answers with the decoded extension answer plus the base it went to.
func addWriteTool[In writeInput, Out any, PO baseSetter[Out]](server *mcp.Server, wp writeProvider, name, description, path string) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
			var zero Out
			if v, ok := any(in).(interface{ validate() error }); ok {
				if err := v.validate(); err != nil {
					return nil, zero, err
				}
			}
			client, base, err := resolveWrite(wp, in.target())
			if err != nil {
				return nil, zero, err
			}
			var out Out
			if err := client.Do(ctx, path, in.body(), &out); err != nil {
				return nil, zero, fmt.Errorf("base %s: %w", base, err)
			}
			PO(&out).setBase(base)
			return nil, out, nil
		})
}

// writeToolNames lists the tools of the write profile, in registration order.
var writeToolNames = []string{
	"create_object", "update_object", "post_document", "unpost_document",
	"set_deletion_mark", "set_constant", "write_register_record", "delete_register_record",
	"read_object", "write_batch", "list_created", "cleanup_created",
	"run_scheduled_job", "scheduled_job_status", "set_scheduled_job",
}

// writeDryRunToolNames are the write tools that take dry_run; the instructions
// tell the agent to call them with dry_run=true first.
// TestWriteDryRunToolNames keeps it in step with the input schemas.
var writeDryRunToolNames = []string{
	"create_object", "update_object", "post_document", "unpost_document",
	"set_deletion_mark", "set_constant", "write_register_record", "delete_register_record",
	"write_batch", "cleanup_created",
}

// registerWriteTools wires the write actions of the MCPЗапись extension.
func registerWriteTools(server *mcp.Server, wp writeProvider) {
	const baseHint = " Pass base=<name> to target one base for this call."
	const dryRunHint = " Call it with dry_run=true first, then without it; a number or code in a dry_run answer is provisional, take the one from the real write." + baseHint
	const movementsHint = " Movements of a posted document come back after a real posting too, compact by default (Dr, Cr, amount, subconto as presentations, no empty fields); movements=full gives all record fields, movements=none drops them. warnings in the answer name what the base changed on its own (a subscription moved the document time)."
	addWriteTool[objectWriteInput, writeOutput](server, wp, "create_object",
		"Creates a catalog item or a document in a TEST base, as a user would from its form: filling defaults, fill check, write (mode=post also posts a document); is_folder=true creates a group of a hierarchical catalog. Fill it as the form would: based_on (Создать на основании), fill_data (filling values) or copy_from (a copy), one of them; empty accounting accounts of a document are filled after your attributes unless fill_accounts=false. tag records the object for list_created and cleanup_created. Fill-check messages and a refused write come back as ok=false with messages/write_error, nothing is written then; fix the data and repeat."+movementsHint+dryRunHint,
		source.WritePathCreate)
	addWriteTool[objectWriteInput, writeOutput](server, wp, "update_object",
		"Changes attributes and tabular sections of an existing catalog item or document in a TEST base; a tabular section that is sent replaces all its rows, the others stay: read_object gives the current rows in the same shape. fill_accounts=true fills the empty accounting accounts as the form does; based_on, fill_data, copy_from and tag are create only. The object is locked while it is written, so an object open in a user's form is not overwritten (locked error)."+movementsHint+dryRunHint,
		source.WritePathUpdate)
	addWriteTool[documentStateInput, writeOutput](server, wp, "post_document",
		"Posts a document in a TEST base, as the Post button does. With dry_run=true the answer lists the movements the posting would make (registers and their records) and nothing stays: use it to check posting without leaving data."+movementsHint+dryRunHint,
		source.WritePathPost)
	addWriteTool[documentStateInput, writeOutput](server, wp, "unpost_document",
		"Cancels the posting of a document in a TEST base: its movements are removed, the document stays."+dryRunHint,
		source.WritePathUnpost)
	addWriteTool[deletionMarkInput, writeOutput](server, wp, "set_deletion_mark",
		"Sets (value=true) or clears (value=false) the deletion mark of a catalog item or document in a TEST base; marking a posted document cancels its posting, as in its form. Nothing is deleted physically."+dryRunHint,
		source.WritePathDeletionMark)
	addWriteTool[constantInput, writeOutput](server, wp, "set_constant",
		"Writes the value of a constant in a TEST base; the answer has the previous value. To clear a string constant send value \"\" (an empty string), not the text null."+dryRunHint,
		source.WritePathConstant)
	addWriteTool[registerWriteInput, writeOutput](server, wp, "write_register_record",
		"Writes one record of an independent information register in a TEST base, keyed by period and dimensions; a record with the same key is replaced whole. Registers written by document posting are refused: post the document instead."+dryRunHint,
		source.WritePathRegisterWrite)
	addWriteTool[registerDeleteInput, writeOutput](server, wp, "delete_register_record",
		"Deletes the record of an independent information register in a TEST base with the given period and dimensions; deleted tells how many records there were."+dryRunHint,
		source.WritePathRegisterDelete)
	addWriteTool[readInput, readOutput](server, wp, "read_object",
		"Reads a catalog item or document of a TEST base in the shape update_object takes: attributes (a reference as {type, ref}), tabular sections as arrays of rows, plus presentation, deletion_mark, number, date and posted or code, is_folder. An empty reference comes as {type, ref: \"00000000-0000-0000-0000-000000000000\"} and an empty enum as {type, value: \"\"}; attributes and fill_data take them back the same way. Read before changing a tabular section: update_object replaces all rows of a section it gets. Writes nothing."+baseHint,
		source.WritePathRead)
	addWriteTool[batchInput, batchOutput](server, wp, "write_batch",
		"Runs up to 50 write actions in a TEST base in one transaction, all or nothing. An action refers to an object created earlier in the batch by the ref you gave it. The first refused or failed action rolls the whole batch back: ok=false, failed_index is its position in actions (from 0), results hold the answers up to it, and an input error of that action (a missing object, 404) is its result {error: {status, code, message}}, not a tool error. In a rolled-back batch every answer has written=false. The whole batch is refused (a tool error, 400) only for actions that are not an array, empty or over 50, an unknown action, dry_run inside an action or a bad tag. dry_run=true runs the whole chain and rolls all of it back, nothing stays: use it to try a chain (counterparty, contract, invoice, sale with post) without leaving data; document movements are read before the rollback."+dryRunHint,
		source.WritePathBatch)
	addWriteTool[createdInput, createdOutput](server, wp, "list_created",
		"Lists the objects of a TEST base created by create_object or write_batch with a tag: the extension records them on a real write, never on dry_run. Filter by tag and since; each item has type, ref, presentation, tag, created and deletion_mark; an object no longer in the base has deletion_mark null and presentation <объект удален>. Writes nothing."+baseHint,
		source.WritePathCreated)
	addWriteTool[cleanupInput, cleanupOutput](server, wp, "cleanup_created",
		"Sets the deletion mark on the objects of a TEST base recorded by create with the given tag (what list_created shows for it; tag is required), each in its own transaction; nothing is deleted physically, a posted document loses its posting. items tell per object whether it was marked (ok, error). Call it with dry_run=true first to see what would be marked."+baseHint,
		source.WritePathCleanup)
	addWriteTool[jobRunInput, jobOutput](server, wp, "run_scheduled_job",
		"Runs a scheduled job of a TEST base now, as Выполнить сейчас does, in a background job. Only jobs from the whitelist in the MCPЗапись extension run, any other is refused. A job may call external systems (bank, Bitrix24, Diadoc, billing) with the production settings copied into the test base: run one only when the task needs it. Waits for the end up to wait_seconds (60 by default, 120 at most); a job still running comes back with its state and job_id for scheduled_job_status."+baseHint,
		source.WritePathJobRun)
	addWriteTool[jobStatusInput, jobOutput](server, wp, "scheduled_job_status",
		"State of a background job started by run_scheduled_job in a TEST base, by its job_id: state, messages, error, started, finished. Writes nothing."+baseHint,
		source.WritePathJobStatus)
	addWriteTool[jobSetInput, jobSetOutput](server, wp, "set_scheduled_job",
		"Turns a scheduled job of a TEST base on or off (use) and sets its repeat period within a day (period_seconds); send only what changes, the rest of the schedule stays. The same whitelist as run_scheduled_job: a job turned on runs by itself and may call external systems with production settings. The answer has the job's use and period after the change."+baseHint,
		source.WritePathJobSet)
}
