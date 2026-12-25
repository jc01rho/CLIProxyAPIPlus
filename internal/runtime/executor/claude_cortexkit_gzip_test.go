package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const cortexGzipOKBody = `{"id":"msg_gzip","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`

type cortexGzipReply struct {
	status int
	header http.Header
	body   string
}

func cortexGzipOKReply() cortexGzipReply {
	return cortexGzipReply{
		status: http.StatusOK,
		header: http.Header{
			"Content-Type": {"application/json"},
			"Request-Id":   {"req_011CTestOk000000000001"},
		},
		body: cortexGzipOKBody,
	}
}

type cortexGzipCapture struct {
	host          string
	encoding      string
	body          []byte
	headers       http.Header
	contentLength int64
}

type cortexGzipTransport struct {
	mu      sync.Mutex
	replies []cortexGzipReply
	sends   []cortexGzipCapture
}

func (rt *cortexGzipTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, errRead := io.ReadAll(req.Body)
	if errRead != nil {
		return nil, errRead
	}
	rt.mu.Lock()
	rt.sends = append(rt.sends, cortexGzipCapture{
		host:          req.URL.Host,
		encoding:      helps.HeaderValueCaseInsensitive(req.Header, "Content-Encoding"),
		body:          raw,
		headers:       req.Header.Clone(),
		contentLength: req.ContentLength,
	})
	reply := cortexGzipOKReply()
	if len(rt.replies) > 0 {
		reply = rt.replies[0]
		rt.replies = rt.replies[1:]
	}
	rt.mu.Unlock()
	header := reply.header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{
		StatusCode: reply.status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(reply.body)),
		Request:    req,
	}, nil
}

func (rt *cortexGzipTransport) snapshot() []cortexGzipCapture {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]cortexGzipCapture(nil), rt.sends...)
}

func cortexGzipPayload(t *testing.T, prompt string) []byte {
	t.Helper()
	payload, errMarshal := json.Marshal(map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 64,
		"messages":   []any{map[string]any{"role": "user", "content": prompt}},
	})
	if errMarshal != nil {
		t.Fatalf("marshal request payload: %v", errMarshal)
	}
	return payload
}

func runCortexGzipRequest(t *testing.T, gzipEnabled bool, transport http.RoundTripper, payload []byte) error {
	t.Helper()
	cfg := &config.Config{}
	cfg.Claude.RequestGzip = &gzipEnabled
	auth := &cliproxyauth.Auth{
		ID:         "cortex-gzip-oauth",
		Provider:   "claude",
		Metadata:   claudeOAuthTestMetadata(),
		Attributes: map[string]string{"api_key": "sk-ant-oat-cortex-gzip"},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
	_, errExecute := NewClaudeExecutor(cfg).Execute(
		ctx,
		auth,
		cliproxyexecutor.Request{Model: "claude-opus-5", Payload: payload},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude},
	)
	return errExecute
}

func cortexGunzip(t *testing.T, body []byte) []byte {
	t.Helper()
	reader, errReader := gzip.NewReader(bytes.NewReader(body))
	if errReader != nil {
		t.Fatalf("gzip.NewReader: %v", errReader)
	}
	plain, errRead := io.ReadAll(reader)
	if errRead != nil {
		t.Fatalf("read gzip body: %v", errRead)
	}
	if errClose := reader.Close(); errClose != nil {
		t.Fatalf("close gzip reader: %v", errClose)
	}
	return plain
}

func cortexCCH(t *testing.T, body []byte) string {
	t.Helper()
	offset, ok := claudeBillingCCHDigitsOffset(body)
	if !ok {
		t.Fatalf("body has no billing CCH: %q", body)
	}
	return string(body[offset : offset+claudeCCHLength])
}

func cortexResetCCH(t *testing.T, body []byte) []byte {
	t.Helper()
	offset, ok := claudeBillingCCHDigitsOffset(body)
	if !ok {
		t.Fatalf("body has no billing CCH: %q", body)
	}
	reset := bytes.Clone(body)
	copy(reset[offset:offset+claudeCCHLength], claudeCCHZero)
	return reset
}

func cortexCheckPadding(t *testing.T, padding []byte) {
	t.Helper()
	if len(padding) == 0 || padding[0] != '\n' {
		t.Fatalf("padding = %q, want a leading newline", padding)
	}
	if len(padding)-1 > 256 {
		t.Fatalf("padding length = %d, want at most 256 spaces and tabs", len(padding)-1)
	}
	for _, b := range padding[1:] {
		if b != ' ' && b != '\t' {
			t.Fatalf("padding = %q, want only spaces and tabs after the newline", padding)
		}
	}
}

