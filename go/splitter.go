package main

import (
	"encoding/json"
	"html"
	"regexp"
	"strings"
)

// splitResult is what a piece of the model's text turned out to be: the text
// the agent sees, the reasoning it wrote into it, and the tool calls it wrote
// as blocks.
type splitResult struct {
	Text      string
	Reasoning string
	Calls     []traeCall
	Err       string
}

const (
	reasonMarker = `{"reasoning_content"`

	cutShortText = "the model's tool call, written as text, was cut short; it is not sent on as the answer"
	unreadable   = "the model's tool call, written as text, can't be read; it is not sent on as the answer"

	maxHoldWindow = 512
)

// codeState tracks Markdown fenced-code (` ``` `) and inline-code (` `)
// context incrementally across arbitrary stream chunks in O(1) space.
type codeState struct {
	inFence      bool
	inInline     bool
	pendingTicks int
}

func (c *codeState) advance(text string) {
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch == '`' {
			c.pendingTicks++
			if c.pendingTicks == 3 {
				c.inFence = !c.inFence
				if c.inFence {
					c.inInline = false
				}
				c.pendingTicks = 0
			}
			continue
		}
		if c.pendingTicks > 0 {
			if !c.inFence && c.pendingTicks%2 == 1 {
				c.inInline = !c.inInline
			}
			c.pendingTicks = 0
		}
		if ch == '\n' && !c.inFence {
			c.inInline = false
		}
	}
}

func (c codeState) quoted() bool {
	if c.inFence {
		return true
	}
	inInline := c.inInline
	if c.pendingTicks%2 == 1 {
		inInline = !inInline
	}
	return inInline
}

// Marker and tag regular expressions for text-written tool calls.
var (
	// <tool_call> / <toolcall> with optional attributes.
	reToolCallOpen  = regexp.MustCompile(`<(tool_call|toolcall)(\s[^<>]*)?>`)
	reToolCallClose = regexp.MustCompile(`</tool_?call\s*>`)

	// ByteDance Seed / Doubao XML: <seed:tool_call> ... </seed:tool_call>
	reSeedOpen  = regexp.MustCompile(`<seed:tool_call(\s[^<>]*)?>`)
	reSeedClose = regexp.MustCompile(`</seed:tool_call\s*>`)

	// DeepSeek DSML (V3.2 function_calls, V4 tool_calls, V4.1 " calls",
	// single/double full-width ｜ or ASCII | variants).
	reDSMLWrapperOpen  = regexp.MustCompile(`<[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*(?:function_calls|tool_calls|calls)\s*>`)
	reDSMLWrapperClose = regexp.MustCompile(`</[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*(?:function_calls|tool_calls|calls)\s*>`)
	reDSMLInvokeOpen   = regexp.MustCompile(`<[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*invoke\s+([^<>]+?)>`)
	reDSMLInvokeClose  = regexp.MustCompile(`</[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*invoke\s*>`)
	reDSMLParamOpen    = regexp.MustCompile(`<[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*parameter\s+([^<>]+?)>`)
	reDSMLParamClose   = regexp.MustCompile(`</[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*parameter\s*>`)

	// Anthropic / Qwen / DeepSeek-V4-Pro XML wrappers and bare calls.
	reXMLWrapperOpen  = regexp.MustCompile(`<(?:tool_calls|(?:antml:)?function_calls)\s*>`)
	reXMLWrapperClose = regexp.MustCompile(`</(?:tool_calls|(?:antml:)?function_calls)\s*>`)
	reXMLInvokeOpen   = regexp.MustCompile(`<(?:antml:)?invoke\s+([^<>]+?)>`)
	reXMLInvokeClose  = regexp.MustCompile(`</(?:antml:)?invoke\s*>`)
	reXMLFuncEqOpen   = regexp.MustCompile(`<function=([^\s<>]+?)\s*>`)
	reXMLFuncAttrOpen = regexp.MustCompile(`<function\s+([^<>]+?)>`)
	reXMLFuncClose    = regexp.MustCompile(`</function\s*>`)
	reXMLParamOpen    = regexp.MustCompile(`<(?:antml:)?parameter(?:\s+([^<>]+?)|=([^\s<>]+?))\s*>`)
	reXMLParamClose   = regexp.MustCompile(`</(?:antml:)?parameter\s*>`)
	reXMLParamHint    = regexp.MustCompile(`<(?:antml:)?parameter\b|<arg_key>`)

	// Kimi K3 XTML channel format: <|open|>tools<|sep|> ... <|close|>tools<|sep|>
	reKimiK3ToolsOpen = regexp.MustCompile(`<[｜|]open[｜|]>tools<[｜|]sep[｜|]>`)
	reKimiK3CallOpen  = regexp.MustCompile(`<[｜|]open[｜|]>call\s+([^<>]+?)<[｜|]sep[｜|]>`)
	reKimiK3CallClose = regexp.MustCompile(`<[｜|]close[｜|]>call<[｜|]sep[｜|]>`)
	reKimiK3ArgOpen   = regexp.MustCompile(`<[｜|]open[｜|]>argument\s+([^<>]+?)<[｜|]sep[｜|]>`)
	reKimiK3ArgClose  = regexp.MustCompile(`<[｜|]close[｜|]>argument<[｜|]sep[｜|]>`)
	reKimiK3AnyClose  = regexp.MustCompile(`<[｜|]close[｜|]>(?:tools|call|argument|message)<[｜|]sep[｜|]>`)

	// Kimi K2 / K2.5 format: <|tool_calls_section_begin|> ... <|tool_calls_section_end|>
	reKimiK2SectionOpen  = regexp.MustCompile(`<[｜|]tool_calls_section_begin[｜|]>`)
	reKimiK2SectionClose = regexp.MustCompile(`<[｜|]tool_calls_section_end[｜|]>`)
	reKimiK2CallOpen     = regexp.MustCompile(`<[｜|]tool_call_begin[｜|]>`)
	reKimiK2ArgBegin     = regexp.MustCompile(`<[｜|]tool_call_argument_begin[｜|]>`)
	reKimiK2CallClose    = regexp.MustCompile(`<[｜|]tool_call_end[｜|]>`)

	// Generic <tool> / <tool name="..."> tag.
	reToolTagOpen  = regexp.MustCompile(`<tool(?:\s+([^<>]+?))?>`)
	reToolTagClose = regexp.MustCompile(`</tool\s*>`)

	// Unambiguous orphan closing tags dropped even without a preceding call.
	reOrphanClose = regexp.MustCompile(
		`</[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*(?:function_calls|tool_calls|calls|invoke|parameter)\s*>` +
			`|</seed:tool_call\s*>` +
			`|</tool_?call\s*>` +
			`|</tool_calls\s*>` +
			`|</(?:antml:)?function_calls\s*>` +
			`|<[｜|]close[｜|]>(?:tools|call|argument|message)<[｜|]sep[｜|]>` +
			`|<[｜|](?:tool_calls_section_end|tool_call_end)[｜|]>`,
	)

	// Leading whitespace and closing tags stripped right after a parsed call.
	reAfterCallLead = regexp.MustCompile(
		`^(?:\s+` +
			`|</[｜|]{1,2}\s*DSML\s*[｜|]{1,2}\s*(?:function_calls|tool_calls|calls|invoke|parameter)\s*>` +
			`|</(?:tool_?call|tool_calls|(?:antml:)?function_calls|seed:tool_call|(?:antml:)?invoke|function|tool)\s*>` +
			`|<[｜|]close[｜|]>(?:tools|call|argument|message)<[｜|]sep[｜|]>` +
			`|<[｜|](?:tool_calls_section_end|tool_call_end)[｜|]>)+`,
	)

	// Attribute parser: key="value" or key='value' (also handles bare key=value).
	reAttr = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_:-]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s<>]+))`)

	// Tool-name identifier validation for bare GLM names without args.
	reToolIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.:-]{0,127}$`)

	// In-progress opener regexes held during streaming so split openers never leak.
	reHoldOpener = []*regexp.Regexp{
		regexp.MustCompile(`^<(?:tool_call|toolcall|tool_calls|seed:tool_call|(?:antml:)?function_calls|tool)\s[^<>]{0,300}$`),
		regexp.MustCompile(`^<(?:antml:)?invoke\s[^<>]{0,300}$`),
		regexp.MustCompile(`^<function(?:=|\s)[^<>]{0,300}$`),
		regexp.MustCompile(`^<(?:/\s*)?[｜|]{1,2}(?:\s*(?:D(?:S(?:M(?:L(?:\s*[｜|]{0,2}[^<>]{0,300})?)?)?)?)?)?$`),
		regexp.MustCompile(`^<[｜|]open[｜|]>call\s[^<>]{0,300}(?:<[｜|]?(?:s(?:e(?:p(?:[｜|]?)?)?)?)?)?$`),
	}

	// Cut-short openers at EOF (unambiguous enough to never false-positive on prose).
	reEOFTruncatedOpener = regexp.MustCompile(
		`<(?:tool_call|toolcall|tool_calls|seed:tool_call|(?:antml:)?function_calls)(?:\s[^<>]*)?$` +
			`|<[｜|]{1,2}\s*DSML[^<>]*$` +
			`|<[｜|]open[｜|]>(?:tools|call\b)[^<>]*(?:<[^<>]*)?$` +
			`|<[｜|]tool_call(?:s_section)?_begin[^<>]*$` +
			`|<(?:antml:)?invoke\s+name\s*=[^<>]*$` +
			`|<function(?:=|\s+name\s*=)[^<>]*$` +
			`|<tool\s+name\s*=[^<>]*$`,
	)

	// Truncated unambiguous orphan closing tags at EOF (dropped, not emitted as text).
	reEOFTruncatedOrphanClose = regexp.MustCompile(
		`</[｜|]{1,2}\s*DSML[^<>]*$` +
			`|</seed:tool_call[^<>]*$` +
			`|</tool_calls[^<>]*$` +
			`|</(?:antml:)?function_calls[^<>]*$` +
			`|<[｜|]close[｜|]>(?:tools|call|argument|message)[^<>]*$` +
			`|<[｜|](?:tool_calls_section_end|tool_call_end)[^<>]*$`,
	)

	// Truncated closing tags allowed right after a completed call at EOF.
	reAfterCallEOFClose = regexp.MustCompile(
		`^(?:</[｜|]{1,2}\s*DSML[^<>]*$` +
			`|</(?:tool_?call|tool_calls|(?:antml:)?function_calls|seed:tool_call|(?:antml:)?invoke|function|tool)[^<>]*$` +
			`|<[｜|]close[｜|]>(?:tools|call|argument|message)[^<>]*$` +
			`|<[｜|](?:tool_calls_section_end|tool_call_end)[^<>]*$)`,
	)

	// Literal markers whose proper prefixes are held during streaming.
	literalHoldMarkers = []string{
		"<tool_call>", "<tool_call ",
		"<toolcall>", "<toolcall ",
		"</tool_call>", "</toolcall>",
		"<tool_calls>", "</tool_calls>",
		"<function_calls>", "</function_calls>",
		"<antml:function_calls>", "</antml:function_calls>",
		"<seed:tool_call>", "</seed:tool_call>",
		"<invoke ", "<antml:invoke ",
		"<function=", "<function ",
		"<tool>", "<tool ",
		"<|open|>tools<|sep|>", "<|open|>call ",
		"<|close|>tools<|sep|>", "<|close|>call<|sep|>", "<|close|>argument<|sep|>", "<|close|>message<|sep|>",
		"<｜open｜>tools<｜sep｜>", "<｜open｜>call ",
		"<｜close｜>tools<｜sep｜>", "<｜close｜>call<｜sep｜>", "<｜close｜>argument<｜sep｜>", "<｜close｜>message<｜sep｜>",
		"<|tool_calls_section_begin|>", "<|tool_call_begin|>", "<|tool_calls_section_end|>", "<|tool_call_end|>",
		"<｜tool_calls_section_begin｜>", "<｜tool_call_begin｜>", "<｜tool_calls_section_end｜>", "<｜tool_call_end｜>",
	}

	// Literal closing tags whose prefixes are held when afterCall is active.
	afterCallHoldMarkers = []string{
		"</tool_call>", "</toolcall>", "</tool_calls>",
		"</function_calls>", "</antml:function_calls>",
		"</seed:tool_call>", "</invoke>", "</antml:invoke>", "</function>", "</tool>",
		"<|close|>tools<|sep|>", "<|close|>call<|sep|>", "<|close|>argument<|sep|>", "<|close|>message<|sep|>",
		"<｜close｜>tools<｜sep｜>", "<｜close｜>call<｜sep｜>", "<｜close｜>argument<｜sep｜>", "<｜close｜>message<｜sep｜>",
		"<|tool_calls_section_end|>", "<|tool_call_end|>",
		"<｜tool_calls_section_end｜>", "<｜tool_call_end｜>",
	}
)

