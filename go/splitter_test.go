package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func splitterTestTools() []chatTool {
	return []chatTool{
		{Function: chatFunction{
			Name:       "Read",
			Parameters: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}`),
		}},
		{Function: chatFunction{
			Name:       "LS",
			Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		}},
		{Function: chatFunction{
			Name:       "Grep",
			Parameters: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"},"output_mode":{"type":"string"},"-n":{"type":"boolean"}},"required":["pattern"]}`),
		}},
		{Function: chatFunction{
			Name:       "edit",
			Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"line":{"type":"integer"},"content":{"type":"string"}},"required":["path","content"]}`),
		}},
		{Function: chatFunction{
			Name:       "Bash",
			Parameters: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`),
		}},
		{Function: chatFunction{
			Name:       "get_weather",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"},"days":{"type":"integer"}},"required":["city"]}`),
		}},
		{Function: chatFunction{
			Name:       "ping",
			Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		}},
	}
}

type splitterSummary struct {
	text      string
	reasoning string
	calls     []struct {
		name string
		args map[string]any
	}
	err string
}

func runSplitter(t *testing.T, tools []chatTool, chunks ...string) splitterSummary {
	t.Helper()
	s := newTextSplitter(tools)
	var out splitterSummary
	consume := func(r splitResult) {
		out.text += r.Text
		out.reasoning += r.Reasoning
		for _, c := range r.Calls {
			var m map[string]any
			if err := json.Unmarshal([]byte(c.Args), &m); err != nil {
				t.Fatalf("call %s has invalid JSON args %q: %v", c.Name, c.Args, err)
			}
			out.calls = append(out.calls, struct {
				name string
				args map[string]any
			}{name: c.Name, args: m})
		}
		if r.Err != "" && out.err == "" {
			out.err = r.Err
		}
	}
	for _, ch := range chunks {
		consume(s.feed(ch))
	}
	consume(s.flush())
	if s.broken && out.err == "" {
		out.err = s.brokenText
	}
	return out
}

func splitIntoRunes(s string) []string {
	runes := []rune(s)
	out := make([]string, len(runes))
	for i, r := range runes {
		out[i] = string(r)
	}
	return out
}

func splitIntoChunks(s string, step int) []string {
	runes := []rune(s)
	var out []string
	for i := 0; i < len(runes); i += step {
		end := i + step
		if end > len(runes) {
			end = len(runes)
		}
		out = append(out, string(runes[i:end]))
	}
	return out
}

