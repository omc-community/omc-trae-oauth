package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func testCNCredential15(uid string) credential {
	c := testCredential(siteTraeCN)
	c.UID = uid
	c.DeviceID = "123456789012345"
	c.MachineID = strings.Repeat("b", 64)
	return c
}

func TestV5SealUnsealRoundtripAndHeaders(t *testing.T) {
	plain := []byte(`{"hello":"trae-cn","n":42}`)
	salt := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	nonce := []byte{10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21}
	sealed, err := sealV5With(plain, salt, nonce, 1766800000)
	if err != nil {
		t.Fatal(err)
	}
	got, err := unsealV5(sealed.Body, sealed.Pin, sealed.At)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(plain) {
		t.Fatalf("unsealed = %q, want %q", got, plain)
	}
	// Wrong AAD or pin must fail GCM verification.
	if _, err := unsealV5(sealed.Body, sealed.Pin, "1766800001"); err == nil {
		t.Fatal("expected AAD mismatch to fail")
	}
	if _, err := unsealV5(sealed.Body, "ffffffffffffffff", sealed.At); err == nil {
		t.Fatal("expected pin mismatch to fail")
	}

	c := testCNCredential15("v5-hdr")
	spec := mustSite(t, siteTraeCN)
	h := v5Headers(c, spec, &sealed)
	if h.Get("User-Agent") != "TraeClient/TTNet" {
		t.Fatalf("User-Agent = %q", h.Get("User-Agent"))
	}
	if h.Get("App-Version") != "3.4.44" || h.Get("X-Ide-Version") != "3.4.44" || h.Get("X-Ide-Version-Code") != "20261222" {
		t.Fatalf("versions = %q / %q / %q", h.Get("App-Version"), h.Get("X-Ide-Version"), h.Get("X-Ide-Version-Code"))
	}
	if h.Get("X-Request-Pin") != sealed.Pin || h.Get("X-Requested-At") != sealed.At {
		t.Fatalf("seal headers = %q / %q", h.Get("X-Request-Pin"), h.Get("X-Requested-At"))
	}
	if h.Get("X-Harness") != "1" || h.Get("X-Bridge-Transport") != "aha" || h.Get("X-Device-Id") != c.DeviceID || h.Get("X-Machine-Id") != c.MachineID {
		t.Fatalf("headers = %#v", h)
	}
}

func TestBuildV5RequestAliasesEffortAndFunction(t *testing.T) {
	c := testCNCredential15("v5-build")
	spec := mustSite(t, siteTraeCN)
	cases := []struct {
		name       string
		model      traeModel
		fn         string
		effort     string
		wantModel  string
		wantAgent  string
		wantEffort string
	}{
		{"alias Doubao_1_6", traeModel{ID: "Doubao_1_6"}, "solo_agent", "max", "Doubao-Seed-Code", "Agent", "extra_high"},
		{"alias doubao-for-auto", traeModel{ID: "doubao-for-auto"}, "chat_v3", "low", "Doubao-Seed-Code", "chat_v3", "light"},
		{"max variant uses base", traeModel{ID: "glm-5.2-max", Base: "glm-5.2"}, "solo_work_lite", "", "glm-5.2", "solo_work_lite", "high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chat := chatRequest{
				Messages:        []chatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
				ReasoningEffort: tc.effort,
			}
			v5Req, err := buildV5Request(chat, c, spec, tc.model, tc.fn, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			if v5Req.URL != "https://api5-normal.mchost.guru/api/agent/v5/generate" {
				t.Fatalf("url = %q", v5Req.URL)
			}
			plain, err := unsealV5(string(v5Req.HTTP.Body), v5Req.HTTP.Headers.Get("X-Request-Pin"), v5Req.HTTP.Headers.Get("X-Requested-At"))
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			if err := json.Unmarshal(plain, &body); err != nil {
				t.Fatal(err)
			}
			agent := body["run_context"].(map[string]any)["agent"].(map[string]any)
			if agent["model_name"] != tc.wantModel || agent["config_name"] != tc.wantModel {
				t.Fatalf("agent model = %v / %v, want %s", agent["model_name"], agent["config_name"], tc.wantModel)
			}
			if agent["agent_type"] != tc.fn || agent["function"] != tc.fn || agent["agent_name"] != tc.wantAgent {
				t.Fatalf("agent fn = %#v", agent)
			}
			opts := body["options"].(map[string]any)
			if opts["reasoning_effort_level"] != tc.wantEffort {
				t.Fatalf("effort = %v, want %s", opts["reasoning_effort_level"], tc.wantEffort)
			}
			rcVars := body["run_context"].(map[string]any)["base_render_context"].(map[string]any)["render_context"].(map[string]any)["variables"].(string)
			var vars map[string]any
			if err := json.Unmarshal([]byte(rcVars), &vars); err != nil {
				t.Fatal(err)
			}
			if vars["workspace_folder"] != "" || vars["home_dir"] != "/root" || vars["unique_user_id"] != c.DeviceID {
				t.Fatalf("sanitized vars = %#v", vars)
			}
		})
	}
}