type markerKind int

const (
	mkToolCall markerKind = iota
	mkSeedToolCall
	mkDSMLWrapper
	mkDSMLInvoke
	mkXMLWrapper
	mkXMLInvoke
	mkXMLFuncEq
	mkXMLFuncAttr
	mkKimiK3Tools
	mkKimiK3Call
	mkKimiK2Section
	mkKimiK2Call
	mkToolTag
	mkOrphanClose
)

type markerMatch struct {
	kind  markerKind
	start int
	end   int
	sub1  string
	sub2  string
}

type markerSpec struct {
	kind markerKind
	re   *regexp.Regexp
}

var markerSpecs = []markerSpec{
	{mkToolCall, reToolCallOpen},
	{mkSeedToolCall, reSeedOpen},
	{mkDSMLWrapper, reDSMLWrapperOpen},
	{mkDSMLInvoke, reDSMLInvokeOpen},
	{mkXMLWrapper, reXMLWrapperOpen},
	{mkXMLInvoke, reXMLInvokeOpen},
	{mkXMLFuncEq, reXMLFuncEqOpen},
	{mkXMLFuncAttr, reXMLFuncAttrOpen},
	{mkKimiK3Tools, reKimiK3ToolsOpen},
	{mkKimiK3Call, reKimiK3CallOpen},
	{mkKimiK2Section, reKimiK2SectionOpen},
	{mkKimiK2Call, reKimiK2CallOpen},
	{mkToolTag, reToolTagOpen},
	{mkOrphanClose, reOrphanClose},
}