func TestTextSplitterFormats(t *testing.T) {
	tools := splitterTestTools()

	issue3DSML := "<｜｜DSML｜｜ calls>\n" +
		"<｜｜DSML｜｜ invoke name=\"Read\">\n" +
		"<｜｜DSML｜｜ parameter name=\"file_path\" string=\"true\">/etc/hostname</｜｜DSML｜｜ parameter>\n" +
		"</｜｜DSML｜｜ invoke>\n" +
		"</｜｜DSML｜｜ calls>"

	issue3V4ProXML := "我来搜索代码库中的 TODO 注释。\n\n" +
		"先快速查看一下项目结构，同时搜索 TODO 相关内容。\n\n" +
		"<tool_calls>\n" +
		"<tool_calls>\n" +
		"<invoke name=\"LS\">\n" +
		"<parameter name=\"path\">.</parameter>\n" +
		"</invoke>\n" +
		"<invoke name=\"Grep\">\n" +
		"<parameter name=\"pattern\">TODO|FIXME|XXX|HACK|todo|fixme</parameter>\n" +
		"<parameter name=\"output_mode\">content</parameter>\n" +
		"<parameter name=\"-n\">true</parameter>\n" +
		"</invoke>\n" +
		"</tool_calls>"

	type wantCall struct {
		name string
		args map[string]any
	}

	cases := []struct {
		name          string
		input         string
		wantText      string
		wantReasoning string
		wantCalls     []wantCall
	}{
		{
			name:  "issue3 deepseek v4.1 fullwidth double-bar DSML",
			input: issue3DSML,
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "/etc/hostname"}},
			},
		},
		{
			name:  "deepseek v3.2 single fullwidth bar DSML with typed params",
			input: "<｜DSML｜function_calls>\n<｜DSML｜invoke name=\"edit\">\n<｜DSML｜parameter name=\"path\" string=\"true\">/tmp/x.c</｜DSML｜parameter>\n<｜DSML｜parameter name=\"line\" string=\"false\">42</｜DSML｜parameter>\n<｜DSML｜parameter name=\"content\" string=\"true\">123</｜DSML｜parameter>\n</｜DSML｜invoke>\n</｜DSML｜function_calls>",
			wantCalls: []wantCall{
				{name: "edit", args: map[string]any{"path": "/tmp/x.c", "line": float64(42), "content": "123"}},
			},
		},
		{
			name:  "deepseek ASCII single and double pipe DSML",
			input: "<|DSML|tool_calls><||DSML|| invoke name=\"get_weather\"><||DSML|| parameter string=\"true\" name=\"city\">北京</||DSML|| parameter></||DSML|| invoke></|DSML|tool_calls>",
			wantCalls: []wantCall{
				{name: "get_weather", args: map[string]any{"city": "北京"}},
			},
		},
		{
			name:     "bare DSML invoke without wrapper and self-closing invoke",
			input:    "Checking.<｜DSML｜invoke name=\"Read\"><｜DSML｜parameter name=\"file_path\" string=\"true\">a.go</｜DSML｜parameter></｜DSML｜invoke>\n<｜DSML｜invoke name=\"ping\" />",
			wantText: "Checking.",
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "a.go"}},
				{name: "ping", args: map[string]any{}},
			},
		},
		{
			name:     "issue3 deepseek v4 pro duplicate tool_calls XML with lead-in text",
			input:    issue3V4ProXML,
			wantText: "我来搜索代码库中的 TODO 注释。\n\n先快速查看一下项目结构，同时搜索 TODO 相关内容。\n\n",
			wantCalls: []wantCall{
				{name: "LS", args: map[string]any{"path": "."}},
				{name: "Grep", args: map[string]any{"pattern": "TODO|FIXME|XXX|HACK|todo|fixme", "output_mode": "content", "-n": true}},
			},
		},
		{
			name:     "anthropic function_calls and antml prefix",
			input:    `<antml:function_calls><antml:invoke name="Read"><antml:parameter name="file_path">README.md</antml:parameter></antml:invoke></antml:function_calls> done`,
			wantText: "done",
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "README.md"}},
			},
		},
		{
			name:  "qwen bare function= preserves string-typed schema arg",
			input: `<function=Bash><parameter=command>[1, 2]</parameter></function>`,
			wantCalls: []wantCall{
				{name: "Bash", args: map[string]any{"command": "[1, 2]"}},
			},
		},
		{
			name:  "issue3 seed tool_call with function name attribute",
			input: `<seed:tool_call><function name="Read"><parameter name="file_path">/etc/hostname</parameter></function></seed:tool_call>`,
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "/etc/hostname"}},
			},
		},
		{
			name:  "seed tool_call with function= syntax",
			input: "<seed:tool_call>\n<function=Read>\n<parameter=file_path>/etc/hostname</parameter>\n</function>\n</seed:tool_call>",
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "/etc/hostname"}},
			},
		},
		{
			name:  "tool_call with escaped JSON quotes",
			input: `<tool_call>{\"name\":\"Bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>`,
			wantCalls: []wantCall{
				{name: "Bash", args: map[string]any{"command": "ls"}},
			},
		},
		{
			name:  "tool_call attribute-framed with parameter tags",
			input: "<tool_call name=\"Bash\">\n<parameter name=\"command\">ls -la</parameter>\n</tool_call>",
			wantCalls: []wantCall{
				{name: "Bash", args: map[string]any{"command": "ls -la"}},
			},
		},
		{
			name:  "tool_call deepseek hybrid JSON name plus parameter tags",
			input: `<tool_call>{"name":"Bash"}<parameter name="command">pwd</parameter></tool_call>`,
			wantCalls: []wantCall{
				{name: "Bash", args: map[string]any{"command": "pwd"}},
			},
		},
		{
			name:     "empty toolcall and tool_call blocks dropped without error",
			input:    `Hello <toolcall></toolcall><tool_call>  </tool_call>world`,
			wantText: "Hello world",
		},
		{
			name:  "EOF stop-token recovery for complete JSON and GLM blocks",
			input: `<tool_call>{"name":"Read","arguments":{"file_path":"/etc/hostname"}}`,
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "/etc/hostname"}},
			},
		},
		{
			name:  "EOF stop-token recovery for complete GLM block with required args",
			input: `<tool_call>Read<arg_key>file_path</arg_key><arg_value>/etc/hostname</arg_value>`,
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "/etc/hostname"}},
			},
		},
		{
			name:  "kimi k3 XTML tools channel with HTML-escaped attr",
			input: `<|open|>tools<|sep|><|open|>call tool="get_weather" index="0"<|sep|><|open|>argument key="city" type="string"<|sep|>北京<|close|>argument<|sep|><|open|>argument key="days" type="number"<|sep|>3<|close|>argument<|sep|><|close|>call<|sep|><|close|>tools<|sep|><|close|>message<|sep|>`,
			wantCalls: []wantCall{
				{name: "get_weather", args: map[string]any{"city": "北京", "days": float64(3)}},
			},
		},
		{
			name:  "kimi k2 tool_calls_section_begin",
			input: `<|tool_calls_section_begin|><|tool_call_begin|>functions.get_weather:0<|tool_call_argument_begin|>{"city":"北京"}<|tool_call_end|><|tool_calls_section_end|>`,
			wantCalls: []wantCall{
				{name: "get_weather", args: map[string]any{"city": "北京"}},
			},
		},
		{
			name:  "tool tag with name attribute and JSON body",
			input: `<tool name="get_weather"><parameter name="city">北京</parameter></tool><tool>{"name":"ping","arguments":{}}</tool>`,
			wantCalls: []wantCall{
				{name: "get_weather", args: map[string]any{"city": "北京"}},
				{name: "ping", args: map[string]any{}},
			},
		},
		{
			name:     "orphan DSML closing tag tail dropped",
			input:    "The hostname is devbox.</｜｜DSML｜｜ invoke>",
			wantText: "The hostname is devbox.",
		},
		{
			name:     "multiple orphan closing tails dropped",
			input:    "Done.</｜｜DSML｜｜ invoke></｜｜DSML｜｜ calls></seed:tool_call></tool_call><|close|>tools<|sep|>",
			wantText: "Done.",
		},
		{
			name:     "truncated orphan DSML closing tag at EOF dropped",
			input:    "Done.</｜｜DSML｜｜ inv",
			wantText: "Done.",
		},
		{
			name:     "code fence protects DSML and XML from parsing",
			input:    "Example:\n```xml\n" + issue3DSML + "\n```\nEnd.",
			wantText: "Example:\n```xml\n" + issue3DSML + "\n```\nEnd.",
		},
		{
			name:     "inline backticks protect tool_call and orphan DSML tags",
			input:    "Use `<tool_call>` and `</｜｜DSML｜｜ invoke>` literally.",
			wantText: "Use `<tool_call>` and `</｜｜DSML｜｜ invoke>` literally.",
		},
		{
			name:     "ordinary prose mentioning tags stays text",
			input:    "The <tool_calls> field and <tool> tag work when a < b and <function name=\"demo\">prose</function>.",
			wantText: "The <tool_calls> field and <tool> tag work when a < b and <function name=\"demo\">prose</function>.",
		},
		{
			name:          "reasoning object followed by DSML tool call",
			input:         `{"reasoning_content":"need host"}` + issue3DSML,
			wantReasoning: "need host",
			wantCalls: []wantCall{
				{name: "Read", args: map[string]any{"file_path": "/etc/hostname"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				label  string
				chunks []string
			}{
				{"whole", []string{tc.input}},
				{"chunk5", splitIntoChunks(tc.input, 5)},
				{"rune1", splitIntoRunes(tc.input)},
			} {
				got := runSplitter(t, tools, mode.chunks...)
				if got.err != "" {
					t.Fatalf("[%s] unexpected err = %q", mode.label, got.err)
				}
				if got.text != tc.wantText {
					t.Fatalf("[%s] text = %q, want %q", mode.label, got.text, tc.wantText)
				}
				if got.reasoning != tc.wantReasoning {
					t.Fatalf("[%s] reasoning = %q, want %q", mode.label, got.reasoning, tc.wantReasoning)
				}
				if len(got.calls) != len(tc.wantCalls) {
					t.Fatalf("[%s] calls = %#v, want %#v", mode.label, got.calls, tc.wantCalls)
				}
				for i, want := range tc.wantCalls {
					if got.calls[i].name != want.name || !reflect.DeepEqual(got.calls[i].args, want.args) {
						t.Fatalf("[%s] call[%d] = %#v, want %#v", mode.label, i, got.calls[i], want)
					}
				}
			}
		})
	}
}