func TestOfferedToolsAndToolChoice(t *testing.T) {
	tools := []chatTool{
		{Function: chatFunction{Name: "read", Description: "read file", Parameters: json.RawMessage(`{"type":"object"}`)}},
		{Function: chatFunction{Name: "read", Description: "dup"}},
		{Function: chatFunction{Name: "bash", Description: "run shell"}},
	}
	if got := offeredTools(chatRequest{Tools: tools, ToolChoice: json.RawMessage(`"none"`)}); len(got) != 0 {
		t.Fatalf("none choice = %#v", got)
	}
	got := offeredTools(chatRequest{Tools: tools, ToolChoice: json.RawMessage(`{"type":"function","function":{"name":"read"}}`)})
	if len(got) != 1 || got[0].Function.Name != "read" {
		t.Fatalf("named choice = %#v", got)
	}
	all := offeredTools(chatRequest{Tools: tools})
	if len(all) != 2 || all[0].Function.Name != "read" || all[1].Function.Name != "bash" {
		t.Fatalf("auto choice = %#v", all)
	}

	c := testCNCredential15("v5-tools")
	v5Req, err := buildV5Request(chatRequest{
		Messages:   []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:      tools,
		ToolChoice: json.RawMessage(`{"type":"function","function":{"name":"read"}}`),
	}, c, mustSite(t, siteTraeCN), traeModel{ID: "glm-5.2"}, "solo_agent", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	caps := v5Req.Obj["run_context"].(map[string]any)["capabilities"].(map[string]any)
	avail := caps["available_tool_list"].([]string)
	if len(avail) != 2 || avail[0] != "ToolSearch" || avail[1] != "DeferExecuteTool" {
		t.Fatalf("available_tool_list = %#v", avail)
	}
	mcpNames := caps["mcp_tool_names"].(map[string]any)["client"].([]string)
	if len(mcpNames) != 1 || mcpNames[0] != "read" {
		t.Fatalf("mcp_tool_names = %#v", mcpNames)
	}
}

func TestFitV5BudgetAndPerformance(t *testing.T) {
	oldBudget := v5InputTokenBudget
	t.Cleanup(func() { v5InputTokenBudget = oldBudget })

	v5InputTokenBudget = 600
	msgs := []chatMessage{
		{Role: "system", Content: json.RawMessage(`"SYSTEM_RULES_KEEP"`)},
		{Role: "user", Content: json.RawMessage(`"FIRST_TASK_KEEP"`)},
	}
	for i := 0; i < 40; i++ {
		msgs = append(msgs, chatMessage{
			Role:    "user",
			Content: json.RawMessage(fmt.Sprintf(`"middle turn %02d %s"`, i, strings.Repeat("x", 120))),
		})
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: json.RawMessage(`"NEWEST_TURN_KEEP"`)})
	fitted := fitV5(msgs, false, nil, nil)
	if !strings.Contains(fitted.System, "SYSTEM_RULES_KEEP") || !strings.Contains(fitted.Prompt, "NEWEST_TURN_KEEP") {
		t.Fatalf("fitted lost system or newest: system=%q prompt=%q", fitted.System, fitted.Prompt)
	}
	if !strings.Contains(fitted.System, v5OmittedMarker) && !strings.Contains(fitted.Prompt, v5OmittedMarker) {
		t.Fatalf("expected omitted marker in fitted result")
	}
	if v5Tokens(fitted.whole()) > v5InputTokenBudget {
		t.Fatalf("fitted tokens %d exceeded budget %d", v5Tokens(fitted.whole()), v5InputTokenBudget)
	}

	// Single over-budget message keeps system + tail.
	huge := []chatMessage{
		{Role: "system", Content: json.RawMessage(`"KEEP_SYS"`)},
		{Role: "user", Content: json.RawMessage(`"` + strings.Repeat("a", 8000) + `TAIL_END"`)},
	}
	cut := fitV5(huge, false, nil, nil)
	if !strings.Contains(cut.System, "KEEP_SYS") || !strings.HasPrefix(cut.Prompt, v5CutStartMarker) || !strings.HasSuffix(cut.Prompt, "TAIL_END") {
		t.Fatalf("single over-budget cut = system:%q prompt:%q", cut.System, cut.Prompt)
	}

	// O(n) performance check across 2500 messages.
	v5InputTokenBudget = 4000
	many := make([]chatMessage, 0, 2501)
	many = append(many, chatMessage{Role: "system", Content: json.RawMessage(`"sys"`)})
	for i := 0; i < 2500; i++ {
		many = append(many, chatMessage{Role: "user", Content: json.RawMessage(`"message ` + strings.Repeat("z", 80) + `"`)})
	}
	start := time.Now()
	_ = fitV5(many, false, nil, nil)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("fitV5 took %v on 2500 messages, expected O(n)", elapsed)
	}
}

func TestV5ImageUploadAndUnseenFallback(t *testing.T) {
	resetV5Caches()
	t.Cleanup(resetV5Caches)

	pngBytes := []byte{0x89, 0x50, 0x4e, 0x47, 1, 2, 3, 4}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	oldBytes := []byte{0x89, 0x50, 0x4e, 0x47, 9, 9, 9, 9}
	oldURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(oldBytes)
	wantCRC := fmt.Sprintf("%08x", crc32.ChecksumIEEE(pngBytes))

	c := testCNCredential15("v5-img-1")
	spec := mustSite(t, siteTraeCN)
	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(fmt.Sprintf(`[{"type":"image_url","image_url":{"url":%q}}]`, oldURL))},
		{Role: "assistant", Content: json.RawMessage(`"saw it"`)},
		{Role: "user", Content: json.RawMessage(fmt.Sprintf(`[{"type":"text","text":"now look"},{"type":"image_url","image_url":{"url":%q}}]`, dataURL))},
	}

	var putCRC, putAuth string
	uploadCalls := 0
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.HasSuffix(req.URL, v5UploadURLPath):
			uploadCalls++
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"Result":{"session_key":"sk-1","upload_hosts":["tos-upload.example.com"],"store_infos":[{"store_uri":"img/abc.png","auth":"tos-auth-1"}]}}`)}, nil
		case req.Method == "PUT" && req.URL == "https://tos-upload.example.com/img/abc.png":
			putCRC = req.Headers.Get("Content-CRC32")
			putAuth = req.Headers.Get("Authorization")
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"ok":true}`)}, nil
		case strings.HasSuffix(req.URL, v5UploadDonePath):
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(`{"Result":{"override_resource_id":"res-override-99"}}`)}, nil
		default:
			return pluginapi.HTTPResponse{}, fmt.Errorf("unexpected %s %s", req.Method, req.URL)
		}
	}}

	ids := uploadV5Images(sender, c, spec, msgs)
	if len(ids) != 1 || putCRC != wantCRC || putAuth != "tos-auth-1" || uploadCalls != 1 {
		t.Fatalf("ids=%v putCRC=%q (want %q) putAuth=%q calls=%d", ids, putCRC, wantCRC, putAuth, uploadCalls)
	}
	// Cache hit on second call does not hit network again.
	ids2 := uploadV5Images(sender, c, spec, msgs)
	if len(ids2) != 1 || uploadCalls != 1 {
		t.Fatalf("expected cache hit: ids2=%v calls=%d", ids2, uploadCalls)
	}
	v5Req, err := buildV5Request(chatRequest{Messages: msgs}, c, spec, traeModel{ID: "glm-5.2"}, "solo_agent", true, ids)
	if err != nil {
		t.Fatal(err)
	}
	umMsgs := v5Req.Obj["input"].(map[string]any)["user_message"].(map[string]any)["messages"].([]any)
	if len(umMsgs) != 2 {
		t.Fatalf("user_message.messages = %#v", umMsgs)
	}
	textPart := umMsgs[0].(map[string]any)["text_content"].(string)
	if !strings.Contains(textPart, v5OldImagePlaceholder) || !strings.Contains(textPart, "[Image #1]") {
		t.Fatalf("prompt = %q", textPart)
	}
	imgPart := umMsgs[1].(map[string]any)
	if imgPart["type"] != "image" || imgPart["image_id"] != "res-override-99" {
		t.Fatalf("imgPart = %#v", imgPart)
	}

	// Failed upload falls back cleanly to unseen placeholder.
	cFail := testCNCredential15("v5-img-fail")
	failSender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{StatusCode: 500, Body: []byte(`{"error":"boom"}`)}, nil
	}}
	failIDs := uploadV5Images(failSender, cFail, spec, msgs)
	if failIDs != nil {
		t.Fatalf("expected nil on failed upload, got %#v", failIDs)
	}
	v5Fallback, err := buildV5Request(chatRequest{Messages: msgs}, cFail, spec, traeModel{ID: "glm-5.2"}, "solo_agent", true, failIDs)
	if err != nil {
		t.Fatal(err)
	}
	fbMsgs := v5Fallback.Obj["input"].(map[string]any)["user_message"].(map[string]any)["messages"].([]any)
	if len(fbMsgs) != 1 || !strings.Contains(fbMsgs[0].(map[string]any)["text_content"].(string), v5UnseenImagePlaceholder) {
		t.Fatalf("fallback messages = %#v", fbMsgs)
	}
}

