package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:embed v5template.json
var v5TemplateJSON []byte

const (
	// v5Path is Trae CN 3.4.44+'s encrypted agent generation channel.
	// Legacy v3 endpoints (llm_utils_chat and create_agent_task) return
	// 4011 access_rejected [U002] since 2026-12-26 while official Trae CN
	// desktop clients chat over /api/agent/v5/generate.
	v5Path          = "/api/agent/v5/generate"
	v5ClientVersion = "3.4.44"
	v5ClientCode    = "20261222"

	v5UploadURLPath  = "/api/ide/v1/get_resource_upload_url"
	v5UploadDonePath = "/api/ide/v1/commit_resource_upload_result"

	v5OldImagePlaceholder    = "[历史图片（早前轮次已发过，本轮未重新附上）]"
	v5UnseenImagePlaceholder = "[an image, which this model can't see]"
	v5OmittedMarker          = "[Earlier messages were omitted.]"
	v5CutStartMarker         = "[The start of this message was omitted.]\n"

	v5MaxToolRounds = 10
	v5UploadedMax   = 500
	v5UploadedTTL   = time.Hour
)

var (
	v5BaseKey = mustHexBytes("6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955")

	// v5Aliases maps hidden legacy Trae CN entries to the visible model config
	// v5 actually serves (asked by their old names, v5 stalls on progress_notice).
	v5Aliases = map[string]string{
		"Doubao_1_6":      "Doubao-Seed-Code",
		"doubao-for-auto": "Doubao-Seed-Code",
	}

	v5ImageKinds = map[string]string{
		"image/png":  "png",
		"image/jpeg": "jpg",
		"image/webp": "webp",
		"image/gif":  "gif",
	}

	v5InputTokenBudget = 180000
	v5StallTimeout     = 120 * time.Second
	beijingZone        = time.FixedZone("UTC+8", 8*3600)
	dataImagePrefixRe  = regexp.MustCompile(`(?i)^data:([^;,]+)(?:;[^;,]*)*;base64,`)
	digits15Re         = regexp.MustCompile(`^\d{15}$`)
	digits16Re         = regexp.MustCompile(`^\d{16}$`)
	hex32Re            = regexp.MustCompile(`(?i)^[0-9a-f]{32}$`)
	hex64Re            = regexp.MustCompile(`(?i)^[0-9a-f]{64}$`)
)

func mustHexBytes(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// ---- Trae CN 15-digit / 64-hex device compatibility -------------------------

var (
	deviceShapeMu sync.Mutex
	shapedDevices = map[string]bool{}
	shapeRejected = map[string]bool{}
)

func resetV5Caches() {
	deviceShapeMu.Lock()
	shapedDevices = map[string]bool{}
	shapeRejected = map[string]bool{}
	deviceShapeMu.Unlock()

	v5UploadMu.Lock()
	v5Uploaded = map[string]v5UploadedEntry{}
	v5UploadOrder = nil
	v5UploadMu.Unlock()
}

func isOldDeviceShape(c credential) bool {
	return digits16Re.MatchString(strings.TrimSpace(c.DeviceID)) && hex32Re.MatchString(strings.TrimSpace(c.MachineID))
}

func derivedCNDeviceID(c credential) string {
	id := strings.TrimSpace(c.DeviceID)
	if digits15Re.MatchString(id) {
		return id
	}
	if id == "" && strings.TrimSpace(c.UID) == "" {
		return id
	}
	sum := sha256.Sum256([]byte("trae-cn-device\x00" + id + "\x00" + strings.TrimSpace(c.UID)))
	hex30 := hex.EncodeToString(sum[:])[:30]
	n, ok := new(big.Int).SetString(hex30, 16)
	if !ok {
		return id
	}
	base := big.NewInt(100_000_000_000_000)
	span := big.NewInt(900_000_000_000_000)
	rem := new(big.Int).Mod(n, span)
	return new(big.Int).Add(base, rem).String()
}

// chatDevice returns the 15-digit / 64-hex chat device shape Trae CN expects,
// deterministically derived from a legacy 16/32 credential without mutating
// the stored auth record or token-refresh binding.
func chatDevice(c credential, spec siteSpec) credential {
	if spec.ID != siteTraeCN {
		return c
	}
	devID := derivedCNDeviceID(c)
	if !digits15Re.MatchString(devID) {
		return c
	}
	mid := strings.TrimSpace(c.MachineID)
	machineID := mid
	if !hex64Re.MatchString(mid) {
		sum := sha256.Sum256([]byte("trae-cn-machine\x00" + mid + "\x00" + strings.TrimSpace(c.UID)))
		machineID = hex.EncodeToString(sum[:])
	}
	if devID == c.DeviceID && machineID == c.MachineID {
		return c
	}
	alt := c
	alt.DeviceID = devID
	alt.MachineID = machineID
	return alt
}

func deviceShapeKey(spec siteSpec, c credential) string {
	return spec.ID + "\x00" + strings.TrimSpace(c.UID) + "\x00" + strings.TrimSpace(c.DeviceID)
}

func isDeviceShaped(key string) bool {
	deviceShapeMu.Lock()
	defer deviceShapeMu.Unlock()
	return shapedDevices[key]
}

func isDeviceShapeRejected(key string) bool {
	deviceShapeMu.Lock()
	defer deviceShapeMu.Unlock()
	return shapeRejected[key]
}

func markDeviceShaped(key string) {
	deviceShapeMu.Lock()
	shapedDevices[key] = true
	deviceShapeMu.Unlock()
}

func markDeviceShapeRejected(key string) {
	deviceShapeMu.Lock()
	delete(shapedDevices, key)
	shapeRejected[key] = true
	deviceShapeMu.Unlock()
}

// ---- AES-256-GCM sealing for /api/agent/v5/generate -------------------------

type v5Sealed struct {
	Body string
	Pin  string
	At   string
}

func sealV5(plain []byte) (v5Sealed, error) {
	salt := make([]byte, 8)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return v5Sealed{}, err
	}
	nonce := make([]byte, 12)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return v5Sealed{}, err
	}
	return sealV5With(plain, salt, nonce, time.Now().Unix())
}

func sealV5With(plain, salt, nonce []byte, at int64) (v5Sealed, error) {
	if len(salt) != 8 || len(nonce) != 12 {
		return v5Sealed{}, errors.New("invalid v5 seal parameters")
	}
	key := append([]byte(nil), v5BaseKey...)
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return v5Sealed{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return v5Sealed{}, err
	}
	atStr := strconv.FormatInt(at, 10)
	sealed := gcm.Seal(append([]byte(nil), nonce...), nonce, plain, []byte(atStr))
	return v5Sealed{
		Body: base64.StdEncoding.EncodeToString(sealed),
		Pin:  hex.EncodeToString(salt),
		At:   atStr,
	}, nil
}

// unsealV5 reverses sealV5, used by tests to verify sealed v5 payloads.
func unsealV5(body, pin, at string) ([]byte, error) {
	salt, err := hex.DecodeString(pin)
	if err != nil || len(salt) != 8 {
		return nil, errors.New("invalid v5 pin")
	}
	raw, err := base64.StdEncoding.DecodeString(body)
	if err != nil || len(raw) < 12+16 {
		return nil, errors.New("invalid v5 body")
	}
	key := append([]byte(nil), v5BaseKey...)
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, raw[:12], raw[12:], []byte(at))
}