func cortexSplitPadding(t *testing.T, plain []byte) (body, padding []byte) {
	t.Helper()
	end := bytes.LastIndexByte(plain, '}')
	if end < 0 {
		t.Fatalf("body has no closing JSON brace: %q", plain)
	}
	return plain[:end+1], plain[end+1:]
}

func cortexJSONEqual(t *testing.T, left, right []byte) {
	t.Helper()
	var leftValue, rightValue any
	if errUnmarshal := json.Unmarshal(left, &leftValue); errUnmarshal != nil {
		t.Fatalf("unmarshal left JSON: %v", errUnmarshal)
	}
	if errUnmarshal := json.Unmarshal(right, &rightValue); errUnmarshal != nil {
		t.Fatalf("unmarshal right JSON: %v", errUnmarshal)
	}
	if !reflect.DeepEqual(leftValue, rightValue) {
		t.Fatalf("JSON bodies differ")
	}
}

func TestCortexkitRequestGzip_UTF16Threshold(t *testing.T) {
	if helps.ClaudeRequestGzipMinChars != 4096 {
		t.Fatalf("ClaudeRequestGzipMinChars = %d, want 4096", helps.ClaudeRequestGzipMinChars)
	}
	target, errParse := url.Parse("https://api.anthropic.com/v1/messages?beta=true")
	if errParse != nil {
		t.Fatalf("parse target URL: %v", errParse)
	}
	cases := []struct {
		name       string
		body       string
		wantGzip   bool
		wantReason string
	}{
		{
			name:       "below the limit",
			body:       strings.Repeat("a", helps.ClaudeRequestGzipMinChars-1),
			wantReason: helps.ClaudeRequestGzipSkipSize,
		},
		{
			name:     "at the limit",
			body:     strings.Repeat("a", helps.ClaudeRequestGzipMinChars),
			wantGzip: true,
		},
		{
			name:       "surrogate pairs below the limit",
			body:       strings.Repeat("😀", 2047) + "a",
			wantReason: helps.ClaudeRequestGzipSkipSize,
		},
		{
			name:     "surrogate pairs at the limit",
			body:     strings.Repeat("😀", 2048),
			wantGzip: true,
		},
		{
			name:     "multibyte BMP characters at the limit",
			body:     strings.Repeat("가", helps.ClaudeRequestGzipMinChars),
			wantGzip: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotGzip, gotReason := helps.DecideClaudeRequestGzip(true, target, []byte(tc.body), false)
			if gotGzip != tc.wantGzip || gotReason != tc.wantReason {
				t.Fatalf("DecideClaudeRequestGzip(%d bytes) = (%v, %q), want (%v, %q)", len(tc.body), gotGzip, gotReason, tc.wantGzip, tc.wantReason)
			}
		})
	}
}

