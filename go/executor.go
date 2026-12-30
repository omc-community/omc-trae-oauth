package main

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// chatPath is the legacy v3 SSE endpoint Trae's IDE agent talks to.
const chatPath = "/api/agent/v3/llm_utils_chat"

type credentialGate struct {
	cond   *sync.Cond
	active int
}

var gateMu sync.Mutex
var gates = map[string]*credentialGate{}

// acquire bounds simultaneous requests per credential.
func acquire(id string) func() {
	gateMu.Lock()
	g := gates[id]
	if g == nil {
		g = &credentialGate{cond: sync.NewCond(&gateMu)}
		gates[id] = g
	}
	for g.active >= getConfig().MaxConcurrency {
		g.cond.Wait()
	}
	g.active++
	gateMu.Unlock()
	return func() { gateMu.Lock(); g.active--; g.cond.Broadcast(); gateMu.Unlock() }
}

type requestPlan struct {
	Chat       chatRequest
	Model      traeModel
	ModelName  string
	Functions  []string
	Session    string
	Sees       bool
	Credential credential
	Spec       siteSpec
}

// prepareRequest turns an OpenAI chat completion into the request Trae's IDE
// agent sends.
func prepareRequest(req pluginapi.ExecutorRequest, sender httpSender) (requestPlan, error) {
	var plan requestPlan
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return plan, pluginabi.NewError("invalid_auth", "invalid Trae credential", 401)
	}
	spec, ok := siteFor(c.Site)
	if !ok {
		return plan, pluginabi.NewError("invalid_auth", "invalid Trae credential", 401)
	}
	model := trimModelPrefix(req.Model)
	if model == "" {
		return plan, pluginabi.NewError("invalid_request", "model is required", 400)
	}
	chat, err := parseChatRequest(req.Payload)
	if err != nil {
		return plan, pluginabi.NewError("invalid_request", "invalid chat completion request", 400)
	}
	m, ok := findModel(sender, c, spec, model)
	if !ok {
		return plan, pluginabi.NewError("unknown_model", unknownModelMessage(sender, c, spec, model), 400)
	}
	session := sessionID(chat, req.Headers, c.UID)
	functions := []string{m.Function}
	for _, fn := range chatFunctions {
		if fn != m.Function {
			functions = append(functions, fn)
		}
	}
	return requestPlan{
		Chat:       chat,
		Model:      m,
		ModelName:  model,
		Functions:  functions,
		Session:    session,
		Sees:       m.Images,
		Credential: c,
		Spec:       spec,
	}, nil
}

// v5Functions orders functions for Trae CN's /api/agent/v5/generate:
// when the request offers client tools, solo_agent goes first so Trae CN
// exposes MCP ToolSearch/DeferExecuteTool and returns structured tool_calls
// rather than falling back to chat_v3's built-in IDE toolset; p.Model.Function
// remains next as fallback if v5 rejects solo_agent with 500 5900000.
func (p requestPlan) v5Functions() []string {
	out := make([]string, 0, len(chatFunctions)+1)
	seen := map[string]bool{}
	add := func(fn string) {
		fn = strings.TrimSpace(fn)
		if fn == "" || seen[fn] {
			return
		}
		seen[fn] = true
		out = append(out, fn)
	}
	if len(offeredTools(p.Chat)) > 0 {
		add("solo_agent")
	}
	add(p.Model.Function)
	add("solo_agent")
	for _, fn := range chatFunctions {
		add(fn)
	}
	return out
}

func (p requestPlan) httpFor(fn string) (pluginapi.HTTPRequest, error) {
	return p.httpForCred(p.Credential, fn)
}

func (p requestPlan) httpForCred(c credential, fn string) (pluginapi.HTTPRequest, error) {
	body, err := chatBody(p.Chat, p.Model, fn, p.Session, p.Sees)
	if err != nil {
		return pluginapi.HTTPRequest{}, pluginabi.NewError("invalid_request", err.Error(), 400)
	}
	return pluginapi.HTTPRequest{
		Method:  "POST",
		URL:     c.modelHost(p.Spec) + chatPath,
		Headers: ideHeaders(c, p.Spec, map[string]string{"Accept": "text/event-stream"}),
		Body:    body,
	}, nil
}

