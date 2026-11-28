package executor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	mistralDefaultBaseURL = "https://api.mistral.ai"
	mistralChatEndpoint   = "/v1/chat/completions"
)

type MistralExecutor struct {
	provider string
	cfg      *config.Config
}

func NewMistralExecutor(cfg *config.Config) *MistralExecutor {
	return &MistralExecutor{provider: "mistral", cfg: cfg}
}

func (e *MistralExecutor) Identifier() string { return e.provider }

func (e *MistralExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("mistral executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	apiKey := mistralAPIKey(auth)
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs)
	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

func (e *MistralExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	baseModel = resolveMistralModelName(e.cfg, auth, baseModel)

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	apiKey := mistralAPIKey(auth)
	if apiKey == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "mistral: missing API key"}
		return
	}

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")
	vibeWire := isMistralVibeWire(auth)
	translated := sdktranslator.TranslateRequest(from, to, baseModel, bytes.Clone(req.Payload), vibeWire)

	var vibeSessionID string
	if vibeWire {
		var buildErr error
		translated, vibeSessionID, buildErr = buildMistralVibeRequestBody(baseModel, translated, req.Payload)
		if buildErr != nil {
			return resp, buildErr
		}
	} else {
		translated = stripMistralUnsupportedFields(translated)
		translated = normalizeMistralReasoningEffort(baseModel, translated)
	}

	url := e.resolveBaseURL(auth) + mistralChatEndpoint
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(translated))
	if err != nil {
		return resp, err
	}
	if vibeWire {
		applyMistralVibeHeaders(httpReq, apiKey, vibeSessionID)
	} else {
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      translated,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("mistral executor: close response body error: %v", errClose)
		}
	}()

	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, _ := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		err = statusErr{code: httpResp.StatusCode, msg: string(b)}
		return resp, err
	}
	var body []byte
	if vibeWire {
		rawStream, readErr := io.ReadAll(httpResp.Body)
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			return resp, readErr
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, rawStream)
		body, err = aggregateMistralVibeSSE(bytes.NewReader(rawStream))
		if err != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			return resp, err
		}
	} else {
		body, err = io.ReadAll(httpResp.Body)
		if err != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			return resp, err
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, body)
		body = normalizeMistralArrayContent(body, false)
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	reporter.EnsurePublished(ctx)

	var param any
	out := sdktranslator.TranslateNonStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, body, &param)
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

func (e *MistralExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	baseModel = resolveMistralModelName(e.cfg, auth, baseModel)

	reporter := helps.NewUsageReporter(ctx, e.Identifier(), baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	apiKey := mistralAPIKey(auth)
	if apiKey == "" {
		err = statusErr{code: http.StatusUnauthorized, msg: "mistral: missing API key"}
		return nil, err
	}

	from := opts.SourceFormat
	to := sdktranslator.FromString("openai")
	vibeWire := isMistralVibeWire(auth)
	translated := sdktranslator.TranslateRequest(from, to, baseModel, bytes.Clone(req.Payload), true)

	var vibeSessionID string
	if vibeWire {
		var buildErr error
		translated, vibeSessionID, buildErr = buildMistralVibeRequestBody(baseModel, translated, req.Payload)
		if buildErr != nil {
			return nil, buildErr
		}
	} else {
		translated = stripMistralUnsupportedFields(translated)
		translated = normalizeMistralReasoningEffort(baseModel, translated)
	}

	url := e.resolveBaseURL(auth) + mistralChatEndpoint
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(translated))
	if err != nil {
		return nil, err
	}
	if vibeWire {
		applyMistralVibeHeaders(httpReq, apiKey, vibeSessionID)
	} else {
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, attrs)

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      translated,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}

	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, _ := io.ReadAll(httpResp.Body)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("mistral executor: close response body error: %v", errClose)
		}
		err = statusErr{code: httpResp.StatusCode, msg: string(b)}
		return nil, err
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		defer func() {
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("mistral executor: close response body error: %v", errClose)
			}
		}()

		scanner := bufio.NewScanner(httpResp.Body)
		scanner.Buffer(nil, 52_428_800)
		var param any
		for scanner.Scan() {
			line := scanner.Bytes()
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				continue
			}
			helps.AppendAPIResponseChunk(ctx, e.cfg, trimmed)
			normalized := normalizeMistralStreamLine(trimmed)
			if detail, ok := helps.ParseOpenAIStreamUsage(trimmed); ok {
				reporter.Publish(ctx, detail)
			}
			chunks := sdktranslator.TranslateStream(ctx, to, from, req.Model, opts.OriginalRequest, translated, bytes.Clone(normalized), &param)
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					return
				}
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
			reporter.PublishFailure(ctx, errScan)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
			return
		}
		reporter.EnsurePublished(ctx)
	}()

	return &cliproxyexecutor.StreamResult{
		Headers: httpResp.Header.Clone(),
		Chunks:  out,
	}, nil
}

func (e *MistralExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("mistral executor: refresh called")
	return auth, nil
}

func (e *MistralExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, fmt.Errorf("mistral: count tokens not supported")
}