func findEarliestMarker(buf string) (markerMatch, bool) {
	if !strings.ContainsRune(buf, '<') {
		return markerMatch{}, false
	}
	var best markerMatch
	found := false
	for _, spec := range markerSpecs {
		loc := spec.re.FindStringSubmatchIndex(buf)
		if loc == nil {
			continue
		}
		if !found || loc[0] < best.start || (loc[0] == best.start && loc[1] > best.end) {
			best = markerMatch{
				kind:  spec.kind,
				start: loc[0],
				end:   loc[1],
			}
			if len(loc) >= 4 && loc[2] >= 0 {
				best.sub1 = buf[loc[2]:loc[3]]
			}
			if len(loc) >= 6 && loc[4] >= 0 {
				best.sub2 = buf[loc[4]:loc[5]]
			}
			found = true
		}
	}
	return best, found
}

// textSplitter splits the model's text into what the agent sees and the tool
// calls it wrote as blocks, holding back the start of a block until it is
// whole. A block cut short at the stream's end is not sent on as the answer:
// the reply ends with an error so the gateway can try again.
type textSplitter struct {
	tools      []chatTool
	buf        string
	code       codeState
	afterCall  bool
	inWrapper  bool
	said       bool
	called     bool
	broken     bool
	brokenText string
}

func newTextSplitter(tools []chatTool) *textSplitter {
	return &textSplitter{tools: tools}
}

func (s *textSplitter) holding() bool {
	return (s.buf != "" || s.afterCall) && !s.broken
}

func (s *textSplitter) feed(text string) splitResult {
	if s.broken || text == "" {
		return splitResult{}
	}
	s.buf += text
	return s.drain(false)
}

func (s *textSplitter) flush() splitResult {
	if s.broken {
		return splitResult{}
	}
	return s.drain(true)
}

func (s *textSplitter) codeAt(pos int) codeState {
	cs := s.code
	if pos > 0 {
		cs.advance(s.buf[:pos])
	}
	return cs
}

func (s *textSplitter) fail(out *splitResult, msg string) {
	s.broken = true
	s.brokenText = msg
	s.buf = ""
	out.Err = msg
}

func (s *textSplitter) consumeAfterCall(end bool) bool {
	rest := reAfterCallLead.ReplaceAllString(s.buf, "")
	if rest == "" {
		s.buf = ""
		if end {
			s.afterCall = false
			s.inWrapper = false
			return false
		}
		return true
	}
	if end && reAfterCallEOFClose.MatchString(rest) {
		s.buf = ""
		s.afterCall = false
		s.inWrapper = false
		return false
	}
	if !end && isAfterCallPrefix(rest) {
		s.buf = rest
		return true
	}
	s.buf = rest
	s.afterCall = false
	if !strings.HasPrefix(rest, "<") {
		s.inWrapper = false
	}
	return false
}

func isAfterCallPrefix(s string) bool {
	if !strings.HasPrefix(s, "<") {
		return false
	}
	for _, m := range afterCallHoldMarkers {
		if len(s) < len(m) && strings.HasPrefix(m, s) {
			return true
		}
	}
	// DSML close prefix: </｜DSML｜...
	if reHoldOpener[3].MatchString(s) && strings.HasPrefix(s, "</") {
		return true
	}
	return false
}