func v5Headers(c credential, spec siteSpec, sealed *v5Sealed) http.Header {
	trace := randomHex(16)
	span := randomHex(8)
	brand := firstNonEmpty(spec.Brand, "All Series")
	h := http.Header{
		"Content-Type":                  {"application/json"},
		"Accept":                        {"*/*"},
		"User-Agent":                    {"TraeClient/TTNet"},
		"Authorization":                 {"Cloud-IDE-JWT " + c.Access},
		"X-Ide-Token":                   {c.Access},
		"App-Version":                   {v5ClientVersion},
		"Package-Type":                  {"stable_cn"},
		"X-App-Id":                      {spec.AppID},
		"X-App-Version":                 {v5ClientVersion},
		"X-App-Version-Code":            {v5ClientCode},
		"X-Ide-Version":                 {v5ClientVersion},
		"X-Ide-Version-Code":            {v5ClientCode},
		"X-Ide-Version-Type":            {"stable"},
		"X-Device-Id":                   {c.DeviceID},
		"X-Device-Brand":                {brand},
		"X-Device-Cpu":                  {"Intel"},
		"X-Device-Type":                 {"windows"},
		"X-Machine-Id":                  {c.MachineID},
		"X-Os-Version":                  {"Windows 11 Pro"},
		"X-User-Region":                 {"CN"},
		"X-Harness":                     {"1"},
		"X-Bridge-Transport":            {"aha"},
		"X-Agent-Host-Type":             {"0"},
		"X-Lgw-Req-Sdk-Type":            {"3"},
		"X-Trae-Exec-Review-Capability": {"exec_review_v1"},
		"X-Custom-Trace-Id":             {trace},
		"Traceparent":                   {"00-" + trace + "-" + span + "-01"},
		"X-Flow-Traceparent":            {"04-" + trace + "-" + span + "-01"},
		"X-Request-Id":                  {"req_" + uuidString(mustNonce())},
		"X-Trae-Request-Id":             {"req_" + randomHex(12)},
		"X-Lscbd-Aid":                   {"787976"},
		"X-Ss-Dp":                       {"787976"},
		"X-Lscbd-Platform":              {"windows"},
		"X-Ahanet-Timeout":              {"86400"},
		"X-Tt-Trace-Id":                 {"00-" + trace + span + "-" + trace + span[:6] + "-01"},
		"Referer":                       {"https://trae-api-cn.mchost.guru/api/agent/v5/generate"},
	}
	if sealed != nil {
		h.Set("X-Request-Pin", sealed.Pin)
		h.Set("X-Requested-At", sealed.At)
		h.Set("X-Requested-At-Ms", strconv.FormatInt(time.Now().UnixMilli(), 10))
	}
	return h
}

func v5UploadHeaders(c credential, spec siteSpec) http.Header {
	trace := randomHex(16)
	span := randomHex(8)
	brand := url.PathEscape(firstNonEmpty(spec.Brand, "All Series"))
	return http.Header{
		"Content-Type":         {"application/json"},
		"Accept":               {"application/json"},
		"User-Agent":           {"TraeClient/TTNet"},
		"Authorization":        {"Cloud-IDE-JWT " + c.Access},
		"X-Cloudide-Token":     {c.Access},
		"X-Ide-Token":          {c.Access},
		"X-Uid":                {c.UID},
		"X-App-Id":             {spec.AppID},
		"App-Version":          {v5ClientVersion},
		"X-App-Version":        {v5ClientVersion},
		"X-Ide-Version":        {v5ClientVersion},
		"X-Ide-Version-Code":   {v5ClientCode},
		"X-App-Version-Code":   {v5ClientCode},
		"X-Ide-Version-Type":   {"stable"},
		"X-Plugin-Channel":     {"stable_cn"},
		"Package-Type":         {"stable_cn"},
		"X-Device-Id":          {c.DeviceID},
		"X-Machine-Id":         {c.MachineID},
		"X-Device-Type":        {"windows"},
		"X-Device-Cpu":         {"Intel"},
		"X-Os-Version":         {"Windows 11 Pro"},
		"X-Device-Brand":       {brand},
		"Request-Traffic-Type": {"prod"},
		"X-User-Region":        {"CN"},
		"X-Harness":            {"1"},
		"X-Bridge-Transport":   {"aha"},
		"X-Agent-Host-Type":    {"0"},
		"X-Lgw-Req-Sdk-Type":   {"3"},
		"X-Custom-Trace-Id":    {trace},
		"Traceparent":          {"00-" + trace + "-" + span + "-01"},
		"X-Flow-Traceparent":   {"04-" + trace + "-" + span + "-01"},
		"X-Request-Id":         {"req_" + uuidString(mustNonce())},
		"X-Trae-Request-Id":    {uuidString(mustNonce())},
	}
}

// ---- Tool offering, conversation flattening, budget fitting, image upload ---

func v5EffortLevel(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "max", "xhigh", "extra_high":
		return "extra_high"
	case "low", "light", "minimal":
		return "light"
	default:
		return "high"
	}
}

