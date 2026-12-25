package helps

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Request-body gzip as Claude Code 2.1.358 sends it (cortexkit/anthropic-auth
// b9a8bd928 request-gzip.ts). Claude Code gzips a request body of at least
// 4096 characters when it talks straight to api.anthropic.com. Before
// compressing it resets cch in the billing block to 00000 and appends a
// newline plus 0 to 256 random spaces and tabs. If the compressed body is
// rejected it resends the uncompressed, signed body once and stops
// compressing for the rest of the process.

const (
	// ClaudeRequestGzipMinChars is the smallest body, in UTF-16 code units,
	// Claude Code gzips.
	ClaudeRequestGzipMinChars = 4096
	claudeRequestGzipHost     = "api.anthropic.com"
	claudeRequestGzipLevel    = 6
	claudeRequestGzipMaxPad   = 256
)

// Skip reasons reported by DecideClaudeRequestGzip.
const (
	ClaudeRequestGzipSkipDisabled   = "disabled"
	ClaudeRequestGzipSkipHost       = "host"
	ClaudeRequestGzipSkipSize       = "below_min_size"
	ClaudeRequestGzipSkipProxy      = "proxy"
	ClaudeRequestGzipSkipLatched    = "latched_off"
	ClaudeGzipRejectionNonAnthropic = "non_anthropic_rejection"
	ClaudeGzipRejectionInvalidJSON  = "invalid_json_at_origin"
)

var claudeRequestGzipLatched atomic.Bool

// LatchClaudeRequestGzipOff stops gzip for the rest of the process.
func LatchClaudeRequestGzipOff() { claudeRequestGzipLatched.Store(true) }

// ClaudeRequestGzipLatched reports whether a rejection turned gzip off.
func ClaudeRequestGzipLatched() bool { return claudeRequestGzipLatched.Load() }

// ResetClaudeRequestGzipLatchForTest clears the process latch.
func ResetClaudeRequestGzipLatchForTest() { claudeRequestGzipLatched.Store(false) }

// ClaudeRequestGzipEnabled reports the upstream.claude.request-gzip setting,
// which defaults to on like Claude Code 2.1.358.
func ClaudeRequestGzipEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.Claude.RequestGzipEnabled()
}

// ClaudeRequestUsesProxy reports whether the request leaves through a
// configured or environment proxy. Claude Code sends uncompressed bodies
// through any proxy, so these sends stay uncompressed.
func ClaudeRequestUsesProxy(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, req *http.Request) bool {
	if effectiveProxyURL(ctx, cfg, auth) != "" {
		return true
	}
	if req != nil {
		if proxyURL, errProxy := http.ProxyFromEnvironment(req); errProxy != nil || proxyURL != nil {
			return true
		}
	}
	return false
}

// DecideClaudeRequestGzip decides, in Claude Code's order, whether body goes
// out gzipped. It returns the skip reason when it does not.
func DecideClaudeRequestGzip(enabled bool, target *url.URL, body []byte, proxied bool) (bool, string) {
	if !enabled {
		return false, ClaudeRequestGzipSkipDisabled
	}
	if target == nil || !strings.EqualFold(target.Scheme, "https") || !strings.EqualFold(target.Host, claudeRequestGzipHost) {
		return false, ClaudeRequestGzipSkipHost
	}
	if utf16Length(body) < ClaudeRequestGzipMinChars {
		return false, ClaudeRequestGzipSkipSize
	}
	if proxied {
		return false, ClaudeRequestGzipSkipProxy
	}
	if ClaudeRequestGzipLatched() {
		return false, ClaudeRequestGzipSkipLatched
	}
	return true, ""
}