type deviceAttempt struct {
	orig       credential
	spec       siteSpec
	key        string
	current    credential
	triedAlt   bool
	storedFail *traeFailure
}

func newDeviceAttempt(c credential, spec siteSpec) *deviceAttempt {
	d := &deviceAttempt{
		orig:    c,
		spec:    spec,
		key:     deviceShapeKey(spec, c),
		current: c,
	}
	if spec.ID == siteTraeCN && isOldDeviceShape(c) && isDeviceShaped(d.key) {
		d.current = chatDevice(c, spec)
	}
	return d
}

func (d *deviceAttempt) usingAlt() bool {
	return d.current.DeviceID != d.orig.DeviceID || d.current.MachineID != d.orig.MachineID
}

func (d *deviceAttempt) flip(f *traeFailure) (bool, *traeFailure) {
	if d.spec.ID != siteTraeCN || !isOldDeviceShape(d.orig) || f == nil {
		return false, f
	}
	if !d.triedAlt && !d.usingAlt() && f.Code == "4011" && !isDeviceShapeRejected(d.key) {
		alt := chatDevice(d.orig, d.spec)
		if alt.DeviceID != d.orig.DeviceID || alt.MachineID != d.orig.MachineID {
			d.storedFail = f
			d.current = alt
			d.triedAlt = true
			return true, nil
		}
	}
	if d.usingAlt() && f.Lapsed {
		markDeviceShapeRejected(d.key)
		if d.storedFail != nil {
			return false, d.storedFail
		}
	}
	return false, f
}

func (d *deviceAttempt) recordSuccess() {
	if d.usingAlt() {
		markDeviceShaped(d.key)
	}
}

// execute answers one non-streaming chat completion. Trae always streams, so
// the buffered body is read as SSE either way. Trae CN uses /api/agent/v5/generate
// first and falls back to v3 llm_utils_chat only when the host answers 404.
func execute(req pluginapi.ExecutorRequest, sender httpSender) (pluginapi.ExecutorResponse, error) {
	plan, err := prepareRequest(req, sender)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	release := acquire(req.AuthID)
	defer release()

	if plan.Spec.ID == siteTraeCN {
		out, fallbackV3, err := executeV5(plan, sender)
		if !fallbackV3 {
			return out, err
		}
	}
	return executeV3(plan, sender)
}