func TestV5MergeArgsAndStrictToolResolution(t *testing.T) {
	// Split at arbitrary byte offset.
	whole := mergeV5Args([]string{`{"toolName":"r`, `ead","params":{"path":"a.go"}}`})
	if whole["toolName"] != "read" || whole["params"].(map[string]any)["path"] != "a.go" {
		t.Fatalf("whole = %#v", whole)
	}
	// Streamed per-delta JSON objects with nested string concatenation and cumulative prefix.
	nested := mergeV5Args([]string{
		`{"toolName":"read"}`,
		`{"params":{"path":"/etc/"}}`,
		`{"params":{"path":"hosts"}}`,
		`{"params":{"mode":"r"}}`,
		`{"params":{"mode":"ro"}}`,
	})
	params := nested["params"].(map[string]any)
	if nested["toolName"] != "read" || params["path"] != "/etc/hosts" || params["mode"] != "ro" {
		t.Fatalf("nested = %#v", nested)
	}

	// Strict resolution never maps "Bash" to "kill_bash".
	tools := []chatTool{{Function: chatFunction{Name: "kill_bash"}}}
	if got := resolveV5Declared(tools, "Bash", false); got != nil {
		t.Fatalf("strict resolution matched %#v, want nil", got)
	}
	if got := resolveV5Declared(tools, "Bash", true); got == nil || got.Function.Name != "kill_bash" {
		t.Fatalf("loose resolution = %#v, want kill_bash", got)
	}
	// MCP client prefixes normalize to declared tool name.
	weatherTools := []chatTool{{Function: chatFunction{Name: "get_weather"}}}
	for _, raw := range []string{"mcp__client__get_weather", "client__get_weather", "client:get_weather", "client/get_weather", "GetWeather"} {
		if got := resolveV5Declared(weatherTools, raw, false); got == nil || got.Function.Name != "get_weather" {
			t.Fatalf("resolve(%q) = %#v, want get_weather", raw, got)
		}
	}

	// Array delta merging: incremental append, cumulative snapshot, and element string prefix.
	arrInc := mergeV5Args([]string{
		`{"tool_names":["read"]}`,
		`{"tool_names":["write"]}`,
	})
	namesInc, _ := arrInc["tool_names"].([]any)
	if len(namesInc) != 2 || namesInc[0] != "read" || namesInc[1] != "write" {
		t.Fatalf("incremental array merge = %#v", arrInc)
	}
	arrCum := mergeV5Args([]string{
		`{"params":{"paths":["/etc/"]}}`,
		`{"params":{"paths":["/etc/hosts"]}}`,
		`{"params":{"paths":["/etc/hosts","/etc/hostname"]}}`,
	})
	pathsCum, _ := arrCum["params"].(map[string]any)["paths"].([]any)
	if len(pathsCum) != 2 || pathsCum[0] != "/etc/hosts" || pathsCum[1] != "/etc/hostname" {
		t.Fatalf("cumulative array merge = %#v", arrCum)
	}
}