func utf16Length(body []byte) int {
	n := 0
	for len(body) > 0 {
		r, size := utf8.DecodeRune(body)
		body = body[size:]
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// ClaudeRequestGzipPadding returns a newline and 0 to 256 random spaces and
// tabs, as Claude Code appends before compressing.
func ClaudeRequestGzipPadding(random func() float64) []byte {
	if random == nil {
		random = rand.Float64
	}
	length := int(random() * float64(claudeRequestGzipMaxPad+1))
	if length > claudeRequestGzipMaxPad {
		length = claudeRequestGzipMaxPad
	}
	padding := make([]byte, 0, length+1)
	padding = append(padding, '\n')
	for i := 0; i < length; i++ {
		if random() < 0.5 {
			padding = append(padding, ' ')
		} else {
			padding = append(padding, '\t')
		}
	}
	return padding
}

// EncodeClaudeRequestGzip returns the gzipped wire bytes for an identity body
// whose cch the caller already reset to 00000. Never sign the result.
func EncodeClaudeRequestGzip(unsignedBody []byte, random func() float64) ([]byte, error) {
	var buf bytes.Buffer
	writer, errWriter := gzip.NewWriterLevel(&buf, claudeRequestGzipLevel)
	if errWriter != nil {
		return nil, errWriter
	}
	if _, errWrite := writer.Write(unsignedBody); errWrite != nil {
		return nil, errWrite
	}
	if _, errWrite := writer.Write(ClaudeRequestGzipPadding(random)); errWrite != nil {
		return nil, errWrite
	}
	if errClose := writer.Close(); errClose != nil {
		return nil, errClose
	}
	out := buf.Bytes()
	// Claude Code's runtime writes OS byte 255 (unknown); the byte is outside the CRC.
	if len(out) > 9 {
		out[9] = 0xff
	}
	return out, nil
}

var (
	claudeGzipInvalidJSONMessages = []string{
		"The request body is not valid JSON",
		"Failed to parse request: could not parse request body as JSON",
	}
	claudeGzipBadJSONText = regexp.MustCompile(`^bad json: (?:invalid character |unexpected EOF$|unexpected end of JSON input$|EOF$)`)
)

// ClassifyClaudeGzipRejection is Claude Code's test for a rejected gzipped
// body: a 400, 403 or 415 that did not come from Anthropic (no req_ request id
// and no cf-ray), or a 400 that says the JSON could not be parsed. decodedBody
// is the start of the decoded response body. It returns "" for any other
// response, including an ordinary API 400.
func ClassifyClaudeGzipRejection(status int, header http.Header, decodedBody []byte) string {
	if status != http.StatusBadRequest && status != http.StatusForbidden && status != http.StatusUnsupportedMediaType {
		return ""
	}
	if !strings.HasPrefix(header.Get("request-id"), "req_") && header.Get("cf-ray") == "" {
		return ClaudeGzipRejectionNonAnthropic
	}
	if status == http.StatusBadRequest && claudeGzipInvalidJSONBody(decodedBody) {
		return ClaudeGzipRejectionInvalidJSON
	}
	return ""
}

func claudeGzipInvalidJSONBody(body []byte) bool {
	var parsed map[string]any
	if errUnmarshal := json.Unmarshal(body, &parsed); errUnmarshal != nil {
		return claudeGzipBadJSONText.MatchString(strings.TrimRight(string(body), " \t\r\n"))
	}
	if parsed["type"] == "error" {
		if errObj, ok := parsed["error"].(map[string]any); ok {
			message, _ := errObj["message"].(string)
			if _, okType := errObj["type"].(string); okType {
				for _, prefix := range claudeGzipInvalidJSONMessages {
					if strings.HasPrefix(message, prefix) {
						return true
					}
				}
			}
		}
		return false
	}
	errText, _ := parsed["error"].(string)
	return parsed["reason"] == "bad_json" && claudeGzipBadJSONText.MatchString(errText)
}

// claudeGzipMinBytes matches the threshold Claude Code uses for its own gzip request bodies.
const claudeGzipMinBytes = 4096

var claudeGzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

func hasContentEncodingHeader(h http.Header) bool {
	for key, values := range h {
		if !strings.EqualFold(key, "Content-Encoding") {
			continue
		}
		for _, v := range values {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// CompressClaudeRequest returns a gzip-compressed clone of req, or nil when
// compression is disabled, not eligible, or does not shrink the payload.
// Anthropic accepts only gzip; it answers zstd with 400 and br with 415.
func CompressClaudeRequest(req *http.Request, body []byte, cfg *config.Config) *http.Request {
	if req == nil || cfg == nil || !cfg.Claude.UpstreamRequestCompression ||
		!IsAnthropicUpstreamURL(req.URL) || len(body) < claudeGzipMinBytes ||
		hasContentEncodingHeader(req.Header) {
		return nil
	}
	var compressed bytes.Buffer
	writer, _ := claudeGzipWriterPool.Get().(*gzip.Writer)
	if writer == nil {
		writer = gzip.NewWriter(&compressed)
	} else {
		writer.Reset(&compressed)
	}
	_, errWrite := writer.Write(body)
	errClose := writer.Close()
	writer.Reset(io.Discard)
	if errWrite != nil || errClose != nil {
		return nil
	}
	claudeGzipWriterPool.Put(writer)
	compressedBytes := compressed.Bytes()
	if len(compressedBytes) >= len(body) {
		return nil
	}
	compressedReq := req.Clone(req.Context())
	if compressedReq.Header == nil {
		compressedReq.Header = make(http.Header)
	}
	compressedReq.ContentLength = int64(len(compressedBytes))
	compressedReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(compressedBytes)), nil
	}
	compressedReq.Body, _ = compressedReq.GetBody()
	compressedReq.Header.Set("Content-Encoding", "gzip")
	return compressedReq
}

// errReader replays a read error after the bytes buffered before it.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// firstByteCaptureReader records the timestamp of the first non-empty Read.
type firstByteCaptureReader struct {
	r           io.Reader
	now         func() time.Time
	firstByteAt *time.Time
}

func (r *firstByteCaptureReader) Read(p []byte) (int, error) {
	n, errRead := r.r.Read(p)
	if n > 0 && r.firstByteAt != nil && r.firstByteAt.IsZero() {
		*r.firstByteAt = r.now()
	}
	return n, errRead
}

func isEncodingIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '/'
}

func isQuoteByte(b byte) bool {
	return b == '\'' || b == '"' || b == '`'
}

func hasStandaloneToken(msg, token string) bool {
	offset := 0
	for {
		idx := strings.Index(msg[offset:], token)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(token)
		leftOK := start == 0 || (!isEncodingIdentByte(msg[start-1]) && msg[start-1] != '.')
		rightOK := end == len(msg) || (!isEncodingIdentByte(msg[end]) && !(msg[end] == '.' && end+1 < len(msg) && isEncodingIdentByte(msg[end+1])))
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func hasHeaderContextAround(msg string, start, end int) bool {
	before := strings.TrimRight(msg[:start], " \t'\":")
	after := strings.TrimLeft(msg[end:], " \t'\":")
	return strings.HasSuffix(before, "header") || strings.HasPrefix(after, "header")
}

func precededByNonHeaderNoun(prefix string) bool {
	trimmed := strings.TrimRight(prefix, " \t'\":([")
	for _, noun := range []string{
		"parameter", "param", "property", "field", "argument", "arg",
		"attribute", "key", "column", "tool", "tools", "schema", "input", "name",
	} {
		if strings.HasSuffix(trimmed, noun) {
			nounStart := len(trimmed) - len(noun)
			if nounStart == 0 || !isEncodingIdentByte(trimmed[nounStart-1]) {
				return true
			}
		}
	}
	return false
}

// containsContentEncodingHeaderMention reports whether msg references the HTTP
// Content-Encoding header itself rather than a tool parameter, schema property,
// or dotted path segment.
func containsContentEncodingHeaderMention(msg string) bool {
	for _, needle := range []string{"content-encoding", "content encoding"} {
		offset := 0
		for {
			idx := strings.Index(msg[offset:], needle)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(needle)
			leftOK := start == 0 || (!isEncodingIdentByte(msg[start-1]) && msg[start-1] != '.')
			rightOK := end == len(msg) || (!isEncodingIdentByte(msg[end]) && !(msg[end] == '.' && end+1 < len(msg) && isEncodingIdentByte(msg[end+1])))
			if leftOK && rightOK {
				quoted := (start > 0 && isQuoteByte(msg[start-1])) || (end < len(msg) && isQuoteByte(msg[end]))
				if !precededByNonHeaderNoun(msg[:start]) && (!quoted || hasHeaderContextAround(msg, start, end)) {
					return true
				}
			}
			offset = start + 1
		}
	}
	return false
}

func isClaudeEncodingRejectionMessage(msg string) bool {
	for _, code := range []string{
		"request_body_encoding_unsupported",
		"request_body_encoding_invalid",
		"request_body_encoding_malformed",
	} {
		if hasStandaloneToken(msg, code) {
			return true
		}
	}
	if !containsContentEncodingHeaderMention(msg) {
		return false
	}
	for _, phrase := range []string{
		"unsupported content-encoding",
		"unsupported content encoding",
		"invalid content-encoding",
		"invalid content encoding",
		"unknown content-encoding",
		"unknown content encoding",
		"bad content-encoding",
		"bad content encoding",
		"malformed content-encoding",
		"malformed content encoding",
		"unrecognized content-encoding",
		"unrecognized content encoding",
		"disallowed content-encoding",
		"disallowed content encoding",
		"unsupported",
		"not supported",
		"not accepted",
		"not allowed",
		"unrecognized",
		"unknown encoding",
		"invalid encoding",
		"invalid header",
		"failed to decode",
		"failed to decompress",
		"cannot decode",
		"cannot decompress",
		"decompression",
		"corrupt",
		"malformed",
		"rejected",
	} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

func isClaudeEncodingRejectionBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if ojson.ValidBytes(trimmed) {
		errType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(trimmed, "error.type").String()))
		errCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(trimmed, "error.code").String()))
		errMsg := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(trimmed, "error.message").String()))
		if errType == "" {
			topType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(trimmed, "type").String()))
			if topType != "error" {
				errType = topType
			}
		}
		if errCode == "" {
			errCode = strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(trimmed, "code").String()))
		}
		if errMsg == "" {
			errMsg = strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(trimmed, "message").String()))
		}
		if strings.HasPrefix(errType, "request_body_encoding_") || strings.HasPrefix(errCode, "request_body_encoding_") {
			return true
		}
		if errMsg == "" {
			return false
		}
		return isClaudeEncodingRejectionMessage(errMsg)
	}
	return isClaudeEncodingRejectionMessage(strings.ToLower(string(trimmed)))
}