func (e *MistralExecutor) resolveBaseURL(auth *cliproxyauth.Auth) string {
	if auth != nil && auth.Attributes != nil {
		if baseURL := strings.TrimSpace(auth.Attributes["base_url"]); baseURL != "" {
			baseURL = strings.TrimSuffix(baseURL, "/")
			baseURL = strings.TrimSuffix(baseURL, "/v1")
			return baseURL
		}
	}
	return mistralDefaultBaseURL
}

func mistralAPIKey(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes["api_key"])
}

func resolveMistralModelName(cfg *config.Config, auth *cliproxyauth.Auth, model string) string {
	if cfg == nil || auth == nil {
		return model
	}
	apiKey := mistralAPIKey(auth)
	for _, key := range cfg.MistralKey {
		if key.APIKey != apiKey {
			continue
		}
		for _, m := range key.Models {
			if m.Alias == model {
				return m.Name
			}
		}
	}
	return model
}

func stripMistralUnsupportedFields(payload []byte) []byte {
	paths := []string{"reasoning", "reasoningSummary", "include", "verbosity", "interleaved", "thinking", "stream_options"}
	for _, path := range paths {
		if updated, err := sjson.DeleteBytes(payload, path); err == nil {
			payload = updated
		}
	}

	messages := gjson.GetBytes(payload, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return payload
	}

	for idx, msg := range messages.Array() {
		if strings.TrimSpace(msg.Get("role").String()) == "assistant" {
			path := "messages." + strconv.Itoa(idx) + ".reasoning_content"
			if updated, err := sjson.DeleteBytes(payload, path); err == nil {
				payload = updated
			}
		}
	}

	messages = gjson.GetBytes(payload, "messages")
	if messages.Exists() && messages.IsArray() {
		msgArray := messages.Array()
		kept := make([]string, 0, len(msgArray))
		dropped := 0
		for _, msg := range msgArray {
			if shouldDropEmptyAssistantMessage(msg) {
				dropped++
				continue
			}
			kept = append(kept, msg.Raw)
		}
		if dropped > 0 {
			rawMessages := []byte("[" + strings.Join(kept, ",") + "]")
			if next, err := sjson.SetRawBytes(payload, "messages", rawMessages); err == nil {
				payload = next
			}
			log.WithField("dropped_assistant_messages", dropped).Debug("mistral executor: dropped empty assistant messages")
		}
	}
	return payload
}

func shouldDropEmptyAssistantMessage(msg gjson.Result) bool {
	role := strings.TrimSpace(msg.Get("role").String())
	if role != "assistant" {
		return false
	}
	if msg.Get("tool_calls").Exists() && len(msg.Get("tool_calls").Array()) > 0 {
		return false
	}
	content := strings.TrimSpace(msg.Get("content").String())
	return content == ""
}

// normalizeMistralArrayContent rewrites Mistral's array-shaped content into the
// flat shape expected by OpenAI-compatible translators. Mistral returns
// `content` as an array of parts, for example:
//
//	{"type":"thinking","thinking":[{"type":"text","text":"..."}],"closed":true}
//	{"type":"text","text":"..."}
//
// Downstream translators expect a string `content`, so thinking parts are moved
// to `reasoning_content` and text parts are joined into `content`. Without this
// the raw array leaks into the assistant output.
func normalizeMistralArrayContent(payload []byte, stream bool) []byte {
	choices := gjson.GetBytes(payload, "choices")
	if !choices.Exists() || !choices.IsArray() {
		return payload
	}
	container := "message"
	if stream {
		container = "delta"
	}
	updated := payload
	for idx, choice := range choices.Array() {
		base := "choices." + strconv.Itoa(idx) + "." + container
		content := choice.Get(container + ".content")
		if !content.Exists() || !content.IsArray() {
			continue
		}
		var text strings.Builder
		var reasoning strings.Builder
		for _, part := range content.Array() {
			switch strings.TrimSpace(part.Get("type").String()) {
			case "thinking":
				for _, thought := range part.Get("thinking").Array() {
					reasoning.WriteString(thought.Get("text").String())
				}
			case "text":
				text.WriteString(part.Get("text").String())
			}
		}
		if next, err := sjson.SetBytes(updated, base+".content", text.String()); err == nil {
			updated = next
		}
		if reasoning.Len() > 0 {
			existing := gjson.GetBytes(updated, base+".reasoning_content").String()
			if next, err := sjson.SetBytes(updated, base+".reasoning_content", existing+reasoning.String()); err == nil {
				updated = next
			}
		}
	}
	return updated
}

// normalizeMistralStreamLine applies normalizeMistralArrayContent to a single
// SSE `data:` line, leaving non-JSON lines untouched.
func normalizeMistralStreamLine(line []byte) []byte {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return line
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	if len(payload) == 0 || payload[0] != '{' {
		return line
	}
	normalized := normalizeMistralArrayContent(payload, true)
	if bytes.Equal(normalized, payload) {
		return line
	}
	out := make([]byte, 0, len(normalized)+len("data: "))
	out = append(out, "data: "...)
	out = append(out, normalized...)
	return out
}