func executeV5(plan requestPlan, sender httpSender) (pluginapi.ExecutorResponse, bool, error) {
	var imageIDs map[string]string
	imageUploaded := false
	var last error
	for _, fn := range plan.v5Functions() {
		dev := newDeviceAttempt(plan.Credential, plan.Spec)
		for {
			last = nil
			if plan.Sees && !imageUploaded {
				imageIDs = uploadV5Images(sender, dev.current, plan.Spec, plan.Chat.Messages)
				imageUploaded = true
			}
			v5Req, err := buildV5Request(plan.Chat, dev.current, plan.Spec, plan.Model, fn, plan.Sees, imageIDs)
			if err != nil {
				return pluginapi.ExecutorResponse{}, true, nil
			}
			httpReq := v5Req.HTTP
			var allEvents []traeEvent
			var aggUsage *openAIUsage
			nextFn := false
			retryDev := false
			for roundIdx := 0; roundIdx < v5MaxToolRounds; roundIdx++ {
				resp, err := sender.Do(httpReq)
				if err != nil {
					return pluginapi.ExecutorResponse{}, false, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream transport failed", 503)
				}
				if roundIdx == 0 && resp.StatusCode == http.StatusNotFound {
					return pluginapi.ExecutorResponse{}, true, nil
				}
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					code, msg := errorOf(resp.Body)
					f := classifyV5Failure(plan.Spec, code, msg, resp.StatusCode, resp.Headers)
					if roundIdx == 0 && f.WrongFunction {
						last = decisionError(f)
						nextFn = true
						break
					}
					if roundIdx == 0 {
						if retry, resolved := dev.flip(f); retry {
							retryDev = true
							break
						} else {
							f = resolved
						}
					}
					return pluginapi.ExecutorResponse{}, false, decisionError(f)
				}
				if !bytes.Contains(resp.Body, []byte("data:")) {
					code, msg := errorOf(resp.Body)
					f := classifyV5Failure(plan.Spec, code, msg, http.StatusBadGateway, resp.Headers)
					if roundIdx == 0 && f.WrongFunction {
						last = decisionError(f)
						nextFn = true
						break
					}
					if roundIdx == 0 {
						if retry, resolved := dev.flip(f); retry {
							retryDev = true
							break
						} else {
							f = resolved
						}
					}
					return pluginapi.ExecutorResponse{}, false, decisionError(f)
				}
				round := newV5Round(v5Req)
				allEvents = append(allEvents, round.feed(resp.Body)...)
				outcome := round.complete(aggUsage)
				allEvents = append(allEvents, outcome.Events...)
				aggUsage = outcome.Usage
				if outcome.Failure != nil {
					f := outcome.Failure
					if roundIdx == 0 && len(allEvents) == 0 && f.WrongFunction {
						last = decisionError(f)
						nextFn = true
						break
					}
					if roundIdx == 0 && len(allEvents) == 0 {
						if retry, resolved := dev.flip(f); retry {
							retryDev = true
							break
						} else {
							f = resolved
						}
					}
					return pluginapi.ExecutorResponse{}, false, decisionError(f)
				}
				if outcome.NextHTTP != nil {
					httpReq = *outcome.NextHTTP
					continue
				}
				if outcome.Finished {
					dev.recordSuccess()
					payload, failure := completionFromEvents(plan.ModelName, allEvents)
					if failure != nil {
						return pluginapi.ExecutorResponse{}, false, decisionError(failure)
					}
					return pluginapi.ExecutorResponse{
						Payload: payload,
						Headers: http.Header{"Content-Type": {"application/json"}},
						Metadata: map[string]any{
							"upstream_host":  plan.Spec.ID,
							"upstream_model": plan.Model.ID,
						},
					}, false, nil
				}
			}
			if retryDev {
				imageUploaded = false
				continue
			}
			if nextFn {
				break
			}
			return pluginapi.ExecutorResponse{}, false, pluginabi.NewError("upstream_error", "Trae CN v5 took too many tool-discovery rounds", 502)
		}
	}
	if last == nil {
		last = pluginabi.NewError("upstream_error", plan.Spec.Realm+" did not answer", 502)
	}
	return pluginapi.ExecutorResponse{}, false, last
}