func (s *textSplitter) drain(end bool) splitResult {
	var out splitResult
	emit := func(text string) {
		if text == "" {
			return
		}
		s.code.advance(text)
		s.said = true
		out.Text += text
	}
	addCalls := func(calls []traeCall) {
		if len(calls) == 0 {
			return
		}
		s.called = true
		out.Calls = append(out.Calls, calls...)
	}

	for !s.broken {
		if s.afterCall {
			if s.consumeAfterCall(end) {
				break
			}
			if s.buf == "" {
				break
			}
		}

		reasonAt := strings.Index(s.buf, reasonMarker)
		match, hasMatch := findEarliestMarker(s.buf)

		if reasonAt >= 0 && (!hasMatch || reasonAt < match.start) {
			if stop, ok := jsonObjectEnd(s.buf, reasonAt); ok {
				var obj struct {
					Reasoning string `json:"reasoning_content"`
				}
				if json.Unmarshal([]byte(s.buf[reasonAt:stop]), &obj) == nil && obj.Reasoning != "" {
					emit(s.buf[:reasonAt])
					out.Reasoning += obj.Reasoning
					s.buf = s.buf[stop:]
					continue
				}
			} else if !end {
				emit(s.buf[:reasonAt])
				s.buf = s.buf[reasonAt:]
				break
			}
		}

		if !hasMatch {
			if !end {
				hold := s.holdLen(s.buf)
				if hold == 0 {
					emit(s.buf)
					s.buf = ""
				} else {
					emit(s.buf[:len(s.buf)-hold])
					s.buf = s.buf[len(s.buf)-hold:]
				}
				break
			}
			// EOF with no complete marker: check for truncated opener or orphan close.
			if idx, isOrphan := s.findEOFTruncated(s.buf); idx >= 0 {
				emit(s.buf[:idx])
				if isOrphan {
					s.buf = ""
					break
				}
				s.fail(&out, cutShortText)
				break
			}
			emit(s.buf)
			s.buf = ""
			break
		}

		// Any marker inside a code fence or inline code span stays literal text.
		if s.codeAt(match.start).quoted() {
			emit(s.buf[:match.end])
			s.buf = s.buf[match.end:]
			continue
		}

		switch match.kind {
		case mkOrphanClose:
			emit(s.buf[:match.start])
			s.buf = s.buf[match.end:]
			continue

		case mkToolCall:
			emit(s.buf[:match.start])
			rest := s.buf[match.end:]
			attrName := extractAttr(match.sub2, "name")
			if loc := reToolCallClose.FindStringIndex(rest); loc != nil {
				inner := rest[:loc[0]]
				after := rest[loc[1]:]
				if strings.TrimSpace(inner) == "" && attrName == "" {
					s.buf = after
					continue
				}
				calls, errMsg := parseToolCallBlock(attrName, inner, s.tools, false)
				if errMsg != "" {
					s.fail(&out, errMsg)
					break
				}
				addCalls(calls)
				s.afterCall = true
				s.buf = after
				continue
			}
			if !end {
				s.buf = s.buf[match.start:]
				return out
			}
			// EOF without </tool_call>: recover only if the body is structurally complete.
			if calls, ok := parseToolCallBlockEOF(attrName, rest, s.tools); ok {
				addCalls(calls)
				s.buf = ""
				break
			}
			s.fail(&out, cutShortText)
			break

		case mkSeedToolCall:
			emit(s.buf[:match.start])
			rest := s.buf[match.end:]
			attrName := extractAttr(match.sub1, "name")
			if loc := reSeedClose.FindStringIndex(rest); loc != nil {
				inner := rest[:loc[0]]
				after := rest[loc[1]:]
				if strings.TrimSpace(inner) == "" && attrName == "" {
					s.buf = after
					continue
				}
				calls, errMsg := parseToolCallBlock(attrName, inner, s.tools, false)
				if errMsg != "" {
					s.fail(&out, errMsg)
					break
				}
				addCalls(calls)
				s.afterCall = true
				s.buf = after
				continue
			}
			if !end {
				s.buf = s.buf[match.start:]
				return out
			}
			if calls, ok := parseToolCallBlockEOF(attrName, rest, s.tools); ok {
				addCalls(calls)
				s.buf = ""
				break
			}
			s.fail(&out, cutShortText)
			break

		case mkDSMLWrapper:
			rest := skipRepeatedWrappers(s.buf[match.end:], reDSMLWrapperOpen)
			if loc := reDSMLWrapperClose.FindStringIndex(rest); loc != nil && loc[0] == 0 {
				emit(s.buf[:match.start])
				s.buf = rest[loc[1]:]
				continue
			}
			if reDSMLInvokeOpen.FindStringIndex(rest) != nil && reDSMLInvokeOpen.FindStringIndex(rest)[0] == 0 ||
				reXMLInvokeOpen.FindStringIndex(rest) != nil && reXMLInvokeOpen.FindStringIndex(rest)[0] == 0 {
				emit(s.buf[:match.start])
				s.inWrapper = true
				s.buf = rest
				continue
			}
			if strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "[") {
				emit(s.buf[:match.start])
				if loc := reDSMLWrapperClose.FindStringIndex(rest); loc != nil {
					calls, errMsg := parseJSONCalls(rest[:loc[0]], s.tools)
					if errMsg != "" {
						s.fail(&out, errMsg)
						break
					}
					addCalls(calls)
					s.afterCall = true
					s.buf = rest[loc[1]:]
					continue
				}
				if !end {
					s.buf = s.buf[match.start:]
					return out
				}
				if calls, errMsg := parseJSONCalls(rest, s.tools); errMsg == "" && len(calls) > 0 {
					addCalls(calls)
					s.buf = ""
					break
				}
				s.fail(&out, cutShortText)
				break
			}
			if !end && (rest == "" || couldBeWrappedCallStart(rest, true)) {
				emit(s.buf[:match.start])
				s.buf = s.buf[match.start:]
				return out
			}
			emit(s.buf[:match.start])
			if end {
				s.fail(&out, cutShortText)
			} else {
				s.fail(&out, unreadable)
			}
			break

		case mkDSMLInvoke:
			name := extractAttr(match.sub1, "name")
			if name == "" {
				emit(s.buf[:match.start])
				s.fail(&out, unreadable)
				break
			}
			if isSelfClosingAttrs(match.sub1) {
				emit(s.buf[:match.start])
				addCalls([]traeCall{{ID: randomCallID(), Name: toolNamed(name, s.tools), Args: "{}"}})
				s.afterCall = true
				s.buf = s.buf[match.end:]
				continue
			}
			body := s.buf[match.end:]
			loc := reDSMLInvokeClose.FindStringIndex(body)
			if loc == nil {
				emit(s.buf[:match.start])
				if !end {
					s.buf = s.buf[match.start:]
					return out
				}
				s.fail(&out, cutShortText)
				break
			}
			emit(s.buf[:match.start])
			inner := body[:loc[0]]
			call := parseDSMLInvokeBody(name, inner, s.tools)
			addCalls([]traeCall{call})
			s.afterCall = true
			s.buf = body[loc[1]:]
			continue

		case mkXMLWrapper:
			rest := skipRepeatedWrappers(s.buf[match.end:], reXMLWrapperOpen)
			if loc := reXMLWrapperClose.FindStringIndex(rest); loc != nil && loc[0] == 0 {
				emit(s.buf[:match.start])
				s.buf = rest[loc[1]:]
				continue
			}
			if startsWithWrappedCall(rest) {
				emit(s.buf[:match.start])
				s.inWrapper = true
				s.buf = rest
				continue
			}
			if strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "[") {
				if loc := reXMLWrapperClose.FindStringIndex(rest); loc != nil {
					emit(s.buf[:match.start])
					calls, errMsg := parseJSONCalls(rest[:loc[0]], s.tools)
					if errMsg != "" {
						s.fail(&out, errMsg)
						break
					}
					addCalls(calls)
					s.afterCall = true
					s.buf = rest[loc[1]:]
					continue
				}
				if !end {
					emit(s.buf[:match.start])
					s.buf = s.buf[match.start:]
					return out
				}
				emit(s.buf[:match.start])
				if calls, errMsg := parseJSONCalls(rest, s.tools); errMsg == "" && len(calls) > 0 {
					addCalls(calls)
					s.buf = ""
					break
				}
				s.fail(&out, cutShortText)
				break
			}
			if !end && (rest == "" || couldBeWrappedCallStart(rest, false)) {
				emit(s.buf[:match.start])
				s.buf = s.buf[match.start:]
				return out
			}
			if end && (rest == "" || couldBeWrappedCallStart(rest, false)) {
				emit(s.buf[:match.start])
				s.fail(&out, cutShortText)
				break
			}
			// Followed by normal prose (e.g. "the <tool_calls> field"): keep as text.
			emit(s.buf[:match.end])
			s.buf = s.buf[match.end:]
			continue

		case mkXMLInvoke, mkXMLFuncEq, mkXMLFuncAttr:
			var name string
			selfClosing := false
			closeRe := reXMLInvokeClose
			switch match.kind {
			case mkXMLInvoke:
				name = extractAttr(match.sub1, "name")
				selfClosing = isSelfClosingAttrs(match.sub1)
			case mkXMLFuncEq:
				raw := strings.TrimSpace(match.sub1)
				if strings.HasSuffix(raw, "/") {
					selfClosing = true
					raw = strings.TrimSpace(strings.TrimSuffix(raw, "/"))
				}
				name = raw
				closeRe = reXMLFuncClose
			case mkXMLFuncAttr:
				name = extractAttr(match.sub1, "name")
				selfClosing = isSelfClosingAttrs(match.sub1)
				closeRe = reXMLFuncClose
			}
			if name == "" {
				emit(s.buf[:match.end])
				s.buf = s.buf[match.end:]
				continue
			}
			if selfClosing {
				emit(s.buf[:match.start])
				addCalls([]traeCall{{ID: randomCallID(), Name: toolNamed(name, s.tools), Args: "{}"}})
				s.afterCall = true
				s.buf = s.buf[match.end:]
				continue
			}
			body := s.buf[match.end:]
			loc := closeRe.FindStringIndex(body)
			if loc == nil {
				trimmed := strings.TrimLeft(body, " \t\r\n")
				if !end {
					if trimmed == "" || strings.HasPrefix(trimmed, "<") || strings.HasPrefix(trimmed, "{") {
						emit(s.buf[:match.start])
						s.buf = s.buf[match.start:]
						return out
					}
					// Bare tag followed by ordinary prose: not a tool call.
					emit(s.buf[:match.end])
					s.buf = s.buf[match.end:]
					continue
				}
				if s.inWrapper || reXMLParamHint.MatchString(body) {
					emit(s.buf[:match.start])
					s.fail(&out, cutShortText)
					break
				}
				// Bare tag in prose at EOF with no parameters and no closing tag.
				emit(s.buf[:match.end])
				s.buf = s.buf[match.end:]
				continue
			}
			bodyInner := body[:loc[0]]
			isAntml := strings.HasPrefix(s.buf[match.start:], "<antml:")
			if !s.inWrapper && !isAntml && strings.TrimSpace(bodyInner) != "" &&
				!reXMLParamHint.MatchString(bodyInner) &&
				!strings.HasPrefix(strings.TrimSpace(bodyInner), "{") &&
				resolveV5Declared(s.tools, name, false) == nil {
				emit(s.buf[:match.end+loc[1]])
				s.buf = body[loc[1]:]
				continue
			}
			emit(s.buf[:match.start])
			call := parseXMLCallBody(name, bodyInner, s.tools)
			addCalls([]traeCall{call})
			s.afterCall = true
			s.buf = body[loc[1]:]
			continue

		case mkKimiK3Tools:
			rest := strings.TrimLeft(s.buf[match.end:], " \t\r\n")
			if loc := reKimiK3AnyClose.FindStringIndex(rest); loc != nil && loc[0] == 0 {
				emit(s.buf[:match.start])
				s.buf = rest[loc[1]:]
				continue
			}
			if loc := reKimiK3CallOpen.FindStringIndex(rest); loc != nil && loc[0] == 0 {
				emit(s.buf[:match.start])
				s.inWrapper = true
				s.buf = rest
				continue
			}
			if !end && (rest == "" || strings.HasPrefix(rest, "<")) {
				emit(s.buf[:match.start])
				s.buf = s.buf[match.start:]
				return out
			}
			emit(s.buf[:match.start])
			if end {
				s.fail(&out, cutShortText)
			} else {
				s.fail(&out, unreadable)
			}
			break

		case mkKimiK3Call:
			name := html.UnescapeString(extractAttr(match.sub1, "tool"))
			if name == "" {
				name = html.UnescapeString(extractAttr(match.sub1, "name"))
			}
			if name == "" {
				emit(s.buf[:match.start])
				s.fail(&out, unreadable)
				break
			}
			body := s.buf[match.end:]
			loc := reKimiK3CallClose.FindStringIndex(body)
			if loc == nil {
				emit(s.buf[:match.start])
				if !end {
					s.buf = s.buf[match.start:]
					return out
				}
				s.fail(&out, cutShortText)
				break
			}
			emit(s.buf[:match.start])
			call := parseKimiK3CallBody(name, body[:loc[0]], s.tools)
			addCalls([]traeCall{call})
			s.afterCall = true
			s.buf = body[loc[1]:]
			continue

		case mkKimiK2Section:
			rest := strings.TrimLeft(s.buf[match.end:], " \t\r\n")
			if loc := reKimiK2SectionClose.FindStringIndex(rest); loc != nil && loc[0] == 0 {
				emit(s.buf[:match.start])
				s.buf = rest[loc[1]:]
				continue
			}
			if loc := reKimiK2CallOpen.FindStringIndex(rest); loc != nil && loc[0] == 0 {
				emit(s.buf[:match.start])
				s.inWrapper = true
				s.buf = rest
				continue
			}
			if !end && (rest == "" || strings.HasPrefix(rest, "<")) {
				emit(s.buf[:match.start])
				s.buf = s.buf[match.start:]
				return out
			}
			emit(s.buf[:match.start])
			if end {
				s.fail(&out, cutShortText)
			} else {
				s.fail(&out, unreadable)
			}
			break

		case mkKimiK2Call:
			body := s.buf[match.end:]
			loc := reKimiK2CallClose.FindStringIndex(body)
			if loc == nil {
				emit(s.buf[:match.start])
				if !end {
					s.buf = s.buf[match.start:]
					return out
				}
				s.fail(&out, cutShortText)
				break
			}
			emit(s.buf[:match.start])
			call, errMsg := parseKimiK2CallBody(body[:loc[0]], s.tools)
			if errMsg != "" {
				s.fail(&out, errMsg)
				break
			}
			addCalls([]traeCall{call})
			s.afterCall = true
			s.buf = body[loc[1]:]
			continue

		case mkToolTag:
			attrName := extractAttr(match.sub1, "name")
			rest := s.buf[match.end:]
			loc := reToolTagClose.FindStringIndex(rest)
			if loc == nil {
				trimmed := strings.TrimLeft(rest, " \t\r\n")
				if !end {
					if attrName != "" || trimmed == "" || looksLikeToolTagBody(trimmed) {
						emit(s.buf[:match.start])
						s.buf = s.buf[match.start:]
						return out
					}
					emit(s.buf[:match.end])
					s.buf = s.buf[match.end:]
					continue
				}
				if attrName != "" || looksLikeToolTagBody(trimmed) {
					emit(s.buf[:match.start])
					if calls, ok := parseToolCallBlockEOF(attrName, rest, s.tools); ok {
						addCalls(calls)
						s.buf = ""
						break
					}
					s.fail(&out, cutShortText)
					break
				}
				emit(s.buf[:match.end])
				s.buf = s.buf[match.end:]
				continue
			}
			inner := rest[:loc[0]]
			after := rest[loc[1]:]
			trimmed := strings.TrimSpace(inner)
			if trimmed == "" && attrName == "" {
				emit(s.buf[:match.start])
				s.buf = after
				continue
			}
			if attrName == "" && !looksLikeToolTagBody(trimmed) {
				// Prose <tool>something</tool>: keep literal text.
				emit(s.buf[:match.end+loc[1]])
				s.buf = after
				continue
			}
			emit(s.buf[:match.start])
			calls, errMsg := parseToolTagInner(attrName, inner, s.tools)
			if errMsg != "" {
				s.fail(&out, errMsg)
				break
			}
			addCalls(calls)
			s.afterCall = true
			s.buf = after
			continue
		}
	}
	return out
}

