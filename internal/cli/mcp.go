package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"time"

	"github.com/spf13/cobra"
)

func (a *app) mcpCmd(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Run an MCP server on stdin/stdout exposing every gomail command",
		Long: `Serve gomail as a Model Context Protocol server over stdio, so AI apps such
as Claude Desktop can do through it whatever the CLI does: search, read,
download, draft, send, reply, forward, label, archive and trash mail, and
manage signatures and profiles. The server runs on the host, so it uses this
machine's config and network.

Every tool carries MCP annotations (readOnlyHint, destructiveHint,
openWorldHint), so a client can let reads through and ask before anything is
sent or deleted. The sending tools (send, draft_send, reply_send,
forward_send) send at once, like the CLI with --yes; preview and the _draft
tools let the user see the message first.

Each tool call runs this gomail binary with --json, so --config (if given)
applies to every call. Example Claude Desktop entry (claude_desktop_config.json):

  "mcpServers": {
    "gomail": { "command": "/opt/homebrew/bin/gomail", "args": ["mcp"] }
  }`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			s := &mcpServer{version: version, run: execRunner(exe, a.cfgPath)}
			return s.serve(cmd.Context(), a.in, a.out)
		},
	}
}

// mcpRunner runs gomail with args and returns its combined output and
// whether it failed.
type mcpRunner func(ctx context.Context, args []string) (string, bool)

func execRunner(exe, cfgPath string) mcpRunner {
	return func(ctx context.Context, args []string) (string, bool) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		full := []string{"--json"}
		if cfgPath != "" {
			full = append(full, "--config", cfgPath)
		}
		full = append(full, args...)
		var stdout, stderr bytes.Buffer
		c := exec.CommandContext(ctx, exe, full...)
		c.Stdout, c.Stderr = &stdout, &stderr
		err := c.Run()
		out := bytes.TrimSpace(append(stdout.Bytes(), stderr.Bytes()...))
		if len(out) == 0 && err != nil {
			return err.Error(), true
		}
		return string(out), err != nil
	}
}

type mcpServer struct {
	version string
	run     mcpRunner
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

// serve reads newline-delimited JSON-RPC requests from r and answers on w
// until r is closed.
func (s *mcpServer) serve(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req mcpRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if err := enc.Encode(mcpResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &mcpError{-32700, "parse error"}}); err != nil {
				return err
			}
			continue
		}
		if len(req.ID) == 0 {
			continue // notification
		}
		resp := mcpResponse{JSONRPC: "2.0", ID: req.ID}
		resp.Result, resp.Error = s.handle(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func (s *mcpServer) handle(ctx context.Context, req mcpRequest) (any, *mcpError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "gomail", "version": s.version},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := make([]map[string]any, 0, len(mcpTools))
		for _, t := range mcpTools {
			list = append(list, t.schema())
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &mcpError{-32602, "invalid params: " + err.Error()}
		}
		t := findMCPTool(p.Name)
		if t == nil {
			return nil, &mcpError{-32602, "unknown tool: " + p.Name}
		}
		args, err := t.cmdArgs(mcpArgs(p.Arguments))
		if err != nil {
			return toolResult(err.Error(), true), nil
		}
		out, failed := s.run(ctx, args)
		if out == "" {
			out = "(no output)"
		}
		return toolResult(out, failed), nil
	}
	return nil, &mcpError{-32601, "method not found: " + req.Method}
}

func toolResult(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isError,
	}
}

// mcpArgs are a tool call's arguments, with typed accessors.
type mcpArgs map[string]any