func executeV3(plan requestPlan, sender httpSender) (pluginapi.ExecutorResponse, error) {
	var last error
	for _, fn := range plan.Functions {
		dev := newDeviceAttempt(plan.Credential, plan.Spec)
		for {
			last = nil
			httpReq, err := plan.httpForCred(dev.current, fn)
			if err != nil {
				return pluginapi.ExecutorResponse{}, err
			}
			resp, err := sender.Do(httpReq)
			if err != nil {
				return pluginapi.ExecutorResponse{}, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream transport failed", 503)
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				f := classifyUpstream(plan.Spec, resp.StatusCode, resp.Headers, resp.Body)
				if f.WrongFunction {
					last = decisionError(f)
					break
				}
				if retry, resolved := dev.flip(f); retry {
					continue
				} else {
					f = resolved
				}
				return pluginapi.ExecutorResponse{}, decisionError(f)
			}
			if !bytes.Contains(resp.Body, []byte("data:")) {
				// A 200 that is not an SSE stream is Trae refusing in JSON.
				f := classifyUpstream(plan.Spec, http.StatusBadGateway, resp.Headers, resp.Body)
				if f.WrongFunction {
					last = decisionError(f)
					break
				}
				if retry, resolved := dev.flip(f); retry {
					continue
				} else {
					f = resolved
				}
				return pluginapi.ExecutorResponse{}, decisionError(f)
			}
			events := newTraeEvents(plan.Spec, plan.Chat.Tools)
			var out []traeEvent
			out = append(out, events.feed(resp.Body)...)
			out = append(out, events.flush()...)
			nextFn := false
			retryDev := false
			for _, e := range out {
				if e.Err != nil {
					if e.Err.WrongFunction {
						last = decisionError(e.Err)
						nextFn = true
						break
					}
					if retry, resolved := dev.flip(e.Err); retry {
						retryDev = true
						break
					} else {
						return pluginapi.ExecutorResponse{}, decisionError(resolved)
					}
				}
			}
			if retryDev {
				continue
			}
			if nextFn {
				break
			}
			dev.recordSuccess()
			payload, failure := completionFromEvents(plan.ModelName, out)
			if failure != nil {
				return pluginapi.ExecutorResponse{}, decisionError(failure)
			}
			return pluginapi.ExecutorResponse{
				Payload: payload,
				Headers: http.Header{"Content-Type": {"application/json"}},
				Metadata: map[string]any{
					"upstream_host":  plan.Spec.ID,
					"upstream_model": plan.Model.ID,
				},
			}, nil
		}
	}
	if last == nil {
		last = pluginabi.NewError("upstream_error", plan.Spec.Realm+" did not answer", 502)
	}
	return pluginapi.ExecutorResponse{}, last
}

type hostStreamResponse struct {
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers"`
	StreamID   string      `json:"stream_id"`
}

type hostReadResponse struct {
	Payload []byte `json:"payload"`
	Error   string `json:"error"`
	Done    bool   `json:"done"`
}

func readHostStream(id string) (hostReadResponse, error) {
	var r hostReadResponse
	if err := hostRPC("host.http.stream_read", map[string]any{"stream_id": id}, &r); err != nil {
		return r, errors.New("upstream stream read failed")
	}
	if r.Error != "" {
		return r, errors.New("upstream stream failed")
	}
	return r, nil
}

func closeHostStream(id string) {
	_ = hostRPC("host.http.stream_close", map[string]any{"stream_id": id}, nil)
}

func emitStreamChunk(id string, payload []byte) error {
	return hostRPC("host.stream.emit", map[string]any{"stream_id": id, "payload": payload}, nil)
}

func closeStream(id, message string) {
	_ = hostRPC("host.stream.close", map[string]any{"stream_id": id, "error": message}, nil)
}

// closeStreamWithError ends a stream with the structured error the host's router
// reads: without error_detail the host sees a statusless plugin failure and
// answers every mid-stream refusal as a 500, so a 403 or a 429 never reaches the
// routing and cooldown decisions.
func closeStreamWithError(id, message string, err error) {
	var detail *pluginabi.Error
	_ = errors.As(err, &detail)
	if detail == nil {
		closeStreamHook(id, message)
		return
	}
	_ = hostRPC("host.stream.close", map[string]any{"stream_id": id, "error": message, "error_detail": detail}, nil)
}

// readWholeStream drains and closes a host HTTP stream, with a bound so a
// misbehaving upstream cannot exhaust memory.
func readWholeStream(id string) ([]byte, error) {
	defer closeHostStream(id)
	var out []byte
	for {
		r, err := readStreamChunk(id)
		if err != nil {
			return nil, err
		}
		out = append(out, r.Payload...)
		if len(out) > 1<<20 {
			return nil, errors.New("upstream error body too large")
		}
		if r.Done {
			return out, nil
		}
	}
}

// Streaming seams. Tests replace them to exercise the pump without a plugin host.
var (
	readStreamChunk = readHostStream
	emitStreamFrame = emitStreamChunk
	closeStreamHook = closeStream
	openHTTPStream  = openUpstreamStream
	openRawStream   = openRawUpstreamStream
)

func openRawUpstreamStream(httpReq pluginapi.HTTPRequest, callbackID string) (hostStreamResponse, error) {
	var response hostStreamResponse
	err := hostRPC("host.http.do_stream", map[string]any{"host_callback_id": callbackID, "request": httpReq}, &response)
	return response, err
}