// holdLen returns the longest suffix of buf that could become a tool-call
// opener or unambiguous orphan closing tag once more chunks arrive.
// Scanning from the earliest `<` in the tail window ensures multi-`<` markers
// such as `<|open|>tools<|sep|>` are held from their opening `<`.
func (s *textSplitter) holdLen(buf string) int {
	start := 0
	if len(buf) > maxHoldWindow {
		start = len(buf) - maxHoldWindow
	}
	for i := start; i < len(buf); i++ {
		if buf[i] == '{' {
			if !s.codeAt(i).quoted() {
				tail := buf[i:]
				if len(tail) < len(reasonMarker) && strings.HasPrefix(reasonMarker, tail) {
					return len(buf) - i
				}
			}
			continue
		}
		if buf[i] != '<' {
			continue
		}
		if s.codeAt(i).quoted() {
			continue
		}
		if couldBeMarkerPrefix(buf[i:]) {
			return len(buf) - i
		}
	}
	return 0
}

func couldBeMarkerPrefix(tail string) bool {
	if tail == "" || tail[0] != '<' {
		return false
	}
	for _, m := range literalHoldMarkers {
		if len(tail) < len(m) && strings.HasPrefix(m, tail) {
			return true
		}
	}
	for _, re := range reHoldOpener {
		if re.MatchString(tail) {
			return true
		}
	}
	return false
}

// findEOFTruncated reports whether buf ends with a truncated tool-call opener
// (isOrphan=false) or a truncated unambiguous orphan close tag (isOrphan=true),
// ignoring anything inside Markdown code fences or inline code spans.
func (s *textSplitter) findEOFTruncated(buf string) (idx int, isOrphan bool) {
	if loc := reEOFTruncatedOrphanClose.FindStringIndex(buf); loc != nil {
		if !s.codeAt(loc[0]).quoted() {
			return loc[0], true
		}
	}
	if loc := reEOFTruncatedOpener.FindStringIndex(buf); loc != nil {
		if !s.codeAt(loc[0]).quoted() {
			return loc[0], false
		}
	}
	return -1, false
}

func skipRepeatedWrappers(s string, re *regexp.Regexp) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		loc := re.FindStringIndex(s)
		if loc == nil || loc[0] != 0 {
			return s
		}
		s = s[loc[1]:]
	}
}