func TestExecuteV5BufferedTextReasoningToolSearchAndDeferExecute(t *testing.T) {
	resetV5Caches()
	t.Cleanup(resetV5Caches)

	c := testCNCredential15("v5-exec-1")
	v5RoundNum := 0
	var secondPlain map[string]any

	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
		}
		if !strings.HasSuffix(req.URL, v5Path) {
			return pluginapi.HTTPResponse{}, fmt.Errorf("unexpected %s", req.URL)
		}
		plain, err := unsealV5(string(req.Body), req.Headers.Get("X-Request-Pin"), req.Headers.Get("X-Requested-At"))
		if err != nil {
			t.Fatalf("cannot unseal v5 request: %v", err)
		}
		v5RoundNum++
		if v5RoundNum == 1 {
			sse := strings.Join([]string{
				`event: context_config`, `data: {"context_id":"ctx-42"}`, ``,
				`event: history`, `data: {"history":{"history_id":"h-1"}}`, ``,
				`event: reasoning_delta`, `data: {"delta":"need to inspect file"}`, ``,
				`event: tool_call_delta`, `data: {"tool_call_id":"tc_search","tool_name":"ToolSearch","arguments_delta":"{\"tool_names\":[\"read\"]}"}`, ``,
				`event: token_usage`, `data: {"input_tokens":120,"output_tokens":15,"cache_read_input_tokens":20}`, ``,
				`event: request_completion`, `data: {"status":"completed","finish_reason":"tool_calls"}`, ``, ``,
			}, "\n")
			return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(sse)}, nil
		}
		if err := json.Unmarshal(plain, &secondPlain); err != nil {
			t.Fatal(err)
		}
		sse := strings.Join([]string{
			`event: output_text_delta`, `data: {"delta":"Reading now."}`, ``,
			`event: tool_call_delta`, `data: {"tool_call_id":"tc_exec","tool_name":"DeferExecuteTool","arguments_delta":"{\"toolName\":\"read\"}"}`, ``,
			`event: tool_call_delta`, `data: {"tool_call_id":"tc_exec","arguments_delta":"{\"params\":{\"path\":\"/etc/\"}}"}`, ``,
			`event: tool_call_delta`, `data: {"tool_call_id":"tc_exec","arguments_delta":"{\"params\":{\"path\":\"hosts\"}}"}`, ``,
			`event: token_usage`, `data: {"input_tokens":180,"output_tokens":25,"cache_read_input_tokens":40}`, ``,
			`event: request_completion`, `data: {"status":"completed","finish_reason":"tool_calls"}`, ``, ``,
		}, "\n")
		return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(sse)}, nil
	}}

	resp, err := execute(pluginapi.ExecutorRequest{
		AuthID: "a-v5", Model: "glm-5.2", StorageJSON: credentialJSON(c),
		Payload: []byte(`{"model":"glm-5.2","tools":[{"type":"function","function":{"name":"read","description":"read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}],"messages":[{"role":"user","content":"check hosts"}]}`),
	}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if v5RoundNum != 2 {
		t.Fatalf("v5RoundNum = %d, want 2", v5RoundNum)
	}
	if secondPlain["context_id"] != "ctx-42" {
		t.Fatalf("continuation context_id = %v", secondPlain["context_id"])
	}
	toolResults := secondPlain["input"].(map[string]any)["tool_results"].(map[string]any)["results"].([]any)
	if len(toolResults) != 1 || !strings.Contains(toolResults[0].(map[string]any)["content"].(string), "## read") {
		t.Fatalf("continuation tool_results = %#v", toolResults)
	}

	var completion struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Total      int `json:"total_tokens"`
			Details    struct {
				Cached int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(resp.Payload, &completion); err != nil {
		t.Fatal(err)
	}
	ch := completion.Choices[0]
	if ch.Message.Content != "Reading now." || ch.Message.ReasoningContent != "need to inspect file" || ch.Finish != "tool_calls" {
		t.Fatalf("choice = %#v", ch)
	}
	if len(ch.Message.ToolCalls) != 1 || ch.Message.ToolCalls[0].Function.Name != "read" || ch.Message.ToolCalls[0].Function.Arguments != `{"path":"/etc/hosts"}` {
		t.Fatalf("tool_calls = %#v", ch.Message.ToolCalls)
	}
	if completion.Usage.Prompt != 120 || completion.Usage.Completion != 40 || completion.Usage.Total != 160 || completion.Usage.Details.Cached != 40 {
		t.Fatalf("usage = %#v", completion.Usage)
	}
}

func TestExecuteV5FunctionFailover5900000AndErrorClassification(t *testing.T) {
	resetV5Caches()
	t.Cleanup(resetV5Caches)

	c := testCNCredential15("v5-failover")
	var triedFns []string
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
		}
		plain, err := unsealV5(string(req.Body), req.Headers.Get("X-Request-Pin"), req.Headers.Get("X-Requested-At"))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		_ = json.Unmarshal(plain, &doc)
		fn := doc["run_context"].(map[string]any)["agent"].(map[string]any)["function"].(string)
		triedFns = append(triedFns, fn)
		if len(triedFns) == 1 {
			return pluginapi.HTTPResponse{StatusCode: 500, Body: []byte(`{"code":5900000,"message":"V5 request failed"}`)}, nil
		}
		sse := "event: output_text_delta\ndata: {\"delta\":\"recovered\"}\n\nevent: request_completion\ndata: {\"status\":\"completed\"}\n\n"
		return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(sse)}, nil
	}}

	resp, err := execute(pluginapi.ExecutorRequest{
		AuthID: "a-fo", Model: "glm-5.2", StorageJSON: credentialJSON(c),
		Payload: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
	}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if len(triedFns) != 2 || triedFns[0] != "chat_v3" || triedFns[1] != "solo_agent" {
		t.Fatalf("triedFns = %v, want [chat_v3 solo_agent]", triedFns)
	}
	if !strings.Contains(string(resp.Payload), `"recovered"`) {
		t.Fatalf("payload = %s", resp.Payload)
	}

	// 4026 and V5_STALL -> HTTP 400 request_scoped, not credential-scoped.
	spec := mustSite(t, siteTraeCN)
	for _, code := range []string{"4026", "V5_STALL"} {
		f := classifyV5Failure(spec, code, "context too long", 502, nil)
		var perr *pluginabi.Error
		if !errors.As(decisionError(f), &perr) || perr.HTTPStatus != 400 || perr.Code != pluginabi.ErrorCodeRequestScoped || perr.CredentialScoped {
			t.Fatalf("%s decisionError = %#v", code, perr)
		}
	}

	// 4011 access_rejected [U002] -> HTTP 429, RetryAfter 1800, clear message.
	f4011 := classifyUpstream(spec, 403, nil, []byte(`{"code":4011,"message":"access_rejected [U002]"}`))
	var perr4011 *pluginabi.Error
	if !errors.As(decisionError(f4011), &perr4011) || perr4011.HTTPStatus != 429 || perr4011.RetryAfterSeconds != 1800 || !perr4011.CredentialScoped || !strings.Contains(perr4011.Message, "non-official client traffic") {
		t.Fatalf("4011 access_rejected = %#v", perr4011)
	}
}

func TestExecuteV5LegacyDeviceFlipAndRollback(t *testing.T) {
	resetV5Caches()
	t.Cleanup(resetV5Caches)

	// Case 1: Legacy 16/32 device hits 4011, flips to deterministic 15/64, succeeds and remembers.
	c := testCredential(siteTraeCN)
	c.UID = "v5-legacy-ok"
	var seenDevIDs []string
	var seenMachLens []int
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
		}
		devID := req.Headers.Get("X-Device-Id")
		seenDevIDs = append(seenDevIDs, devID)
		seenMachLens = append(seenMachLens, len(req.Headers.Get("X-Machine-Id")))
		if len(devID) == 16 {
			return pluginapi.HTTPResponse{StatusCode: 403, Body: []byte(`{"code":4011,"message":"access_rejected [U002]"}`)}, nil
		}
		sse := "event: output_text_delta\ndata: {\"delta\":\"ok15\"}\n\nevent: request_completion\ndata: {\"status\":\"completed\"}\n\n"
		return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(sse)}, nil
	}}
	resp, err := execute(pluginapi.ExecutorRequest{
		AuthID: "a-leg", Model: "glm-5.2", StorageJSON: credentialJSON(c),
		Payload: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
	}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp.Payload), `"ok15"`) {
		t.Fatalf("payload = %s", resp.Payload)
	}
	if len(seenDevIDs) != 2 || len(seenDevIDs[0]) != 16 || len(seenDevIDs[1]) != 15 || seenMachLens[1] != 64 {
		t.Fatalf("seenDevIDs=%v seenMachLens=%v", seenDevIDs, seenMachLens)
	}
	// Second request immediately starts with the remembered 15/64 device.
	seenDevIDs = nil
	if _, err := execute(pluginapi.ExecutorRequest{
		AuthID: "a-leg", Model: "glm-5.2", StorageJSON: credentialJSON(c),
		Payload: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi again"}]}`),
	}, sender); err != nil {
		t.Fatal(err)
	}
	if len(seenDevIDs) != 1 || len(seenDevIDs[0]) != 15 {
		t.Fatalf("remembered device not reused: %v", seenDevIDs)
	}

	// Case 2: Flipped 15/64 gets 1001 (not logged in) -> rolls back to original 4011, not reauth_required.
	cBad := testCredential(siteTraeCN)
	cBad.UID = "v5-legacy-rollback"
	badSender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
		}
		if len(req.Headers.Get("X-Device-Id")) == 16 {
			return pluginapi.HTTPResponse{StatusCode: 403, Body: []byte(`{"code":4011,"message":"access_rejected [U002]"}`)}, nil
		}
		return pluginapi.HTTPResponse{StatusCode: 401, Body: []byte(`{"code":1001,"message":"not logged in"}`)}, nil
	}}
	_, err = execute(pluginapi.ExecutorRequest{
		AuthID: "a-leg-bad", Model: "glm-5.2", StorageJSON: credentialJSON(cBad),
		Payload: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
	}, badSender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.Code != "quota_exhausted" || perr.HTTPStatus != 429 {
		t.Fatalf("expected original 4011 error after rollback, got %#v", err)
	}
	if !isDeviceShapeRejected(deviceShapeKey(mustSite(t, siteTraeCN), cBad)) {
		t.Fatal("expected rejected device shape to be recorded")
	}
}