func openUpstreamStream(plan requestPlan, fn, callbackID string) (hostStreamResponse, error) {
	httpReq, err := plan.httpFor(fn)
	if err != nil {
		return hostStreamResponse{}, err
	}
	return openRawStream(httpReq, callbackID)
}

// streamPump copies one Trae v3 SSE stream into the host stream as OpenAI chunks.
type streamPump struct {
	source  string
	target  string
	events  *traeEvents
	writer  *streamAnswer
	emitted bool
}

func (p *streamPump) deliver(events []traeEvent) bool {
	for _, e := range events {
		if e.Err != nil {
			closeStreamWithError(p.target, e.Err.Message, decisionError(e.Err))
			return false
		}
		for _, frame := range p.writer.frames(e) {
			if emitStreamFrame(p.target, frame) != nil {
				closeStreamHook(p.target, "client stream closed")
				return false
			}
			p.emitted = true
		}
	}
	return true
}

func (p *streamPump) finish() {
	if !p.deliver(p.events.flush()) {
		return
	}
	if !p.writer.saidSomething() {
		closeStreamHook(p.target, "Trae ended without an answer")
		return
	}
	if frame := p.writer.done(); len(frame) > 0 {
		_ = emitStreamFrame(p.target, frame)
	}
	closeStreamHook(p.target, "")
}

func (p *streamPump) run() {
	for {
		r, err := readStreamChunk(p.source)
		if err != nil {
			if len(r.Payload) > 0 && !p.deliver(p.events.feed(r.Payload)) {
				return
			}
			if p.events.done {
				p.finish()
			} else {
				closeStreamHook(p.target, "Trae stream failed")
			}
			return
		}
		if !p.deliver(p.events.feed(r.Payload)) {
			return
		}
		if r.Done {
			p.finish()
			return
		}
	}
}

// v5StreamPump copies Trae CN's v5 SSE stream (including ToolSearch continuation
// rounds) into the host stream as OpenAI chunks.
type v5StreamPump struct {
	source     string
	target     string
	callbackID string
	v5Req      *v5Request
	round      *v5Round
	roundIdx   int
	aggUsage   *openAIUsage
	writer     *streamAnswer
	sourceDone bool
}

func (p *v5StreamPump) deliver(events []traeEvent) bool {
	for _, e := range events {
		if e.Err != nil {
			closeStreamWithError(p.target, e.Err.Message, decisionError(e.Err))
			return false
		}
		for _, frame := range p.writer.frames(e) {
			if emitStreamFrame(p.target, frame) != nil {
				closeStreamHook(p.target, "client stream closed")
				return false
			}
		}
	}
	return true
}

func (p *v5StreamPump) finishStream() {
	if !p.writer.saidSomething() {
		closeStreamHook(p.target, "Trae ended without an answer")
		return
	}
	if frame := p.writer.done(); len(frame) > 0 {
		_ = emitStreamFrame(p.target, frame)
	}
	closeStreamHook(p.target, "")
}