func TestCortexkitRequestGzip_PaddingFromRandomSource(t *testing.T) {
	values := []float64{0.9999, 0.1, 0.9}
	draw := 0
	random := func() float64 {
		value := values[len(values)-1]
		if draw < len(values) {
			value = values[draw]
		}
		draw++
		return value
	}
	got := string(helps.ClaudeRequestGzipPadding(random))
	want := "\n " + strings.Repeat("\t", 255)
	if got != want {
		t.Fatalf("ClaudeRequestGzipPadding = %q, want %q", got, want)
	}

	zero := string(helps.ClaudeRequestGzipPadding(func() float64 { return 0 }))
	if zero != "\n" {
		t.Fatalf("zero-length padding = %q, want newline only", zero)
	}

	unsigned := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}]}`)
	compressed, errEncode := helps.EncodeClaudeRequestGzip(unsigned, func() float64 { return 0 })
	if errEncode != nil {
		t.Fatalf("EncodeClaudeRequestGzip: %v", errEncode)
	}
	if len(compressed) < 10 || compressed[0] != 0x1f || compressed[1] != 0x8b || compressed[2] != 0x08 {
		t.Fatalf("gzip header = %x, want 1f8b08", compressed[:len(compressed)])
	}
	if compressed[9] != 0xff {
		t.Fatalf("gzip OS byte = %#x, want 0xff", compressed[9])
	}
	plain := cortexGunzip(t, compressed)
	if wantPlain := string(unsigned) + "\n"; string(plain) != wantPlain {
		t.Fatalf("gzip plain = %q, want the unsigned body plus newline padding", plain)
	}
}

func TestCortexkitRequestGzip_CCHResetAndWireBody(t *testing.T) {
	helps.ResetClaudeRequestGzipLatchForTest()
	t.Cleanup(helps.ResetClaudeRequestGzipLatchForTest)

	signedInput := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"Summarise the README."}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.302.abc; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"` + strings.Repeat("x", 20000) + `"}],"max_tokens":32000,"stream":true}`)
	signed, errSign := signAnthropicMessagesBody(signedInput)
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody: %v", errSign)
	}
	if got := cortexCCH(t, signed); got == claudeCCHZero {
		t.Fatalf("signed body CCH = %q, want a real signature", got)
	}
	unsigned := cortexResetCCH(t, signed)
	if bytes.Equal(unsigned, signed) {
		t.Fatal("resetting CCH did not change the signed body")
	}
	if got := cortexCCH(t, unsigned); got != claudeCCHZero {
		t.Fatalf("reset CCH = %q, want %q", got, claudeCCHZero)
	}

	compressed, errEncode := helps.EncodeClaudeRequestGzip(unsigned, func() float64 { return 0.9999 })
	if errEncode != nil {
		t.Fatalf("EncodeClaudeRequestGzip: %v", errEncode)
	}
	if compressed[9] != 0xff {
		t.Fatalf("gzip OS byte = %#x, want 0xff", compressed[9])
	}
	plain := cortexGunzip(t, compressed)
	if !bytes.HasPrefix(plain, unsigned) {
		t.Fatal("gzip plain does not start with the cch-reset unsigned body")
	}
	padding := plain[len(unsigned):]
	cortexCheckPadding(t, padding)
	if len(padding) != 257 {
		t.Fatalf("padding length = %d, want 257 bytes (newline plus 256 tabs)", len(padding))
	}
	var plainValue, unsignedValue any
	if errUnmarshal := json.Unmarshal(plain, &plainValue); errUnmarshal != nil {
		t.Fatalf("padded plain is not JSON: %v", errUnmarshal)
	}
	if errUnmarshal := json.Unmarshal(unsigned, &unsignedValue); errUnmarshal != nil {
		t.Fatalf("unsigned body is not JSON: %v", errUnmarshal)
	}
	if !reflect.DeepEqual(plainValue, unsignedValue) {
		t.Fatal("padding changed the parsed JSON body")
	}

	transport := &cortexGzipTransport{}
	payload := cortexGzipPayload(t, strings.Repeat("x", 20000))
	if errExecute := runCortexGzipRequest(t, true, transport, payload); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	sends := transport.snapshot()
	if len(sends) != 1 {
		t.Fatalf("sends = %d, want 1", len(sends))
	}
	send := sends[0]
	if send.host != "api.anthropic.com" {
		t.Fatalf("host = %q, want api.anthropic.com", send.host)
	}
	if send.encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", send.encoding)
	}
	if send.contentLength != int64(len(send.body)) {
		t.Fatalf("ContentLength = %d, want compressed body length %d", send.contentLength, len(send.body))
	}
	if len(send.body) < 10 || send.body[0] != 0x1f || send.body[1] != 0x8b || send.body[2] != 0x08 {
		t.Fatalf("gzip header = %x, want 1f8b08", send.body[:len(send.body)])
	}
	if send.body[9] != 0xff {
		t.Fatalf("gzip OS byte = %#x, want 0xff", send.body[9])
	}
	wirePlain := cortexGunzip(t, send.body)
	if len(send.body) >= len(wirePlain)/4 {
		t.Fatalf("compressed body = %d bytes, want less than a quarter of %d", len(send.body), len(wirePlain))
	}
	trimmed, wirePadding := cortexSplitPadding(t, wirePlain)
	cortexCheckPadding(t, wirePadding)
	if got := cortexCCH(t, trimmed); got != claudeCCHZero {
		t.Fatalf("wire body CCH = %q, want %q", got, claudeCCHZero)
	}
	cortexJSONEqual(t, wirePlain, trimmed)
}