func TestExecuteStreamV5ToolSearchContinuationAnd404Fallback(t *testing.T) {
	resetV5Caches()
	t.Cleanup(resetV5Caches)

	t.Run("v5 streaming with reasoning before ToolSearch continuation", func(t *testing.T) {
		c := testCNCredential15("v5-stream-1")
		sender := &fakeSender{reply: jsonReply(testListing)}

		oldRaw, oldRead, oldEmit, oldClose := openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook
		t.Cleanup(func() {
			openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook = oldRaw, oldRead, oldEmit, oldClose
		})

		var mu sync.Mutex
		streamCalls := 0
		streams := map[string][]hostReadResponse{
			"up-1": {
				{Payload: []byte("event: context_config\ndata: {\"context_id\":\"ctx-s1\"}\n\nevent: reasoning_delta\ndata: {\"delta\":\"planning\"}\n\n")},
				{Payload: []byte("event: tool_call_delta\ndata: {\"tool_call_id\":\"ts1\",\"tool_name\":\"ToolSearch\",\"arguments_delta\":\"{\\\"tool_names\\\":[\\\"bash\\\"]}\"}\n\nevent: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"tool_calls\"}\n\n"), Done: true},
			},
			"up-2": {
				{Payload: []byte("event: output_text_delta\ndata: {\"delta\":\"Running\"}\n\n")},
				{Payload: []byte("event: tool_call_delta\ndata: {\"tool_call_id\":\"ex1\",\"tool_name\":\"DeferExecuteTool\",\"arguments_delta\":\"{\\\"toolName\\\":\\\"bash\\\",\\\"params\\\":{\\\"cmd\\\":\\\"ls\\\"}}\"}\n\nevent: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"tool_calls\"}\n\n"), Done: true},
			},
		}
		openRawStream = func(req pluginapi.HTTPRequest, _ string) (hostStreamResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			streamCalls++
			id := fmt.Sprintf("up-%d", streamCalls)
			return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: id}, nil
		}
		readStreamChunk = func(id string) (hostReadResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			q := streams[id]
			if len(q) == 0 {
				return hostReadResponse{Done: true}, nil
			}
			r := q[0]
			streams[id] = q[1:]
			return r, nil
		}
		frames := make(chan []byte, 32)
		emitStreamFrame = func(_ string, payload []byte) error {
			frames <- payload
			return nil
		}
		closed := make(chan string, 1)
		closeStreamHook = func(_ string, msg string) {
			closed <- msg
		}

		if _, err := executeStream(pluginapi.ExecutorRequest{
			AuthID: "a-sv5", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","stream":true,"tools":[{"type":"function","function":{"name":"bash","description":"run"}}],"messages":[{"role":"user","content":"list files"}]}`),
		}, "cb", "down", sender); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-closed:
			if msg != "" {
				t.Fatalf("close msg = %q", msg)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for v5 stream close")
		}
		close(frames)
		var all []byte
		for f := range frames {
			all = append(all, f...)
		}
		got := string(all)
		if !strings.Contains(got, `"reasoning_content":"planning"`) || !strings.Contains(got, `"content":"Running"`) || !strings.Contains(got, `"name":"bash"`) || !strings.Contains(got, `"finish_reason":"tool_calls"`) || !strings.Contains(got, "data: [DONE]") {
			t.Fatalf("stream frames = %s", got)
		}
	})

	t.Run("v5 404 falls back to v3 stream", func(t *testing.T) {
		c := testCNCredential15("v5-stream-404")
		sender := &fakeSender{reply: jsonReply(testListing)}

		oldRaw, oldOpen, oldRead, oldEmit, oldClose := openRawStream, openHTTPStream, readStreamChunk, emitStreamFrame, closeStreamHook
		t.Cleanup(func() {
			openRawStream, openHTTPStream, readStreamChunk, emitStreamFrame, closeStreamHook = oldRaw, oldOpen, oldRead, oldEmit, oldClose
		})

		rawCalls := 0
		openRawStream = func(req pluginapi.HTTPRequest, _ string) (hostStreamResponse, error) {
			rawCalls++
			return hostStreamResponse{StatusCode: http.StatusNotFound}, nil
		}
		openHTTPStream = func(plan requestPlan, fn, callbackID string) (hostStreamResponse, error) {
			return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "v3-up"}, nil
		}
		done := false
		readStreamChunk = func(string) (hostReadResponse, error) {
			if done {
				return hostReadResponse{Done: true}, nil
			}
			done = true
			return hostReadResponse{Payload: []byte("event: output\ndata: {\"response\":\"from-v3\"}\n\nevent: done\ndata: {\"finish_reason\":\"stop\"}\n\n"), Done: true}, nil
		}
		frames := make(chan []byte, 16)
		emitStreamFrame = func(_ string, payload []byte) error {
			frames <- payload
			return nil
		}
		closed := make(chan string, 1)
		closeStreamHook = func(_ string, msg string) {
			closed <- msg
		}

		if _, err := executeStream(pluginapi.ExecutorRequest{
			AuthID: "a-sv5-404", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}, "cb", "down", sender); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-closed:
			if msg != "" {
				t.Fatalf("close msg = %q", msg)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for fallback stream close")
		}
		close(frames)
		var all []byte
		for f := range frames {
			all = append(all, f...)
		}
		if rawCalls != 1 || !strings.Contains(string(all), `"content":"from-v3"`) {
			t.Fatalf("rawCalls=%d frames=%s", rawCalls, all)
		}
	})
}