// offeredTools returns the deduplicated tools the model may invoke, respecting
// tool_choice ("none" offers nothing; a named choice offers only that tool).
func offeredTools(chat chatRequest) []chatTool {
	if len(chat.Tools) == 0 {
		return nil
	}
	only := ""
	if len(chat.ToolChoice) > 0 && string(chat.ToolChoice) != "null" {
		var s string
		if json.Unmarshal(chat.ToolChoice, &s) == nil {
			s = strings.TrimSpace(s)
			if strings.EqualFold(s, "none") {
				return nil
			}
			switch strings.ToLower(s) {
			case "", "auto", "required", "any":
			default:
				only = s
			}
		} else {
			var obj struct {
				Type     string `json:"type"`
				Name     string `json:"name"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if json.Unmarshal(chat.ToolChoice, &obj) == nil {
				if strings.EqualFold(strings.TrimSpace(obj.Type), "none") {
					return nil
				}
				only = firstNonEmpty(obj.Function.Name, obj.Name)
			}
		}
	}
	seen := make(map[string]bool, len(chat.Tools))
	out := make([]chatTool, 0, len(chat.Tools))
	for _, t := range chat.Tools {
		name := strings.TrimSpace(t.Function.Name)
		if name == "" || seen[name] || (only != "" && name != only) {
			continue
		}
		seen[name] = true
		cp := t
		cp.Function.Name = name
		out = append(out, cp)
	}
	return out
}

type v5Image struct {
	Data []byte
	Mime string
	Key  string
}

func v5ImageKey(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func inlineImageOf(p contentPart) (v5Image, bool) {
	rawURL := p.URL
	if len(p.ImageURL) > 0 {
		var s string
		if json.Unmarshal(p.ImageURL, &s) == nil {
			rawURL = s
		} else {
			var obj struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(p.ImageURL, &obj) == nil {
				rawURL = obj.URL
			}
		}
	}
	m := dataImagePrefixRe.FindStringSubmatchIndex(rawURL)
	if m == nil {
		return v5Image{}, false
	}
	mime := strings.ToLower(rawURL[m[2]:m[3]])
	if mime == "image/jpg" {
		mime = "image/jpeg"
	}
	if _, ok := v5ImageKinds[mime]; !ok {
		return v5Image{}, false
	}
	encoded := strings.TrimSpace(rawURL[m[1]:])
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return v5Image{}, false
		}
	}
	if len(data) == 0 {
		return v5Image{}, false
	}
	return v5Image{Data: data, Mime: mime, Key: v5ImageKey(data)}, true
}

func isImagePart(p contentPart) bool {
	return p.Type == "image_url" || p.Type == "image" || p.Type == "input_image" || len(p.ImageURL) > 0
}

type v5Flat struct {
	System string
	Prompt string
	Images []v5Image
}

func flattenV5(messages []chatMessage, sees bool) (v5Flat, bool) {
	if len(messages) == 0 {
		return v5Flat{}, false
	}
	back := func(i int, pred func(string) bool) int {
		for i > 0 && pred(strings.ToLower(strings.TrimSpace(messages[i-1].Role))) {
			i--
		}
		return i
	}
	end := back(len(messages), func(r string) bool { return r == "assistant" })
	asked := back(end, func(r string) bool { return r != "assistant" })
	userEnd := back(end, func(r string) bool { return r != "user" })
	userFrom := back(userEnd, func(r string) bool { return r == "user" })

	names := map[string]string{}
	for _, m := range messages {
		for _, c := range m.ToolCalls {
			if c.ID != "" && strings.TrimSpace(c.Function.Name) != "" {
				names[c.ID] = strings.TrimSpace(c.Function.Name)
			}
		}
	}

	var images []v5Image
	lost := false
	at := 0
	picture := func(p contentPart) string {
		if !sees {
			return v5UnseenImagePlaceholder
		}
		if at >= asked || (at >= userFrom && at < userEnd) {
			if img, ok := inlineImageOf(p); ok {
				images = append(images, img)
				return fmt.Sprintf("[Image #%d]", len(images))
			}
			if at >= asked {
				lost = true
			}
		}
		return v5OldImagePlaceholder
	}

	said := func(raw json.RawMessage) string {
		if len(raw) == 0 || string(raw) == "null" {
			return ""
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s)
		}
		var parts []contentPart
		if json.Unmarshal(raw, &parts) != nil {
			var single contentPart
			if json.Unmarshal(raw, &single) == nil {
				parts = []contentPart{single}
			}
		}
		var segs []string
		for _, p := range parts {
			if isImagePart(p) {
				segs = append(segs, picture(p))
			} else if p.Text != "" {
				segs = append(segs, p.Text)
			}
		}
		return strings.TrimSpace(strings.Join(segs, "\n"))
	}

	var blocks []string
	var system []string
	for at = 0; at < len(messages); at++ {
		m := messages[at]
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "" {
			role = "user"
		}
		switch role {
		case "system", "developer":
			if t := said(m.Content); t != "" {
				system = append(system, t)
			}
		case "user":
			blocks = append(blocks, "User: "+said(m.Content))
		case "assistant":
			t := said(m.Content)
			var b strings.Builder
			if t != "" {
				b.WriteString("Assistant: ")
				b.WriteString(t)
			} else {
				b.WriteString("Assistant:")
			}
			for _, c := range m.ToolCalls {
				name := strings.TrimSpace(c.Function.Name)
				args := argumentsText(c.Function.Arguments)
				if len(c.Function.Arguments) == 0 || string(c.Function.Arguments) == "null" {
					args = ""
				}
				b.WriteString(fmt.Sprintf("\n[Assistant called tool %s (call_id=%s) with arguments: %s]", name, c.ID, args))
			}
			blocks = append(blocks, b.String())
		case "tool", "function":
			id := strings.TrimSpace(m.ToolCallID)
			name := firstNonEmpty(m.Name, names[id])
			header := "Tool result (call_id=" + id
			if name != "" {
				header += ", name=" + name
			}
			header += "):\n" + said(m.Content)
			blocks = append(blocks, header)
		default:
			blocks = append(blocks, role+": "+said(m.Content))
		}
	}
	if len(blocks) == 0 || lost {
		return v5Flat{}, false
	}
	return v5Flat{
		System: strings.Join(system, "\n\n"),
		Prompt: strings.Join(blocks, "\n\n"),
		Images: images,
	}, true
}

func plainPromptV5(messages []chatMessage) string {
	var blocks []string
	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "" {
			role = "user"
		}
		body := strings.TrimSpace(contentText(m.Content, false))
		if body == "" {
			continue
		}
		switch role {
		case "system", "developer":
			blocks = append(blocks, body)
		case "assistant":
			blocks = append(blocks, "Assistant: "+body)
		default:
			blocks = append(blocks, "User: "+body)
		}
	}
	return strings.Join(blocks, "\n\n")
}

type v5Read struct {
	System   string
	Prompt   string
	ImageIDs []string
}

func (r v5Read) whole() string {
	if r.System != "" {
		return r.System + "\n\n" + r.Prompt
	}
	return r.Prompt
}

func readV5(messages []chatMessage, sees bool, imageIDs map[string]string) v5Read {
	flat, ok := flattenV5(messages, sees)
	var ids []string
	if ok {
		for _, img := range flat.Images {
			id := ""
			if imageIDs != nil {
				id = imageIDs[img.Key]
			}
			if id == "" {
				ok = false
				break
			}
			ids = append(ids, id)
		}
	}
	if !ok {
		flat, ok = flattenV5(messages, false)
		ids = nil
	}
	if !ok {
		return v5Read{Prompt: plainPromptV5(messages)}
	}
	return v5Read{System: flat.System, Prompt: flat.Prompt, ImageIDs: ids}
}

func v5CharCost(r rune) float64 {
	if (r >= 0x2e80 && r <= 0x9fff) || (r >= 0xf900 && r <= 0xfaff) || (r >= 0xfe30 && r <= 0xfe4f) || (r >= 0xff00 && r <= 0xffef) {
		return 0.6
	}
	return 0.2
}

func v5Tokens(text string) int {
	var total float64
	for _, r := range text {
		total += v5CharCost(r)
	}
	return int(math.Ceil(total))
}

func v5TailOf(text string, budget int) string {
	if budget <= 0 {
		return ""
	}
	runes := []rune(text)
	left := float64(budget)
	at := len(runes)
	for at > 0 {
		left -= v5CharCost(runes[at-1])
		if left < 0 {
			break
		}
		at--
	}
	return string(runes[at:])
}

// fitV5 fits the flattened conversation within v5's ~180k token budget in O(n)
// passes so Trae CN does not reject with 4026 compaction failure.
func fitV5(messages []chatMessage, sees bool, imageIDs map[string]string, tools []chatTool) v5Read {
	all := readV5(messages, sees, imageIDs)
	toolLen := 0
	if len(tools) > 0 {
		if raw, err := json.Marshal(tools); err == nil {
			toolLen = len(raw)
		}
	}
	budget := v5InputTokenBudget - int(math.Ceil(float64(toolLen)*0.35)) - 200
	minBudget := int(math.Ceil(float64(v5InputTokenBudget) / 4.0))
	if budget < minBudget {
		budget = minBudget
	}
	if v5Tokens(all.whole()) <= budget || len(messages) == 0 {
		return all
	}
	isSys := func(m chatMessage) bool {
		r := strings.ToLower(strings.TrimSpace(m.Role))
		return r == "system" || r == "developer"
	}
	var sys, rest []chatMessage
	for _, m := range messages {
		if isSys(m) {
			sys = append(sys, m)
		} else {
			rest = append(rest, m)
		}
	}
	msgCost := func(m chatMessage) int {
		return v5Tokens(readV5([]chatMessage{m}, false, nil).whole()) + 10
	}
	costs := make([]int, len(rest))
	for i, m := range rest {
		costs[i] = msgCost(m)
	}
	left := budget - 10
	for _, m := range sys {
		left -= msgCost(m)
	}
	first := len(rest) > 1 && costs[0] <= left/4
	if first {
		left -= costs[0]
	}
	from := len(rest)
	minFrom := 0
	if first {
		minFrom = 1
	}
	for from > minFrom && costs[from-1] <= left {
		from--
		left -= costs[from]
	}
	if len(rest) > 0 && from == len(rest) {
		from--
	}
	omittedMsg := chatMessage{Role: "system", Content: json.RawMessage(`"` + v5OmittedMarker + `"`)}
	kept := func() v5Read {
		list := make([]chatMessage, 0, len(sys)+len(rest)-from+2)
		list = append(list, sys...)
		minIdx := 0
		if first {
			minIdx = 1
		}
		if from > minIdx {
			list = append(list, omittedMsg)
		}
		if first {
			list = append(list, rest[0])
		}
		list = append(list, rest[from:]...)
		return readV5(list, sees, imageIDs)
	}
	out := kept()
	for {
		over := v5Tokens(out.whole()) - budget
		if over <= 0 || (!first && from >= len(rest)-1) {
			break
		}
		if from == len(rest)-1 {
			first = false
		}
		for over > 0 && from < len(rest)-1 {
			over -= costs[from]
			from++
		}
		out = kept()
	}
	if v5Tokens(out.whole()) <= budget {
		return out
	}
	sysToks := v5Tokens(out.System)
	if out.System != "" && sysToks <= budget/2 {
		out.Prompt = v5CutStartMarker + v5TailOf(out.Prompt, budget-sysToks-20)
		return out
	}
	return v5Read{
		System:   "",
		Prompt:   v5CutStartMarker + v5TailOf(out.whole(), budget-20),
		ImageIDs: out.ImageIDs,
	}
}

// ---- Image upload store for v5 ---------------------------------------------

type v5UploadedEntry struct {
	id string
	at time.Time
}

var (
	v5UploadMu    sync.Mutex
	v5Uploaded    = map[string]v5UploadedEntry{}
	v5UploadOrder []string
)

func uploadV5Images(sender httpSender, c credential, spec siteSpec, messages []chatMessage) map[string]string {
	flat, ok := flattenV5(messages, true)
	if !ok || len(flat.Images) == 0 {
		return nil
	}
	ids := make(map[string]string, len(flat.Images))
	for _, img := range flat.Images {
		if _, exists := ids[img.Key]; exists {
			continue
		}
		id, err := uploadOneV5Image(sender, c, spec, img)
		if err != nil || id == "" {
			return nil
		}
		ids[img.Key] = id
	}
	return ids
}

func uploadOneV5Image(sender httpSender, c credential, spec siteSpec, img v5Image) (string, error) {
	cacheKey := firstNonEmpty(c.UID, c.Access) + "|" + img.Key
	now := time.Now()
	v5UploadMu.Lock()
	if entry, ok := v5Uploaded[cacheKey]; ok && now.Sub(entry.at) < v5UploadedTTL {
		v5UploadMu.Unlock()
		return entry.id, nil
	}
	v5UploadMu.Unlock()

	ext := v5ImageKinds[img.Mime]
	if ext == "" {
		return "", errors.New("unsupported image mime")
	}
	host := c.v5Host(spec)
	ask := func(path string, body any) (map[string]any, error) {
		raw, _ := json.Marshal(body)
		resp, err := sender.Do(pluginapi.HTTPRequest{
			Method:  "POST",
			URL:     host + path,
			Headers: v5UploadHeaders(c, spec),
			Body:    raw,
		})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("%s answered HTTP %d", path, resp.StatusCode)
		}
		var doc map[string]any
		if json.Unmarshal(resp.Body, &doc) != nil {
			return nil, fmt.Errorf("%s returned invalid json", path)
		}
		merged := make(map[string]any, len(doc))
		for k, v := range doc {
			merged[k] = v
		}
		for _, wrapper := range []string{"Result", "result", "data"} {
			if inner, ok := doc[wrapper].(map[string]any); ok {
				for k, v := range inner {
					merged[k] = v
				}
			}
		}
		return merged, nil
	}

	to, err := ask(v5UploadURLPath, map[string]any{
		"targets":  []string{uuidString(mustNonce()) + "." + ext},
		"biz_type": "image",
	})
	if err != nil {
		return "", err
	}
	stores, _ := to["store_infos"].([]any)
	if len(stores) == 0 {
		return "", errors.New("upload url returned no store_infos")
	}
	store, _ := stores[0].(map[string]any)
	storeURI := rawString(store["store_uri"])
	uploadHost := firstUploadHost(to["upload_hosts"])
	if storeURI == "" || uploadHost == "" {
		return "", errors.New("upload url missing store_uri or upload_host")
	}
	putURL := uploadHost
	if !strings.HasPrefix(putURL, "http://") && !strings.HasPrefix(putURL, "https://") {
		putURL = "https://" + putURL
	}
	putURL = strings.TrimRight(putURL, "/") + "/" + strings.TrimLeft(storeURI, "/")
	putHeaders := http.Header{}
	putHeaders.Set("Authorization", rawString(store["auth"]))
	putHeaders.Set("Content-CRC32", fmt.Sprintf("%08x", crc32.ChecksumIEEE(img.Data)))
	putHeaders.Set("Content-Type", img.Mime)
	putResp, err := sender.Do(pluginapi.HTTPRequest{
		Method:  "PUT",
		URL:     putURL,
		Headers: putHeaders,
		Body:    img.Data,
	})
	if err != nil || putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		return "", errors.New("image upload PUT failed")
	}
	done, _ := ask(v5UploadDonePath, map[string]any{
		"oids":         []string{storeURI},
		"success_oids": []string{storeURI},
		"session_key":  to["session_key"],
		"biz_type":     "image",
	})
	id := firstNonEmpty(findRenamedResourceID(done), findRenamedResourceID(to), storeURI)
	v5UploadMu.Lock()
	if _, exists := v5Uploaded[cacheKey]; !exists {
		if len(v5UploadOrder) >= v5UploadedMax {
			oldest := v5UploadOrder[0]
			v5UploadOrder = v5UploadOrder[1:]
			delete(v5Uploaded, oldest)
		}
		v5UploadOrder = append(v5UploadOrder, cacheKey)
	}
	v5Uploaded[cacheKey] = v5UploadedEntry{id: id, at: now}
	v5UploadMu.Unlock()
	return id, nil
}

func firstUploadHost(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		for _, item := range x {
			if s := firstUploadHost(item); s != "" {
				return s
			}
		}
	}
	return ""
}

func findRenamedResourceID(v any) string {
	switch x := v.(type) {
	case map[string]any:
		if s, ok := x["override_resource_id"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		for _, val := range x {
			if id := findRenamedResourceID(val); id != "" {
				return id
			}
		}
	case []any:
		for _, item := range x {
			if id := findRenamedResourceID(item); id != "" {
				return id
			}
		}
	}
	return ""
}

// ---- v5 request builder -----------------------------------------------------

type v5Request struct {
	URL     string
	HTTP    pluginapi.HTTPRequest
	Obj     map[string]any
	Model   string
	Tools   []chatTool
	Cred    credential
	Spec    siteSpec
	Context string
	History []string
}

func beijingClock(now time.Time) (date, stamp string) {
	at := now.In(beijingZone)
	return at.Format("2006-01-02"), at.Format("20060102 15:04:05, Monday")
}

func buildV5Request(chat chatRequest, c credential, spec siteSpec, m traeModel, fn string, sees bool, imageIDs map[string]string) (*v5Request, error) {
	tools := offeredTools(chat)
	asked := fitV5(chat.Messages, sees, imageIDs, tools)
	prompt := asked.whole()
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("empty v5 prompt")
	}
	var tpl map[string]any
	if err := json.Unmarshal(v5TemplateJSON, &tpl); err != nil {
		return nil, err
	}
	umid := randomHex(12)
	tpl["turn"] = map[string]any{
		"user_message_id": umid,
		"conversation_id": strings.ReplaceAll(uuidString(mustNonce()), "-", ""),
		"agent_run_id":    "arun_" + randomHex(10),
	}

	rawModel := m.ID
	if m.Base != "" {
		rawModel = m.Base
	}
	rawModel = trimModelPrefix(rawModel)
	cfg := rawModel
	if alias, ok := v5Aliases[rawModel]; ok {
		cfg = alias
	}
	if cfg == "" {
		return nil, errors.New("empty v5 model")
	}

	runCtx := tpl["run_context"].(map[string]any)
	agent := runCtx["agent"].(map[string]any)
	agent["model_name"] = cfg
	agent["config_name"] = cfg
	if fnName := strings.TrimSpace(fn); fnName != "" {
		agent["agent_type"] = fnName
		agent["agent_id"] = fnName
		agent["function"] = fnName
		if fnName == "solo_agent" {
			agent["agent_name"] = "Agent"
		} else {
			agent["agent_name"] = fnName
		}
	}

	options := tpl["options"].(map[string]any)
	options["reasoning_effort_level"] = v5EffortLevel(chat.ReasoningEffort)

	inputObj := tpl["input"].(map[string]any)
	um := inputObj["user_message"].(map[string]any)
	userMsgs := make([]any, 0, 1+len(asked.ImageIDs))
	userMsgs = append(userMsgs, map[string]any{"type": "text", "text_content": prompt})
	for _, imgID := range asked.ImageIDs {
		userMsgs = append(userMsgs, map[string]any{"type": "image", "image_id": imgID})
	}
	um["messages"] = userMsgs
	um["skill_list_changed"] = false
	materials := um["materials"].(map[string]any)
	materials["chat_memory_context"] = map[string]any{
		"user_profile":   nil,
		"project_memory": nil,
		"recent_topics":  []any{},
	}
	materials["session_initial_items"] = nil
	tpl["history_id_list"] = []any{}

	baseRender := runCtx["base_render_context"].(map[string]any)
	renderCtx := baseRender["render_context"].(map[string]any)
	vars := map[string]any{}
	if varStr, ok := renderCtx["variables"].(string); ok {
		_ = json.Unmarshal([]byte(varStr), &vars)
	}
	dateStr, stampStr := beijingClock(time.Now())
	extMem, _ := json.Marshal(map[string]any{
		"schemaVersion":    1,
		"requestId":        umid,
		"settingsRevision": 0,
		"enabled":          false,
		"status":           "disabled",
		"text":             "",
	})
	vars["input"] = prompt
	vars["raw_input"] = prompt
	vars["conversation_name"] = "New chat"
	vars["date"] = dateStr
	vars["current_time"] = stampStr
	vars["unique_user_id"] = firstNonEmpty(c.DeviceID, c.UID)
	vars["external_memory_context"] = string(extMem)
	for _, emptyKey := range []string{
		"workspace_folder", "workspace_folders", "workspace_path", "workspace_id",
		"project_name", "project_id_for_chat_memory", "project_chat_memory_folder",
		"chat_memory_folder", "user_data_dir", "upload_dir",
		"global_rule", "workspace_rule", "environment_context", "runtime_environment_context",
	} {
		vars[emptyKey] = ""
	}
	vars["home_dir"] = "/root"
	varsJSON, err := json.Marshal(vars)
	if err != nil {
		return nil, err
	}
	renderCtx["variables"] = string(varsJSON)

	capObj := runCtx["capabilities"].(map[string]any)
	if len(tools) > 0 {
		names := make([]string, 0, len(tools))
		mcpTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			names = append(names, t.Function.Name)
			schema := `{"type":"object","properties":{}}`
			if len(t.Function.Parameters) > 0 && string(t.Function.Parameters) != "null" {
				var s string
				if json.Unmarshal(t.Function.Parameters, &s) == nil {
					schema = s
				} else {
					schema = string(t.Function.Parameters)
				}
			}
			mcpTools = append(mcpTools, map[string]any{
				"name":         t.Function.Name,
				"label":        nil,
				"full_label":   t.Function.Name,
				"description":  t.Function.Description,
				"input_schema": schema,
			})
		}
		capObj["available_tool_list"] = []string{"ToolSearch", "DeferExecuteTool"}
		capObj["mcp_tool_names"] = map[string]any{"client": names}
		capObj["mcp_tools"] = []map[string]any{{
			"server_name":               "client",
			"server_label":              nil,
			"description":               nil,
			"defer_loading_server_name": "client",
			"tools":                     mcpTools,
		}}
	} else {
		capObj["available_tool_list"] = []string{}
		capObj["mcp_tool_names"] = map[string]any{}
		capObj["mcp_tools"] = []any{}
	}

	plain, err := json.Marshal(tpl)
	if err != nil {
		return nil, err
	}
	sealed, err := sealV5(plain)
	if err != nil {
		return nil, err
	}
	endpoint := c.v5Host(spec) + v5Path
	return &v5Request{
		URL: endpoint,
		HTTP: pluginapi.HTTPRequest{
			Method:  "POST",
			URL:     endpoint,
			Headers: v5Headers(c, spec, &sealed),
			Body:    []byte(sealed.Body),
		},
		Obj:   tpl,
		Model: cfg,
		Tools: tools,
		Cred:  c,
		Spec:  spec,
	}, nil
}

func (r *v5Request) continuationHTTP(results []map[string]any) (pluginapi.HTTPRequest, error) {
	hist := append([]string(nil), r.History...)
	if hist == nil {
		hist = []string{}
	}
	payload := map[string]any{
		"context_id":      r.Context,
		"history_id_list": hist,
		"input": map[string]any{
			"tool_results": map[string]any{
				"results": results,
				"materials": map[string]any{
					"goal":                  map[string]any{"reason": 4},
					"session_initial_items": nil,
				},
			},
		},
		"turn_context":                     r.Obj["turn_context"],
		"options":                          r.Obj["options"],
		"render_state":                     r.Obj["render_state"],
		"turn":                             r.Obj["turn"],
		"biz_context":                      r.Obj["biz_context"],
		"compaction_capabilities":          r.Obj["compaction_capabilities"],
		"output_length_recovery_supported": true,
		"trustlayer_context":               map[string]any{},
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		return pluginapi.HTTPRequest{}, err
	}
	sealed, err := sealV5(plain)
	if err != nil {
		return pluginapi.HTTPRequest{}, err
	}
	return pluginapi.HTTPRequest{
		Method:  "POST",
		URL:     r.URL,
		Headers: v5Headers(r.Cred, r.Spec, &sealed),
		Body:    []byte(sealed.Body),
	}, nil
}

// ---- v5 tool-call resolution, argument merging, and SSE parser --------------

func normToolName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// resolveV5Declared maps a model's tool name to a declared client tool.
// loose=true is only used when serving ToolSearch schemas, never when executing
// a tool call (otherwise "Bash" would invoke a client's "kill_bash").
func resolveV5Declared(tools []chatTool, raw string, loose bool) *chatTool {
	key := strings.TrimSpace(raw)
	if key == "" {
		return nil
	}
	matchExactOrNorm := func(k string) *chatTool {
		if k == "" {
			return nil
		}
		for i := range tools {
			if tools[i].Function.Name == k {
				return &tools[i]
			}
		}
		lower := strings.ToLower(k)
		for i := range tools {
			if strings.ToLower(tools[i].Function.Name) == lower {
				return &tools[i]
			}
		}
		norm := normToolName(k)
		if norm != "" {
			for i := range tools {
				if normToolName(tools[i].Function.Name) == norm {
					return &tools[i]
				}
			}
		}
		return nil
	}
	if hit := matchExactOrNorm(key); hit != nil {
		return hit
	}
	lowerKey := strings.ToLower(key)
	for _, prefix := range []string{"mcp__client__", "client__", "client:", "client/", "client."} {
		if strings.HasPrefix(lowerKey, prefix) {
			if hit := matchExactOrNorm(strings.TrimSpace(key[len(prefix):])); hit != nil {
				return hit
			}
		}
	}
	norm := normToolName(key)
	if loose && len(norm) >= 2 {
		var near []*chatTool
		for i := range tools {
			tn := normToolName(tools[i].Function.Name)
			if strings.Contains(tn, norm) || strings.Contains(norm, tn) {
				near = append(near, &tools[i])
			}
		}
		if len(near) == 1 {
			return near[0]
		}
	}
	return nil
}

func v5ToolSearchText(names []string, tools []chatTool) string {
	var items []string
	seen := map[string]bool{}
	formatTool := func(t *chatTool) string {
		schema := "{}"
		if len(t.Function.Parameters) > 0 && string(t.Function.Parameters) != "null" {
			var s string
			if json.Unmarshal(t.Function.Parameters, &s) == nil {
				schema = s
			} else if pretty, err := json.MarshalIndent(json.RawMessage(t.Function.Parameters), "", "  "); err == nil {
				schema = string(pretty)
			} else {
				schema = string(t.Function.Parameters)
			}
		}
		return fmt.Sprintf("## %s\n%s\n\nParameters:\n```json\n%s\n```", t.Function.Name, t.Function.Description, schema)
	}
	for _, n := range names {
		if fn := resolveV5Declared(tools, n, true); fn != nil && !seen[fn.Function.Name] {
			seen[fn.Function.Name] = true
			items = append(items, formatTool(fn))
		}
	}
	if len(items) == 0 {
		limit := len(tools)
		if limit > 40 {
			limit = 40
		}
		for i := 0; i < limit; i++ {
			items = append(items, formatTool(&tools[i]))
		}
	}
	if len(items) == 0 {
		return "No tools are available to this client."
	}
	return fmt.Sprintf("Found %d tool(s). Use DeferExecuteTool to invoke them.\n\n%s", len(items), strings.Join(items, "\n\n"))
}

// mergeV5Value recursively merges nested objects, concatenates string
// fragments at any depth, and merges incremental or cumulative slices
// (handling cumulative prefixes as well as deltas).
func mergeV5Value(dst, src map[string]any) map[string]any {
	for k, v := range src {
		cur := dst[k]
		switch val := v.(type) {
		case string:
			if curStr, ok := cur.(string); ok && curStr != "" {
				if strings.HasPrefix(val, curStr) {
					dst[k] = val
				} else {
					dst[k] = curStr + val
				}
			} else {
				dst[k] = val
			}
		case map[string]any:
			curMap, ok := cur.(map[string]any)
			if !ok || curMap == nil {
				curMap = map[string]any{}
			}
			dst[k] = mergeV5Value(curMap, val)
		case []any:
			if curSlice, ok := cur.([]any); ok && len(curSlice) > 0 {
				dst[k] = mergeV5Slice(curSlice, val)
			} else {
				dst[k] = val
			}
		default:
			dst[k] = v
		}
	}
	return dst
}

func mergeV5Slice(cur, next []any) []any {
	if len(next) == 0 {
		return cur
	}
	if len(next) >= len(cur) {
		prefixMatch := true
		for i := 0; i < len(cur)-1; i++ {
			if !reflect.DeepEqual(cur[i], next[i]) {
				prefixMatch = false
				break
			}
		}
		if prefixMatch && v5ElemPrefix(cur[len(cur)-1], next[len(cur)-1]) {
			return next
		}
	}
	out := make([]any, 0, len(cur)+len(next))
	out = append(out, cur...)
	out = append(out, next...)
	return out
}

func v5ElemPrefix(prev, next any) bool {
	if reflect.DeepEqual(prev, next) {
		return true
	}
	ps, ok1 := prev.(string)
	ns, ok2 := next.(string)
	return ok1 && ok2 && strings.HasPrefix(ns, ps)
}

// mergeV5Args joins tool_call_delta argument pieces whether split at arbitrary
// JSON byte offsets or streamed as per-delta partial JSON objects.
func mergeV5Args(pieces []string) map[string]any {
	if len(pieces) == 0 {
		return map[string]any{}
	}
	var whole map[string]any
	if json.Unmarshal([]byte(strings.Join(pieces, "")), &whole) == nil && whole != nil {
		return whole
	}
	out := map[string]any{}
	for _, p := range pieces {
		var obj map[string]any
		if json.Unmarshal([]byte(p), &obj) != nil || obj == nil {
			continue
		}
		out = mergeV5Value(out, obj)
	}
	return out
}

func sumV5Usage(acc *openAIUsage, raw map[string]any) *openAIUsage {
	u := tokensOf(raw)
	if u == nil {
		return acc
	}
	if acc == nil {
		cp := *u
		return &cp
	}
	acc.CompletionTokens += u.CompletionTokens
	acc.TotalTokens = acc.PromptTokens + acc.CompletionTokens
	acc.ReasoningTokens += u.ReasoningTokens
	if u.CachedTokens > acc.CachedTokens {
		acc.CachedTokens = u.CachedTokens
	}
	return acc
}

func mergeV5Usage(acc, round *openAIUsage) *openAIUsage {
	if round == nil {
		return acc
	}
	if acc == nil {
		cp := *round
		return &cp
	}
	acc.CompletionTokens += round.CompletionTokens
	acc.TotalTokens = acc.PromptTokens + acc.CompletionTokens
	acc.ReasoningTokens += round.ReasoningTokens
	if round.CachedTokens > acc.CachedTokens {
		acc.CachedTokens = round.CachedTokens
	}
	return acc
}

type v5CallAcc struct {
	id     string
	name   string
	pieces []string
}

type v5Round struct {
	req          *v5Request
	dec          sseDecoder
	split        *textSplitter
	calls        map[string]*v5CallAcc
	callOrder    []string
	textCalls    []traeCall
	usage        *openAIUsage
	finish       string
	status       string
	errCode      string
	errMsg       string
	done         bool
	lastProgress time.Time
	stalled      bool
}

func newV5Round(req *v5Request) *v5Round {
	return &v5Round{
		req:          req,
		split:        newTextSplitter(req.Tools),
		calls:        map[string]*v5CallAcc{},
		status:       "completed",
		lastProgress: time.Now(),
	}
}

var v5ProgressEvents = map[string]bool{
	"output_text_delta":  true,
	"reasoning_delta":    true,
	"tool_call_delta":    true,
	"request_completion": true,
	"error":              true,
	"token_usage":        true,
}

func (r *v5Round) feed(chunk []byte) []traeEvent {
	var out []traeEvent
	for _, f := range r.dec.feed(chunk) {
		out = append(out, r.handleFrame(f)...)
	}
	return out
}

func (r *v5Round) flushDecoder() []traeEvent {
	var out []traeEvent
	for _, f := range r.dec.flush() {
		out = append(out, r.handleFrame(f)...)
	}
	return out
}

func (r *v5Round) handleFrame(frame sseFrame) []traeEvent {
	if r.done || r.stalled {
		return nil
	}
	data := strings.TrimSpace(frame.Data)
	if data == "" || data == "[DONE]" {
		return nil
	}
	var d map[string]any
	if json.Unmarshal([]byte(data), &d) != nil {
		return nil
	}
	ev := eventName(frame.Event)
	if ev == "" {
		ev = eventName(firstNonEmpty(rawString(d["event"]), rawString(d["type"])))
	}
	now := time.Now()
	if v5ProgressEvents[ev] {
		r.lastProgress = now
	} else if v5StallTimeout > 0 && now.Sub(r.lastProgress) > v5StallTimeout {
		r.stalled = true
		r.done = true
		return nil
	}
	switch ev {
	case "error":
		code, msg := errorOf([]byte(data))
		r.errCode = firstNonEmpty(code, rawString(d["code"]))
		r.errMsg = firstNonEmpty(msg, rawString(d["message"]), rawString(d["msg"]), "Trae CN v5 returned an error")
		r.done = true
	case "context_config":
		if r.req.Context == "" {
			if ctxID := rawString(d["context_id"]); ctxID != "" {
				r.req.Context = ctxID
			}
		}
	case "history":
		if hist, ok := d["history"].(map[string]any); ok {
			if hid := rawString(hist["history_id"]); hid != "" {
				found := false
				for _, existing := range r.req.History {
					if existing == hid {
						found = true
						break
					}
				}
				if !found {
					r.req.History = append(r.req.History, hid)
				}
			}
		}
	case "reasoning_delta":
		if delta, ok := d["delta"].(string); ok && delta != "" {
			return []traeEvent{{Reasoning: delta}}
		}
	case "output_text_delta":
		if delta, ok := d["delta"].(string); ok && delta != "" {
			return r.consumeSplit(r.split.feed(delta))
		}
	case "tool_call_delta":
		key := firstNonEmpty(rawString(d["tool_call_id"]), rawString(d["id"]), rawString(d["index"]))
		c := r.calls[key]
		if c == nil {
			c = &v5CallAcc{id: rawString(d["tool_call_id"])}
			r.calls[key] = c
			r.callOrder = append(r.callOrder, key)
		}
		if name := rawString(d["tool_name"]); name != "" {
			c.name = name
		}
		if delta, ok := d["arguments_delta"].(string); ok && delta != "" {
			c.pieces = append(c.pieces, delta)
		}
	case "token_usage":
		r.usage = sumV5Usage(r.usage, d)
	case "request_completion":
		if st := rawString(d["status"]); st != "" {
			r.status = st
		}
		if f := finishOf(d); f != "" {
			r.finish = f
		} else {
			r.finish = firstNonEmpty(rawString(d["finish_reason"]), rawString(d["stop_reason"]))
		}
		if r.finish == "" && r.status == "completed" {
			r.finish = "stop"
		}
		r.done = true
	}
	return nil
}

func (r *v5Round) consumeSplit(found splitResult) []traeEvent {
	var out []traeEvent
	if found.Reasoning != "" {
		out = append(out, traeEvent{Reasoning: found.Reasoning})
	}
	if found.Text != "" {
		out = append(out, traeEvent{Text: found.Text})
	}
	if len(found.Calls) > 0 {
		r.textCalls = append(r.textCalls, found.Calls...)
	}
	if found.Err != "" {
		out = append(out, traeEvent{Err: &traeFailure{Status: 502, Message: found.Err}})
	}
	return out
}

type v5RoundOutcome struct {
	Events      []traeEvent
	NextHTTP    *pluginapi.HTTPRequest
	Usage       *openAIUsage
	Failure     *traeFailure
	Finished    bool
	FinishLabel string
}

func (r *v5Round) complete(aggUsage *openAIUsage) v5RoundOutcome {
	var events []traeEvent
	events = append(events, r.flushDecoder()...)
	if r.stalled {
		msg := fmt.Sprintf("Trae CN v5 made no progress for %ds (model %s)", int(math.Round(v5StallTimeout.Seconds())), r.req.Model)
		return v5RoundOutcome{Events: events, Failure: classifyV5Failure(r.req.Spec, "V5_STALL", msg, http.StatusBadRequest, nil)}
	}
	if r.errMsg != "" {
		return v5RoundOutcome{Events: events, Failure: classifyV5Failure(r.req.Spec, r.errCode, r.errMsg, http.StatusBadGateway, nil)}
	}
	if r.split.broken {
		return v5RoundOutcome{Events: events, Failure: &traeFailure{Status: 502, Message: r.split.brokenText}}
	}
	if r.finish == "" {
		return v5RoundOutcome{Events: events, Failure: &traeFailure{Status: 502, Message: "Trae's v5 stream ended before its turn did"}}
	}
	totalUsage := mergeV5Usage(aggUsage, r.usage)

	// Flush any buffered text or text-written tool calls before settling
	// ToolSearch continuations, DeferExecuteTool unwrapping, or declared-tool checks.
	flushed := r.split.flush()
	events = append(events, r.consumeSplit(flushed)...)
	if r.split.broken {
		return v5RoundOutcome{Events: events, Failure: &traeFailure{Status: 502, Message: r.split.brokenText}}
	}

	type parsedCall struct {
		id      string
		name    string
		args    map[string]any
		rawArgs string
	}
	var parsed []parsedCall
	for _, key := range r.callOrder {
		c := r.calls[key]
		if c == nil || strings.TrimSpace(c.name) == "" {
			continue
		}
		parsed = append(parsed, parsedCall{id: c.id, name: c.name, args: mergeV5Args(c.pieces)})
	}
	for _, tc := range r.textCalls {
		if strings.TrimSpace(tc.Name) == "" {
			continue
		}
		argsMap := map[string]any{}
		if strings.TrimSpace(tc.Args) != "" {
			_ = json.Unmarshal([]byte(tc.Args), &argsMap)
		}
		parsed = append(parsed, parsedCall{id: tc.ID, name: tc.Name, args: argsMap, rawArgs: tc.Args})
	}

	var realCalls, searches []parsedCall
	var undeclared []string
	for _, c := range parsed {
		if strings.EqualFold(c.name, "ToolSearch") {
			if len(r.req.Tools) > 0 {
				searches = append(searches, c)
			} else {
				undeclared = append(undeclared, c.name)
			}
			continue
		}
		if strings.EqualFold(c.name, "DeferExecuteTool") {
			argsObj := c.args
			if argsObj == nil {
				argsObj = map[string]any{}
			}
			tn := firstNonEmpty(rawString(argsObj["toolName"]), rawString(argsObj["tool_name"]), rawString(argsObj["name"]))
			rawParams := firstAny(argsObj["params"], argsObj["arguments"], argsObj["input"], argsObj["args"])
			paramsObj := map[string]any{}
			switch p := rawParams.(type) {
			case map[string]any:
				paramsObj = p
			case string:
				if strings.TrimSpace(p) != "" {
					if json.Unmarshal([]byte(p), &paramsObj) != nil || paramsObj == nil {
						paramsObj = map[string]any{"input": p}
					}
				}
			}
			if resolved := resolveV5Declared(r.req.Tools, tn, false); resolved != nil {
				realCalls = append(realCalls, parsedCall{id: c.id, name: resolved.Function.Name, args: paramsObj})
			} else {
				undeclared = append(undeclared, firstNonEmpty(tn, c.name))
			}
			continue
		}
		if resolved := resolveV5Declared(r.req.Tools, c.name, false); resolved != nil {
			realCalls = append(realCalls, parsedCall{id: c.id, name: resolved.Function.Name, args: c.args, rawArgs: c.rawArgs})
		} else {
			undeclared = append(undeclared, c.name)
		}
	}

	if len(searches) > 0 && len(realCalls) == 0 {
		if r.req.Context == "" {
			return v5RoundOutcome{Events: events, Failure: &traeFailure{Status: 502, Message: "Trae's v5 stream gave no context_id for its continuation"}}
		}
		results := make([]map[string]any, 0, len(searches))
		for _, sc := range searches {
			var names []string
			for _, field := range []string{"tool_names", "names"} {
				switch v := sc.args[field].(type) {
				case []any:
					for _, item := range v {
						if s := rawString(item); s != "" {
							names = append(names, s)
						}
					}
				case string:
					trimmed := strings.TrimSpace(v)
					var arr []any
					if json.Unmarshal([]byte(trimmed), &arr) == nil {
						for _, item := range arr {
							if s := rawString(item); s != "" {
								names = append(names, s)
							}
						}
					} else if trimmed != "" {
						names = append(names, trimmed)
					}
				}
			}
			if len(names) == 0 {
				if single := firstNonEmpty(rawString(sc.args["tool_name"]), rawString(sc.args["query"])); single != "" {
					names = append(names, single)
				}
			}
			callID := sc.id
			if callID == "" {
				callID = "call_" + randomHex(8)
			}
			results = append(results, map[string]any{
				"tool_call_id": callID,
				"tool_name":    "ToolSearch",
				"status":       "success",
				"content":      v5ToolSearchText(names, r.req.Tools),
				"is_truncated": false,
			})
		}
		nextHTTP, err := r.req.continuationHTTP(results)
		if err != nil {
			return v5RoundOutcome{Events: events, Failure: &traeFailure{Status: 502, Message: "cannot build Trae CN v5 continuation request"}}
		}
		return v5RoundOutcome{Events: events, NextHTTP: &nextHTTP, Usage: totalUsage}
	}

	if len(realCalls) > 0 {
		for _, c := range realCalls {
			argsText := "{}"
			if strings.TrimSpace(c.rawArgs) != "" && json.Valid([]byte(c.rawArgs)) {
				argsText = c.rawArgs
			} else {
				argsObj := c.args
				if argsObj == nil {
					argsObj = map[string]any{}
				}
				if raw, err := json.Marshal(argsObj); err == nil {
					argsText = string(raw)
				}
			}
			callID := c.id
			if callID == "" {
				callID = randomCallID()
			}
			call := traeCall{ID: callID, Name: c.name, Args: argsText}
			events = append(events, traeEvent{Call: &call})
		}
		events = append(events, traeEvent{Stop: "tool_calls", Usage: totalUsage})
		return v5RoundOutcome{Events: events, Usage: totalUsage, Finished: true, FinishLabel: "tool_calls"}
	}

	if len(undeclared) > 0 {
		return v5RoundOutcome{
			Events:  events,
			Failure: &traeFailure{Status: 502, Message: "Trae CN v5 called a tool this client did not declare: " + strings.Join(undeclared, ", ")},
		}
	}

	stop := r.finish
	if stop == "" {
		stop = "stop"
	}
	events = append(events, traeEvent{Stop: stop, Usage: totalUsage})
	return v5RoundOutcome{Events: events, Usage: totalUsage, Finished: true, FinishLabel: stop}
}

func classifyV5Failure(spec siteSpec, code, message string, status int, headers http.Header) *traeFailure {
	c := strings.TrimSpace(code)
	if c == "4026" || c == "V5_STALL" {
		return &traeFailure{
			Status:        http.StatusBadRequest,
			Code:          c,
			Message:       spec.Realm + ": " + firstNonEmpty(message, c),
			RequestScoped: true,
		}
	}
	if c == "5900000" {
		return &traeFailure{
			Status:        http.StatusBadGateway,
			Code:          c,
			Message:       spec.Realm + ": " + firstNonEmpty(message, "V5 request failed"),
			WrongFunction: true,
		}
	}
	body, _ := json.Marshal(map[string]any{"code": c, "message": message})
	return classifyUpstream(spec, status, headers, body)
}
