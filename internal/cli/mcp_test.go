package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// mcpExchange feeds lines to a server whose runner records the gomail
// command line, and returns the decoded responses.
func mcpExchange(t *testing.T, lines ...string) ([]map[string]any, [][]string) {
	t.Helper()
	var calls [][]string
	s := &mcpServer{version: "test", run: func(ctx context.Context, args []string) (string, bool) {
		calls = append(calls, args)
		return `{"ok":true}`, false
	}}
	var out strings.Builder
	if err := s.serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")), &out); err != nil {
		t.Fatal(err)
	}
	var resps []map[string]any
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad response %q: %v", sc.Text(), err)
		}
		resps = append(resps, m)
	}
	return resps, calls
}

func callLine(name, args string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
}

func TestMCPInitializeAndList(t *testing.T) {
	resps, _ := mcpExchange(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`,
	)
	if len(resps) != 3 {
		t.Fatalf("got %d responses, want 3 (notifications get none)", len(resps))
	}
	init := resps[0]["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" {
		t.Errorf("protocolVersion = %v", init["protocolVersion"])
	}
	tools := resps[1]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(mcpTools) {
		t.Errorf("listed %d tools, want %d", len(tools), len(mcpTools))
	}
	if resps[2]["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Errorf("unknown method: %v", resps[2])
	}
}

// Tools that send mail must say so to the client, so it asks the user first;
// tools that only read must say that, so it needn't.
func TestMCPAnnotations(t *testing.T) {
	names := map[string]bool{}
	for _, tool := range mcpTools {
		if names[tool.name] {
			t.Errorf("duplicate tool %q", tool.name)
		}
		names[tool.name] = true
		ann := tool.schema()["annotations"].(map[string]any)
		sends := false
		for _, f := range tool.fixed {
			sends = sends || f == "--send" || (f == "--yes" && tool.cmd[len(tool.cmd)-1] == "send")
		}
		if sends != (tool.effect == effectSend) {
			t.Errorf("%s: sends=%v but effect=%v", tool.name, sends, tool.effect)
		}
		if sends && (ann["destructiveHint"] != true || ann["openWorldHint"] != true || ann["readOnlyHint"] != false) {
			t.Errorf("%s sends mail but is annotated %v", tool.name, ann)
		}
		if sends && !strings.Contains(tool.desc, "can't be undone") {
			t.Errorf("%s sends mail but its description doesn't warn", tool.name)
		}
		if tool.title == "" || tool.desc == "" {
			t.Errorf("%s: missing title or description", tool.name)
		}
	}
}

// TestMCPCoversCLI keeps the MCP server at parity with the CLI: every
// command needs a tool, and every flag a tool param (or an entry in
// mcpUncovered saying why not).
func TestMCPCoversCLI(t *testing.T) {
	root := (&app{}).rootCmd("test")
	covered := map[string]map[string]bool{}
	for _, tool := range mcpTools {
		c, rest, err := root.Find(tool.cmd)
		path := strings.Join(tool.cmd, " ")
		if err != nil || len(rest) > 0 || c.CommandPath() != "gomail "+path {
			t.Errorf("tool %s: gomail %s is not a command", tool.name, path)
			continue
		}
		if covered[path] == nil {
			covered[path] = map[string]bool{}
		}
		var flags []string
		flags = append(flags, tool.fixed...)
		for _, p := range tool.params {
			if p.flag != "" {
				flags = append(flags, p.flag)
			}
		}
		for _, f := range flags {
			name := strings.TrimPrefix(f, "--")
			if c.Flags().Lookup(name) == nil {
				t.Errorf("tool %s: gomail %s has no flag %s", tool.name, path, f)
			}
			covered[path][name] = true
		}
	}
	for k := range mcpUncovered {
		path, flag, _ := strings.Cut(k, " --")
		c, _, err := root.Find(strings.Fields(path))
		if err != nil || c.Flags().Lookup(flag) == nil {
			t.Errorf("mcpUncovered: stale entry %q", k)
		}
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			walk(sub)
		}
		if !c.Runnable() || c == root {
			return
		}
		path := strings.TrimPrefix(c.CommandPath(), "gomail ")
		if path == "mcp" || path == "help" || strings.HasPrefix(path, "completion") {
			return
		}
		if covered[path] == nil {
			t.Errorf("no MCP tool runs gomail %s", path)
			return
		}
		c.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
			if f.Name == "help" || covered[path][f.Name] {
				return
			}
			if _, ok := mcpUncovered[path+" --"+f.Name]; !ok {
				t.Errorf("gomail %s --%s has no MCP param (add one, or a reason to mcpUncovered)", path, f.Name)
			}
		})
	}
	walk(root)
}

// Every tool, called with every param set, must build a command line that
// gomail itself accepts.
func TestMCPArgsParse(t *testing.T) {
	for _, tool := range mcpTools {
		m := mcpArgs{}
		for _, p := range append([]mcpParam{mcpProfileParam}, tool.params...) {
			if p.key == "profile" && tool.noProfile {
				continue
			}
			switch p.typ {
			case pBool:
				m[p.key] = true
			case pInt:
				m[p.key] = float64(2)
			case pList:
				m[p.key] = []any{"a@b.com", "c@d.com"}
			case pIntList:
				m[p.key] = []any{float64(1), float64(3)}
			default:
				m[p.key] = "x"
			}
		}
		args, err := tool.cmdArgs(m)
		if err != nil {
			t.Errorf("%s: %v", tool.name, err)
			continue
		}
		root := (&app{}).rootCmd("test")
		c, rest, err := root.Find(args)
		if err == nil {
			err = c.ParseFlags(rest)
		}
		if err != nil {
			t.Errorf("%s: gomail %q: %v", tool.name, args, err)
		}
	}
}

func TestMCPToolArgs(t *testing.T) {
	cases := []struct {
		name string
		args string
		want []string
	}{
		{"profiles", `{}`, []string{"profile", "list"}},
		{"search", `{"profile":"work","query":"from:a@b.com in:sent","limit":5,"snippets":true}`,
			[]string{"--profile", "work", "search", "--limit", "5", "--snippets", "--", "from:a@b.com in:sent"}},
		{"read", `{"id":"18c3f2a1b2c3d4e5"}`, []string{"read", "--", "18c3f2a1b2c3d4e5"}},
		{"reply_draft", `{"id":"18c3f2a1b2c3d4e5","all":true,"cc":["x@y.com"],"markdown":"**hi**"}`,
			[]string{"reply", "--draft", "--all", "--cc", "x@y.com", "--markdown", "**hi**", "--", "18c3f2a1b2c3d4e5"}},
		{"reply_send", `{"id":"18c3f2a1b2c3d4e5","body":"Thanks"}`,
			[]string{"reply", "--send", "--yes", "--body", "Thanks", "--", "18c3f2a1b2c3d4e5"}},
		{"forward_draft", `{"id":"18c3f2a1b2c3d4e5","to":"a@b.com"}`,
			[]string{"forward", "--draft", "--to", "a@b.com", "--", "18c3f2a1b2c3d4e5"}},
		{"send", `{"profile":"personal","to":["a@b.com","c@d.com"],"subject":"Hi","body":"Hello","signature":"no-phone"}`,
			[]string{"--profile", "personal", "send", "--yes", "--to", "a@b.com", "--to", "c@d.com", "--subject", "Hi", "--body", "Hello", "--signature", "no-phone"}},
		{"draft_send", `{"id":"18c3f2a1b2c3d4e5"}`, []string{"draft", "send", "--yes", "--", "18c3f2a1b2c3d4e5"}},
		{"preview", `{"to":"a@b.com","open":true}`, []string{"preview", "--to", "a@b.com", "--open"}},
		{"modify", `{"ids":["aa","bb"],"add_label":"Clients/Acme","read":true,"thread":true}`,
			[]string{"modify", "--add-label", "Clients/Acme", "--read", "--thread", "--", "aa", "bb"}},
		{"trash", `{"ids":"aa"}`, []string{"trash", "--", "aa"}},
		{"attachments", `{"id":"aa","output":"/tmp/x","index":[1,3]}`,
			[]string{"attachments", "--output", "/tmp/x", "--index", "1", "--index", "3", "--", "aa"}},
		{"signature_default", `{"name":"none"}`, []string{"signature", "default", "--", "none"}},
		{"profile_add", `{"name":"work","email":"me@x.com","display_name":"Me","password_env":"WORK_PW","default":true}`,
			[]string{"profile", "add", "--email", "me@x.com", "--name", "Me", "--default", "--password-env", "WORK_PW", "--", "work"}},
	}
	for _, c := range cases {
		resps, calls := mcpExchange(t, callLine(c.name, c.args))
		if len(calls) != 1 || !reflect.DeepEqual(calls[0], c.want) {
			t.Errorf("%s: ran %q, want %q", c.name, calls, c.want)
		}
		if resps[0]["result"].(map[string]any)["isError"] != false {
			t.Errorf("%s: isError set", c.name)
		}
	}
}

func TestMCPBadArguments(t *testing.T) {
	cases := []struct{ name, args, want string }{
		{"search", `{}`, `missing required argument "query"`},
		{"forward_send", `{"id":"aa"}`, `missing required argument "to"`},
		{"send", `{"to":"a@b.com","tos":"c@d.com"}`, `unknown argument "tos"`},
		{"profiles", `{"profile":"work"}`, `unknown argument "profile"`},
	}
	for _, c := range cases {
		resps, calls := mcpExchange(t, callLine(c.name, c.args))
		if len(calls) != 0 {
			t.Errorf("%s %s: ran gomail anyway: %q", c.name, c.args, calls)
		}
		res := resps[0]["result"].(map[string]any)
		text := res["content"].([]any)[0].(map[string]any)["text"].(string)
		if res["isError"] != true || !strings.Contains(text, c.want) {
			t.Errorf("%s %s: got %v, want error %q", c.name, c.args, res, c.want)
		}
	}
}