func startsWithWrappedCall(rest string) bool {
	for _, re := range []*regexp.Regexp{
		reXMLInvokeOpen, reXMLFuncEqOpen, reXMLFuncAttrOpen,
		reDSMLInvokeOpen, reToolCallOpen, reSeedOpen,
	} {
		if loc := re.FindStringIndex(rest); loc != nil && loc[0] == 0 {
			return true
		}
	}
	return false
}

func couldBeWrappedCallStart(rest string, dsmlOnly bool) bool {
	if rest == "" || rest[0] != '<' {
		return false
	}
	if couldBeMarkerPrefix(rest) {
		return true
	}
	if dsmlOnly {
		return reHoldOpener[3].MatchString(rest)
	}
	for _, m := range []string{"</tool_calls>", "</function_calls>", "</antml:function_calls>"} {
		if len(rest) < len(m) && strings.HasPrefix(m, rest) {
			return true
		}
	}
	return false
}

func looksLikeToolTagBody(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	for _, p := range []string{"{", "[", "<name>", "<function", "<invoke", "<parameter", "<arg_key>"} {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	// Also hold partial prefixes of those inner tags while streaming.
	if trimmed[0] == '<' {
		for _, p := range []string{"<name>", "<function=", "<function ", "<invoke ", "<parameter", "<arg_key>"} {
			if len(trimmed) < len(p) && strings.HasPrefix(p, trimmed) {
				return true
			}
		}
	}
	return false
}

func isSelfClosingAttrs(attrs string) bool {
	return strings.HasSuffix(strings.TrimSpace(attrs), "/")
}

func extractAttr(attrs, key string) string {
	attrs = strings.TrimSuffix(strings.TrimSpace(attrs), "/")
	for _, m := range reAttr.FindAllStringSubmatch(attrs, -1) {
		if strings.EqualFold(m[1], key) {
			for _, v := range m[2:] {
				if v != "" {
					return strings.TrimSpace(v)
				}
			}
			// Explicitly empty attribute value (e.g. name="")
			return ""
		}
	}
	return ""
}

// jsonObjectEnd is where the JSON object starting at i ends, when it is whole.
// Strings and escapes are respected.
func jsonObjectEnd(text string, i int) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for j := i; j < len(text); j++ {
		c := text[j]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return j + 1, true
			}
		}
	}
	return 0, false
}

// ---- Tool-call block and parameter parsers ----------------------------------

func toolTextProps(tools []chatTool, name string) map[string]bool {
	out := map[string]bool{}
	resolved := resolveV5Declared(tools, name, false)
	if resolved == nil || len(resolved.Function.Parameters) == 0 {
		return out
	}
	var schema struct {
		Properties map[string]struct {
			Type json.RawMessage `json:"type"`
		} `json:"properties"`
	}
	raw := resolved.Function.Parameters
	var rawStr string
	if json.Unmarshal(raw, &rawStr) == nil {
		raw = []byte(rawStr)
	}
	if json.Unmarshal(raw, &schema) != nil {
		return out
	}
	for key, prop := range schema.Properties {
		var kind string
		if json.Unmarshal(prop.Type, &kind) == nil && strings.TrimSpace(kind) == "string" {
			out[key] = true
		}
	}
	return out
}

func hasRequiredToolProps(tools []chatTool, name string, fields map[string]any) bool {
	resolved := resolveV5Declared(tools, name, false)
	if resolved == nil || len(resolved.Function.Parameters) == 0 {
		return true
	}
	var schema struct {
		Required []string `json:"required"`
	}
	raw := resolved.Function.Parameters
	var rawStr string
	if json.Unmarshal(raw, &rawStr) == nil {
		raw = []byte(rawStr)
	}
	if json.Unmarshal(raw, &schema) != nil {
		return true
	}
	for _, req := range schema.Required {
		if _, ok := fields[req]; !ok {
			return false
		}
	}
	return true
}

func typedParamValue(raw string, explicitString string, schemaString bool) any {
	switch strings.ToLower(strings.TrimSpace(explicitString)) {
	case "true":
		return raw
	case "false":
		var out any
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &out) == nil {
			return out
		}
		return raw
	}
	if schemaString {
		return raw
	}
	var out any
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &out) == nil {
		return out
	}
	return raw
}

func trimOneNewline(v string) string {
	if s, ok := strings.CutPrefix(v, "\r\n"); ok {
		v = s
	} else if s, ok := strings.CutPrefix(v, "\n"); ok {
		v = s
	}
	if s, ok := strings.CutSuffix(v, "\r\n"); ok {
		v = s
	} else if s, ok := strings.CutSuffix(v, "\n"); ok {
		v = s
	}
	return v
}