func TestTextSplitterErrors(t *testing.T) {
	tools := splitterTestTools()

	cases := []struct {
		name     string
		input    string
		wantText string
		wantErr  string
	}{
		{"cut-short tool_call opener", "Checking <tool_call name", "Checking ", "cut short"},
		{"cut-short tool_call tag", "<tool_call", "", "cut short"},
		{"cut-short toolcall tag", "<toolcall", "", "cut short"},
		{"cut-short DSML opener", "<｜｜DSML｜｜ invoke name=\"Re", "", "cut short"},
		{"cut-short DSML wrapper", "<｜｜DSML｜｜ calls>\n", "", "cut short"},
		{"cut-short DSML invoke body", "<｜｜DSML｜｜ calls>\n<｜｜DSML｜｜ invoke name=\"Read\">\n<｜｜DSML｜｜ parameter name=\"file_path\" string=\"true\">/etc/host", "", "cut short"},
		{"cut-short XML wrapped invoke", "<tool_calls>\n<invoke name=\"LS\"><parameter name=\"path\">.</parameter>", "", "cut short"},
		{"cut-short bare invoke with parameter", "<invoke name=\"Read\"><parameter name=\"file_path\">/etc/host", "", "cut short"},
		{"cut-short seed tool_call", "<seed:tool_call><function name=\"Read\"><parameter name=\"file_path\">/etc/host", "", "cut short"},
		{"cut-short kimi k3 opener", "<|open|>tools<|sep|><|open|>call tool=\"get_weather\"", "", "cut short"},
		{"cut-short kimi k2 call", "<|tool_calls_section_begin|><|tool_call_begin|>functions.get_weather:0<|tool_call_argument_begin|>{\"city\":\"北", "", "cut short"},
		{"cut-short JSON missing outer brace", `<tool_call>{"name":"Bash","arguments":{"command":"ls"}`, "", "cut short"},
		{"cut-short GLM missing arg_value close", `<tool_call>Bash<arg_key>command</arg_key><arg_value>ls`, "", "cut short"},
		{"cut-short GLM missing required parameter at EOF", `<tool_call>edit<arg_key>path</arg_key><arg_value>a.go</arg_value>`, "", "cut short"},
		{"unreadable closed tool_call JSON", `<tool_call>{not json}</tool_call>`, "", "can't be read"},
		{"unreadable closed seed block", `<seed:tool_call>{not json}</seed:tool_call>`, "", "can't be read"},
		{"unreadable kimi k2 JSON", `<|tool_call_begin|>functions.Read:0<|tool_call_argument_begin|>{bad}<|tool_call_end|>`, "", "can't be read"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				label  string
				chunks []string
			}{
				{"whole", []string{tc.input}},
				{"rune1", splitIntoRunes(tc.input)},
			} {
				got := runSplitter(t, tools, mode.chunks...)
				if !strings.Contains(got.err, tc.wantErr) {
					t.Fatalf("[%s] err = %q, want substring %q (text=%q calls=%#v)", mode.label, got.err, tc.wantErr, got.text, got.calls)
				}
				if got.text != tc.wantText {
					t.Fatalf("[%s] text = %q, want %q (markup must not leak)", mode.label, got.text, tc.wantText)
				}
				if len(got.calls) != 0 {
					t.Fatalf("[%s] unexpected calls = %#v", mode.label, got.calls)
				}
			}
		})
	}
}