func TestV5FunctionsPrefersSoloAgentWhenToolsDeclared(t *testing.T) {
	resetV5Caches()
	t.Cleanup(resetV5Caches)

	basePlan := requestPlan{
		Model: traeModel{ID: "glm-5.2", Function: "chat_v3"},
		Chat:  chatRequest{Messages: []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}},
	}
	if fns := basePlan.v5Functions(); len(fns) < 2 || fns[0] != "chat_v3" || fns[1] != "solo_agent" {
		t.Fatalf("no-tools v5Functions = %v, want [chat_v3 solo_agent ...]", fns)
	}

	nonePlan := basePlan
	nonePlan.Chat.Tools = []chatTool{{Function: chatFunction{Name: "get_weather"}}}
	nonePlan.Chat.ToolChoice = json.RawMessage(`"none"`)
	if fns := nonePlan.v5Functions(); len(fns) < 2 || fns[0] != "chat_v3" {
		t.Fatalf("tool_choice=none v5Functions = %v, want chat_v3 first", fns)
	}

	toolPlan := basePlan
	toolPlan.Chat.Tools = []chatTool{{Function: chatFunction{Name: "get_weather"}}}
	if fns := toolPlan.v5Functions(); len(fns) < 2 || fns[0] != "solo_agent" || fns[1] != "chat_v3" {
		t.Fatalf("with-tools v5Functions = %v, want [solo_agent chat_v3 ...]", fns)
	}

	// Execute with tools: tries solo_agent first, falls back to chat_v3 on 5900000.
	c := testCNCredential15("v5-solo-first")
	var tried []string
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
			return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
		}
		plain, err := unsealV5(string(req.Body), req.Headers.Get("X-Request-Pin"), req.Headers.Get("X-Requested-At"))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		_ = json.Unmarshal(plain, &doc)
		fn := doc["run_context"].(map[string]any)["agent"].(map[string]any)["function"].(string)
		tried = append(tried, fn)
		if len(tried) == 1 {
			return pluginapi.HTTPResponse{StatusCode: 500, Body: []byte(`{"code":5900000,"message":"V5 request failed"}`)}, nil
		}
		sse := "event: output_text_delta\ndata: {\"delta\":\"ok\"}\n\nevent: request_completion\ndata: {\"status\":\"completed\"}\n\n"
		return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(sse)}, nil
	}}
	if _, err := execute(pluginapi.ExecutorRequest{
		AuthID: "a-solo", Model: "glm-5.2", StorageJSON: credentialJSON(c),
		Payload: []byte(`{"model":"glm-5.2","tools":[{"type":"function","function":{"name":"get_weather","description":"weather"}}],"messages":[{"role":"user","content":"weather"}]}`),
	}, sender); err != nil {
		t.Fatal(err)
	}
	if len(tried) != 2 || tried[0] != "solo_agent" || tried[1] != "chat_v3" {
		t.Fatalf("tried functions = %v, want [solo_agent chat_v3]", tried)
	}
}

