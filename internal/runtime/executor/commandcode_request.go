// commandcode_request.go converts a normalized OpenAI chat-completions payload
// into the CommandCode /v1/generate wire envelope of command-code@1.96.2.
// The payload is parsed once into typed values at this boundary; conversion
// never passes map[string]any across it, and unsupported shapes fail instead
// of being silently flattened.

package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/tidwall/gjson"
)

const (
	// commandCodeDefaultMaxTokens mirrors the npm default output token limit (64e3).
	commandCodeDefaultMaxTokens = 64000
	// commandCodeMaxTokensLimit is the largest params.max_tokens /v1/generate accepts;
	// a bigger value is rejected with BAD_REQUEST ("Too big: expected number to be <=200000").
	commandCodeMaxTokensLimit = 200000
	commandCodePermissionMode = "standard"
	// commandCodeMode mirrors the run mode the CLI sends on the /v1/generate
	// wire (opencodex and the installed CLI both send "agent").
	commandCodeMode = "agent"
	// commandCodeFallbackWorkingDir is the last-resort workspace path when the
	// process working directory cannot be determined.
	commandCodeFallbackWorkingDir = "/home/user/workspace"
	// commandCodeMaxCallIDLen is the upstream CommandCode limit on tool-call/
	// tool-result "toolCallId" wire field length. IDs longer than this are
	// rejected by CommandCode with "input[N].call_id ... must be <= 64".
	commandCodeMaxCallIDLen = 64
)