// ClaudeRejectedRequestEncoding reports whether resp rejects the request body encoding.
// A 400 qualifies only when its structured error type/code or error message rejects the
// request encoding, so ordinary invalid requests are not uploaded twice; resp.Body stays
// readable for the caller and preserves first-byte TTFT on non-retried 400 responses.
func ClaudeRejectedRequestEncoding(resp *http.Response) bool {
	return claudeRejectedRequestEncoding(resp, time.Now)
}

func claudeRejectedRequestEncoding(resp *http.Response, now func() time.Time) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	if resp.StatusCode != http.StatusBadRequest || resp.Body == nil {
		return false
	}
	if now == nil {
		now = time.Now
	}
	// Read beneath the usage tracker so this probe does not commit TTFT for a
	// response the retry may discard, while still capturing the true first-byte
	// timestamp to commit if the response is kept.
	body := &resp.Body
	var tracked *usageTTFTReadCloser
	if tBody, ok := resp.Body.(*usageTTFTReadCloser); ok && tBody != nil {
		tracked = tBody
		body = &tBody.ReadCloser
	}
	if *body == nil {
		return false
	}
	var firstByteAt time.Time
	raw, errRead := io.ReadAll(&firstByteCaptureReader{
		r:           *body,
		now:         now,
		firstByteAt: &firstByteAt,
	})
	if errClose := (*body).Close(); errClose != nil {
		log.Errorf("claude request gzip: close rejection body error: %v", errClose)
	}
	if errRead != nil {
		*body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), errReader{errRead}))
		tracked.commitAt(firstByteAt)
		return false
	}
	*body = io.NopCloser(bytes.NewReader(raw))
	decoded, errDecode := DecodeResponseBody(io.NopCloser(bytes.NewReader(raw)), resp.Header)
	if errDecode != nil {
		tracked.commitAt(firstByteAt)
		return false
	}
	defer func() {
		if errClose := decoded.Close(); errClose != nil {
			log.Errorf("claude request gzip: close decoded rejection body error: %v", errClose)
		}
	}()
	message, errDecodedRead := io.ReadAll(decoded)
	if errDecodedRead != nil {
		tracked.commitAt(firstByteAt)
		return false
	}
	if isClaudeEncodingRejectionBody(message) {
		return true
	}
	tracked.commitAt(firstByteAt)
	return false
}