func marshalArgsMap(args map[string]any) string {
	if args == nil {
		return "{}"
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func parseDSMLInvokeBody(name, body string, tools []chatTool) traeCall {
	props := toolTextProps(tools, name)
	opens := reDSMLParamOpen.FindAllStringSubmatchIndex(body, -1)
	if len(opens) == 0 {
		// Fall back to standard XML parameters or JSON if present.
		return parseXMLCallBody(name, body, tools)
	}
	args := make(map[string]any, len(opens))
	for k, m := range opens {
		attrs := body[m[2]:m[3]]
		key := extractAttr(attrs, "name")
		strAttr := extractAttr(attrs, "string")
		if key == "" {
			continue
		}
		start := m[1]
		end := len(body)
		if k+1 < len(opens) {
			end = opens[k+1][0]
		}
		val := body[start:end]
		if c := reDSMLParamClose.FindStringIndex(val); c != nil {
			val = val[:c[0]]
		}
		if !strings.EqualFold(strAttr, "true") {
			val = trimOneNewline(val)
		}
		args[key] = typedParamValue(val, strAttr, props[key])
	}
	return traeCall{ID: randomCallID(), Name: toolNamed(name, tools), Args: marshalArgsMap(args)}
}

func parseXMLCallBody(name, body string, tools []chatTool) traeCall {
	props := toolTextProps(tools, name)
	if opens := reXMLParamOpen.FindAllStringSubmatchIndex(body, -1); len(opens) > 0 {
		args := make(map[string]any, len(opens))
		for k, m := range opens {
			var key, strAttr string
			if m[2] >= 0 {
				attrs := body[m[2]:m[3]]
				key = extractAttr(attrs, "name")
				strAttr = extractAttr(attrs, "string")
			} else if m[4] >= 0 {
				key = strings.TrimSpace(body[m[4]:m[5]])
			}
			if key == "" {
				continue
			}
			start := m[1]
			end := len(body)
			if k+1 < len(opens) {
				end = opens[k+1][0]
			}
			val := body[start:end]
			if c := reXMLParamClose.FindStringIndex(val); c != nil {
				val = val[:c[0]]
			}
			if !strings.EqualFold(strAttr, "true") {
				val = trimOneNewline(val)
			}
			args[key] = typedParamValue(val, strAttr, props[key])
		}
		return traeCall{ID: randomCallID(), Name: toolNamed(name, tools), Args: marshalArgsMap(args)}
	}
	if strings.Contains(body, "<arg_key>") {
		if fields, complete := parseGLMArgPairs(body, props); len(fields) > 0 || complete {
			return traeCall{ID: randomCallID(), Name: toolNamed(name, tools), Args: marshalArgsMap(fields)}
		}
	}
	trimmed := strings.TrimSpace(body)
	if strings.HasPrefix(trimmed, "{") {
		if obj, ok := decodeJSONObject(trimmed); ok {
			return traeCall{ID: randomCallID(), Name: toolNamed(name, tools), Args: marshalArgsMap(obj)}
		}
	}
	return traeCall{ID: randomCallID(), Name: toolNamed(name, tools), Args: "{}"}
}

func parseKimiK3CallBody(name, body string, tools []chatTool) traeCall {
	props := toolTextProps(tools, name)
	opens := reKimiK3ArgOpen.FindAllStringSubmatchIndex(body, -1)
	args := make(map[string]any, len(opens))
	for k, m := range opens {
		attrs := body[m[2]:m[3]]
		key := html.UnescapeString(extractAttr(attrs, "key"))
		if key == "" {
			key = html.UnescapeString(extractAttr(attrs, "name"))
		}
		typ := html.UnescapeString(extractAttr(attrs, "type"))
		if key == "" {
			continue
		}
		start := m[1]
		end := len(body)
		if k+1 < len(opens) {
			end = opens[k+1][0]
		}
		val := body[start:end]
		if c := reKimiK3ArgClose.FindStringIndex(val); c != nil {
			val = val[:c[0]]
		}
		switch strings.ToLower(strings.TrimSpace(typ)) {
		case "string":
			args[key] = val
		case "":
			args[key] = typedParamValue(val, "", props[key])
		default:
			args[key] = typedParamValue(val, "false", false)
		}
	}
	return traeCall{ID: randomCallID(), Name: toolNamed(name, tools), Args: marshalArgsMap(args)}
}

func parseKimiK2CallBody(body string, tools []chatTool) (traeCall, string) {
	loc := reKimiK2ArgBegin.FindStringIndex(body)
	var rawName, rawArgs string
	if loc != nil {
		rawName = strings.TrimSpace(body[:loc[0]])
		rawArgs = strings.TrimSpace(body[loc[1]:])
	} else {
		rawName = strings.TrimSpace(body)
	}
	rawName = strings.TrimPrefix(rawName, "functions.")
	if colon := strings.LastIndexByte(rawName, ':'); colon > 0 && isAllDigits(rawName[colon+1:]) {
		rawName = rawName[:colon]
	}
	rawName = strings.TrimSpace(rawName)
	if rawName == "" {
		return traeCall{}, unreadable
	}
	argsText := "{}"
	if rawArgs != "" {
		if json.Valid([]byte(rawArgs)) {
			argsText = rawArgs
		} else if unescaped, ok := unescapeEscapedJSON(rawArgs); ok && json.Valid([]byte(unescaped)) {
			argsText = unescaped
		} else {
			return traeCall{}, unreadable
		}
	}
	return traeCall{ID: randomCallID(), Name: toolNamed(rawName, tools), Args: argsText}, ""
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseGLMArgPairs parses <arg_key>k</arg_key><arg_value>v</arg_value> pairs.
// complete is true only when at least one pair was parsed and no unclosed tag
// or non-whitespace garbage remains after the last </arg_value>.
func parseGLMArgPairs(text string, props map[string]bool) (map[string]any, bool) {
	fields := map[string]any{}
	rest := text
	count := 0
	for {
		idx := strings.Index(rest, "<arg_key>")
		if idx < 0 {
			return fields, count > 0 && strings.TrimSpace(rest) == ""
		}
		if count > 0 && strings.TrimSpace(rest[:idx]) != "" {
			return fields, false
		}
		rest = rest[idx+len("<arg_key>"):]
		key, after, ok := strings.Cut(rest, "</arg_key>")
		if !ok {
			return fields, false
		}
		key = strings.TrimSpace(key)
		after = strings.TrimLeft(after, " \t\r\n")
		if !strings.HasPrefix(after, "<arg_value>") {
			return fields, false
		}
		after = strings.TrimPrefix(after, "<arg_value>")
		value, tail, ok := strings.Cut(after, "</arg_value>")
		if !ok {
			return fields, false
		}
		fields[key] = typedParamValue(value, "", props[key])
		count++
		rest = tail
	}
}

func unescapeEscapedJSON(s string) (string, bool) {
	if !strings.Contains(s, `\"`) {
		return "", false
	}
	var unquoted string
	if json.Unmarshal([]byte(`"`+s+`"`), &unquoted) == nil {
		return strings.TrimSpace(unquoted), true
	}
	replaced := strings.ReplaceAll(s, `\"`, `"`)
	return strings.TrimSpace(replaced), true
}

func decodeJSONObject(raw string) (map[string]any, bool) {
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) == nil && obj != nil {
		return obj, true
	}
	if unescaped, ok := unescapeEscapedJSON(raw); ok {
		if json.Unmarshal([]byte(unescaped), &obj) == nil && obj != nil {
			return obj, true
		}
	}
	return nil, false
}

func callFromJSONObject(obj map[string]any, tools []chatTool) (traeCall, bool) {
	name := firstNonEmpty(rawString(obj["name"]), rawString(obj["tool"]))
	var args any
	if fn, ok := obj["function"].(map[string]any); ok {
		name = firstNonEmpty(name, rawString(fn["name"]))
		args = fn["arguments"]
	}
	if args == nil {
		for _, key := range []string{"arguments", "input", "parameters", "args"} {
			if v, ok := obj[key]; ok {
				args = v
				break
			}
		}
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return traeCall{}, false
	}
	argsText := "{}"
	switch v := args.(type) {
	case nil:
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			if json.Valid([]byte(trimmed)) {
				argsText = trimmed
			} else if unescaped, ok := unescapeEscapedJSON(trimmed); ok && json.Valid([]byte(unescaped)) {
				argsText = unescaped
			}
		}
	default:
		if raw, err := json.Marshal(v); err == nil {
			argsText = string(raw)
		}
	}
	if !json.Valid([]byte(argsText)) {
		argsText = "{}"
	}
	return traeCall{ID: randomCallID(), Name: toolNamed(name, tools), Args: argsText}, true
}

func parseJSONCalls(raw string, tools []chatTool) ([]traeCall, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, unreadable
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []map[string]any
		if json.Unmarshal([]byte(trimmed), &list) != nil {
			if unescaped, ok := unescapeEscapedJSON(trimmed); !ok || json.Unmarshal([]byte(unescaped), &list) != nil {
				return nil, unreadable
			}
		}
		var calls []traeCall
		for _, obj := range list {
			c, ok := callFromJSONObject(obj, tools)
			if !ok {
				return nil, unreadable
			}
			calls = append(calls, c)
		}
		if len(calls) == 0 {
			return nil, unreadable
		}
		return calls, ""
	}
	if obj, ok := decodeJSONObject(trimmed); ok {
		c, ok := callFromJSONObject(obj, tools)
		if !ok {
			return nil, unreadable
		}
		return []traeCall{c}, ""
	}
	return nil, unreadable
}