// commandCodeNormalizeCallID returns id unchanged when it already fits the
// upstream CommandCode call-id length limit. Longer IDs are replaced with a
// deterministic 64-char lowercase hex sha256 digest of the original value, so
// the same raw ID always normalizes to the same wire value independently at
// every call site — no shared remap table is needed to keep an assistant
// tool-call and its paired tool-result message consistent on the wire.
// Empty IDs are returned unchanged; callers validate emptiness separately.
func commandCodeNormalizeCallID(id string) string {
	if len(id) <= commandCodeMaxCallIDLen {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

// --- OpenAI input types ---

type commandCodeOpenAIRequest struct {
	Model           string                     `json:"model"`
	Messages        []commandCodeOpenAIMessage `json:"messages"`
	Tools           []commandCodeOpenAITool    `json:"tools"`
	MaxTokens       int64                      `json:"max_tokens"`
	Temperature     *float64                   `json:"temperature"`
	ReasoningEffort string                     `json:"reasoning_effort"`
}

type commandCodeOpenAIMessage struct {
	Role       string                      `json:"role"`
	Content    json.RawMessage             `json:"content"`
	ToolCalls  []commandCodeOpenAIToolCall `json:"tool_calls"`
	ToolCallID string                      `json:"tool_call_id"`
	// ReasoningContent is the reasoning returned with an earlier assistant turn;
	// reasoning models reject a replayed history that omits it.
	ReasoningContent string `json:"reasoning_content"`
}

type commandCodeOpenAIContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

type commandCodeOpenAIToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type commandCodeOpenAITool struct {
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// --- CommandCode wire types ---

// commandCodeWireContentBlock is the sealed union of typed content blocks the
// CommandCode wire accepts: text, reasoning, image, tool-call, tool-result.
type commandCodeWireContentBlock interface{ commandCodeWireBlock() }

// commandCodeWireTextBlock carries both "text" and "reasoning" blocks.
type commandCodeWireTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type commandCodeWireImageBlock struct {
	Type     string `json:"type"`
	Image    string `json:"image"`
	MimeType string `json:"mimeType"`
}

type commandCodeWireToolCallBlock struct {
	Type       string          `json:"type"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Input      json.RawMessage `json:"input"`
}

type commandCodeWireToolResultBlock struct {
	Type       string                    `json:"type"`
	ToolCallID string                    `json:"toolCallId"`
	ToolName   string                    `json:"toolName"`
	Output     commandCodeWireToolOutput `json:"output"`
}

type commandCodeWireToolOutput struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

func (commandCodeWireTextBlock) commandCodeWireBlock()       {}
func (commandCodeWireImageBlock) commandCodeWireBlock()      {}
func (commandCodeWireToolCallBlock) commandCodeWireBlock()   {}
func (commandCodeWireToolResultBlock) commandCodeWireBlock() {}

type commandCodeWireMessage struct {
	Role    string                        `json:"role"`
	Content []commandCodeWireContentBlock `json:"content"`
}

type commandCodeWireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type commandCodeWireParams struct {
	Model           string                   `json:"model"`
	Messages        []commandCodeWireMessage `json:"messages"`
	Tools           []commandCodeWireTool    `json:"tools,omitempty"`
	System          string                   `json:"system,omitempty"`
	MaxTokens       int64                    `json:"max_tokens"`
	Stream          bool                     `json:"stream"`
	Temperature     *float64                 `json:"temperature,omitempty"`
	ReasoningEffort string                   `json:"reasoning_effort,omitempty"`
}

type commandCodeWireConfig struct {
	WorkingDir    string   `json:"workingDir"`
	Date          string   `json:"date"`
	Environment   string   `json:"environment"`
	Structure     []string `json:"structure"`
	IsGitRepo     bool     `json:"isGitRepo"`
	CurrentBranch string   `json:"currentBranch"`
	MainBranch    string   `json:"mainBranch"`
	GitStatus     string   `json:"gitStatus"`
	RecentCommits []string `json:"recentCommits"`
}

type commandCodeWireEnvelope struct {
	Config         commandCodeWireConfig `json:"config"`
	Memory         json.RawMessage       `json:"memory"`
	Taste          json.RawMessage       `json:"taste"`
	Skills         json.RawMessage       `json:"skills"`
	PermissionMode string                `json:"permissionMode"`
	// Mode mirrors the agent run mode the CLI sends on every /v1/generate
	// request; requests without it are flagged as non-CLI traffic by upstream.
	Mode   string                `json:"mode"`
	Params commandCodeWireParams `json:"params"`
}

// commandCodeMaxWorkspaceStructureEntries caps the directory listing sent
// upstream; mirrors opencodex MAX_WORKSPACE_STRUCTURE_ENTRIES behavior.
const commandCodeMaxWorkspaceStructureEntries = 64

// commandCodeWorkspaceConfig mirrors the workspace metadata the official CLI
// reports in config: the real working directory, platform, directory listing,
// and git state. Fixed placeholder values are a non-CLI fingerprint the
// upstream proxy detector keys on.
func commandCodeWorkspaceConfig() commandCodeWireConfig {
	workingDir := ""
	if cwd, err := os.Getwd(); err == nil {
		workingDir = strings.TrimSpace(cwd)
	}
	if workingDir == "" {
		workingDir = commandCodeFallbackWorkingDir
	}
	cfg := commandCodeWireConfig{
		WorkingDir:    workingDir,
		Date:          time.Now().Format("2006-01-02"),
		Environment:   runtime.GOOS,
		Structure:     commandCodeWorkspaceStructure(workingDir),
		IsGitRepo:     false,
		CurrentBranch: "",
		MainBranch:    "",
		GitStatus:     "",
		RecentCommits: []string{},
	}
	if git := commandCodeGitWorkspaceInfo(workingDir); git != nil {
		cfg.IsGitRepo = true
		cfg.CurrentBranch = git.currentBranch
		cfg.MainBranch = git.mainBranch
		cfg.GitStatus = git.status
		cfg.RecentCommits = git.recentCommits
	}
	return cfg
}

func commandCodeWorkspaceStructure(workingDir string) []string {
	if strings.TrimSpace(workingDir) == "" {
		return []string{}
	}
	entries, err := os.ReadDir(workingDir)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, commandCodeMaxWorkspaceStructureEntries)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		out = append(out, name)
		if len(out) >= commandCodeMaxWorkspaceStructureEntries {
			break
		}
	}
	return out
}

type commandCodeGitInfo struct {
	currentBranch string
	mainBranch    string
	status        string
	recentCommits []string
}

func commandCodeGitWorkspaceInfo(workingDir string) *commandCodeGitInfo {
	if strings.TrimSpace(workingDir) == "" {
		return nil
	}
	run := func(args ...string) (string, bool) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workingDir
		out, err := cmd.Output()
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(out)), true
	}
	if _, ok := run("rev-parse", "--git-dir"); !ok {
		return nil
	}
	info := &commandCodeGitInfo{}
	if branch, ok := run("rev-parse", "--abbrev-ref", "HEAD"); ok {
		info.currentBranch = branch
	}
	if main, ok := run("symbolic-ref", "refs/remotes/origin/HEAD"); ok {
		if idx := strings.LastIndex(main, "/"); idx >= 0 {
			info.mainBranch = main[idx+1:]
		}
	}
	if info.mainBranch == "" {
		if main, ok := run("branch", "--show-current"); ok {
			info.mainBranch = main
		}
	}
	if status, ok := run("status", "--porcelain"); ok {
		info.status = status
	}
	if log, ok := run("log", "--oneline", "-5"); ok && log != "" {
		info.recentCommits = strings.Split(log, "\n")
	}
	return info
}

// buildCommandCodePayload constructs the CommandCode envelope from an OpenAI-format payload.
// System/developer messages are extracted into params.system; tools and tool-related
// messages are converted to the typed CommandCode wire shapes.
// logCommandCodeMaxTokensCap reports when the builder lowered a client max_tokens
// to the upstream limit, so oversized senders can be identified.
func logCommandCodeMaxTokensCap(ctx context.Context, model string, openAIPayload []byte) {
	if requested := gjson.GetBytes(openAIPayload, "max_tokens").Int(); requested > commandCodeMaxTokensLimit {
		helps.LogMaxTokensCapped(ctx, "commandcode", model, requested, commandCodeMaxTokensLimit)
	}
}

func buildCommandCodePayload(openAIPayload []byte, model string, stream bool) ([]byte, error) {
	var request commandCodeOpenAIRequest
	if err := json.Unmarshal(openAIPayload, &request); err != nil {
		return nil, fmt.Errorf("commandcode: parse openai payload: %w", err)
	}
	if model == "" {
		model = request.Model
	}

	// Build the tool call ID -> tool name map before converting messages so
	// tool-result blocks can resolve their tool name ("" when unknown, matching npm).
	// Tool calls with an empty function name are dropped from the assistant wire
	// message; their IDs are tracked so the matching tool-result messages are
	// dropped too — otherwise upstream rejects the orphaned result with
	// "No function call found for function call output with call_id ...".
	toolNames := make(map[string]string)
	skippedToolCallIDs := make(map[string]bool)
	for _, msg := range request.Messages {
		for _, call := range msg.ToolCalls {
			if call.ID == "" {
				continue
			}
			if call.Function.Name == "" {
				skippedToolCallIDs[call.ID] = true
				continue
			}
			toolNames[call.ID] = call.Function.Name
		}
	}

	requireAssistantReasoning := commandCodeRequiresAssistantReasoning(model)
	messages := make([]commandCodeWireMessage, 0, len(request.Messages))
	var systemParts []string
	for _, msg := range request.Messages {
		switch msg.Role {
		case "system", "developer":
			text, err := commandCodeTextContent(msg)
			if err != nil {
				return nil, err
			}
			if text != "" {
				systemParts = append(systemParts, text)
			}
		case "user":
			wire, err := commandCodeUserMessage(msg)
			if err != nil {
				return nil, err
			}
			messages = append(messages, wire)
		case "assistant":
			wire, err := commandCodeAssistantMessage(msg, requireAssistantReasoning)
			if err != nil {
				return nil, err
			}
			// A malformed assistant message can end up with no content blocks
			// (e.g. every tool call had an empty name and no text) — skip it
			// rather than sending an empty-content message upstream.
			if len(wire.Content) == 0 {
				continue
			}
			messages = append(messages, wire)
		case "tool":
			if skippedToolCallIDs[msg.ToolCallID] {
				continue
			}
			wire, err := commandCodeToolMessage(msg, toolNames)
			if err != nil {
				return nil, err
			}
			messages = append(messages, wire)
		default:
			return nil, fmt.Errorf("commandcode: unsupported message role %q", msg.Role)
		}
	}

	maxTokens := request.MaxTokens
	if maxTokens == 0 {
		maxTokens = commandCodeDefaultMaxTokens
	}
	if maxTokens > commandCodeMaxTokensLimit {
		maxTokens = commandCodeMaxTokensLimit
	}
	workspace := commandCodeWorkspaceConfig()
	envelope := commandCodeWireEnvelope{
		Config:         workspace,
		PermissionMode: commandCodePermissionMode,
		Mode:           commandCodeMode,
		Params: commandCodeWireParams{
			Model:       model,
			Messages:    messages,
			Tools:       commandCodeConvertTools(request.Tools),
			System:      strings.Join(systemParts, "\n"),
			MaxTokens:   maxTokens,
			Stream:      stream,
			Temperature: request.Temperature,
			// Forward reasoning_effort only when the resolved model documents the
			// requested effort; unsupported values are omitted so the upstream never
			// sees a field it rejects (mirrors opencodex's supportedCommandCodeEffort).
			ReasoningEffort: commandCodeSupportedEffort(model, request.ReasoningEffort),
		},
	}
	return json.Marshal(envelope)
}