func (p *v5StreamPump) openContinuation(nextHTTP pluginapi.HTTPRequest) bool {
	p.roundIdx++
	if p.roundIdx >= v5MaxToolRounds {
		f := &traeFailure{Status: 502, Message: "Trae CN v5 took too many tool-discovery rounds"}
		closeStreamWithError(p.target, f.Message, decisionError(f))
		return false
	}
	resp, err := openRawStream(nextHTTP, p.callbackID)
	if err != nil || resp.StreamID == "" {
		closeStreamHook(p.target, "Trae CN v5 continuation failed")
		return false
	}
	contentType := strings.ToLower(resp.Headers.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || strings.Contains(contentType, "application/json") {
		raw, readErr := readWholeStream(resp.StreamID)
		if readErr != nil {
			closeStreamHook(p.target, "Trae CN v5 continuation failed")
			return false
		}
		code, msg := errorOf(raw)
		f := classifyV5Failure(p.v5Req.Spec, code, msg, resp.StatusCode, resp.Headers)
		closeStreamWithError(p.target, f.Message, decisionError(f))
		return false
	}
	p.source = resp.StreamID
	p.round = newV5Round(p.v5Req)
	p.sourceDone = false
	return true
}

func (p *v5StreamPump) run(pending []traeEvent, alreadyFinished bool, initialNext *pluginapi.HTTPRequest) {
	defer func() {
		if p.source != "" {
			closeHostStream(p.source)
			p.source = ""
		}
	}()
	if !p.deliver(pending) {
		return
	}
	if alreadyFinished {
		p.finishStream()
		return
	}
	if initialNext != nil {
		if !p.openContinuation(*initialNext) {
			return
		}
	}
	for {
		if !p.sourceDone && p.source != "" {
			for {
				r, err := readStreamChunk(p.source)
				if err != nil {
					if len(r.Payload) > 0 && !p.deliver(p.round.feed(r.Payload)) {
						return
					}
					if p.round.done {
						break
					}
					closeStreamHook(p.target, "Trae stream failed")
					return
				}
				if !p.deliver(p.round.feed(r.Payload)) {
					return
				}
				if p.round.done || r.Done {
					break
				}
			}
		}
		if p.source != "" {
			closeHostStream(p.source)
			p.source = ""
		}
		outcome := p.round.complete(p.aggUsage)
		p.aggUsage = outcome.Usage
		if outcome.Failure != nil {
			closeStreamWithError(p.target, outcome.Failure.Message, decisionError(outcome.Failure))
			return
		}
		if !p.deliver(outcome.Events) {
			return
		}
		if outcome.Finished || outcome.NextHTTP == nil {
			p.finishStream()
			return
		}
		if !p.openContinuation(*outcome.NextHTTP) {
			return
		}
	}
}

// executeStream opens the upstream stream, rejects a refusal before any chunk
// reaches the client, and then pumps asynchronously.
func executeStream(req pluginapi.ExecutorRequest, callbackID, streamID string, sender httpSender) (map[string]any, error) {
	if streamID == "" {
		return nil, pluginabi.NewError("invalid_request", "stream ID required", 400)
	}
	plan, err := prepareRequest(req, sender)
	if err != nil {
		return nil, err
	}
	release := acquire(req.AuthID)
	if plan.Spec.ID == siteTraeCN {
		headers, fallbackV3, handoff, err := executeStreamV5(plan, callbackID, streamID, sender, release)
		if !fallbackV3 {
			if !handoff {
				release()
			}
			return headers, err
		}
	}
	return executeStreamV3(plan, callbackID, streamID, release)
}

func executeStreamV5(plan requestPlan, callbackID, streamID string, sender httpSender, release func()) (map[string]any, bool, bool, error) {
	var imageIDs map[string]string
	imageUploaded := false
	var last error
	for _, fn := range plan.v5Functions() {
		dev := newDeviceAttempt(plan.Credential, plan.Spec)
		for {
			last = nil
			if plan.Sees && !imageUploaded {
				imageIDs = uploadV5Images(sender, dev.current, plan.Spec, plan.Chat.Messages)
				imageUploaded = true
			}
			v5Req, err := buildV5Request(plan.Chat, dev.current, plan.Spec, plan.Model, fn, plan.Sees, imageIDs)
			if err != nil {
				return nil, true, false, nil
			}
			httpReq := v5Req.HTTP
			var aggUsage *openAIUsage
			nextFn := false
			retryDev := false
			for roundIdx := 0; roundIdx < v5MaxToolRounds; roundIdx++ {
				response, err := openRawStream(httpReq, callbackID)
				if err != nil {
					return nil, false, false, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream failed", 503)
				}
				if roundIdx == 0 && response.StatusCode == http.StatusNotFound {
					if response.StreamID != "" {
						closeHostStream(response.StreamID)
					}
					return nil, true, false, nil
				}
				if response.StreamID == "" {
					return nil, false, false, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream unavailable", 503)
				}
				contentType := strings.ToLower(response.Headers.Get("Content-Type"))
				if response.StatusCode < 200 || response.StatusCode >= 300 || strings.Contains(contentType, "application/json") {
					raw, readErr := readWholeStream(response.StreamID)
					if readErr != nil {
						return nil, false, false, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream failed", 503)
					}
					code, msg := errorOf(raw)
					f := classifyV5Failure(plan.Spec, code, msg, response.StatusCode, response.Headers)
					if roundIdx == 0 && f.WrongFunction {
						last = decisionError(f)
						nextFn = true
						break
					}
					if roundIdx == 0 {
						if retry, resolved := dev.flip(f); retry {
							retryDev = true
							break
						} else {
							f = resolved
						}
					}
					return nil, false, false, decisionError(f)
				}

				round := newV5Round(v5Req)
				var pending []traeEvent
				sourceDone := false
				for attempt, silent := 0, 0; attempt < 256 && len(pending) == 0 && !round.done; attempt++ {
					if !round.split.holding() && len(round.textCalls) == 0 && len(round.callOrder) == 0 {
						if silent >= 32 {
							break
						}
						silent++
					}
					r, readErr := readStreamChunk(response.StreamID)
					if readErr != nil {
						if len(r.Payload) > 0 {
							pending = append(pending, round.feed(r.Payload)...)
						}
						if round.done {
							sourceDone = true
							break
						}
						closeHostStream(response.StreamID)
						return nil, false, false, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream failed", 503)
					}
					pending = append(pending, round.feed(r.Payload)...)
					if round.done || r.Done {
						sourceDone = true
						break
					}
				}

				// If the round already completed during bootstrap (error, ToolSearch, or short reply),
				// settle it before handing the stream to the client so refusals keep their real status.
				if sourceDone || round.done {
					closeHostStream(response.StreamID)
					outcome := round.complete(aggUsage)
					aggUsage = outcome.Usage
					if outcome.Failure != nil {
						f := outcome.Failure
						if roundIdx == 0 && len(pending) == 0 && f.WrongFunction {
							last = decisionError(f)
							nextFn = true
							break
						}
						if roundIdx == 0 && len(pending) == 0 {
							if retry, resolved := dev.flip(f); retry {
								retryDev = true
								break
							} else {
								f = resolved
							}
						}
						return nil, false, false, decisionError(f)
					}
					pending = append(pending, outcome.Events...)
					if outcome.NextHTTP != nil && len(pending) == 0 {
						httpReq = *outcome.NextHTTP
						continue
					}
					dev.recordSuccess()
					pump := &v5StreamPump{
						target:     streamID,
						callbackID: callbackID,
						v5Req:      v5Req,
						round:      round,
						roundIdx:   roundIdx,
						aggUsage:   aggUsage,
						writer:     newStreamAnswer(plan.ModelName),
						sourceDone: true,
					}
					if outcome.NextHTTP != nil {
						nextHTTP := *outcome.NextHTTP
						go func() {
							defer release()
							pump.run(pending, false, &nextHTTP)
						}()
						return map[string]any{"headers": response.Headers}, false, true, nil
					}
					go func() {
						defer release()
						pump.run(pending, true, nil)
					}()
					return map[string]any{"headers": response.Headers}, false, true, nil
				}

				// Round is still open and streaming; hand off to async pump.
				for _, e := range pending {
					if e.Err != nil {
						closeHostStream(response.StreamID)
						return nil, false, false, decisionError(e.Err)
					}
				}
				dev.recordSuccess()
				pump := &v5StreamPump{
					source:     response.StreamID,
					target:     streamID,
					callbackID: callbackID,
					v5Req:      v5Req,
					round:      round,
					roundIdx:   roundIdx,
					aggUsage:   aggUsage,
					writer:     newStreamAnswer(plan.ModelName),
				}
				go func() {
					defer release()
					pump.run(pending, false, nil)
				}()
				return map[string]any{"headers": response.Headers}, false, true, nil
			}
			if retryDev {
				imageUploaded = false
				continue
			}
			if nextFn {
				break
			}
			return nil, false, false, pluginabi.NewError("upstream_error", "Trae CN v5 took too many tool-discovery rounds", 502)
		}
	}
	if last == nil {
		last = pluginabi.NewError("upstream_error", plan.Spec.Realm+" did not answer", 502)
	}
	return nil, false, false, last
}

func executeStreamV3(plan requestPlan, callbackID, streamID string, release func()) (map[string]any, error) {
	var last error
	for _, fn := range plan.Functions {
		dev := newDeviceAttempt(plan.Credential, plan.Spec)
		for {
			planForDev := plan
			planForDev.Credential = dev.current
			response, err := openHTTPStream(planForDev, fn, callbackID)
			if err != nil {
				release()
				return nil, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream failed", 503)
			}
			if response.StreamID == "" {
				release()
				return nil, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream unavailable", 503)
			}
			contentType := strings.ToLower(response.Headers.Get("Content-Type"))
			if response.StatusCode < 200 || response.StatusCode >= 300 || strings.Contains(contentType, "application/json") {
				raw, readErr := readWholeStream(response.StreamID)
				if readErr != nil {
					release()
					return nil, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream failed", 503)
				}
				f := classifyUpstream(plan.Spec, response.StatusCode, response.Headers, raw)
				if f.WrongFunction {
					last = decisionError(f)
					break
				}
				if retry, resolved := dev.flip(f); retry {
					continue
				} else {
					f = resolved
				}
				release()
				return nil, decisionError(f)
			}
			events := newTraeEvents(plan.Spec, plan.Chat.Tools)
			writer := newStreamAnswer(plan.ModelName)
			// Read until the answer starts so a refusal carried inside an OK frame
			// (a lapsed token, a model this account lacks) keeps its real status
			// instead of arriving as a 200 stream that ends in an error.
			var pending []traeEvent
			retryFn := false
			retryDev := false
			sourceDone := false
			for attempt, silent := 0, 0; attempt < 256 && len(pending) == 0; attempt++ {
				if !events.split.holding() {
					if silent >= 16 {
						break
					}
					silent++
				}
				r, err := readStreamChunk(response.StreamID)
				if err != nil {
					if len(r.Payload) > 0 {
						pending = append(pending, events.feed(r.Payload)...)
					}
					if events.done {
						pending = append(pending, events.flush()...)
						sourceDone = true
						break
					}
					closeHostStream(response.StreamID)
					release()
					return nil, pluginabi.NewError("transport_error", plan.Spec.Realm+" upstream stream failed", 503)
				}
				pending = append(pending, events.feed(r.Payload)...)
				if r.Done {
					pending = append(pending, events.flush()...)
					sourceDone = true
					break
				}
			}
			for _, e := range pending {
				if e.Err == nil {
					continue
				}
				if e.Err.WrongFunction {
					retryFn = true
					last = decisionError(e.Err)
					break
				}
				if retry, resolved := dev.flip(e.Err); retry {
					retryDev = true
					break
				} else {
					closeHostStream(response.StreamID)
					release()
					return nil, decisionError(resolved)
				}
			}
			if retryDev {
				closeHostStream(response.StreamID)
				continue
			}
			if retryFn {
				closeHostStream(response.StreamID)
				break
			}
			dev.recordSuccess()
			pump := &streamPump{source: response.StreamID, target: streamID, events: events, writer: writer}
			go func() {
				defer release()
				defer closeHostStream(pump.source)
				if !pump.deliver(pending) {
					return
				}
				if sourceDone {
					pump.finish()
					return
				}
				pump.run()
			}()
			return map[string]any{"headers": response.Headers}, nil
		}
	}
	release()
	if last == nil {
		last = pluginabi.NewError("upstream_error", plan.Spec.Realm+" did not answer", 502)
	}
	return nil, last
}

// countTokens is not supported: Trae documents no token-count endpoint, and a
// guess would misbill clients that trust it.
func countTokens() (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, pluginabi.NewError("not_supported", "Trae does not provide a verified token-count endpoint", http.StatusNotImplemented)
}