// extractEmbeddedXMLCalls extracts one or more closed <function=...>,
// <function name="...">, <invoke name="...">, or DSML invoke calls from inner.
// complete is true only when at least one call was found and no unclosed call
// opener or non-whitespace garbage remains.
func extractEmbeddedXMLCalls(inner string, tools []chatTool) ([]traeCall, bool) {
	rest := strings.TrimSpace(inner)
	var calls []traeCall
	for rest != "" {
		if loc := reDSMLInvokeOpen.FindStringSubmatchIndex(rest); loc != nil && loc[0] == 0 {
			name := extractAttr(rest[loc[2]:loc[3]], "name")
			after := rest[loc[1]:]
			endLoc := reDSMLInvokeClose.FindStringIndex(after)
			if name == "" || endLoc == nil {
				return nil, false
			}
			calls = append(calls, parseDSMLInvokeBody(name, after[:endLoc[0]], tools))
			rest = strings.TrimSpace(after[endLoc[1]:])
			continue
		}
		if loc := reXMLInvokeOpen.FindStringSubmatchIndex(rest); loc != nil && loc[0] == 0 {
			name := extractAttr(rest[loc[2]:loc[3]], "name")
			after := rest[loc[1]:]
			endLoc := reXMLInvokeClose.FindStringIndex(after)
			if name == "" || endLoc == nil {
				return nil, false
			}
			calls = append(calls, parseXMLCallBody(name, after[:endLoc[0]], tools))
			rest = strings.TrimSpace(after[endLoc[1]:])
			continue
		}
		if loc := reXMLFuncEqOpen.FindStringSubmatchIndex(rest); loc != nil && loc[0] == 0 {
			name := strings.TrimSpace(rest[loc[2]:loc[3]])
			after := rest[loc[1]:]
			endLoc := reXMLFuncClose.FindStringIndex(after)
			if name == "" || endLoc == nil {
				return nil, false
			}
			calls = append(calls, parseXMLCallBody(name, after[:endLoc[0]], tools))
			rest = strings.TrimSpace(after[endLoc[1]:])
			continue
		}
		if loc := reXMLFuncAttrOpen.FindStringSubmatchIndex(rest); loc != nil && loc[0] == 0 {
			name := extractAttr(rest[loc[2]:loc[3]], "name")
			after := rest[loc[1]:]
			endLoc := reXMLFuncClose.FindStringIndex(after)
			if name == "" || endLoc == nil {
				return nil, false
			}
			calls = append(calls, parseXMLCallBody(name, after[:endLoc[0]], tools))
			rest = strings.TrimSpace(after[endLoc[1]:])
			continue
		}
		return nil, false
	}
	return calls, len(calls) > 0
}

// parseToolCallBlock parses the interior of a closed <tool_call>, <toolcall>,
// or <seed:tool_call> block.
func parseToolCallBlock(attrName, inner string, tools []chatTool, eofStrict bool) ([]traeCall, string) {
	trimmed := strings.TrimSpace(inner)
	if attrName != "" {
		if eofStrict {
			// Without closing tag at EOF, require complete parameters or valid JSON.
			if strings.HasPrefix(trimmed, "{") {
				if obj, ok := decodeJSONObject(trimmed); ok {
					return []traeCall{{ID: randomCallID(), Name: toolNamed(attrName, tools), Args: marshalArgsMap(obj)}}, ""
				}
				return nil, unreadable
			}
			return nil, unreadable
		}
		return []traeCall{parseXMLCallBody(attrName, inner, tools)}, ""
	}
	if trimmed == "" {
		return nil, unreadable
	}

	// 1. Embedded XML calls (<function=...>, <function name="...">, <invoke ...>, DSML invoke).
	if calls, ok := extractEmbeddedXMLCalls(trimmed, tools); ok {
		return calls, ""
	}

	// 2. JSON object, JSON array, or DeepSeek hybrid {"name":"..."}<parameter ...>.
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if calls, errMsg := parseJSONCalls(trimmed, tools); errMsg == "" && len(calls) > 0 {
			if eofStrict {
				for _, c := range calls {
					var argsMap map[string]any
					if json.Unmarshal([]byte(c.Args), &argsMap) != nil || !hasRequiredToolProps(tools, c.Name, argsMap) {
						return nil, unreadable
					}
				}
			}
			return calls, ""
		}
		if strings.HasPrefix(trimmed, "{") {
			if stop, ok := jsonObjectEnd(trimmed, 0); ok {
				if obj, ok := decodeJSONObject(trimmed[:stop]); ok {
					tail := strings.TrimSpace(trimmed[stop:])
					if tail != "" && reXMLParamHint.MatchString(tail) {
						name := firstNonEmpty(rawString(obj["name"]), rawString(obj["tool"]))
						if name != "" && (!eofStrict || strings.HasSuffix(tail, "</parameter>") || strings.HasSuffix(tail, "</arg_value>")) {
							return []traeCall{parseXMLCallBody(name, tail, tools)}, ""
						}
					}
				}
			}
		}
		return nil, unreadable
	}

	// 3. GLM template: name<arg_key>k</arg_key><arg_value>v</arg_value>
	if head, rest, found := strings.Cut(trimmed, "<arg_key>"); found {
		name := strings.TrimSpace(head)
		if name == "" {
			return nil, unreadable
		}
		props := toolTextProps(tools, name)
		fields, complete := parseGLMArgPairs("<arg_key>"+rest, props)
		if eofStrict {
			if !complete || !hasRequiredToolProps(tools, name, fields) {
				return nil, unreadable
			}
		}
		if len(fields) == 0 && !complete {
			return nil, unreadable
		}
		return []traeCall{{ID: randomCallID(), Name: toolNamed(name, tools), Args: marshalArgsMap(fields)}}, ""
	}

	// 4. Bare tool name inside a closed block (e.g. <tool_call>get_time</tool_call>).
	if !eofStrict && reToolIdent.MatchString(trimmed) {
		return []traeCall{{ID: randomCallID(), Name: toolNamed(trimmed, tools), Args: "{}"}}, ""
	}

	return nil, unreadable
}

// parseToolCallBlockEOF attempts to recover a complete tool call when the
// upstream stripped the closing </tool_call> or </seed:tool_call> stop token.
// Genuinely truncated blocks return ok=false so the caller fails with cutShortText.
func parseToolCallBlockEOF(attrName, rest string, tools []chatTool) ([]traeCall, bool) {
	calls, errMsg := parseToolCallBlock(attrName, rest, tools, true)
	if errMsg != "" || len(calls) == 0 {
		return nil, false
	}
	return calls, true
}

var (
	reTagName = regexp.MustCompile(`(?s)<name>(.*?)</name>`)
	reTagArgs = regexp.MustCompile(`(?s)<(?:arguments|args|parameters|input)>(.*?)</(?:arguments|args|parameters|input)>`)
)

func parseToolTagInner(attrName, inner string, tools []chatTool) ([]traeCall, string) {
	if attrName == "" {
		if nm := reTagName.FindStringSubmatch(inner); nm != nil {
			name := strings.TrimSpace(nm[1])
			if name == "" {
				return nil, unreadable
			}
			argsText := "{}"
			if am := reTagArgs.FindStringSubmatch(inner); am != nil {
				raw := strings.TrimSpace(am[1])
				if raw != "" {
					if json.Valid([]byte(raw)) {
						argsText = raw
					} else if unescaped, ok := unescapeEscapedJSON(raw); ok && json.Valid([]byte(unescaped)) {
						argsText = unescaped
					} else {
						return nil, unreadable
					}
				}
			}
			return []traeCall{{ID: randomCallID(), Name: toolNamed(name, tools), Args: argsText}}, ""
		}
	}
	return parseToolCallBlock(attrName, inner, tools, false)
}