func TestCortexkitRequestGzip_RejectedBodyResendsIdentityAndLatches(t *testing.T) {
	rejections := []struct {
		name  string
		reply cortexGzipReply
	}{
		{
			name:  "400 without request-id or cf-ray",
			reply: cortexGzipReply{status: http.StatusBadRequest, body: "Bad Request"},
		},
		{
			name:  "403 without request-id or cf-ray",
			reply: cortexGzipReply{status: http.StatusForbidden, body: "Forbidden"},
		},
		{
			name: "415 with a non-Anthropic request-id",
			reply: cortexGzipReply{
				status: http.StatusUnsupportedMediaType,
				header: http.Header{"Request-Id": {"proxy-123"}},
				body:   "Unsupported Media Type",
			},
		},
		{
			name: "400 from Anthropic: request body is not valid JSON",
			reply: cortexGzipReply{
				status: http.StatusBadRequest,
				header: http.Header{"Request-Id": {"req_011CTestBadJson00000001"}},
				body:   `{"type":"error","error":{"type":"invalid_request_error","message":"The request body is not valid JSON: expected value"}}`,
			},
		},
		{
			name: "400 behind Cloudflare: bad_json reason",
			reply: cortexGzipReply{
				status: http.StatusBadRequest,
				header: http.Header{"Cf-Ray": {"8f00000000000000-LHR"}},
				body:   `{"reason":"bad_json","error":"bad json: invalid character '\\x1f' looking for value"}`,
			},
		},
		{
			name: "400 behind Cloudflare: plain bad json text",
			reply: cortexGzipReply{
				status: http.StatusBadRequest,
				header: http.Header{"Cf-Ray": {"8f00000000000000-LHR"}},
				body:   "bad json: unexpected EOF\n",
			},
		},
	}
	for _, rejection := range rejections {
		t.Run(rejection.name, func(t *testing.T) {
			helps.ResetClaudeRequestGzipLatchForTest()
			t.Cleanup(helps.ResetClaudeRequestGzipLatchForTest)

			payload := cortexGzipPayload(t, strings.Repeat("x", 20000))
			transport := &cortexGzipTransport{replies: []cortexGzipReply{rejection.reply, cortexGzipOKReply()}}
			if errExecute := runCortexGzipRequest(t, true, transport, payload); errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			sends := transport.snapshot()
			if len(sends) != 2 {
				t.Fatalf("sends = %d, want gzip send then identity resend", len(sends))
			}
			first, resend := sends[0], sends[1]
			if first.encoding != "gzip" {
				t.Fatalf("first Content-Encoding = %q, want gzip", first.encoding)
			}
			if resend.encoding != "" {
				t.Fatalf("resend Content-Encoding = %q, want none", resend.encoding)
			}
			if len(first.body) < 10 || first.body[0] != 0x1f || first.body[1] != 0x8b || first.body[2] != 0x08 {
				t.Fatalf("first gzip header = %x, want 1f8b08", first.body[:len(first.body)])
			}
			plain := cortexGunzip(t, first.body)
			unsigned := cortexResetCCH(t, resend.body)
			if got := cortexCCH(t, unsigned); got != claudeCCHZero {
				t.Fatalf("resend reset CCH = %q, want %q", got, claudeCCHZero)
			}
			if !bytes.HasPrefix(plain, unsigned) {
				t.Fatal("gzip body does not start with the cch-reset resend body")
			}
			cortexCheckPadding(t, plain[len(unsigned):])
			if got := cortexCCH(t, resend.body); got == claudeCCHZero {
				t.Fatalf("resend CCH = %q, want the signed identity body", got)
			}
			cortexJSONEqual(t, plain, unsigned)

			firstID := helps.HeaderValueCaseInsensitive(first.headers, "x-client-request-id")
			resendID := helps.HeaderValueCaseInsensitive(resend.headers, "x-client-request-id")
			if firstID == "" || resendID != firstID {
				t.Fatalf("x-client-request-id first = %q, resend = %q, want the same non-empty request id", firstID, resendID)
			}
			for name, send := range map[string]cortexGzipCapture{"first": first, "resend": resend} {
				if got := helps.HeaderValueCaseInsensitive(send.headers, "x-stainless-retry-count"); got != "0" {
					t.Fatalf("%s x-stainless-retry-count = %q, want 0", name, got)
				}
			}
			if !helps.ClaudeRequestGzipLatched() {
				t.Fatal("gzip not latched off after rejection")
			}

			after := &cortexGzipTransport{}
			if errExecute := runCortexGzipRequest(t, true, after, payload); errExecute != nil {
				t.Fatalf("Execute() after latch error = %v", errExecute)
			}
			afterSends := after.snapshot()
			if len(afterSends) != 1 {
				t.Fatalf("sends after latch = %d, want 1", len(afterSends))
			}
			if afterSends[0].encoding != "" {
				t.Fatalf("send after latch Content-Encoding = %q, want none", afterSends[0].encoding)
			}
			if got := cortexCCH(t, afterSends[0].body); got == claudeCCHZero {
				t.Fatalf("send after latch CCH = %q, want the signed identity body", got)
			}
		})
	}
}