func TestExecuteV5TextToolCallsDSMLXMLAndUndeclared(t *testing.T) {
	resetV5Caches()
	t.Cleanup(resetV5Caches)

	dsmlRead := "<｜｜DSML｜｜ calls>\n<｜｜DSML｜｜ invoke name=\"Read\">\n<｜｜DSML｜｜ parameter name=\"file_path\" string=\"true\">/etc/hostname</｜｜DSML｜｜ parameter>\n</｜｜DSML｜｜ invoke>\n</｜｜DSML｜｜ calls>"
	xmlMulti := "我来搜索代码库中的 TODO 注释。\n\n<tool_calls>\n<tool_calls>\n<invoke name=\"LS\">\n<parameter name=\"path\">.</parameter>\n</invoke>\n<invoke name=\"Grep\">\n<parameter name=\"pattern\">TODO|FIXME</parameter>\n<parameter name=\"-n\">true</parameter>\n</invoke>\n</tool_calls>"
	seedRead := `<seed:tool_call><function name="Read"><parameter name="file_path">/etc/hostname</parameter></function></seed:tool_call>`

	buildSSE := func(chunks ...string) []byte {
		var b strings.Builder
		for _, ch := range chunks {
			raw, _ := json.Marshal(map[string]any{"delta": ch})
			b.WriteString("event: output_text_delta\ndata: ")
			b.Write(raw)
			b.WriteString("\n\n")
		}
		b.WriteString("event: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n")
		return []byte(b.String())
	}

	t.Run("DSML converted to structured tool_calls when declared", func(t *testing.T) {
		c := testCNCredential15("v5-dsml-ok")
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
			}
			return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: buildSSE(splitIntoChunks(dsmlRead, 7)...)}, nil
		}}
		resp, err := execute(pluginapi.ExecutorRequest{
			AuthID: "a-dsml", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","tools":[{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{"file_path":{"type":"string"}}}}}],"messages":[{"role":"user","content":"read hostname"}]}`),
		}, sender)
		if err != nil {
			t.Fatal(err)
		}
		var out completionResponse
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			t.Fatal(err)
		}
		ch := out.Choices[0]
		if ch.Finish != "tool_calls" || ch.Message.Content != "" || len(ch.Message.ToolCalls) != 1 {
			t.Fatalf("choice = %#v", ch)
		}
		if ch.Message.ToolCalls[0].Function.Name != "Read" || ch.Message.ToolCalls[0].Function.Arguments != `{"file_path":"/etc/hostname"}` {
			t.Fatalf("tool_call = %#v", ch.Message.ToolCalls[0])
		}
	})

	t.Run("DeepSeek-V4-Pro duplicate tool_calls XML converted when declared", func(t *testing.T) {
		c := testCNCredential15("v5-xml-ok")
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
			}
			return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: buildSSE(xmlMulti)}, nil
		}}
		resp, err := execute(pluginapi.ExecutorRequest{
			AuthID: "a-xml", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","tools":[{"type":"function","function":{"name":"LS"}},{"type":"function","function":{"name":"Grep"}}],"messages":[{"role":"user","content":"find TODO"}]}`),
		}, sender)
		if err != nil {
			t.Fatal(err)
		}
		var out completionResponse
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			t.Fatal(err)
		}
		ch := out.Choices[0]
		if ch.Finish != "tool_calls" || len(ch.Message.ToolCalls) != 2 || strings.Contains(ch.Message.Content, "<tool_calls>") {
			t.Fatalf("choice = %#v", ch)
		}
		if ch.Message.ToolCalls[0].Function.Name != "LS" || ch.Message.ToolCalls[1].Function.Name != "Grep" {
			t.Fatalf("tool_calls = %#v", ch.Message.ToolCalls)
		}
	})

	t.Run("Seed XML converted when declared", func(t *testing.T) {
		c := testCNCredential15("v5-seed-ok")
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
			}
			return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: buildSSE(seedRead)}, nil
		}}
		resp, err := execute(pluginapi.ExecutorRequest{
			AuthID: "a-seed", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","tools":[{"type":"function","function":{"name":"Read"}}],"messages":[{"role":"user","content":"read"}]}`),
		}, sender)
		if err != nil {
			t.Fatal(err)
		}
		var out completionResponse
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			t.Fatal(err)
		}
		if out.Choices[0].Finish != "tool_calls" || len(out.Choices[0].Message.ToolCalls) != 1 || out.Choices[0].Message.ToolCalls[0].Function.Name != "Read" {
			t.Fatalf("choice = %#v", out.Choices[0])
		}
	})

	t.Run("undeclared DSML call with no tools returns 502 instead of 200 markup", func(t *testing.T) {
		c := testCNCredential15("v5-dsml-undeclared")
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
			}
			return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: buildSSE(dsmlRead)}, nil
		}}
		_, err := execute(pluginapi.ExecutorRequest{
			AuthID: "a-undec", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"read /etc/hostname"}]}`),
		}, sender)
		var perr *pluginabi.Error
		if !errors.As(err, &perr) || perr.HTTPStatus != 502 || !strings.Contains(perr.Message, "did not declare: Read") {
			t.Fatalf("err = %#v, want 502 undeclared Read", err)
		}
	})

	t.Run("undeclared DeferExecuteTool target returns 502", func(t *testing.T) {
		c := testCNCredential15("v5-defer-undeclared")
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
			}
			sse := "event: tool_call_delta\ndata: {\"tool_call_id\":\"tc1\",\"tool_name\":\"DeferExecuteTool\",\"arguments_delta\":\"{\\\"toolName\\\":\\\"Read\\\",\\\"params\\\":{\\\"file_path\\\":\\\"/etc/hostname\\\"}}\"}\n\nevent: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"tool_calls\"}\n\n"
			return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(sse)}, nil
		}}
		_, err := execute(pluginapi.ExecutorRequest{
			AuthID: "a-du", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","tools":[{"type":"function","function":{"name":"get_weather"}}],"messages":[{"role":"user","content":"weather"}]}`),
		}, sender)
		var perr *pluginabi.Error
		if !errors.As(err, &perr) || perr.HTTPStatus != 502 || !strings.Contains(perr.Message, "did not declare: Read") {
			t.Fatalf("err = %#v, want 502 undeclared Read", err)
		}
	})

	t.Run("text-written DSML ToolSearch triggers continuation and DeferExecuteTool unwraps", func(t *testing.T) {
		c := testCNCredential15("v5-dsml-toolsearch")
		roundNum := 0
		var contBody map[string]any
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/api/ide/v1/batch_get_detail_param") {
				return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(testListing)}, nil
			}
			plain, err := unsealV5(string(req.Body), req.Headers.Get("X-Request-Pin"), req.Headers.Get("X-Requested-At"))
			if err != nil {
				t.Fatal(err)
			}
			roundNum++
			if roundNum == 1 {
				dsmlSearch := "<｜｜DSML｜｜ calls>\n<｜｜DSML｜｜ invoke name=\"ToolSearch\">\n<｜｜DSML｜｜ parameter name=\"tool_names\" string=\"false\">[\"get_weather\"]</｜｜DSML｜｜ parameter>\n</｜｜DSML｜｜ invoke>\n</｜｜DSML｜｜ calls>"
				rawDelta, _ := json.Marshal(map[string]any{"delta": dsmlSearch})
				sse := "event: context_config\ndata: {\"context_id\":\"ctx-dsml-1\"}\n\nevent: output_text_delta\ndata: " + string(rawDelta) + "\n\nevent: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n"
				return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(sse)}, nil
			}
			_ = json.Unmarshal(plain, &contBody)
			dsmlExec := "<｜｜DSML｜｜ calls>\n<｜｜DSML｜｜ invoke name=\"DeferExecuteTool\">\n<｜｜DSML｜｜ parameter name=\"toolName\" string=\"true\">get_weather</｜｜DSML｜｜ parameter>\n<｜｜DSML｜｜ parameter name=\"params\" string=\"false\">{\"city\":\"北京\"}</｜｜DSML｜｜ parameter>\n</｜｜DSML｜｜ invoke>\n</｜｜DSML｜｜ calls>"
			return pluginapi.HTTPResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, Body: buildSSE(dsmlExec)}, nil
		}}
		resp, err := execute(pluginapi.ExecutorRequest{
			AuthID: "a-dsml-ts", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}],"messages":[{"role":"user","content":"beijing weather"}]}`),
		}, sender)
		if err != nil {
			t.Fatal(err)
		}
		if roundNum != 2 || contBody["context_id"] != "ctx-dsml-1" {
			t.Fatalf("roundNum=%d contBody=%#v", roundNum, contBody)
		}
		var out completionResponse
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			t.Fatal(err)
		}
		ch := out.Choices[0]
		if ch.Finish != "tool_calls" || len(ch.Message.ToolCalls) != 1 || ch.Message.ToolCalls[0].Function.Name != "get_weather" || ch.Message.ToolCalls[0].Function.Arguments != `{"city":"北京"}` {
			t.Fatalf("choice = %#v", ch)
		}
	})

	t.Run("streaming chunked undeclared DSML fails before HTTP 200 headers", func(t *testing.T) {
		c := testCNCredential15("v5-stream-dsml-undec")
		sender := &fakeSender{reply: jsonReply(testListing)}

		oldRaw, oldRead, oldEmit, oldClose := openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook
		t.Cleanup(func() {
			openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook = oldRaw, oldRead, oldEmit, oldClose
		})

		pieces := splitIntoChunks(dsmlRead, 4) // >40 tiny chunks
		queue := make([]hostReadResponse, 0, len(pieces)+1)
		for _, p := range pieces {
			raw, _ := json.Marshal(map[string]any{"delta": p})
			queue = append(queue, hostReadResponse{Payload: []byte("event: output_text_delta\ndata: " + string(raw) + "\n\n")})
		}
		queue = append(queue, hostReadResponse{Payload: []byte("event: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n"), Done: true})

		openRawStream = func(req pluginapi.HTTPRequest, _ string) (hostStreamResponse, error) {
			return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "up-dsml"}, nil
		}
		readStreamChunk = func(string) (hostReadResponse, error) {
			if len(queue) == 0 {
				return hostReadResponse{Done: true}, nil
			}
			r := queue[0]
			queue = queue[1:]
			return r, nil
		}
		emitted := false
		emitStreamFrame = func(_ string, _ []byte) error {
			emitted = true
			return nil
		}
		closeStreamHook = func(_ string, _ string) {}

		_, err := executeStream(pluginapi.ExecutorRequest{
			AuthID: "a-sv5-dsml", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"read /etc/hostname"}]}`),
		}, "cb", "down", sender)
		var perr *pluginabi.Error
		if !errors.As(err, &perr) || perr.HTTPStatus != 502 || !strings.Contains(perr.Message, "did not declare: Read") {
			t.Fatalf("err = %#v, want pre-header 502 undeclared Read", err)
		}
		if emitted {
			t.Fatal("stream emitted content before rejecting undeclared DSML")
		}
	})

	t.Run("streaming chunked declared DSML emits OpenAI tool_calls frames", func(t *testing.T) {
		c := testCNCredential15("v5-stream-dsml-ok")
		sender := &fakeSender{reply: jsonReply(testListing)}

		oldRaw, oldRead, oldEmit, oldClose := openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook
		t.Cleanup(func() {
			openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook = oldRaw, oldRead, oldEmit, oldClose
		})

		pieces := splitIntoChunks(dsmlRead, 6)
		queue := make([]hostReadResponse, 0, len(pieces)+1)
		for _, p := range pieces {
			raw, _ := json.Marshal(map[string]any{"delta": p})
			queue = append(queue, hostReadResponse{Payload: []byte("event: output_text_delta\ndata: " + string(raw) + "\n\n")})
		}
		queue = append(queue, hostReadResponse{Payload: []byte("event: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n"), Done: true})

		openRawStream = func(req pluginapi.HTTPRequest, _ string) (hostStreamResponse, error) {
			return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "up-dsml-ok"}, nil
		}
		readStreamChunk = func(string) (hostReadResponse, error) {
			if len(queue) == 0 {
				return hostReadResponse{Done: true}, nil
			}
			r := queue[0]
			queue = queue[1:]
			return r, nil
		}
		frames := make(chan []byte, 32)
		emitStreamFrame = func(_ string, payload []byte) error {
			frames <- payload
			return nil
		}
		closed := make(chan string, 1)
		closeStreamHook = func(_ string, msg string) {
			closed <- msg
		}

		if _, err := executeStream(pluginapi.ExecutorRequest{
			AuthID: "a-sv5-dsml-ok", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","stream":true,"tools":[{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{"file_path":{"type":"string"}}}}}],"messages":[{"role":"user","content":"read /etc/hostname"}]}`),
		}, "cb", "down", sender); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-closed:
			if msg != "" {
				t.Fatalf("close msg = %q", msg)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stream close")
		}
		close(frames)
		var all []byte
		for f := range frames {
			all = append(all, f...)
		}
		got := string(all)
		if strings.Contains(got, "DSML") || !strings.Contains(got, `"name":"Read"`) || !strings.Contains(got, `\"file_path\":\"/etc/hostname\"`) || !strings.Contains(got, `"finish_reason":"tool_calls"`) || !strings.Contains(got, "data: [DONE]") {
			t.Fatalf("stream frames = %s", got)
		}
	})

	t.Run("streaming lead-in text then DSML ToolSearch continuation", func(t *testing.T) {
		c := testCNCredential15("v5-stream-dsml-ts")
		sender := &fakeSender{reply: jsonReply(testListing)}

		oldRaw, oldRead, oldEmit, oldClose := openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook
		t.Cleanup(func() {
			openRawStream, readStreamChunk, emitStreamFrame, closeStreamHook = oldRaw, oldRead, oldEmit, oldClose
		})

		dsmlSearch := "<｜｜DSML｜｜ calls><｜｜DSML｜｜ invoke name=\"ToolSearch\"><｜｜DSML｜｜ parameter name=\"tool_names\" string=\"true\">[\"get_weather\"]</｜｜DSML｜｜ parameter></｜｜DSML｜｜ invoke></｜｜DSML｜｜ calls>"
		rawSearch, _ := json.Marshal(map[string]any{"delta": dsmlSearch})
		dsmlExec := "<｜｜DSML｜｜ calls><｜｜DSML｜｜ invoke name=\"DeferExecuteTool\"><｜｜DSML｜｜ parameter name=\"toolName\" string=\"true\">get_weather</｜｜DSML｜｜ parameter><｜｜DSML｜｜ parameter name=\"params\" string=\"true\">{\"city\":\"北京\"}</｜｜DSML｜｜ parameter></｜｜DSML｜｜ invoke></｜｜DSML｜｜ calls>"
		rawExec, _ := json.Marshal(map[string]any{"delta": dsmlExec})

		var mu sync.Mutex
		streamCalls := 0
		streams := map[string][]hostReadResponse{
			"up-1": {
				{Payload: []byte("event: context_config\ndata: {\"context_id\":\"ctx-sts-1\"}\n\nevent: output_text_delta\ndata: {\"delta\":\"Checking weather.\"}\n\n")},
				{Payload: []byte("event: output_text_delta\ndata: " + string(rawSearch) + "\n\nevent: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n"), Done: true},
			},
			"up-2": {
				{Payload: []byte("event: output_text_delta\ndata: " + string(rawExec) + "\n\nevent: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n"), Done: true},
			},
		}
		openRawStream = func(req pluginapi.HTTPRequest, _ string) (hostStreamResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			streamCalls++
			return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: fmt.Sprintf("up-%d", streamCalls)}, nil
		}
		readStreamChunk = func(id string) (hostReadResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			q := streams[id]
			if len(q) == 0 {
				return hostReadResponse{Done: true}, nil
			}
			r := q[0]
			streams[id] = q[1:]
			return r, nil
		}
		frames := make(chan []byte, 32)
		emitStreamFrame = func(_ string, payload []byte) error {
			frames <- payload
			return nil
		}
		closed := make(chan string, 1)
		closeStreamHook = func(_ string, msg string) {
			closed <- msg
		}

		if _, err := executeStream(pluginapi.ExecutorRequest{
			AuthID: "a-sv5-dsml-ts", Model: "glm-5.2", StorageJSON: credentialJSON(c),
			Payload: []byte(`{"model":"glm-5.2","stream":true,"tools":[{"type":"function","function":{"name":"get_weather","description":"weather"}}],"messages":[{"role":"user","content":"beijing weather"}]}`),
		}, "cb", "down", sender); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-closed:
			if msg != "" {
				t.Fatalf("close msg = %q", msg)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stream close")
		}
		close(frames)
		var all []byte
		for f := range frames {
			all = append(all, f...)
		}
		got := string(all)
		if strings.Contains(got, "DSML") || !strings.Contains(got, `"content":"Checking weather."`) || !strings.Contains(got, `"name":"get_weather"`) || !strings.Contains(got, `"finish_reason":"tool_calls"`) || !strings.Contains(got, "data: [DONE]") {
			t.Fatalf("stream frames = %s", got)
		}
	})
}