func (m mcpArgs) str(k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (m mcpArgs) on(k string) bool {
	v, _ := m[k].(bool)
	return v
}

// list returns an array argument's values; a single value counts as a list
// of one.
func (m mcpArgs) list(k string) []string {
	switch v := m[k].(type) {
	case string, float64:
		if s := m.str(k); s != "" {
			return []string{s}
		}
	case []any:
		var out []string
		for _, x := range v {
			if s := (mcpArgs{"x": x}).str("x"); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// Parameter types.
const (
	pString  = "string"
	pInt     = "integer"
	pBool    = "boolean"
	pList    = "array"    // of strings
	pIntList = "intarray" // array of integers
)

// mcpParam is one tool argument and the gomail flag it becomes. A param
// without a flag is a positional argument, passed after "--".
type mcpParam struct {
	key, flag, typ, desc string
}

func (p mcpParam) schema() map[string]any {
	var s map[string]any
	switch p.typ {
	case pList:
		s = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	case pIntList:
		s = map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}
	default:
		s = map[string]any{"type": p.typ}
	}
	if p.desc != "" {
		s["description"] = p.desc
	}
	return s
}

// values returns the command-line words for the param, or nil when unset.
func (p mcpParam) values(m mcpArgs) []string {
	var vals []string
	switch p.typ {
	case pBool:
		if m.on(p.key) {
			return []string{p.flag}
		}
		return nil
	case pList, pIntList:
		vals = m.list(p.key)
	default:
		if v := m.str(p.key); v != "" {
			vals = []string{v}
		}
	}
	if p.flag == "" {
		return vals
	}
	var out []string
	for _, v := range vals {
		out = append(out, p.flag, v)
	}
	return out
}

// mcpEffect is what a tool does to the world, reported to clients as MCP
// tool annotations so they can decide what to ask the user about.
type mcpEffect int

const (
	effectRead        mcpEffect = iota // changes no mail or config
	effectWrite                        // changes mail or config; sends and deletes nothing
	effectDestructive                  // deletes or overwrites something
	effectSend                         // sends mail, which can't be undone
)

type mcpTool struct {
	name, title, desc string
	cmd               []string // gomail command, e.g. {"draft", "send"}
	fixed             []string // flags always passed, e.g. --send --yes
	params            []mcpParam
	required          []string
	noProfile         bool
	effect            mcpEffect
}

func (t *mcpTool) schema() map[string]any {
	props := map[string]any{}
	if !t.noProfile {
		props["profile"] = mcpProfileParam.schema()
	}
	for _, p := range t.params {
		props[p.key] = p.schema()
	}
	required := t.required
	if required == nil {
		required = []string{}
	}
	return map[string]any{
		"name":        t.name,
		"title":       t.title,
		"description": t.desc,
		"inputSchema": map[string]any{"type": "object", "properties": props, "required": required},
		"annotations": map[string]any{
			"title":           t.title,
			"readOnlyHint":    t.effect == effectRead,
			"destructiveHint": t.effect >= effectDestructive,
			"openWorldHint":   t.effect == effectSend,
		},
	}
}

func (t *mcpTool) param(key string) *mcpParam {
	if key == "profile" && !t.noProfile {
		return &mcpProfileParam
	}
	for i := range t.params {
		if t.params[i].key == key {
			return &t.params[i]
		}
	}
	return nil
}

// cmdArgs builds the gomail command line for a call, after checking the
// arguments.
func (t *mcpTool) cmdArgs(m mcpArgs) ([]string, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if t.param(k) == nil {
			return nil, fmt.Errorf("unknown argument %q for %s", k, t.name)
		}
	}
	for _, k := range t.required {
		if m.str(k) == "" && len(m.list(k)) == 0 {
			return nil, fmt.Errorf("missing required argument %q", k)
		}
	}
	var out, positional []string
	if !t.noProfile {
		out = append(out, mcpProfileParam.values(m)...)
	}
	out = append(append(out, t.cmd...), t.fixed...)
	for _, p := range t.params {
		if p.flag == "" {
			positional = append(positional, p.values(m)...)
		} else {
			out = append(out, p.values(m)...)
		}
	}
	if len(positional) > 0 {
		out = append(append(out, "--"), positional...)
	}
	return out, nil
}

func findMCPTool(name string) *mcpTool {
	for i := range mcpTools {
		if mcpTools[i].name == name {
			return &mcpTools[i]
		}
	}
	return nil
}

// join concatenates param lists into a new slice.
func join(sets ...[]mcpParam) []mcpParam {
	var out []mcpParam
	for _, s := range sets {
		out = append(out, s...)
	}
	return out
}

var (
	mcpProfileParam = mcpParam{"profile", "--profile", pString, "Account profile (name or email); see the profiles tool. Defaults to the config's default_profile."}

	idParam  = mcpParam{"id", "", pString, "Gmail message id (hex, as shown in list/search results)"}
	idsParam = mcpParam{"ids", "", pList, "Gmail message ids (hex, as shown in list/search results)"}

	threadParam = mcpParam{"thread", "--thread", pBool, "Apply to every message in each id's thread"}

	mcpPaging = []mcpParam{
		{"limit", "--limit", pInt, "Maximum number of messages (default 25)"},
		{"offset", "--offset", pInt, "Skip this many of the newest matches"},
		{"page", "--page", pInt, "Page number, 1-based (an alternative to offset)"},
		{"snippets", "--snippets", pBool, "Include a short body preview for each message"},
		{"unread", "--unread", pBool, "Only unread messages"},
	}

	mcpMessage = []mcpParam{
		{"to", "--to", pList, `Recipients ("Name <a@b.com>"; comma-separated works too)`},
		{"cc", "--cc", pList, ""},
		{"bcc", "--bcc", pList, ""},
		{"reply_to", "--reply-to", pString, "Reply-To address(es)"},
		{"from", "--from", pString, "From address (default: the profile's). Must be the profile's own address or one of its aliases (see profiles): sending from anything else is refused"},
		{"subject", "--subject", pString, ""},
		{"body", "--body", pString, "Plain-text body"},
		{"body_file", "--body-file", pString, "Read the plain-text body from this file on this machine"},
		{"markdown", "--markdown", pString, "Markdown body, sent as HTML plus plain text; use instead of body"},
		{"markdown_file", "--markdown-file", pString, "Read the Markdown body from this file on this machine"},
		{"html", "--html", pString, "HTML body (a plain-text version is generated unless body is also given)"},
		{"html_file", "--html-file", pString, "Read the HTML body from this file on this machine"},
		{"attach", "--attach", pList, "Paths of files on this machine to attach"},
		{"inline", "--inline", pList, `Image files on this machine to embed in the HTML body, referenced as <img src="cid:FILENAME">`},
		{"signature", "--signature", pString, "Signature name (default: the profile's default signature); see signature_list"},
		{"no_signature", "--no-signature", pBool, "Don't add a signature"},
	}

	// mcpPreviewOut shapes a preview. --raw and --show-html are left out:
	// the JSON preview always carries the text and HTML.
	mcpPreviewOut = []mcpParam{
		{"eml", "--eml", pString, "Also save the raw message to this .eml file on this machine"},
		{"open", "--open", pBool, "Open the HTML version in a browser on this machine, for the user to look at"},
	}

	replyAll          = mcpParam{"all", "--all", pBool, "Reply to all recipients"}
	noAttachments     = mcpParam{"no_attachments", "--no-attachments", pBool, "Don't include the original message's attachments"}
	forwardRecipients = []string{"id", "to"}
)

const sendWarning = " Sends immediately and can't be undone: only call it once the user has seen exactly this message (a preview or a draft) and said to send it."

// mcpUncovered lists the CLI flags the MCP server deliberately leaves out,
// and why. TestMCPCoversCLI fails on any other flag that no tool passes.
var mcpUncovered = map[string]string{
	"attachments --stdout":         "binary output; save to a directory with output instead",
	"profile add --password-stdin": "the server has no stdin to pass on; use password_env or password_cmd",
	"profile add --ask-password":   "interactive prompt",
	"draft list --label":           "always Drafts; use list for other labels",
	"draft show --mark-read":       "drafts have no unread state worth changing",
	"send --dry-run":               "the preview tool does this",
	"send --open":                  "only shapes the confirmation preview, which --yes skips; use preview",
	"send --eml":                   "only shapes the confirmation preview, which --yes skips; use preview",
	"send --raw":                   "only shapes the confirmation preview, which --yes skips; use preview",
	"send --show-html":             "only shapes the confirmation preview, which --yes skips; use preview",
	"preview --raw":                "ignored with --json; the preview carries text and html",
	"preview --show-html":          "ignored with --json; the preview carries text and html",
	"reply --raw":                  "ignored with --json; the preview carries text and html",
	"reply --show-html":            "ignored with --json; the preview carries text and html",
	"forward --raw":                "ignored with --json; the preview carries text and html",
	"forward --show-html":          "ignored with --json; the preview carries text and html",
}

var mcpTools = []mcpTool{
	// Accounts and config.
	{
		name: "profiles", title: "List profiles", desc: "List the configured account profiles.",
		cmd: []string{"profile", "list"}, noProfile: true,
	},
	{
		name: "profile_test", title: "Test profile", desc: "Check that a profile's IMAP and SMTP logins work.",
		cmd: []string{"profile", "test"}, noProfile: true,
		params: []mcpParam{{"name", "", pString, "Profile to test (default: the default profile)"}},
	},
	{
		name: "profile_add", title: "Add or change profile", effect: effectDestructive,
		desc: "Add an account profile, or change an existing one (only the fields given change). The app password can't be passed here: give password_env (an environment variable the gomail mcp process can see) or password_cmd (a shell command that prints it, e.g. a keychain lookup). To store a password in the config, the user runs `gomail profile add` in a terminal.",
		cmd:  []string{"profile", "add"}, noProfile: true, required: []string{"name"},
		params: []mcpParam{
			{"name", "", pString, "Profile name, e.g. personal or work"},
			{"email", "--email", pString, "Gmail address (required for a new profile)"},
			{"display_name", "--name", pString, "Display name for the From header"},
			{"username", "--username", pString, "Login name if different from the email"},
			{"alias", "--alias", pList, "Additional send-as addresses"},
			{"default", "--default", pBool, "Make this the default profile"},
			{"password_env", "--password-env", pString, "Read the app password from this environment variable at run time"},
			{"password_cmd", "--password-cmd", pString, "Shell command that prints the app password at run time"},
			{"imap_host", "--imap-host", pString, "IMAP host (default imap.gmail.com)"},
			{"imap_port", "--imap-port", pInt, "IMAP port (default 993)"},
			{"smtp_host", "--smtp-host", pString, "SMTP host (default smtp.gmail.com)"},
			{"smtp_port", "--smtp-port", pInt, "SMTP port (default 465; 587 uses STARTTLS)"},
		},
	},
	{
		name: "profile_remove", title: "Remove profile", desc: "Remove an account profile from the config.", effect: effectDestructive,
		cmd: []string{"profile", "remove"}, noProfile: true, required: []string{"name"},
		params: []mcpParam{{"name", "", pString, "Profile name"}},
	},
	{
		name: "profile_default", title: "Set default profile", desc: "Make a profile the default.", effect: effectWrite,
		cmd: []string{"profile", "default"}, noProfile: true, required: []string{"name"},
		params: []mcpParam{{"name", "", pString, "Profile name"}},
	},
	{
		name: "config_path", title: "Config path", desc: "Show the config file's location.",
		cmd: []string{"config", "path"}, noProfile: true,
	},
	{
		name: "config_init", title: "Create config", desc: "Write a commented example config file (refuses to overwrite an existing one).", effect: effectWrite,
		cmd: []string{"config", "init"}, noProfile: true,
	},

	// Reading.
	{
		name: "labels", title: "List labels", desc: "List labels/folders (Inbox, Sent, Drafts, user labels...).",
		cmd:    []string{"labels"},
		params: []mcpParam{{"counts", "--counts", pBool, "Include total and unread counts"}},
	},
	{
		name: "list", title: "List messages", desc: "List the newest messages in a label/folder (default inbox).",
		cmd: []string{"list"},
		params: join([]mcpParam{
			{"label", "--label", pString, "inbox, sent, drafts, all, trash, spam, starred, important, or a label name"},
		}, mcpPaging),
	},
	{
		name: "search", title: "Search mail", desc: "Search with Gmail search syntax (from:, to:, subject:, has:attachment, in:sent, after:2026/01/01, is:unread, ...). Searches All Mail unless a label is given.",
		cmd: []string{"search"}, required: []string{"query"},
		params: join([]mcpParam{
			{"query", "", pString, "Gmail search query"},
			{"label", "--label", pString, "Restrict to this label/folder (default all)"},
		}, mcpPaging),
	},
	{
		name: "read", title: "Read message", desc: "Show one message. Doesn't mark it read unless mark_read is set.",
		cmd: []string{"read"}, required: []string{"id"},
		params: []mcpParam{
			idParam,
			{"headers", "--headers", pBool, "Include all headers"},
			{"html", "--html", pBool, "Include the HTML body"},
			{"raw", "--raw", pBool, "Return the raw RFC 822 message instead"},
			{"mark_read", "--mark-read", pBool, "Mark the message as read"},
			{"open", "--open", pBool, "Open the HTML body in a browser on this machine, for the user to look at"},
		},
	},
	{
		name: "thread", title: "Read thread", desc: "Show a whole conversation (thread id or any message id in it).",
		cmd: []string{"thread"}, required: []string{"id"},
		params: []mcpParam{
			idParam,
			{"full", "--full", pBool, "Keep quoted reply text"},
			{"html", "--html", pBool, "Include HTML bodies"},
		},
	},
	{
		name: "attachments", title: "Attachments", desc: "List a message's attachments, or save them into a directory on this machine.",
		cmd: []string{"attachments"}, required: []string{"id"},
		params: []mcpParam{
			idParam,
			{"output", "--output", pString, "Directory to save into (omit to only list)"},
			{"name", "--name", pString, "Only attachments whose filename matches this glob, e.g. *.pdf"},
			{"index", "--index", pIntList, "Only these attachment numbers (as listed)"},
			{"include_inline", "--include-inline", pBool, "Also save inline images"},
		},
	},
	{
		name: "download", title: "Download thread", desc: "Download a whole thread (or one message) to a folder on this machine: thread.md transcript, thread.json, each message as .eml and .html, and the attachments.",
		cmd: []string{"download"}, required: []string{"id"},
		params: []mcpParam{
			idParam,
			{"output", "--output", pString, "Destination folder (default ./<thread-id>-<subject> in the server's working directory)"},
			{"message", "--message", pBool, "Only this message, not its whole thread"},
			{"full", "--full", pBool, "Keep quoted reply text in thread.md"},
			{"no_attachments", "--no-attachments", pBool, "Skip attachments"},
			{"include_inline", "--include-inline", pBool, "Also save inline images as files"},
		},
	},

	// Organising.
	{
		name: "label_create", title: "Create label", desc: "Create a label.", effect: effectWrite,
		cmd: []string{"label", "create"}, required: []string{"name"},
		params: []mcpParam{{"name", "", pString, "Label name; use / to nest, e.g. Clients/Acme"}},
	},
	{
		name: "modify", title: "Modify messages", desc: "Add/remove labels, mark read/unread, star/unstar or archive messages.", effect: effectWrite,
		cmd: []string{"modify"}, required: []string{"ids"},
		params: []mcpParam{
			idsParam,
			{"add_label", "--add-label", pList, "Labels to add (inbox, starred and important work too)"},
			{"remove_label", "--remove-label", pList, "Labels to remove"},
			{"read", "--read", pBool, "Mark as read"},
			{"unread", "--unread", pBool, "Mark as unread"},
			{"star", "--star", pBool, "Star"},
			{"unstar", "--unstar", pBool, "Remove the star"},
			{"archive", "--archive", pBool, "Remove from the inbox"},
			threadParam,
		},
	},
	{
		name: "archive", title: "Archive", desc: "Remove messages from the inbox (they stay in All Mail).", effect: effectWrite,
		cmd: []string{"archive"}, required: []string{"ids"},
		params: []mcpParam{idsParam, threadParam},
	},
	{
		name: "trash", title: "Trash", desc: "Move messages to Trash (Gmail deletes them for good after 30 days).", effect: effectDestructive,
		cmd: []string{"trash"}, required: []string{"ids"},
		params: []mcpParam{idsParam, threadParam},
	},

	// New messages.
	{
		name: "preview", title: "Preview message", desc: "Build a new message and show exactly what would be sent. Sends and saves nothing.",
		cmd: []string{"preview"}, params: join(mcpMessage, mcpPreviewOut),
	},
	{
		name: "send", title: "Send message", desc: "Compose and send a new message in one call: it is saved to Drafts and that draft is sent, as draft_send does. Returns the sent message's id, message_id and thread_id. If sending fails the message stays in Drafts and the error names the draft." + sendWarning, effect: effectSend,
		cmd: []string{"send"}, fixed: []string{"--yes"}, params: mcpMessage,
	},

	// Drafts.
	{
		name: "draft_list", title: "List drafts", desc: "List drafts.",
		cmd: []string{"draft", "list"}, params: mcpPaging,
	},
	{
		name: "draft_show", title: "Show draft", desc: "Show a draft.",
		cmd: []string{"draft", "show"}, required: []string{"id"},
		params: []mcpParam{
			idParam,
			{"headers", "--headers", pBool, "Include all headers"},
			{"html", "--html", pBool, "Include the HTML body"},
			{"raw", "--raw", pBool, "Return the raw RFC 822 message instead"},
			{"open", "--open", pBool, "Open the HTML body in a browser on this machine, for the user to look at"},
		},
	},
	{
		name: "draft_create", title: "Create draft", desc: "Save a new message to Drafts. Does not send.", effect: effectWrite,
		cmd: []string{"draft", "create"}, params: mcpMessage,
	},
	{
		name: "draft_update", title: "Update draft", effect: effectWrite,
		desc: "Change a draft; anything not given is kept. Gmail drafts can't be edited in place, so the draft is replaced and gets a NEW id (returned). Does not send.",
		cmd:  []string{"draft", "update"}, required: []string{"id"},
		params: join([]mcpParam{idParam}, mcpMessage, []mcpParam{
			{"add_recipients", "--add-recipients", pBool, "Add to/cc/bcc to the existing lists instead of replacing them"},
			{"clear_attachments", "--clear-attachments", pBool, "Drop the draft's existing attachments"},
		}),
	},
	{
		name: "draft_send", title: "Send draft", desc: "Send a saved draft (from draft_create, reply_draft, forward_draft or Gmail itself) exactly as it is: body, signature, attachments and threading are not changed. Then the draft is removed from Drafts and Gmail files one copy in Sent. Returns the sent message's id, message_id and thread_id. If sending fails the draft is left untouched." + sendWarning, effect: effectSend,
		cmd: []string{"draft", "send"}, fixed: []string{"--yes"}, required: []string{"id"},
		params: []mcpParam{idParam},
	},
	{
		name: "draft_delete", title: "Delete drafts", desc: "Delete drafts.", effect: effectDestructive,
		cmd: []string{"draft", "delete"}, required: []string{"ids"},
		params: []mcpParam{{"ids", "", pList, "Draft ids"}},
	},

	// Replies.
	{
		name: "reply_preview", title: "Preview reply", desc: "Build a reply to a message and show exactly what would be sent. Sends and saves nothing.",
		cmd: []string{"reply"}, required: []string{"id"},
		params: join([]mcpParam{idParam, replyAll}, mcpMessage, mcpPreviewOut),
	},
	{
		name: "reply_draft", title: "Draft reply", desc: "Save a reply to a message as a draft in its thread. Does not send.", effect: effectWrite,
		cmd: []string{"reply"}, fixed: []string{"--draft"}, required: []string{"id"},
		params: join([]mcpParam{idParam, replyAll}, mcpMessage),
	},
	{
		name: "reply_send", title: "Send reply", desc: "Reply to a message, in its thread." + sendWarning, effect: effectSend,
		cmd: []string{"reply"}, fixed: []string{"--send", "--yes"}, required: []string{"id"},
		params: join([]mcpParam{idParam, replyAll}, mcpMessage),
	},

	// Forwards.
	{
		name: "forward_preview", title: "Preview forward", desc: "Build a forward of a message, with its attachments, and show exactly what would be sent. Sends and saves nothing.",
		cmd: []string{"forward"}, required: forwardRecipients,
		params: join([]mcpParam{idParam, noAttachments}, mcpMessage, mcpPreviewOut),
	},
	{
		name: "forward_draft", title: "Draft forward", desc: "Save a forward of a message, with its attachments, as a draft. Does not send.", effect: effectWrite,
		cmd: []string{"forward"}, fixed: []string{"--draft"}, required: forwardRecipients,
		params: join([]mcpParam{idParam, noAttachments}, mcpMessage),
	},
	{
		name: "forward_send", title: "Send forward", desc: "Forward a message with its attachments." + sendWarning, effect: effectSend,
		cmd: []string{"forward"}, fixed: []string{"--send", "--yes"}, required: forwardRecipients,
		params: join([]mcpParam{idParam, noAttachments}, mcpMessage),
	},

	// Signatures.
	{
		name: "signature_list", title: "List signatures", desc: "List the profile's signatures.",
		cmd: []string{"signature", "list"},
	},
	{
		name: "signature_show", title: "Show signature", desc: "Show a signature's text and HTML.",
		cmd: []string{"signature", "show"}, required: []string{"name"},
		params: []mcpParam{
			{"name", "", pString, "Signature name"},
			{"open", "--open", pBool, "Open the HTML version in a browser on this machine, for the user to look at"},
		},
	},
	{
		name: "signature_set", title: "Set signature", desc: "Create or replace a signature.", effect: effectDestructive,
		cmd: []string{"signature", "set"}, required: []string{"name"},
		params: []mcpParam{
			{"name", "", pString, "Signature name"},
			{"text", "--text", pString, "Plain-text signature"},
			{"text_file", "--text-file", pString, "Read the plain-text signature from this file on this machine"},
			{"html", "--html", pString, "HTML signature"},
			{"html_file", "--html-file", pString, "Read the HTML signature from this file on this machine"},
			{"link", "--link", pBool, "Store the file paths instead of copying the files' contents"},
			{"description", "--description", pString, "Short note on when to use it"},
			{"default", "--default", pBool, "Make it the profile's default signature"},
		},
	},
	{
		name: "signature_remove", title: "Remove signature", desc: "Delete a signature.", effect: effectDestructive,
		cmd: []string{"signature", "remove"}, required: []string{"name"},
		params: []mcpParam{{"name", "", pString, "Signature name"}},
	},
	{
		name: "signature_default", title: "Set default signature", desc: "Set the profile's default signature.", effect: effectWrite,
		cmd: []string{"signature", "default"}, required: []string{"name"},
		params: []mcpParam{{"name", "", pString, `Signature name, or "none" for no default`}},
	},
}