func TestCortexkitRequestGzip_Ordinary400PassedThroughWithoutResendOrLatch(t *testing.T) {
	helps.ResetClaudeRequestGzipLatchForTest()
	t.Cleanup(helps.ResetClaudeRequestGzipLatchForTest)

	reply := cortexGzipReply{
		status: http.StatusBadRequest,
		header: http.Header{"Request-Id": {"req_011CTestOrdinary0000001"}},
		body:   `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: must be at most 128000"}}`,
	}
	transport := &cortexGzipTransport{replies: []cortexGzipReply{reply}}
	errExecute := runCortexGzipRequest(t, true, transport, cortexGzipPayload(t, strings.Repeat("x", 20000)))
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want upstream 400")
	}
	var statusErr interface{ StatusCode() int }
	if !errors.As(errExecute, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error = %v, want status 400", errExecute)
	}
	if errExecute.Error() != reply.body {
		t.Fatalf("error body = %q, want %q", errExecute.Error(), reply.body)
	}
	sends := transport.snapshot()
	if len(sends) != 1 {
		t.Fatalf("sends = %d, want 1 without resend", len(sends))
	}
	if sends[0].encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", sends[0].encoding)
	}
	if helps.ClaudeRequestGzipLatched() {
		t.Fatal("ordinary API 400 latched gzip off")
	}
}

func TestCortexkitRequestGzip_Cloudflare403WithoutParseErrorIsNotRejection(t *testing.T) {
	helps.ResetClaudeRequestGzipLatchForTest()
	t.Cleanup(helps.ResetClaudeRequestGzipLatchForTest)

	headers := http.Header{"Cf-Ray": {"8f00000000000000-LHR"}}
	if got := helps.ClassifyClaudeGzipRejection(http.StatusForbidden, headers, []byte("blocked")); got != "" {
		t.Fatalf("ClassifyClaudeGzipRejection = %q, want no gzip rejection", got)
	}

	transport := &cortexGzipTransport{replies: []cortexGzipReply{{status: http.StatusForbidden, header: headers, body: "blocked"}}}
	errExecute := runCortexGzipRequest(t, true, transport, cortexGzipPayload(t, strings.Repeat("x", 20000)))
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want upstream 403")
	}
	var statusErr interface{ StatusCode() int }
	if !errors.As(errExecute, &statusErr) || statusErr.StatusCode() != http.StatusForbidden {
		t.Fatalf("error = %v, want status 403", errExecute)
	}
	if errExecute.Error() != "blocked" {
		t.Fatalf("error body = %q, want %q", errExecute.Error(), "blocked")
	}
	sends := transport.snapshot()
	if len(sends) != 1 {
		t.Fatalf("sends = %d, want 1 without resend", len(sends))
	}
	if sends[0].encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", sends[0].encoding)
	}
	if helps.ClaudeRequestGzipLatched() {
		t.Fatal("Cloudflare 403 without a JSON parse error latched gzip off")
	}
}

func TestCortexkitRequestGzip_RejectedResendStaysLatched(t *testing.T) {
	helps.ResetClaudeRequestGzipLatchForTest()
	t.Cleanup(helps.ResetClaudeRequestGzipLatchForTest)

	reject := cortexGzipReply{status: http.StatusBadRequest, body: "Bad Request"}
	transport := &cortexGzipTransport{replies: []cortexGzipReply{reject, reject}}
	errExecute := runCortexGzipRequest(t, true, transport, cortexGzipPayload(t, strings.Repeat("x", 20000)))
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want rejected resend status 400")
	}
	var statusErr interface{ StatusCode() int }
	if !errors.As(errExecute, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error = %v, want status 400", errExecute)
	}
	sends := transport.snapshot()
	if len(sends) != 2 {
		t.Fatalf("sends = %d, want gzip send then identity resend", len(sends))
	}
	if sends[0].encoding != "gzip" || sends[1].encoding != "" {
		t.Fatalf("encodings = [%q, %q], want [gzip, \"\"]", sends[0].encoding, sends[1].encoding)
	}
	if !helps.ClaudeRequestGzipLatched() {
		t.Fatal("rejected resend did not keep gzip latched off")
	}
}
