package management

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	alysisauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/alysis"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/cline"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/cursor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	kiloauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kilo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	kiro "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	metaauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	mimocodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/mimocode"
	workbuddyauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/workbuddy"
	xaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/zcode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

type codexOAuthService interface {
	GenerateAuthURL(state string, pkceCodes *codex.PKCECodes) (string, error)
	ExchangeCodeForTokens(ctx context.Context, code string, pkceCodes *codex.PKCECodes) (*codex.CodexAuthBundle, error)
	CreateTokenStorage(bundle *codex.CodexAuthBundle) *codex.CodexTokenStorage
}

var mimocodeOAuthSaveMu sync.Mutex

// RequestMimocodeToken starts the MiMo X25519 authorization flow.
func (h *Handler) RequestMimocodeToken(c *gin.Context) {
	ctx := PopulateAuthContext(context.Background(), c)
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	publicKey, privateKeyDER, errKeys := mimocodeauth.GenerateKeyPair()
	if errKeys != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate encryption key"})
		return
	}
	callbackServer, errServer := mimocodeauth.StartOAuthServer()
	if errServer != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
		return
	}
	keyName, fileName := h.mimocodeReloginIdentity(c)
	if keyName == "" {
		keyName = newMimocodeKeyName()
	}
	redirectURI := callbackServer.RedirectURI()
	metadata := map[string]any{
		"private_key":     base64.RawURLEncoding.EncodeToString(privateKeyDER),
		"key_name":        keyName,
		"file_name":       fileName,
		"callback_server": callbackServer,
	}
	RegisterOAuthSessionWithMetadata(state, "mimocode", metadata)
	authURL := mimocodeauth.BuildAuthorizeURL(publicKey, redirectURI, keyName)

	go func() {
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		defer func() {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer closeCancel()
			_ = callbackServer.Close(closeCtx)
		}()
		payload, errWait := callbackServer.Wait(waitCtx)
		if errWait != nil {
			if IsOAuthSessionPending(state, "mimocode") {
				SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
			}
			return
		}
		if errComplete := h.completeMimocodeAuthorization(ctx, state, payload, privateKeyDER, keyName, fileName); errComplete != nil {
			if IsOAuthSessionPending(state, "mimocode") {
				SetOAuthSessionError(state, oauthSessionErrorWithCause("Failed to save MiMo credentials", errComplete))
			}
		}
	}()

	c.JSON(http.StatusOK, gin.H{
		"status":          "ok",
		"url":             authURL,
		"state":           state,
		"redirect_uri":    redirectURI,
		"manual_endpoint": "/v0/management/mimocode-auth-callback",
		"instructions":    "If the localhost callback cannot be reached, POST the returned u value as code with this state.",
	})
}

// PostMimocodeAuthCallback accepts the encrypted u value for headless login.
func (h *Handler) PostMimocodeAuthCallback(c *gin.Context) {
	var request struct {
		State       string `json:"state"`
		Code        string `json:"code"`
		U           string `json:"u"`
		RedirectURL string `json:"redirect_url"`
	}
	if errBind := c.ShouldBindJSON(&request); errBind != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	state := strings.TrimSpace(request.State)
	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "state is required"})
		return
	}
	provider, status, _, metadata, completed, ok := GetOAuthSessionDetails(state)
	if !ok || completed || !strings.EqualFold(provider, "mimocode") {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown or expired state"})
		return
	}
	if status != "" {
		c.JSON(http.StatusConflict, gin.H{"error": status})
		return
	}
	payload := firstNonEmpty(request.U, request.Code)
	if payload == "" && strings.TrimSpace(request.RedirectURL) != "" {
		if parsed, errParse := url.Parse(strings.TrimSpace(request.RedirectURL)); errParse == nil {
			payload = strings.TrimSpace(parsed.Query().Get("u"))
		}
	}
	if payload == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code or u is required"})
		return
	}
	privateKeyEncoded, _ := metadata["private_key"].(string)
	privateKeyDER, errDecode := base64.RawURLEncoding.DecodeString(privateKeyEncoded)
	if errDecode != nil || len(privateKeyDER) == 0 {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "authorization session is invalid"})
		return
	}
	keyName, _ := metadata["key_name"].(string)
	fileName, _ := metadata["file_name"].(string)
	ctx := PopulateAuthContext(context.Background(), c)
	if errComplete := h.completeMimocodeAuthorization(ctx, state, payload, privateKeyDER, keyName, fileName); errComplete != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errComplete.Error()})
		return
	}
	if callbackServer, okServer := metadata["callback_server"].(*mimocodeauth.OAuthServer); okServer && callbackServer != nil {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		_ = callbackServer.Close(closeCtx)
		cancelClose()
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *Handler) completeMimocodeAuthorization(ctx context.Context, state, payload string, privateKeyDER []byte, keyName, fileName string) error {
	mimocodeOAuthSaveMu.Lock()
	defer mimocodeOAuthSaveMu.Unlock()
	if errGuard := guardOAuthSessionPendingForSave(state, "mimocode"); errGuard != nil {
		return errGuard
	}
	credentials, errDecrypt := mimocodeauth.DecryptPayload(privateKeyDER, payload)
	if errDecrypt != nil {
		return errDecrypt
	}
	baseURL := strings.TrimRight(strings.TrimSpace(credentials.URL), "/")
	if baseURL == "" {
		baseURL = "https://api.xiaomimimo.com/v1"
	}
	if strings.TrimSpace(fileName) == "" {
		identifier := sanitizeZcodeIdentifier(credentials.UID)
		if identifier == "" {
			digest := sha256.Sum256([]byte(credentials.SK))
			identifier = hex.EncodeToString(digest[:])[:8]
		}
		fileName = "mimocode-" + identifier + ".json"
	}
	metadata := map[string]any{
		"type":     "api",
		"provider": "mimocode",
		"api_key":  credentials.SK,
		"uid":      credentials.UID,
		"base_url": baseURL,
		"key_name": strings.TrimSpace(keyName),
	}
	record := &coreauth.Auth{
		ID:       fileName,
		Provider: "mimocode",
		FileName: fileName,
		Label:    credentials.UID,
		Metadata: metadata,
		Attributes: map[string]string{
			"api_key":  credentials.SK,
			"uid":      credentials.UID,
			"base_url": baseURL,
		},
	}
	if _, errSave := h.saveTokenRecord(ctx, record); errSave != nil {
		return errSave
	}
	CompleteOAuthSession(state)
	return nil
}

func (h *Handler) mimocodeReloginIdentity(c *gin.Context) (keyName, fileName string) {
	if h == nil || c == nil {
		return "", ""
	}
	name := strings.TrimSpace(c.Query("name"))
	authIndex := strings.TrimSpace(c.Query("auth_index"))
	if name == "" && authIndex == "" {
		return "", ""
	}
	if h.authManager != nil {
		for _, auth := range h.authManager.List() {
			if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "mimocode") {
				continue
			}
			if authIndex != "" && auth.EnsureIndex() != authIndex {
				continue
			}
			if name != "" && strings.TrimSpace(auth.FileName) != name {
				continue
			}
			fileName = strings.TrimSpace(auth.FileName)
			if value, ok := auth.Metadata["key_name"].(string); ok {
				keyName = strings.TrimSpace(value)
			}
			return keyName, fileName
		}
	}
	if name == "" || filepath.Base(name) != name || !strings.HasSuffix(strings.ToLower(name), ".json") {
		return "", ""
	}
	data, errRead := os.ReadFile(filepath.Join(h.cfg.AuthDir, name))
	if errRead != nil {
		return "", ""
	}
	var stored map[string]any
	if errJSON := json.Unmarshal(data, &stored); errJSON != nil {
		return "", ""
	}
	if provider, _ := stored["provider"].(string); !strings.EqualFold(strings.TrimSpace(provider), "mimocode") {
		return "", ""
	}
	keyName, _ = stored["key_name"].(string)
	return strings.TrimSpace(keyName), name
}

func newMimocodeKeyName() string {
	var suffix [4]byte
	if _, errRead := cryptorand.Read(suffix[:]); errRead != nil {
		return fmt.Sprintf("mimo-code-cli-key-%08x", uint32(time.Now().UnixNano()))
	}
	return "mimo-code-cli-key-" + hex.EncodeToString(suffix[:])
}

type antigravityOAuthService interface {
	BuildAuthURL(state, redirectURI string) string
	ExchangeCodeForTokens(ctx context.Context, code, redirectURI string) (*antigravity.TokenResponse, error)
	FetchUserInfo(ctx context.Context, accessToken string) (string, error)
	FetchProjectID(ctx context.Context, accessToken string) (string, error)
}

type antigravityPKCEOAuthService interface {
	BuildAuthURLWithPKCE(state, redirectURI, codeChallenge string) string
	ExchangeCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*antigravity.TokenResponse, error)
}

type antigravityLoginOAuthService interface {
	FetchLoginIdentity(context.Context, string) (email, subject string, err error)
	FetchLoginProject(context.Context, string) (antigravity.LoginProject, error)
}

type antigravityUnifiedPKCEOAuthService interface {
	BuildUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge string) string
	ExchangeUnifiedCodeForTokensWithPKCE(ctx context.Context, code, redirectURI, codeVerifier string) (*antigravity.TokenResponse, error)
}

type claudeOAuthService interface {
	GenerateAuthURL(state string, pkceCodes *claude.PKCECodes) (string, string, error)
	ExchangeCodeForTokens(ctx context.Context, code, state string, pkceCodes *claude.PKCECodes) (*claude.ClaudeAuthBundle, error)
	CreateTokenStorage(bundle *claude.ClaudeAuthBundle) *claude.ClaudeTokenStorage
}

type kimiOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*kimi.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, deviceCode *kimi.DeviceCodeResponse) (*kimi.KimiAuthBundle, error)
	CreateTokenStorage(bundle *kimi.KimiAuthBundle) *kimi.KimiTokenStorage
}

type xaiOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*xaiauth.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, dc *xaiauth.DeviceCodeResponse) (*xaiauth.AuthBundle, error)
	CreateTokenStorage(bundle *xaiauth.AuthBundle) *xaiauth.TokenStorage
}

type metaOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*metaauth.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, dc *metaauth.DeviceCodeResponse) (*metaauth.MetaAuthBundle, error)
	CreateTokenStorage(bundle *metaauth.MetaAuthBundle) *metaauth.MetaTokenStorage
}

var (
	newClaudeOAuthService = func(cfg *config.Config, proxyURL string) claudeOAuthService {
		return claude.NewClaudeAuthWithProxyURL(cfg, proxyURL)
	}
	newKimiOAuthService = func(cfg *config.Config, domain string) kimiOAuthService {
		return kimi.NewKimiAuthWithDomain(cfg, domain)
	}
	newXAIOAuthService = func(cfg *config.Config, proxyURL string) xaiOAuthService {
		return xaiauth.NewXAIAuthWithProxyURL(cfg, proxyURL)
	}
	newMetaOAuthService = func(cfg *config.Config, proxyURL string) metaOAuthService {
		return metaauth.NewMetaAuthWithProxyURL(cfg, proxyURL)
	}
)

func bindOAuthSessionTarget(c *gin.Context, state string, respPayload gin.H) (oauthRecoveryTarget, bool) {
	sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c)
	if !hasSessionTarget {
		return oauthRecoveryTarget{}, false
	}
	SetOAuthSessionTarget(state, sessionTarget)
	if respPayload != nil {
		respPayload["target_auth_id"] = sessionTarget.AuthID
	}
	return sessionTarget, true
}

func (h *Handler) RequestAnthropicToken(c *gin.Context) {
	h.requestAnthropicToken(c, false)
}

func (h *Handler) requestAnthropicToken(c *gin.Context, alwaysTrackOutcome bool) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Claude authentication...")

	// Generate PKCE codes
	pkceCodes, err := claude.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}

	// Generate random state parameter
	state, err := claude.GenerateState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	// Initialize Claude auth service
	anthropicAuth := newClaudeOAuthService(cfg, sessionProxyURL)

	// Generate authorization URL (then override redirect_uri to reuse server port)
	authURL, state, err := anthropicAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "anthropic", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/anthropic/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute anthropic callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(anthropicCallbackPort, "anthropic", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start anthropic callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(anthropicCallbackPort, forwarder)
		}

		// Helper: wait for callback file
		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-anthropic-%s.oauth", state))
		waitForFile := func(path string, timeout time.Duration) (map[string]string, error) {
			deadline := time.Now().Add(timeout)
			for {
				if !IsOAuthSessionPending(state, "anthropic") {
					return nil, errOAuthSessionNotPending
				}
				if time.Now().After(deadline) {
					SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
					return nil, fmt.Errorf("timeout waiting for OAuth callback")
				}
				data, errRead := os.ReadFile(path)
				if errRead == nil {
					var m map[string]string
					_ = json.Unmarshal(data, &m)
					_ = os.Remove(path)
					return m, nil
				}
				time.Sleep(500 * time.Millisecond)
			}
		}

		fmt.Println("Waiting for authentication callback...")
		// Wait up to 5 minutes
		resultMap, errWait := waitForFile(waitFile, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionNotPending) {
				return
			}
			authErr := claude.NewAuthenticationError(claude.ErrCallbackTimeout, errWait)
			log.Error(claude.GetUserFriendlyMessage(authErr))
			return
		}
		if errStr := resultMap["error"]; errStr != "" {
			oauthErr := claude.NewOAuthError(errStr, "", http.StatusBadRequest)
			log.Error(claude.GetUserFriendlyMessage(oauthErr))
			SetOAuthSessionError(state, "Bad request")
			return
		}
		if resultMap["state"] != state {
			authErr := claude.NewAuthenticationError(claude.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, resultMap["state"]))
			log.Error(claude.GetUserFriendlyMessage(authErr))
			SetOAuthSessionError(state, "State code error")
			return
		}

		// Parse code (Claude may append state after '#')
		rawCode := resultMap["code"]
		code := strings.Split(rawCode, "#")[0]

		// Exchange code for tokens using internal auth service
		bundle, errExchange := anthropicAuth.ExchangeCodeForTokens(ctx, code, state, pkceCodes)
		if errExchange != nil {
			authErr := claude.NewAuthenticationError(claude.ErrCodeExchangeFailed, errExchange)
			log.Errorf("Failed to exchange authorization code for tokens: %s", redactSessionProxyInString(authErr.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to exchange authorization code for tokens")
			return
		}

		// Create token storage
		tokenStorage := anthropicAuth.CreateTokenStorage(bundle)
		metadata := map[string]any{"email": tokenStorage.Email}
		if tokenStorage.AccountUUID != "" {
			metadata["account_uuid"] = tokenStorage.AccountUUID
		}
		if tokenStorage.OrganizationUUID != "" {
			metadata["organization_uuid"] = tokenStorage.OrganizationUUID
		}
		if tokenStorage.OrganizationName != "" {
			metadata["organization_name"] = tokenStorage.OrganizationName
		}
		if tokenStorage.OrganizationType != "" {
			metadata["organization_type"] = tokenStorage.OrganizationType
		}
		if tokenStorage.RateLimitTier != "" {
			metadata["rate_limit_tier"] = tokenStorage.RateLimitTier
		}
		if len(tokenStorage.DeviceIDs) > 0 {
			metadata[claude.ClaudeDeviceIDsMetadataKey] = append([]string(nil), tokenStorage.DeviceIDs...)
		}
		fileName := claude.CredentialFileName(tokenStorage.Email, tokenStorage.OrganizationUUID, tokenStorage.AccountUUID)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "claude",
			FileName: fileName,
			Storage:  tokenStorage,
			Metadata: metadata,
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "anthropic", sessionProxyURL, record, "Failed to save authentication tokens", alwaysTrackOutcome)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if bundle.APIKey != "" {
			fmt.Println("API key obtained and saved")
		}
		fmt.Println("You can now use Claude services through this CLI")
	}()

	c.JSON(200, respPayload)
}

func (h *Handler) RequestCodexToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Codex authentication...")

	// Generate PKCE codes
	pkceCodes, err := codex.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}

	// Generate random state parameter
	state, err := misc.GenerateRandomState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	// Initialize Codex auth service
	openaiAuth := newCodexOAuthService(cfg)

	// Generate authorization URL
	authURL, err := openaiAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "codex", sessionProxyURL)
	sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c)
	if hasSessionTarget {
		SetOAuthSessionTarget(state, sessionTarget)
	}

	isWebUI := isWebUIRequest(c)
	callbackPort := codexCallbackPort
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/codex/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute codex callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		siwcTargetURL, errSIWCTarget := h.managementCallbackURL("/v8/management/oauth/callback")
		if errSIWCTarget != nil {
			log.WithError(errSIWCTarget).Error("failed to compute SIWC callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarderWithTargetResolver(callbackPort, "codex", func(r *http.Request) string {
			return h.resolveCodexCallbackForwardTarget(r, targetURL, siwcTargetURL)
		}); errStart != nil {
			log.WithError(errStart).Error("failed to start codex callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(callbackPort, forwarder)
		}

		// Wait for callback file
		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-codex-%s.oauth", state))
		deadline := time.Now().Add(5 * time.Minute)
		var code string
		for {
			if !IsOAuthSessionPending(state, "codex") {
				return
			}
			if time.Now().After(deadline) {
				authErr := codex.NewAuthenticationError(codex.ErrCallbackTimeout, fmt.Errorf("timeout waiting for OAuth callback"))
				log.Error(codex.GetUserFriendlyMessage(authErr))
				SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
				return
			}
			if data, errR := os.ReadFile(waitFile); errR == nil {
				var m map[string]string
				_ = json.Unmarshal(data, &m)
				_ = os.Remove(waitFile)
				if errStr := m["error"]; errStr != "" {
					oauthErr := codex.NewOAuthError(errStr, "", http.StatusBadRequest)
					log.Error(codex.GetUserFriendlyMessage(oauthErr))
					SetOAuthSessionError(state, "Bad Request")
					return
				}
				if m["state"] != state {
					authErr := codex.NewAuthenticationError(codex.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, m["state"]))
					SetOAuthSessionError(state, "State code error")
					log.Error(codex.GetUserFriendlyMessage(authErr))
					return
				}
				code = m["code"]
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		log.Debug("Authorization code received, exchanging for tokens...")
		// Exchange code for tokens using internal auth service
		bundle, errExchange := openaiAuth.ExchangeCodeForTokens(ctx, code, pkceCodes)
		if errExchange != nil {
			authErr := codex.NewAuthenticationError(codex.ErrCodeExchangeFailed, errExchange)
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Failed to exchange authorization code for tokens", errExchange), sessionProxyURL))
			log.Errorf("Failed to exchange authorization code for tokens: %s", redactSessionProxyInString(authErr.Error(), sessionProxyURL))
			return
		}

		// Extract additional info for filename generation
		claims, _ := codex.ParseJWTToken(bundle.TokenData.IDToken)
		planType := ""
		if bundle != nil && strings.TrimSpace(bundle.TokenData.PlanType) != "" {
			planType = strings.TrimSpace(bundle.TokenData.PlanType)
		}
		hashAccountID := ""
		if claims != nil {
			if pt := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); pt != "" {
				planType = pt
			}
			if accountID := claims.GetAccountID(); accountID != "" {
				digest := sha256.Sum256([]byte(accountID))
				hashAccountID = hex.EncodeToString(digest[:])[:8]
			}
		}
		if planType == "" {
			planType = codex.DefaultPlanType
		}

		// Create token storage and persist
		tokenStorage := openaiAuth.CreateTokenStorage(bundle)
		tokenStorage.PlanType = planType
		fileName := codex.CredentialFileName(tokenStorage.Email, planType, hashAccountID, true)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "codex",
			FileName: fileName,
			Storage:  tokenStorage,
			Metadata: map[string]any{
				"email":      tokenStorage.Email,
				"account_id": tokenStorage.AccountID,
				"plan_type":  planType,
			},
			Attributes: map[string]string{
				"plan_type": planType,
			},
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "codex", sessionProxyURL, record, "Failed to save authentication tokens", true)
		if !okSaved {
			return
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if bundle.APIKey != "" {
			fmt.Println("API key obtained and saved")
		}
		fmt.Println("You can now use Codex services through this CLI")
	}()

	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	if hasSessionTarget {
		respPayload["target_auth_id"] = sessionTarget.AuthID
	}
	c.JSON(200, respPayload)
}

func isIdentitylessOAuthProvider(provider string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(provider))
	return trimmed == "kimi" || trimmed == "kimi-ai"
}

func matchesOAuthRecoveryTarget(target oauthRecoveryTarget, email, accountID, candidateFileName string) bool {
	return matchesOAuthRecoveryTargetWithOrg(target, email, accountID, "", candidateFileName)
}

func matchesOAuthRecoveryTargetWithOrg(target oauthRecoveryTarget, email, accountID, organizationID, candidateFileName string) bool {
	targetAccountID := strings.TrimSpace(target.AccountID)
	targetEmail := strings.TrimSpace(target.Email)
	targetOrgID := strings.TrimSpace(target.OrganizationID)
	gotAccountID := strings.TrimSpace(accountID)
	gotEmail := strings.TrimSpace(email)
	gotOrgID := strings.TrimSpace(organizationID)

	if targetOrgID != "" {
		if gotOrgID == "" || !strings.EqualFold(gotOrgID, targetOrgID) {
			return false
		}
	}

	if strings.EqualFold(strings.TrimSpace(target.Provider), "xai") && (targetEmail != "" || targetAccountID != "") {
		emailMatches := targetEmail != "" && gotEmail != "" && strings.EqualFold(targetEmail, gotEmail)
		emailConflicts := targetEmail != "" && gotEmail != "" && !strings.EqualFold(targetEmail, gotEmail)
		subjectMatches := targetAccountID != "" && gotAccountID != "" && targetAccountID == gotAccountID
		subjectConflicts := targetAccountID != "" && gotAccountID != "" && targetAccountID != gotAccountID
		return (emailMatches || subjectMatches) && !emailConflicts && !subjectConflicts
	}

	if targetAccountID != "" {
		if gotAccountID == "" || !strings.EqualFold(gotAccountID, targetAccountID) {
			return false
		}
	}
	if targetEmail != "" {
		if gotEmail == "" || !strings.EqualFold(gotEmail, targetEmail) {
			return false
		}
	}
	if targetAccountID == "" && targetEmail == "" {
		if gotAccountID == "" && gotEmail == "" {
			return isIdentitylessOAuthProvider(target.Provider)
		}
		if target.FileName != "" && candidateFileName != target.FileName && candidateFileName != target.AuthID {
			return false
		}
	}
	return true
}

func applyOAuthRecoveryTargetToRecord(target oauthRecoveryTarget, record *coreauth.Auth) bool {
	if record == nil || strings.TrimSpace(target.AuthID) == "" {
		return false
	}
	gotEmail, gotAccountID := authIdentityEmailAndAccountID(record)
	gotOrgID := authIdentityOrganizationID(record)
	candidateFileName := coreauth.EnsureAuthJSONFileName(firstNonEmpty(strings.TrimSpace(record.FileName), strings.TrimSpace(record.ID)))

	if !matchesOAuthRecoveryTargetWithOrg(target, gotEmail, gotAccountID, gotOrgID, candidateFileName) {
		return false
	}

	if strings.EqualFold(strings.TrimSpace(record.Provider), "xai") {
		if gotEmail == "" && strings.TrimSpace(target.Email) != "" {
			preservedEmail := strings.TrimSpace(target.Email)
			if record.Metadata == nil {
				record.Metadata = make(map[string]any)
			}
			record.Metadata["email"] = preservedEmail
			if storage, ok := record.Storage.(*xaiauth.TokenStorage); ok && storage != nil {
				storage.Email = preservedEmail
			}
			if record.Label == "" || record.Label == "xAI" {
				record.Label = preservedEmail
			}
		}
		if gotAccountID == "" && strings.TrimSpace(target.AccountID) != "" {
			preservedSub := strings.TrimSpace(target.AccountID)
			if record.Metadata == nil {
				record.Metadata = make(map[string]any)
			}
			record.Metadata["sub"] = preservedSub
			if storage, ok := record.Storage.(*xaiauth.TokenStorage); ok && storage != nil {
				storage.Subject = preservedSub
			}
		}
	}

	record.ID = target.AuthID
	targetFileName := strings.TrimSpace(target.FileName)
	if targetFileName == "" {
		targetFileName = target.AuthID
	}
	targetPath := strings.TrimSpace(target.Path)
	if targetPath == "" && strings.ContainsAny(target.AuthID, "/\\") {
		targetFileName = target.AuthID
	}
	record.FileName = targetFileName
	if record.Attributes == nil {
		record.Attributes = make(map[string]string)
	}
	if targetPath != "" {
		record.Attributes[coreauth.AttributePath] = targetPath
		record.Attributes[coreauth.AttributeSource] = targetPath
	} else {
		delete(record.Attributes, coreauth.AttributePath)
		record.Attributes[coreauth.AttributeSource] = targetFileName
	}
	return true
}

func (h *Handler) commitAndCompleteBuiltinOAuthSession(ctx context.Context, state, sessionProvider, sessionProxyURL string, record *coreauth.Auth, failSaveMessage string, alwaysTrackOutcome bool) (string, bool) {
	if record == nil {
		SetOAuthSessionError(state, failSaveMessage)
		return "", false
	}
	target, hasTarget := GetOAuthSessionTarget(state)
	isTargeted := hasTarget && strings.TrimSpace(target.AuthID) != ""
	if isTargeted {
		if strings.TrimSpace(target.Provider) != "" && strings.TrimSpace(record.Provider) != "" &&
			!h.oauthTargetProviderMatches(target.Provider, record.Provider) {
			SetOAuthSessionError(state, "Authenticated account does not match target credential")
			log.Warnf("%s OAuth recovery rejected for %s: provider %s does not match target provider %s", record.Provider, target.AuthID, record.Provider, target.Provider)
			return "", false
		}
		if !applyOAuthRecoveryTargetToRecord(target, record) {
			SetOAuthSessionError(state, "Authenticated account does not match target credential")
			log.Warnf("%s OAuth recovery rejected for %s: authenticated account does not match target credential", record.Provider, target.AuthID)
			return "", false
		}
		ctx = withTargetedOAuthSave(ctx)
	}

	var hadPrevAuth bool
	var prevVersion uint64
	var prevEpoch uint64
	if h != nil && h.authManager != nil {
		if existing, okExisting := h.authManager.GetByID(record.ID); okExisting && existing != nil {
			hadPrevAuth = true
			prevVersion = existing.CredentialVersion
			prevEpoch = existing.RegistrationEpoch
		}
	}

	applySessionProxyToAuthRecord(record, sessionProxyURL)
	if errGuard := claimOAuthSessionCommit(state, sessionProvider); errGuard != nil {
		return "", false
	}
	savedPath, errSave := h.saveTokenRecord(ctx, record)
	if !alwaysTrackOutcome && !isTargeted {
		if errSave != nil {
			log.Errorf("%s: %v", failSaveMessage, errSave)
			FailOAuthSessionCommit(state, oauthSaveFailureSessionError(failSaveMessage, errSave))
			return "", false
		}
		CompleteOAuthSession(state)
		return savedPath, true
	}

	if errSave != nil && strings.TrimSpace(savedPath) == "" {
		FailOAuthSessionCommit(state, oauthSaveFailureSessionError(failSaveMessage, errSave))
		log.Errorf("%s: %v", failSaveMessage, errSave)
		return "", false
	}

	authID := firstNonEmpty(strings.TrimSpace(record.ID), strings.TrimSpace(record.FileName))
	if authID == "" && strings.TrimSpace(savedPath) != "" {
		authID = strings.TrimSpace(h.authIDForPath(savedPath))
	}

	savedGrantHash := authGrantFingerprint(record)
	var adopted bool
	var adoptedVersion uint64
	var adoptedEpoch uint64
	var adoptErr string
	if errSave != nil {
		adoptErr = "Credential saved to storage, but runtime adoption failed"
		log.Errorf("%s credential saved to %s, but runtime adoption failed: %v", record.Provider, savedPath, errSave)
	} else if h != nil && h.authManager != nil {
		if runtimeAuth, okRuntime := h.lookupRuntimeAuthForOAuthOutcome(authID, savedGrantHash); okRuntime && runtimeAuth != nil {
			if authGrantFingerprint(runtimeAuth) == savedGrantHash || runtimeAuth.AdoptedGrantHash == savedGrantHash {
				if resolvedID := strings.TrimSpace(runtimeAuth.ID); resolvedID != "" {
					authID = resolvedID
				}
				adopted = true
				adoptedVersion = runtimeAuth.CredentialVersion
				adoptedEpoch = runtimeAuth.RegistrationEpoch
			} else {
				adoptErr = "Credential saved to storage, but runtime did not adopt the new credential version"
			}
		} else {
			adoptErr = "Credential saved to storage, but was not registered in active runtime"
		}
	}

	var verifyErr string
	if adopted && isTargeted && target.VerifyAfterLogin && h != nil && h.authManager != nil {
		if _, errVerify := h.authManager.VerifyInference(ctx, authID, target.VerifyModel); errVerify != nil {
			verifyErr = coreauth.SanitizeRenewalMessage(errVerify.Error())
		}
	}

	CompleteOAuthSessionWithOutcome(state, authID, savedGrantHash, strings.TrimSpace(savedPath) != "", adopted, hadPrevAuth, prevVersion, prevEpoch, adoptedVersion, adoptedEpoch, adoptErr, verifyErr)
	return savedPath, true
}

var isWindowsRuntime = func() bool {
	return runtime.GOOS == "windows"
}

func isFileBackedRuntimeAuth(auth *coreauth.Auth) bool {
	if auth == nil || len(auth.Attributes) == 0 || isRuntimeOnlyAuth(auth) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(auth.Attributes[coreauth.AttributeSourceBackend]), coreauth.AuthSourceFile) {
		return true
	}
	return strings.TrimSpace(auth.Attributes[coreauth.AttributePath]) != ""
}

// lookupRuntimeAuthForOAuthOutcome resolves the runtime auth entry for a saved OAuth credential.
// Exact stored ID lookup always takes precedence; on Windows, if the file watcher normalized a
// mixed-case file credential ID to lowercase, fall back to the lowercased ID only when the
// candidate is file-backed and matches the saved grant fingerprint.
func (h *Handler) lookupRuntimeAuthForOAuthOutcome(authID, savedGrantHash string) (*coreauth.Auth, bool) {
	if h == nil || h.authManager == nil {
		return nil, false
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil, false
	}
	if candidate, ok := h.authManager.GetByID(authID); ok && candidate != nil {
		return candidate, true
	}
	savedGrantHash = strings.TrimSpace(savedGrantHash)
	if !isWindowsRuntime() || savedGrantHash == "" {
		return nil, false
	}
	lowerID := strings.ToLower(authID)
	if lowerID == authID {
		return nil, false
	}
	candidate, ok := h.authManager.GetByID(lowerID)
	if !ok || candidate == nil || !isFileBackedRuntimeAuth(candidate) {
		return nil, false
	}
	if authGrantFingerprint(candidate) == savedGrantHash || candidate.AdoptedGrantHash == savedGrantHash {
		return candidate, true
	}
	return nil, false
}

func oauthSaveFailureSessionError(failSaveMessage string, errSave error) string {
	if errors.Is(errSave, sdkAuth.ErrAntigravityLoginRecovery) {
		return fmt.Sprintf("%s: existing Antigravity credential could not be verified automatically; retry with targeted credential recovery (pass name or auth_index to /v8/management/oauth/auth-url)", failSaveMessage)
	}
	return failSaveMessage
}

func oauthGrantFingerprint(accessToken, refreshToken, email, accountID string) string {
	return coreauth.OAuthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func authGrantFingerprint(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	var accessToken, refreshToken, accountID string
	email := authEmail(auth)
	switch storage := auth.Storage.(type) {
	case *codex.CodexTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			accountID = strings.TrimSpace(storage.AccountID)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *claude.ClaudeTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *kimi.KimiTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
		}
	case *xaiauth.TokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *metaauth.MetaTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	}
	if auth.Metadata != nil {
		if accessToken == "" {
			accessToken, _ = auth.Metadata["access_token"].(string)
		}
		if accessToken == "" {
			accessToken, _ = auth.Metadata["api_key"].(string)
		}
		if accessToken == "" {
			accessToken, _ = auth.Metadata["session_token"].(string)
		}
		if refreshToken == "" {
			refreshToken, _ = auth.Metadata["refresh_token"].(string)
		}
		if accountID == "" {
			accountID, _ = auth.Metadata["account_id"].(string)
		}
	}
	if auth.Attributes != nil {
		if accessToken == "" {
			accessToken = strings.TrimSpace(auth.Attributes["api_key"])
		}
		if accessToken == "" {
			accessToken = strings.TrimSpace(auth.Attributes["session_token"])
		}
		if accountID == "" {
			accountID = strings.TrimSpace(auth.Attributes["account_id"])
		}
	}
	if (accessToken == "" || refreshToken == "" || accountID == "" || email == "") && auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if accessToken == "" {
						accessToken, _ = rawMap["access_token"].(string)
					}
					if accessToken == "" {
						accessToken, _ = rawMap["api_key"].(string)
					}
					if accessToken == "" {
						accessToken, _ = rawMap["session_token"].(string)
					}
					if refreshToken == "" {
						refreshToken, _ = rawMap["refresh_token"].(string)
					}
					if accountID == "" {
						accountID, _ = rawMap["account_id"].(string)
					}
					if email == "" {
						email, _ = rawMap["email"].(string)
					}
				}
			}
		}
	}
	return oauthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func (h *Handler) RequestAntigravityToken(c *gin.Context) {
	h.requestAntigravityToken(c, false)
}

func (h *Handler) requestAntigravityToken(c *gin.Context, v8Login bool) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Antigravity authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	authSvc := newAntigravityOAuthService(cfg)

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	var (
		unifiedSvc      antigravityUnifiedPKCEOAuthService
		supportsUnified bool
		pkceSvc         antigravityPKCEOAuthService
		supportsPKCE    bool
		pkceCodes       *antigravity.PKCECodes
	)
	if v8Login {
		unifiedSvc, supportsUnified = authSvc.(antigravityUnifiedPKCEOAuthService)
		pkceSvc, supportsPKCE = authSvc.(antigravityPKCEOAuthService)
		if supportsUnified || supportsPKCE {
			var errPKCE error
			pkceCodes, errPKCE = antigravity.GeneratePKCECodes()
			if errPKCE != nil {
				log.Errorf("Failed to generate PKCE codes: %v", errPKCE)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
				return
			}
		}
	}

	redirectURI := fmt.Sprintf("http://localhost:%d/oauth-callback", antigravity.CallbackPort)
	var authURL string
	switch {
	case supportsUnified:
		authURL = unifiedSvc.BuildUnifiedAuthURLWithPKCE(state, redirectURI, pkceCodes.CodeChallenge)
	case supportsPKCE:
		authURL = pkceSvc.BuildAuthURLWithPKCE(state, redirectURI, pkceCodes.CodeChallenge)
	default:
		authURL = authSvc.BuildAuthURL(state, redirectURI)
	}

	RegisterOAuthSessionWithProxy(state, "antigravity", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/antigravity/callback")
		if errTarget != nil {
			if v8Login {
				CancelOAuthSession(state)
			}
			log.WithError(errTarget).Error("failed to compute antigravity callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(antigravity.CallbackPort, "antigravity", targetURL); errStart != nil {
			if v8Login {
				CancelOAuthSession(state)
			}
			log.WithError(errStart).Error("failed to start antigravity callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(antigravity.CallbackPort, forwarder)
		}

		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-antigravity-%s.oauth", state))
		if v8Login {
			defer func() {
				if errRemove := os.Remove(waitFile); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
					log.Warn("Failed to clean up Antigravity OAuth callback file")
				}
			}()
		}
		deadline := time.Now().Add(5 * time.Minute)
		var authCode string
		for {
			if !IsOAuthSessionPending(state, "antigravity") {
				return
			}
			if time.Now().After(deadline) {
				log.Error("oauth flow timed out")
				SetOAuthSessionError(state, "OAuth flow timed out")
				return
			}
			if data, errReadFile := os.ReadFile(waitFile); errReadFile == nil {
				var payload map[string]string
				_ = json.Unmarshal(data, &payload)
				_ = os.Remove(waitFile)
				if errStr := strings.TrimSpace(payload["error"]); errStr != "" {
					if !v8Login {
						log.Errorf("Authentication failed: %s", errStr)
					}
					SetOAuthSessionError(state, "Authentication failed")
					return
				}
				if payloadState := strings.TrimSpace(payload["state"]); payloadState != "" && payloadState != state {
					log.Errorf("Authentication failed: state mismatch")
					SetOAuthSessionError(state, "Authentication failed: state mismatch")
					return
				}
				authCode = strings.TrimSpace(payload["code"])
				if authCode == "" {
					log.Error("Authentication failed: code not found")
					SetOAuthSessionError(state, "Authentication failed: code not found")
					return
				}
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		credentialCtx := ctx
		if v8Login {
			var cancel context.CancelFunc
			credentialCtx, cancel = context.WithTimeout(ctx, antigravity.OAuthLoginTimeout)
			defer cancel()
		}
		var tokenResp *antigravity.TokenResponse
		var errToken error
		switch {
		case supportsUnified:
			tokenResp, errToken = unifiedSvc.ExchangeUnifiedCodeForTokensWithPKCE(credentialCtx, authCode, redirectURI, pkceCodes.CodeVerifier)
		case supportsPKCE:
			tokenResp, errToken = pkceSvc.ExchangeCodeForTokensWithPKCE(credentialCtx, authCode, redirectURI, pkceCodes.CodeVerifier)
		default:
			tokenResp, errToken = authSvc.ExchangeCodeForTokens(credentialCtx, authCode, redirectURI)
		}
		if errToken != nil {
			if !v8Login {
				log.Errorf("Failed to exchange token: %s", redactSessionProxyInString(errToken.Error(), sessionProxyURL))
			}
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		if tokenResp == nil {
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}
		accessToken := strings.TrimSpace(tokenResp.AccessToken)
		if accessToken == "" {
			log.Error("antigravity: token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		if v8Login {
			h.completeAntigravityV8Login(ctx, credentialCtx, authSvc, tokenResp, state, sessionProxyURL)
			return
		}

		email, errInfo := authSvc.FetchUserInfo(ctx, accessToken)
		if errInfo != nil {
			log.Errorf("Failed to fetch user info: %s", redactSessionProxyInString(errInfo.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to fetch user info")
			return
		}
		email = strings.TrimSpace(email)
		if email == "" {
			log.Error("antigravity: user info returned empty email")
			SetOAuthSessionError(state, "Failed to fetch user info")
			return
		}

		fetchedProjectID, errProject := authSvc.FetchProjectID(ctx, accessToken)
		if errProject != nil {
			log.Errorf("antigravity: failed to fetch project ID: %s", redactSessionProxyInString(errProject.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to fetch project ID")
			return
		}
		projectID := strings.TrimSpace(fetchedProjectID)
		if projectID == "" {
			log.Error("antigravity: project ID discovery returned empty project")
			SetOAuthSessionError(state, "Failed to fetch project ID")
			return
		}
		log.Infof("antigravity: obtained project ID %s", util.HideAPIKey(projectID))

		now := time.Now()
		metadata := map[string]any{
			"type":          "antigravity",
			"access_token":  tokenResp.AccessToken,
			"refresh_token": tokenResp.RefreshToken,
			"expires_in":    tokenResp.ExpiresIn,
			"timestamp":     now.UnixMilli(),
			"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
		}
		if email != "" {
			metadata["email"] = email
		}
		if projectID != "" {
			metadata["project_id"] = projectID
		}

		fileName := antigravity.CredentialFileName(email)
		label := strings.TrimSpace(email)
		if label == "" {
			label = "antigravity"
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "antigravity",
			FileName: fileName,
			Label:    label,
			Metadata: metadata,
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "antigravity", sessionProxyURL, record, "Failed to save token to file", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if projectID != "" {
			fmt.Printf("Using GCP project: %s\n", util.HideAPIKey(projectID))
		}
		fmt.Println("You can now use Antigravity services through this CLI")
	}()

	c.JSON(200, respPayload)
}

func (h *Handler) completeAntigravityV8Login(ctx, credentialCtx context.Context, authSvc antigravityOAuthService, token *antigravity.TokenResponse, state, sessionProxyURL string) {
	service, ok := authSvc.(antigravityLoginOAuthService)
	if !ok {
		SetOAuthSessionError(state, "Antigravity login verification unavailable")
		return
	}
	accessToken := strings.TrimSpace(token.AccessToken)
	email, subject, errIdentity := service.FetchLoginIdentity(credentialCtx, accessToken)
	if errIdentity != nil {
		SetOAuthSessionError(state, "Failed to verify Google account identity")
		return
	}
	project, errProject := service.FetchLoginProject(credentialCtx, accessToken)
	if errProject != nil || !antigravity.ValidLoginProjectID(project.ID) {
		SetOAuthSessionError(state, "Failed to verify project or account eligibility")
		return
	}
	record := sdkAuth.BuildAntigravityLoginAuth(token, email, subject, project)
	if record == nil || credentialCtx.Err() != nil {
		SetOAuthSessionError(state, "Incomplete or expired login credential")
		return
	}
	commitCtx := withAntigravityLoginIdentityFetcher(ctx, service.FetchLoginIdentity)
	if _, okSaved := h.commitAndCompleteBuiltinOAuthSession(commitCtx, state, "antigravity", sessionProxyURL, record, "Failed to save token to file", true); okSaved {
		fmt.Println("Antigravity authentication successful")
	}
}

func (h *Handler) RequestXAIToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing xAI authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state := fmt.Sprintf("xai-%d", time.Now().UnixNano())
	authSvc := newXAIOAuthService(cfg, sessionProxyURL)

	deviceFlow, errStartDeviceFlow := authSvc.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to start xAI device flow: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	RegisterOAuthSessionWithProxy(state, "xai", sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	} else {
		response["expires_in"] = int(xaiauth.MaxPollDuration / time.Second)
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "xai")

		fmt.Println("Waiting for xAI authentication...")
		bundle, errWaitForAuthorization := authSvc.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, "xai") {
				return
			}
			log.Errorf("xAI authentication failed: %s", redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, "xai") {
			return
		}

		tokenStorage := authSvc.CreateTokenStorage(bundle)
		if tokenStorage == nil || strings.TrimSpace(tokenStorage.AccessToken) == "" {
			log.Error("xAI token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		fileName := xaiauth.CredentialFileName(tokenStorage.Email, tokenStorage.Subject)
		label := strings.TrimSpace(tokenStorage.Email)
		if label == "" {
			label = "xAI"
		}

		metadata := map[string]any{
			"type":           "xai",
			"access_token":   tokenStorage.AccessToken,
			"refresh_token":  tokenStorage.RefreshToken,
			"id_token":       tokenStorage.IDToken,
			"token_type":     tokenStorage.TokenType,
			"expires_in":     tokenStorage.ExpiresIn,
			"expired":        tokenStorage.Expire,
			"last_refresh":   tokenStorage.LastRefresh,
			"base_url":       tokenStorage.BaseURL,
			"token_endpoint": tokenStorage.TokenEndpoint,
			"auth_kind":      "oauth",
		}
		if tokenStorage.Email != "" {
			metadata["email"] = tokenStorage.Email
		}
		if tokenStorage.Subject != "" {
			metadata["sub"] = tokenStorage.Subject
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "xai",
			FileName: fileName,
			Label:    label,
			Storage:  tokenStorage,
			Metadata: metadata,
			Attributes: map[string]string{
				"auth_kind": "oauth",
				"base_url":  tokenStorage.BaseURL,
			},
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "xai", sessionProxyURL, record, "Failed to save token to file", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use xAI services through this CLI")
	}()

	c.JSON(200, response)
}

func (h *Handler) RequestMetaToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Meta authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state := fmt.Sprintf("meta-%d", time.Now().UnixNano())
	authSvc := newMetaOAuthService(cfg, sessionProxyURL)

	deviceFlow, errStartDeviceFlow := authSvc.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to start Meta device flow: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	RegisterOAuthSessionWithProxy(state, "meta", sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	} else {
		response["expires_in"] = int(metaauth.MaxPollDuration / time.Second)
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "meta")

		fmt.Println("Waiting for Meta authentication...")
		bundle, errWaitForAuthorization := authSvc.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, "meta") {
				return
			}
			log.Errorf("Meta authentication failed: %s", redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, "meta") {
			return
		}

		tokenStorage := authSvc.CreateTokenStorage(bundle)
		if tokenStorage == nil || strings.TrimSpace(tokenStorage.AccessToken) == "" {
			log.Error("Meta token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		record := buildMetaAuthRecord(bundle, tokenStorage)
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "meta", sessionProxyURL, record, "Failed to save token to file", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use Meta services through this CLI")
	}()

	c.JSON(200, response)
}

// ClineOAuthService is the minimal subset of the Cline authenticator the
// management handler depends on for the /v0/management/cline-auth-url flow.
// It mirrors the seam used by the Codex handler so tests can stub the
// network-bound parts without touching real Cline endpoints.
type ClineOAuthService interface {
	GenerateAuthURL(state, callbackURL string) string
	ExchangeCode(ctx context.Context, code, redirectURI string) (*cline.TokenResponse, error)
}

var newClineOAuthService = func(cfg *config.Config) ClineOAuthService {
	return cline.NewClineAuth(cfg)
}

// RequestClineToken implements the GET /v0/management/cline-auth-url handler.
// It mirrors the Anthropic/Codex pattern: generate a state, register the
// session, return the authorization URL, then wait in a goroutine for the
// callback file written by the WebUI forwarder (port 7829) or the generic
// /v0/management/oauth-callback endpoint and exchange the code for tokens.
func (h *Handler) RequestClineToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	log.Info("Initializing Cline authentication")

	state, err := misc.GenerateRandomState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	authSvc := newClineOAuthService(h.cfg)

	// Cline WorkOS redirects the browser to the configured redirect_uri. For
	// the WebUI flow a forwarder listens on clineCallbackPort and bounces the
	// browser back to the generic management callback endpoint so the
	// single OAuth callback contract writes the result exactly once.
	callbackURL := fmt.Sprintf("http://localhost:%d/callback", clineCallbackPort)
	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/v0/management/oauth-callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute cline callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		// 9Router/WorkOS does not echo the state parameter back in the callback
		// redirect, so embed it in the forwarder target. The generic
		// /v0/management/oauth-callback handler requires state to correlate the
		// session. The forwarder appends the raw query (code=...) with "&".
		separator := "?"
		if strings.Contains(targetURL, "?") {
			separator = "&"
		}
		targetURL = targetURL + separator + "state=" + url.QueryEscape(state)
		var errStart error
		if forwarder, errStart = startCallbackForwarder(clineCallbackPort, "cline", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start cline callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	authURL := authSvc.GenerateAuthURL(state, callbackURL)
	RegisterOAuthSession(state, "cline")

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(clineCallbackPort, forwarder)
		}

		waitFile := filepath.Join(h.cfg.AuthDir, fmt.Sprintf(".oauth-cline-%s.oauth", state))
		deadline := time.Now().Add(5 * time.Minute)
		var code string
		var resultErr string
		for {
			if !IsOAuthSessionPending(state, "cline") {
				return
			}
			if time.Now().After(deadline) {
				SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
				log.Error("Timeout waiting for Cline OAuth callback")
				return
			}
			if data, errR := os.ReadFile(waitFile); errR == nil {
				var m map[string]string
				_ = json.Unmarshal(data, &m)
				_ = os.Remove(waitFile)
				resultErr = m["error"]
				if resultErr == "" {
					code = m["code"]
				}
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		if resultErr != "" {
			SetOAuthSessionError(state, resultErr)
			log.WithFields(log.Fields{"provider": "cline", "stage": "callback"}).Error("Cline OAuth callback returned error")
			return
		}
		if strings.TrimSpace(code) == "" {
			SetOAuthSessionError(state, "Missing authorization code")
			log.WithField("provider", "cline").Error("Cline OAuth callback missing authorization code")
			return
		}

		// The 9Router contract delivers the token payload base64-encoded inside
		// the code parameter. Decode it first; only fall back to a server-side
		// token exchange when the payload is not a valid base64 token blob.
		tokenResp, errResolve := resolveClineCallbackToken(ctx, authSvc, code, callbackURL)
		if errResolve != nil {
			SetOAuthSessionError(state, "Failed to exchange authorization code for tokens")
			log.WithFields(log.Fields{"provider": "cline", "stage": "resolve"}).WithError(errResolve).Error("Failed to resolve Cline authorization code")
			return
		}
		if tokenResp == nil || strings.TrimSpace(tokenResp.AccessToken) == "" {
			SetOAuthSessionError(state, "Missing access token in response")
			log.WithField("provider", "cline").Error("Cline token response missing access token")
			return
		}

		email := strings.TrimSpace(tokenResp.UserEmail())
		if email == "" {
			SetOAuthSessionError(state, "Missing account email")
			log.WithField("provider", "cline").Error("Cline token response missing account email")
			return
		}

		expiresAt := cline.ParseExpiresAt(tokenResp.ExpiresAt)
		storedAccess := strings.TrimPrefix(strings.TrimSpace(tokenResp.AccessToken), "workos:")

		ts := &cline.ClineTokenStorage{
			AccessToken:  storedAccess,
			RefreshToken: strings.TrimSpace(tokenResp.RefreshToken),
			ExpiresAt:    expiresAt,
			Email:        email,
			Type:         "cline",
		}

		fileName := cline.CredentialFileName(email)
		metadata := cline.SyncMetadata(ts, map[string]any{
			"email":           email,
			"workos_prefixed": true,
		})

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "cline",
			FileName: fileName,
			Storage:  ts,
			Metadata: metadata,
		}
		if errGuard := guardOAuthSessionPendingForSave(state, "cline"); errGuard != nil {
			return
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		if errSave != nil {
			log.WithField("provider", "cline").WithError(errSave).Error("Failed to save Cline authentication tokens")
			SetOAuthSessionError(state, "Failed to save authentication tokens")
			return
		}
		log.WithFields(log.Fields{"provider": "cline", "email": email, "path": savedPath}).Info("Cline authentication successful")
		CompleteOAuthSession(state)
	}()

	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authURL, "state": state})
}

// resolveClineCallbackToken implements the 9Router contract for the management
// flow: the Cline callback usually delivers the token payload base64-encoded
// inside the code parameter, so decode it first and only fall back to the
// server-side /api/v1/auth/token exchange when the payload is not a token blob.
func resolveClineCallbackToken(ctx context.Context, authSvc ClineOAuthService, code, callbackURL string) (*cline.TokenResponse, error) {
	if tokenResp, ok := decodeClineCallbackTokenPayload(code); ok {
		return tokenResp, nil
	}
	tokenResp, errExchange := authSvc.ExchangeCode(ctx, code, callbackURL)
	if errExchange != nil {
		return nil, fmt.Errorf("cline token exchange failed: %w", errExchange)
	}
	return tokenResp, nil
}

// decodeClineCallbackTokenPayload mirrors sdk/auth's decodeClineBase64Token:
// pad to a multiple of 4, decode (Std then URL variants), then JSON-parse up to
// the final '}' to drop any trailing junk appended by the browser redirect.
func decodeClineCallbackTokenPayload(code string) (*cline.TokenResponse, bool) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return nil, false
	}
	if padding := 4 - (len(trimmed) % 4); padding != 4 {
		trimmed += strings.Repeat("=", padding)
	}

	decoders := []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding}
	var decoded []byte
	var decodeErr error
	for _, enc := range decoders {
		if buf, err := enc.DecodeString(trimmed); err == nil {
			decoded = buf
			decodeErr = nil
			break
		} else {
			decodeErr = err
		}
	}
	if decodeErr != nil || len(decoded) == 0 {
		return nil, false
	}

	lastBrace := strings.LastIndex(string(decoded), "}")
	if lastBrace == -1 {
		return nil, false
	}
	var tokenResp cline.TokenResponse
	if err := json.Unmarshal([]byte(string(decoded)[:lastBrace+1]), &tokenResp); err != nil {
		return nil, false
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return nil, false
	}
	return &tokenResp, true
}

func buildMetaAuthRecord(bundle *metaauth.MetaAuthBundle, tokenStorage *metaauth.MetaTokenStorage) *coreauth.Auth {
	fileName := metaauth.CredentialFileName(tokenStorage.Email, tokenStorage.DCAToken)
	label := strings.TrimSpace(tokenStorage.Email)
	if label == "" {
		label = "Meta"
	}

	metadata := map[string]any{
		"type":         "meta",
		"access_token": tokenStorage.AccessToken,
		"token_type":   tokenStorage.TokenType,
		"expires_in":   tokenStorage.ExpiresIn,
		"expired":      tokenStorage.Expired,
		"last_refresh": tokenStorage.LastRefresh,
		"base_url":     tokenStorage.BaseURL,
		"auth_kind":    "oauth",
	}
	if tokenStorage.DCAExpired != "" {
		metadata["dca_expired"] = tokenStorage.DCAExpired
	}
	if tokenStorage.DCAExpiresAt > 0 {
		metadata["dca_expires_at"] = tokenStorage.DCAExpiresAt
	}
	if tokenStorage.APIKey != "" {
		metadata["api_key"] = tokenStorage.APIKey
	}
	if tokenStorage.DCAToken != "" {
		metadata["dca_token"] = tokenStorage.DCAToken
	}
	if tokenStorage.Email != "" {
		metadata["email"] = tokenStorage.Email
	}
	if tokenStorage.Name != "" {
		metadata["name"] = tokenStorage.Name
	}
	if bundle != nil && bundle.MintedKey != nil {
		metadata["subs_tier_name"] = bundle.MintedKey.SubsTierName
		metadata["subs_tier_id"] = bundle.MintedKey.SubsTierID
		metadata["is_subs_active"] = bundle.MintedKey.IsSubsActive
		metadata["has_payment_method"] = bundle.MintedKey.HasPaymentMethod
	}

	attrs := map[string]string{
		"auth_kind": "oauth",
		"base_url":  tokenStorage.BaseURL,
	}
	if tokenStorage.APIKey != "" {
		attrs["api_key"] = tokenStorage.APIKey
	}
	if tokenStorage.DCAToken != "" {
		attrs["dca_token"] = tokenStorage.DCAToken
	}
	if tokenStorage.Email != "" {
		attrs["email"] = tokenStorage.Email
	}

	return &coreauth.Auth{
		ID:         fileName,
		Provider:   "meta",
		FileName:   fileName,
		Label:      label,
		Storage:    tokenStorage,
		Metadata:   metadata,
		Attributes: attrs,
	}
}

func (h *Handler) RequestKimiToken(c *gin.Context) {
	domain := kimi.KimiDefaultDomain
	if qDomain := strings.TrimSpace(c.Query("domain")); qDomain != "" {
		domain = qDomain
	} else if qChan := strings.TrimSpace(c.Query("channel")); qChan != "" {
		domain = qChan
	} else if bodyDomain := oauthSessionDomainFromContext(c); bodyDomain != "" {
		domain = bodyDomain
	}
	h.requestKimiTokenWithDomain(c, domain)
}

func (h *Handler) RequestKimiAIToken(c *gin.Context) {
	h.requestKimiTokenWithDomain(c, kimi.KimiAIDomain)
}

func (h *Handler) requestKimiTokenWithDomain(c *gin.Context, domain string) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	isAI := kimi.IsKimiAIDomain(domain)
	displayName := "Kimi"
	providerName := "kimi"
	filePrefix := "kimi"
	statePrefix := "kmi"
	baseURL := kimi.KimiAPIBaseURL
	if isAI {
		displayName = "Kimi.ai"
		providerName = "kimi-ai"
		filePrefix = "kimi-ai"
		statePrefix = "kmi-ai"
		baseURL = kimi.KimiAIAPIBaseURL
	}

	fmt.Printf("Initializing %s authentication...\n", displayName)

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state := fmt.Sprintf("%s-%d", statePrefix, time.Now().UnixNano())
	// Initialize Kimi auth service
	kimiAuth := newKimiOAuthService(cfg, domain)

	// Generate authorization URL
	deviceFlow, errStartDeviceFlow := kimiAuth.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to generate authorization URL: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}
	authURL := deviceFlow.VerificationURIComplete
	if authURL == "" {
		authURL = deviceFlow.VerificationURI
	}

	RegisterOAuthSessionWithProxy(state, providerName, sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, providerName)

		fmt.Printf("Waiting for %s authentication...\n", displayName)
		authBundle, errWaitForAuthorization := kimiAuth.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, providerName) {
				return
			}
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			fmt.Printf("%s authentication failed: %s\n", displayName, redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, providerName) {
			return
		}

		// Create token storage
		tokenStorage := kimiAuth.CreateTokenStorage(authBundle)
		if isAI {
			tokenStorage.Type = providerName
		}

		metadata := map[string]any{
			"type":          providerName,
			"access_token":  authBundle.TokenData.AccessToken,
			"refresh_token": authBundle.TokenData.RefreshToken,
			"token_type":    authBundle.TokenData.TokenType,
			"scope":         authBundle.TokenData.Scope,
			"timestamp":     time.Now().UnixMilli(),
			"domain":        domain,
			"base_url":      baseURL,
		}
		if authBundle.TokenData.ExpiresAt > 0 {
			expired := time.Unix(authBundle.TokenData.ExpiresAt, 0).UTC().Format(time.RFC3339)
			metadata["expired"] = expired
		}
		if strings.TrimSpace(authBundle.DeviceID) != "" {
			metadata["device_id"] = strings.TrimSpace(authBundle.DeviceID)
		}

		fileName := fmt.Sprintf("%s-%d.json", filePrefix, time.Now().UnixMilli())
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: providerName,
			FileName: fileName,
			Label:    fmt.Sprintf("%s User", displayName),
			Storage:  tokenStorage,
			Metadata: metadata,
			Attributes: map[string]string{
				"base_url": baseURL,
				"domain":   domain,
			},
		}
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, providerName, sessionProxyURL, record, "Failed to save authentication tokens", false)
		if !okSaved {
			return
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Printf("You can now use %s services through this CLI\n", displayName)
	}()

	c.JSON(200, response)
}

// RequestCursorToken starts Cursor PKCE login and polls until the user authorizes.
func (h *Handler) RequestCursorToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Cursor authentication...")

	authParams, err := cursor.GenerateAuthParams()
	if err != nil {
		log.Errorf("Failed to generate Cursor authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	state := fmt.Sprintf("csr-%d", time.Now().UnixNano())
	RegisterOAuthSession(state, "cursor")

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "cursor")

		fmt.Println("Waiting for authentication...")
		tokens, errWait := cursor.PollForAuth(pollCtx, authParams.UUID, authParams.Verifier)
		if errWait != nil {
			if !IsOAuthSessionPending(state, "cursor") {
				return
			}
			SetOAuthSessionError(state, oauthSessionErrorWithCause("Authentication failed", errWait))
			fmt.Printf("Authentication failed: %v\n", errWait)
			return
		}
		if !IsOAuthSessionPending(state, "cursor") {
			return
		}

		expiresAt := cursor.GetTokenExpiry(tokens.AccessToken)
		sub := cursor.ParseJWTSub(tokens.AccessToken)
		subHash := cursor.SubToShortHash(sub)
		fileName := cursor.CredentialFileName("", subHash)

		metadata := map[string]any{
			"type":          "cursor",
			"access_token":  tokens.AccessToken,
			"refresh_token": tokens.RefreshToken,
			"expires_at":    expiresAt.Format(time.RFC3339),
			"timestamp":     time.Now().UnixMilli(),
		}
		if sub != "" {
			metadata["sub"] = sub
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "cursor",
			FileName: fileName,
			Label:    cursor.DisplayLabel("", subHash),
			Metadata: metadata,
		}
		if errGuard := guardOAuthSessionPendingForSave(state, "cursor"); errGuard != nil {
			return
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		if errSave != nil {
			log.Errorf("Failed to save authentication tokens: %v", errSave)
			SetOAuthSessionError(state, "Failed to save authentication tokens")
			return
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use Cursor services through this CLI")
		CompleteOAuthSession(state)
	}()

	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": authParams.LoginURL, "state": state, "flow": "device"})
}

// RequestKiloToken implements GET /v0/management/kilo-auth-url.
// Kilo uses a device-code flow (no local callback): POST /api/device-auth/codes
// then poll GET /api/device-auth/codes/{code} until approved.
func (h *Handler) RequestKiloToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Kilo authentication...")

	state := fmt.Sprintf("kilo-%d", time.Now().UnixNano())
	authSvc := kiloauth.NewKiloAuth()

	deviceFlow, errStart := authSvc.InitiateDeviceFlow(ctx)
	if errStart != nil {
		log.Errorf("Failed to start Kilo device flow: %v", errStart)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURL)
	if authURL == "" {
		log.Error("Kilo device flow returned empty verification URL")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}

	RegisterOAuthSession(state, "kilo")

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "kilo")

		fmt.Println("Waiting for Kilo authentication...")
		status, errWait := authSvc.PollForToken(pollCtx, deviceFlow.Code)
		if errWait != nil {
			if !IsOAuthSessionPending(state, "kilo") {
				return
			}
			log.Errorf("Kilo authentication failed: %v", errWait)
			SetOAuthSessionError(state, oauthSessionErrorWithCause("Authentication failed", errWait))
			return
		}
		if !IsOAuthSessionPending(state, "kilo") {
			return
		}
		if status == nil || strings.TrimSpace(status.Token) == "" {
			log.Error("Kilo token poll returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		email := strings.TrimSpace(status.UserEmail)
		orgID := ""
		model := ""
		profile, errProfile := authSvc.GetProfile(pollCtx, status.Token)
		if errProfile != nil {
			log.Warnf("Kilo profile fetch failed: %v", errProfile)
		} else if profile != nil {
			if email == "" {
				email = strings.TrimSpace(profile.Email)
			}
			if len(profile.Orgs) > 0 {
				orgID = strings.TrimSpace(profile.Orgs[0].ID)
			}
		}
		if defaults, errDefaults := authSvc.GetDefaults(pollCtx, status.Token, orgID); errDefaults != nil {
			log.Warnf("Kilo defaults fetch failed: %v", errDefaults)
		} else if defaults != nil {
			model = strings.TrimSpace(defaults.Model)
		}
		if email == "" {
			email = "kilo"
		}

		ts := &kiloauth.KiloTokenStorage{
			Token:          status.Token,
			OrganizationID: orgID,
			Model:          model,
			Email:          email,
			Type:           "kilo",
		}
		fileName := kiloauth.CredentialFileName(email)
		label := email

		metadata := map[string]any{
			"type":                   "kilo",
			"kilocodeToken":          ts.Token,
			"kilocodeOrganizationId": ts.OrganizationID,
			"kilocodeModel":          ts.Model,
			"email":                  email,
			"auth_kind":              "oauth",
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "kilo",
			FileName: fileName,
			Label:    label,
			Storage:  ts,
			Metadata: metadata,
			Attributes: map[string]string{
				"auth_kind": "oauth",
			},
		}
		if errGuard := guardOAuthSessionPendingForSave(state, "kilo"); errGuard != nil {
			return
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		if errSave != nil {
			log.Errorf("Failed to save Kilo token to file: %v", errSave)
			SetOAuthSessionError(state, "Failed to save token to file")
			return
		}

		CompleteOAuthSession(state)
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use Kilo services through this CLI")
	}()

	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.Code); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	} else {
		response["expires_in"] = 300
	}
	c.JSON(http.StatusOK, response)
}

// RequestAlysisToken implements GET /v0/management/alysis-auth-url.
// Alysis uses an RFC 8628-style device flow (no local callback): POST
// /functions/v1/device-code then poll /functions/v1/device-token until the
// user approves the code on https://alysiscode.com/activate.
func (h *Handler) RequestAlysisToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Alysis authentication...")

	state := fmt.Sprintf("alysis-%d", time.Now().UnixNano())
	authSvc := alysisauth.NewAuth()

	grant, errStart := authSvc.InitiateDeviceFlow(ctx)
	if errStart != nil {
		log.Errorf("Failed to start Alysis device flow: %v", errStart)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(grant.VerificationURLComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(grant.VerificationURL)
	}
	if authURL == "" {
		log.Error("Alysis device flow returned empty verification URL")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}

	RegisterOAuthSession(state, "alysis")

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "alysis")

		fmt.Println("Waiting for Alysis authentication...")
		status, errWait := authSvc.PollForToken(pollCtx, grant.DeviceCode)
		if errWait != nil {
			if !IsOAuthSessionPending(state, "alysis") {
				return
			}
			log.Errorf("Alysis authentication failed: %v", errWait)
			SetOAuthSessionError(state, oauthSessionErrorWithCause("Authentication failed", errWait))
			return
		}
		if !IsOAuthSessionPending(state, "alysis") {
			return
		}
		if status == nil || strings.TrimSpace(status.Key) == "" {
			log.Error("Alysis token poll returned empty gateway key")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		ts := &alysisauth.TokenStorage{
			Key:  status.Key,
			Type: "alysis",
		}
		fileName := alysisauth.CredentialFileName("")
		label := "Alysis Code Pro"

		metadata := map[string]any{
			"type":       "alysis",
			"gatewayKey": ts.Key,
			"email":      "",
			"auth_kind":  "oauth",
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "alysis",
			FileName: fileName,
			Label:    label,
			Storage:  ts,
			Metadata: metadata,
			Attributes: map[string]string{
				"auth_kind": "oauth",
			},
		}
		if errGuard := guardOAuthSessionPendingForSave(state, "alysis"); errGuard != nil {
			return
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		if errSave != nil {
			log.Errorf("Failed to save Alysis token to file: %v", errSave)
			SetOAuthSessionError(state, "Failed to save token to file")
			return
		}

		CompleteOAuthSession(state)
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use Alysis Code Pro services through this CLI")
	}()

	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(grant.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if grant.ExpiresIn > 0 {
		response["expires_in"] = grant.ExpiresIn
	} else {
		response["expires_in"] = 900
	}
	c.JSON(http.StatusOK, response)
}

// RequestKiroToken implements GET /v0/management/kiro-auth-url.
// Mirrors kiro-lb's dashboard device login: the operator picks Builder ID
// (default), Google, or GitHub via the provider query, approves in the
// browser, and the resulting refresh token is registered as a Kiro auth file.
// No local callback is needed — the management handler polls upstream.
func (h *Handler) RequestKiroToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	providerParam := strings.TrimSpace(c.Query("provider"))
	if strings.EqualFold(providerParam, "apikey") {
		h.registerKiroAPIKeyAuth(c, ctx)
		return
	}

	kind, errKind := kiro.ParseDeviceLoginKind(providerParam)
	if errKind != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errKind.Error()})
		return
	}

	fmt.Printf("Initializing Kiro authentication (%s)...\n", kind)

	client := kiro.NewDeviceLoginClient(h.cfg)
	var flow *kiro.DeviceLoginFlow
	var errStart error
	if kind == kiro.DeviceLoginIDC {
		startURL, region := kiroIDCQueryParams(c)
		if startURL == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "startUrl is required for an Identity Center login"})
			return
		}
		flow, errStart = client.StartIDC(ctx, startURL, region)
	} else {
		flow, errStart = client.Start(ctx, kind)
	}
	if errStart != nil {
		log.Errorf("Failed to start Kiro device login: %v", errStart)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}

	authURL := strings.TrimSpace(flow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(flow.VerificationURI)
	}
	if authURL == "" {
		log.Error("Kiro device login returned empty verification URL")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}

	state := fmt.Sprintf("kiro-%d", time.Now().UnixNano())
	RegisterOAuthSession(state, "kiro")

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "kiro")

		fmt.Println("Waiting for Kiro authentication...")
		token, errWait := client.Wait(pollCtx, flow)
		if errWait != nil {
			if !IsOAuthSessionPending(state, "kiro") {
				return
			}
			log.Errorf("Kiro authentication failed: %v", errWait)
			SetOAuthSessionError(state, oauthSessionErrorWithCause("Authentication failed", errWait))
			return
		}
		if !IsOAuthSessionPending(state, "kiro") {
			return
		}

		h.persistKiroToken(ctx, state, kind, token)
	}()

	response := gin.H{
		"status": "ok",
		"url":    authURL,
		"state":  state,
		"flow":   "device",
	}
	if userCode := strings.TrimSpace(flow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	expiresIn := int(flow.ExpiresIn.Seconds())
	if expiresIn <= 0 {
		expiresIn = 300
	}
	response["expires_in"] = expiresIn
	c.JSON(http.StatusOK, response)
}

// persistKiroToken writes a completed Kiro login as an auth file and closes the
// session. Device logins and API-key logins share it so the stored shape stays
// identical whichever path produced the credential.
func (h *Handler) persistKiroToken(ctx context.Context, state string, kind kiro.DeviceLoginKind, token *kiro.DeviceLoginToken) {
	tokenData := token.ToTokenData()
	storage := &kiro.KiroTokenStorage{
		Type:         "kiro",
		AccessToken:  tokenData.AccessToken,
		RefreshToken: tokenData.RefreshToken,
		ProfileArn:   tokenData.ProfileArn,
		ExpiresAt:    tokenData.ExpiresAt,
		AuthMethod:   tokenData.AuthMethod,
		Provider:     tokenData.Provider,
		LastRefresh:  time.Now().Format(time.RFC3339),
		ClientID:     tokenData.ClientID,
		ClientSecret: tokenData.ClientSecret,
		Region:       tokenData.Region,
		StartURL:     tokenData.StartURL,
		Email:        tokenData.Email,
	}

	fileName := kiro.GenerateTokenFileName(tokenData)
	label := fmt.Sprintf("kiro-%s", tokenData.AuthMethod)
	if label == "kiro-" {
		label = "kiro"
	}

	metadata := map[string]any{
		"type":          "kiro",
		"access_token":  tokenData.AccessToken,
		"refresh_token": tokenData.RefreshToken,
		"profile_arn":   tokenData.ProfileArn,
		"expires_at":    tokenData.ExpiresAt,
		"auth_method":   tokenData.AuthMethod,
		"provider":      tokenData.Provider,
		"client_id":     tokenData.ClientID,
		"client_secret": tokenData.ClientSecret,
		"email":         tokenData.Email,
		"auth_kind":     "oauth",
	}
	if tokenData.Region != "" {
		metadata["region"] = tokenData.Region
	}
	if tokenData.StartURL != "" {
		metadata["start_url"] = tokenData.StartURL
	}

	attributes := map[string]string{
		"auth_kind": "oauth",
		"email":     tokenData.Email,
		"region":    tokenData.Region,
	}
	if tokenData.ProfileArn != "" {
		attributes["profile_arn"] = tokenData.ProfileArn
	}
	if tokenData.AuthMethod == "builder-id" {
		attributes["source"] = "aws-builder-id"
	} else if tokenData.AuthMethod != "" {
		attributes["source"] = "kiro-" + tokenData.AuthMethod
	} else {
		attributes["source"] = "kiro-device"
	}

	record := &coreauth.Auth{
		ID:         fileName,
		Provider:   "kiro",
		FileName:   fileName,
		Label:      label,
		Storage:    storage,
		Metadata:   metadata,
		Attributes: attributes,
	}

	if errGuard := guardOAuthSessionPendingForSave(state, "kiro"); errGuard != nil {
		return
	}
	savedPath, errSave := h.saveTokenRecord(ctx, record)
	if errSave != nil {
		log.Errorf("Failed to save Kiro token to file: %v", errSave)
		SetOAuthSessionError(state, "Failed to save token to file")
		return
	}

	signedOut := []string{}
	if kind == kiro.DeviceLoginGoogle || kind == kiro.DeviceLoginGitHub {
		signedOut = h.probeKiroSocialCredentials(ctx, fileName)
	}
	completeKiroOAuthSession(state, signedOut)
	fmt.Printf("Kiro authentication successful! Token saved to %s\n", savedPath)
}

// registerKiroAPIKeyAuth validates a Kiro API key (ksk_...), resolves the profile
// it belongs to, and registers it as an auth file. API keys carry no refresh
// token, so there is no polling phase and the session completes inline.
func (h *Handler) registerKiroAPIKeyAuth(c *gin.Context, ctx context.Context) {
	apiKey := strings.TrimSpace(firstNonBlankQueryValue(c, "apiKey", "api_key", "key"))
	if !kiro.IsKiroAPIKey(apiKey) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "apiKey must be a Kiro API key starting with ksk_"})
		return
	}
	region := kiro.NormalizeKiroRegion(firstNonBlankQueryValue(c, "region", "api_region", "apiRegion"))
	profileArn, errResolve := kiro.ResolveKiroAPIKeyProfile(ctx, h.cfg, apiKey, region)
	if errResolve != nil {
		log.WithError(errResolve).Error("Failed to resolve Kiro API key profile")
		if errors.Is(errResolve, kiro.ErrKiroAPIKeyRejected) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Kiro rejected the API key"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to validate the Kiro API key"})
		return
	}

	state := fmt.Sprintf("kiro-%d", time.Now().UnixNano())
	RegisterOAuthSession(state, "kiro")
	go func() {
		h.persistKiroToken(ctx, state, "", &kiro.DeviceLoginToken{
			AccessToken: apiKey,
			ProfileArn:  profileArn,
			Region:      kiro.ResolveKiroAPIKeyRegion(profileArn, region),
			ExpiresIn:   kiro.KiroAPIKeyLifetimeSeconds,
			AuthMethod:  "apikey",
			Provider:    "AWS",
		})
	}()

	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
		"state":  state,
		"flow":   "apikey",
	})
}

// kiroIDCQueryParams reads the Identity Center portal URL and its OIDC region,
// accepting the snake_case spellings the CLI and reference tools use.
func kiroIDCQueryParams(c *gin.Context) (string, string) {
	return firstNonBlankQueryValue(c, "startUrl", "start_url", "startURL"),
		firstNonBlankQueryValue(c, "region", "idc_region", "idcRegion")
}

func firstNonBlankQueryValue(c *gin.Context, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(c.Query(key)); value != "" {
			return value
		}
	}
	return ""
}

// RequestZcodeToken starts the GLM ZCode OAuth flow (UNOFFICIAL, opt-in).
// The user completes Z.AI login in the browser; the broker issues a web-based
// authorize_url (redirect handled by the broker), so no custom protocol
// (zcode://) or manual code pasting is required. The flow provisions a real
// Z.AI API key used against api.z.ai.
func (h *Handler) RequestZcodeToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	state, err := misc.GenerateRandomState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	oauth := zcode.NewOAuth()
	flow, errFlow := oauth.StartCLIFlow(ctx)
	if errFlow != nil {
		log.WithField("provider", "zcode").WithError(errFlow).Error("Failed to start ZCode OAuth flow")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start ZCode OAuth flow"})
		return
	}
	RegisterOAuthSessionWithMetadata(state, "zcode", map[string]any{
		"flow_id":    flow.FlowID,
		"poll_token": flow.PollToken,
	})

	go func() {
		// Honour the broker deadline; fall back to a local cap when the broker
		// did not report expires_at (extension oauth.ts pollCliDeviceFlow).
		deadline := time.Now().Add(5 * time.Minute)
		if !flow.ExpiresAt.IsZero() && flow.ExpiresAt.Before(deadline) {
			deadline = flow.ExpiresAt
		}
		interval := time.Duration(flow.PollIntervalSec) * time.Second
		if interval <= 0 {
			interval = 2 * time.Second
		}
		for {
			if !IsOAuthSessionPending(state, "zcode") {
				return
			}
			if time.Now().After(deadline) {
				SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
				log.Error("Timeout waiting for ZCode OAuth callback")
				return
			}
			result, errPoll := oauth.PollCLIFlow(ctx, flow.FlowID, flow.PollToken)
			if errPoll != nil {
				if !zcode.TransientPollError(errPoll) {
					SetOAuthSessionError(state, oauthSessionErrorWithCause("ZCode broker poll failed", errPoll))
					log.WithFields(log.Fields{"provider": "zcode", "stage": "poll"}).WithError(errPoll).Error("ZCode broker poll failed")
					return
				}
				// Transient broker error; keep polling.
				time.Sleep(interval)
				continue
			}
			switch {
			case result == nil:
				// Broker answered without a status; keep polling.
			case result.Status == "failed":
				SetOAuthSessionError(state, "Z.AI authorization was rejected or cancelled")
				log.WithField("provider", "zcode").Error("ZCode OAuth flow reported failure")
				return
			case result.Ready():
				creds, errExchange := oauth.ProvisionFromUpstream(ctx, result.ZaiAccessToken, result.ZcodeToken)
				if errExchange != nil {
					SetOAuthSessionError(state, oauthSessionErrorWithCause("Failed to provision Z.AI API key", errExchange))
					log.WithFields(log.Fields{"provider": "zcode", "stage": "provision"}).WithError(errExchange).Error("Failed to provision ZCode API key")
					return
				}

				now := time.Now()
				seq := now.UnixNano() % 100000
				idPart := "zcode"
				if creds.Email != "" {
					idPart = sanitizeZcodeIdentifier(creds.Email)
				}
				fileName := fmt.Sprintf("zcode-%s-%05d.json", idPart, seq)

				record := &coreauth.Auth{
					ID:        fileName,
					Provider:  "zcode",
					FileName:  fileName,
					Label:     "zcode",
					Status:    coreauth.StatusActive,
					CreatedAt: now,
					UpdatedAt: now,
					Metadata: map[string]any{
						"type":          "zcode",
						"access_token":  creds.AccessToken,
						"refresh_token": creds.RefreshToken,
						"expires_at":    creds.ExpiresAt.Format(time.RFC3339),
						"email":         creds.Email,
						"account_id":    creds.AccountID,
					},
					Attributes: map[string]string{
						"api_key":  creds.AccessToken,
						"base_url": zcode.DefaultAnthropicBase,
						"email":    creds.Email,
						"source":   "zcode-oauth",
					},
					NextRefreshAfter: creds.ExpiresAt.Add(-24 * time.Hour),
				}
				// Persist the broker JWT and start plan state: the executor's
				// start plan routing reads Metadata["zcode_token"]/["start_plan_active"]
				// after a reload from disk.
				if creds.ZcodeToken != "" {
					record.Metadata["zcode_token"] = creds.ZcodeToken
					record.Attributes["zcode_token"] = creds.ZcodeToken
					record.Metadata["start_plan_active"] = creds.StartPlanActive
				}

				if errGuard := guardOAuthSessionPendingForSave(state, "zcode"); errGuard != nil {
					return
				}
				savedPath, errSave := h.saveTokenRecord(ctx, record)
				if errSave != nil {
					log.WithField("provider", "zcode").WithError(errSave).Error("Failed to save ZCode authentication tokens")
					SetOAuthSessionError(state, "Failed to save authentication tokens")
					return
				}
				log.WithFields(log.Fields{"provider": "zcode", "email": creds.Email, "path": savedPath}).Info("ZCode authentication successful")
				CompleteOAuthSession(state)
				return
			default: // pending
				time.Sleep(interval)
			}
		}
	}()

	c.JSON(http.StatusOK, gin.H{"status": "ok", "url": flow.AuthorizeURL, "state": state})
}

// RequestWorkBuddyToken implements GET /v0/management/workbuddy-auth-url.
// It starts the WorkBuddy device authorization flow (FetchAuthState →
// PollForToken) and persists the resulting auth file in the background.
func (h *Handler) RequestWorkBuddyToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	state := fmt.Sprintf("workbuddy-%d", time.Now().UnixNano())
	authSvc := workbuddyauth.NewWorkBuddyAuth(h.cfg)

	authState, errFetchState := authSvc.FetchAuthState(ctx)
	if errFetchState != nil {
		log.Errorf("Failed to start WorkBuddy auth flow: %v", errFetchState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}

	authURL := strings.TrimSpace(authState.AuthURL)

	RegisterOAuthSession(state, "workbuddy")

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "workbuddy")

		log.Info("Waiting for WorkBuddy authentication...")
		storage, errPoll := authSvc.PollForToken(pollCtx, authState.State)
		if errPoll != nil {
			if !IsOAuthSessionPending(state, "workbuddy") {
				return
			}
			log.Errorf("WorkBuddy authentication failed: %v", errPoll)
			SetOAuthSessionError(state, oauthSessionErrorWithCause("Authentication failed", errPoll))
			return
		}
		if !IsOAuthSessionPending(state, "workbuddy") {
			return
		}

		// Resolve account identity for request headers. Non-fatal on failure.
		if account, errAccount := authSvc.FetchAccountIdentity(pollCtx, authState.State, storage.AccessToken); errAccount != nil {
			log.Warnf("WorkBuddy: failed to fetch account identity: %v", errAccount)
		} else {
			storage.UserID = account.UserID
			storage.EnterpriseID = account.EnterpriseID
			storage.Nickname = account.Nickname
		}
		if storage.UserID == "" {
			storage.UserID, _ = authSvc.DecodeUserID(storage.AccessToken)
		}

		fileName := fmt.Sprintf("workbuddy-%s.json", storage.UserID)
		if storage.UserID == "" {
			fileName = fmt.Sprintf("workbuddy-%d.json", time.Now().UnixNano())
		}

		label := strings.TrimSpace(storage.Nickname)
		if label == "" {
			label = strings.TrimSpace(storage.UserID)
		}
		if label == "" {
			label = "workbuddy-user"
		}

		metadata := map[string]any{
			"type":          "workbuddy",
			"access_token":  storage.AccessToken,
			"refresh_token": storage.RefreshToken,
			"uid":           storage.UserID,
			"domain":        storage.Domain,
			"realm":         storage.Realm,
			"expires_at":    storage.ExpiresAt,
			"enterprise_id": storage.EnterpriseID,
			"nickname":      storage.Nickname,
			"device_token":  storage.DeviceToken,
			"auth_kind":     "oauth",
		}

		record := &coreauth.Auth{
			ID:         fileName,
			Provider:   "workbuddy",
			FileName:   fileName,
			Label:      label,
			Storage:    storage,
			Metadata:   metadata,
			Attributes: map[string]string{"auth_kind": "oauth"},
		}

		if errGuard := guardOAuthSessionPendingForSave(state, "workbuddy"); errGuard != nil {
			return
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		if errSave != nil {
			log.Errorf("Failed to save WorkBuddy token to file: %v", errSave)
			SetOAuthSessionError(state, "Failed to save token to file")
			return
		}

		CompleteOAuthSession(state)
		log.Infof("WorkBuddy authentication successful! Token saved to %s", savedPath)
	}()

	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	response["expires_in"] = 300 // 5 minutes, matching workbuddy maxPollDuration
	c.JSON(200, response)
}

// sanitizeZcodeIdentifier sanitizes an email for use in a filename.
func sanitizeZcodeIdentifier(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return b.String()
}

func (h *Handler) CancelAuthSession(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "missing state"})
		return
	}
	if err := ValidateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}
	_, _, _, metadata, _, _ := GetOAuthSessionDetails(state)
	cancelled := CancelOAuthSession(state)
	if cancelled {
		if callbackServer, okServer := metadata["callback_server"].(*mimocodeauth.OAuthServer); okServer && callbackServer != nil {
			closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
			_ = callbackServer.Close(closeCtx)
			cancelClose()
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "cancelled": cancelled})
}

// Ported from kiro-lb src/pool.rs (1581af9). Probe the auth host even when the
// access token is fresh; a transport failure must not change credential state.
func (h *Handler) probeKiroSocialCredentials(ctx context.Context, exceptID string) []string {
	signedOut := []string{}
	if h.authManager == nil {
		return signedOut
	}
	for _, auth := range h.authManager.List() {
		if auth.ID == exceptID || auth.Disabled || auth.Status == coreauth.StatusDisabled || !strings.EqualFold(auth.Provider, "kiro") {
			continue
		}
		method, _ := auth.Metadata["auth_method"].(string)
		clientID, _ := auth.Metadata["client_id"].(string)
		clientSecret, _ := auth.Metadata["client_secret"].(string)
		refreshToken, _ := auth.Metadata["refresh_token"].(string)
		if strings.EqualFold(method, "builder-id") || strings.EqualFold(method, "idc") ||
			(clientID != "" && clientSecret != "") || strings.TrimSpace(refreshToken) == "" {
			continue
		}
		cfg := h.cfg
		if auth.ProxyURL != "" {
			copyCfg := config.Config{}
			if cfg != nil {
				copyCfg = *cfg
			}
			copyCfg.ProxyURL = auth.ProxyURL
			cfg = &copyCfg
		}
		token, errRefresh := kiro.NewKiroOAuth(cfg).RefreshTokenWithFingerprint(ctx, refreshToken, auth.ID)
		var refreshErr *kiro.RefreshError
		dead := errors.As(errRefresh, &refreshErr) && refreshErr.CredentialDead()
		if errRefresh != nil && !dead {
			log.WithField("auth_id", auth.ID).Debug("Kiro social-session probe failed transiently; credential unchanged")
			continue
		}
		current, exists := h.authManager.GetByID(auth.ID)
		if !exists || current.RegistrationEpoch != auth.RegistrationEpoch || coreauth.CredentialsChanged(auth, current) {
			continue
		}
		updated := current.Clone()
		// Persist current metadata, not the login-time token storage snapshot.
		updated.Storage = nil
		if dead {
			updated.Disabled = true
			updated.Status = coreauth.StatusDisabled
			updated.Unavailable = true
			updated.StatusMessage = fmt.Sprintf("Kiro credential signed out after social login (HTTP %d); log in again", refreshErr.HTTPStatus)
			updated.Metadata["disabled"] = true
			updated.Metadata["status_message"] = updated.StatusMessage
		} else {
			updated.Metadata["access_token"] = token.AccessToken
			if strings.TrimSpace(token.RefreshToken) != "" {
				updated.Metadata["refresh_token"] = token.RefreshToken
			}
			updated.Metadata["expires_at"] = token.ExpiresAt
			updated.LastRefreshedAt = time.Now()
			updated.Metadata["last_refresh"] = updated.LastRefreshedAt.Format(time.RFC3339)
			updated.NextRefreshAfter = time.Time{}
		}
		if _, errUpdate := h.authManager.Update(ctx, updated); errUpdate != nil {
			log.WithError(errUpdate).WithField("auth_id", auth.ID).Error("failed to update probed Kiro credential")
			continue
		}
		if store := h.tokenStoreWithBaseDir(); store != nil {
			if _, errSave := store.Save(ctx, updated); errSave != nil {
				log.WithError(errSave).WithField("auth_id", auth.ID).Error("failed to persist probed Kiro credential")
			}
		}
		if dead {
			label := strings.TrimSpace(auth.Label)
			if label == "" {
				label = auth.ID
			}
			signedOut = append(signedOut, label)
		}
	}
	return signedOut
}

// Keep only the public Kiro result in the completed session; generic completion
// deliberately discards OAuth metadata, which may contain secrets.
func completeKiroOAuthSession(state string, signedOut []string) {
	oauthSessions.mu.Lock()
	defer oauthSessions.mu.Unlock()
	now := time.Now()
	oauthSessions.purgeExpiredLocked(now)
	session, ok := oauthSessions.sessions[state]
	if !ok || session.Provider != "kiro" || session.Completed || session.Status != "" {
		return
	}
	session.Completed = true
	session.Metadata = map[string]any{"signedOut": append([]string{}, signedOut...)}
	session.ExpiresAt = now.Add(oauthSessions.completedTTL)
	oauthSessions.sessions[state] = session
}

func (h *Handler) GetAuthStatus(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if err := ValidateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}

	session, ok := oauthSessions.Get(state)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if session.Completed {
		h.writeCompletedOAuthStatus(c, state, session)
		return
	}
	if session.Status != "" {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": session.Status})
		return
	}
	if session.Committing || session.SIWCCommitting {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	provider := session.Provider
	isPlugin := session.Source == oauthSessionSourcePlugin
	metadata := session.Metadata
	sessionProxyURL := strings.TrimSpace(session.ProxyURL)
	h.mu.Lock()
	host := h.pluginHost
	h.mu.Unlock()
	if isPlugin && host != nil && host.HasAuthProvider(provider) {
		ctx := PopulateAuthContext(context.Background(), c)
		if sessionProxyURL != "" {
			ctx = pluginhost.WithOAuthProxyURL(ctx, sessionProxyURL)
		}
		resp, handled, errPoll := host.PollLogin(ctx, provider, state, metadata)
		if handled {
			if errPoll != nil {
				message := redactSessionProxyInString(strings.TrimSpace(errPoll.Error()), sessionProxyURL)
				writePluginPollFailureStatus(c, state, message)
				return
			}
			switch resp.Status {
			case "", pluginapi.AuthLoginStatusPending:
				writeNonCommitPluginPollStatus(c, state, true)
				return
			case pluginapi.AuthLoginStatusError:
				message := redactSessionProxyInString(strings.TrimSpace(resp.Message), sessionProxyURL)
				writePluginPollFailureStatus(c, state, message)
				return
			case pluginapi.AuthLoginStatusSuccess:
				if errGuard := claimOAuthSessionCommit(state, provider); errGuard != nil {
					writeNonCommitPluginPollStatus(c, state, false)
					return
				}
				records := pluginLoginPollAuthsWithProvider(host, provider, resp)
				authDir := h.currentHandlerAuthDir()
				for _, record := range records {
					coreauth.NormalizePluginPersistFileName(authDir, record)
				}
				if len(records) == 0 {
					FailOAuthSessionCommit(state, "Authentication failed")
					c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Authentication failed"})
					return
				}
				target, hasTarget := GetOAuthSessionTarget(state)
				isTargeted := hasTarget && strings.TrimSpace(target.AuthID) != ""
				if isTargeted {
					if !applyPluginOAuthRecoveryTarget(target, provider, records) {
						FailOAuthSessionCommit(state, "Authenticated account does not match target credential")
						c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Authenticated account does not match target credential"})
						return
					}
					ctx = withTargetedOAuthSave(ctx)
				}
				var hadPrevAuth bool
				var prevVersion uint64
				var prevEpoch uint64
				if isTargeted && len(records) == 1 && records[0] != nil && h != nil && h.authManager != nil {
					if existing, okExisting := h.authManager.GetByID(records[0].ID); okExisting && existing != nil {
						hadPrevAuth = true
						prevVersion = existing.CredentialVersion
						prevEpoch = existing.RegistrationEpoch
					}
				}
				for _, record := range records {
					applySessionProxyToAuthRecord(record, sessionProxyURL)
				}
				if errSave := h.savePluginLoginRecords(ctx, records); errSave != nil {
					log.WithError(errSave).WithField("provider", provider).Error("failed to save plugin auth tokens")
					FailOAuthSessionCommit(state, "Failed to save authentication tokens")
					c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Failed to save authentication tokens"})
					return
				}
				if isTargeted && len(records) == 1 && records[0] != nil {
					record := records[0]
					savedGrantHash := authGrantFingerprint(record)
					var adopted bool
					var adoptedVersion uint64
					var adoptedEpoch uint64
					var adoptErr string
					if h != nil && h.authManager != nil {
						if runtimeAuth, okRuntime := h.authManager.GetByID(record.ID); okRuntime && runtimeAuth != nil {
							if authGrantFingerprint(runtimeAuth) == savedGrantHash || runtimeAuth.AdoptedGrantHash == savedGrantHash {
								adopted = true
								adoptedVersion = runtimeAuth.CredentialVersion
								adoptedEpoch = runtimeAuth.RegistrationEpoch
							} else {
								adoptErr = "Credential saved to storage, but runtime did not adopt the new credential version"
							}
						} else {
							adoptErr = "Credential saved to storage, but was not registered in active runtime"
						}
					}
					var verifyErr string
					if adopted && target.VerifyAfterLogin && h != nil && h.authManager != nil {
						if _, errVerify := h.authManager.VerifyInference(ctx, record.ID, target.VerifyModel); errVerify != nil {
							verifyErr = coreauth.SanitizeRenewalMessage(errVerify.Error())
						}
					}
					CompleteOAuthSessionWithOutcome(state, record.ID, savedGrantHash, true, adopted, hadPrevAuth, prevVersion, prevEpoch, adoptedVersion, adoptedEpoch, adoptErr, verifyErr)
					if completedSession, okSession := oauthSessions.Get(state); okSession {
						h.writeCompletedOAuthStatus(c, state, completedSession)
						return
					}
				}
				CompleteOAuthSession(state)
				c.JSON(http.StatusOK, gin.H{"status": "ok"})
				return
			default:
				c.JSON(http.StatusOK, gin.H{"status": "wait"})
				return
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "wait"})
}

func (h *Handler) writeCompletedOAuthStatus(c *gin.Context, state string, session oauthSession) {
	resp := gin.H{"status": "ok"}
	if session.Provider == "kiro" {
		if signedOut, okSignedOut := session.Metadata["signedOut"]; okSignedOut {
			resp["signedOut"] = signedOut
		}
	}
	if session.AuthID != "" {
		resp["auth_id"] = session.AuthID
		resp["saved"] = session.Saved
		var adoptedAuth *coreauth.Auth
		var adoptErr string
		if h != nil && h.authManager != nil {
			if candidate, okAuth := h.lookupRuntimeAuthForOAuthOutcome(session.AuthID, session.SavedGrantHash); okAuth && candidate != nil {
				if session.SavedGrantHash != "" {
					if authGrantFingerprint(candidate) == session.SavedGrantHash ||
						candidate.AdoptedGrantHash == session.SavedGrantHash {
						adoptedAuth = candidate
						resolvedID := strings.TrimSpace(candidate.ID)
						idChanged := resolvedID != "" && resolvedID != session.AuthID
						if idChanged {
							session.AuthID = resolvedID
							resp["auth_id"] = resolvedID
						}
						if !session.Adopted || idChanged {
							oauthSessions.MarkAdoptedWithAuthID(state, session.AuthID, candidate.CredentialVersion, candidate.RegistrationEpoch)
							session.Adopted = true
							session.AdoptedVersion = candidate.CredentialVersion
							session.AdoptedEpoch = candidate.RegistrationEpoch
							session.AdoptError = ""
						}
					} else if session.Adopted {
						adoptErr = "Credential was replaced in active runtime after login"
					}
				} else if session.Adopted {
					if (session.AdoptedVersion == 0 && session.AdoptedEpoch == 0) ||
						(candidate.RegistrationEpoch == session.AdoptedEpoch && candidate.CredentialVersion == session.AdoptedVersion) {
						adoptedAuth = candidate
					}
				}
			}
		}
		if adoptErr == "" {
			adoptErr = session.AdoptError
		}
		if adoptedAuth != nil {
			nowUTC := time.Now().UTC()
			resp["adopted"] = true
			resp["recovery_stage"] = adoptedAuth.RecoveryStageAt(nowUTC)
			resp["renewal_state"] = adoptedAuth.RenewalStateAt(nowUTC)
			resp["requires_sign_in"] = adoptedAuth.RequiresSignIn
			resp["inference_verified"] = adoptedAuth.InferenceVerified
			resp["renewal_verified"] = adoptedAuth.RenewalVerified
			resp["quota_blocked"] = adoptedAuth.RecoveryStageAt(nowUTC) == coreauth.RecoveryStageQuotaBlocked
		} else if session.Saved {
			resp["adopted"] = false
			resp["recovery_stage"] = coreauth.RecoveryStageCredentialSaved
			if adoptErr != "" {
				resp["adoption_error"] = adoptErr
			}
		}
		if session.VerifyError != "" {
			resp["verification_error"] = session.VerifyError
		}
	}
	c.JSON(http.StatusOK, resp)
}

func writePluginPollFailureStatus(c *gin.Context, state, message string) {
	errStatus, completed, committing, ok := oauthSessions.FailPendingPoll(state, message)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if completed {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if committing {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "error", "error": errStatus})
}

func writeNonCommitPluginPollStatus(c *gin.Context, state string, allowPendingWait bool) {
	session, ok := oauthSessions.Get(state)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if session.Completed {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if session.Status != "" {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": session.Status})
		return
	}
	if session.Committing || session.SIWCCommitting || allowPendingWait {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
}

func pluginLoginPollAuths(host *pluginhost.Host, resp pluginapi.AuthLoginPollResponse) []*coreauth.Auth {
	return pluginLoginPollAuthsWithProvider(host, "", resp)
}

func pluginLoginPollAuthsWithProvider(host *pluginhost.Host, provider string, resp pluginapi.AuthLoginPollResponse) []*coreauth.Auth {
	if host == nil {
		return nil
	}
	authDatas := resp.Auths
	if len(authDatas) == 0 {
		authDatas = []pluginapi.AuthData{resp.Auth}
	}
	records := make([]*coreauth.Auth, 0, len(authDatas))
	trimmedSessionProvider := strings.ToLower(strings.TrimSpace(provider))
	for _, authData := range authDatas {
		if strings.TrimSpace(authData.Provider) == "" && trimmedSessionProvider != "" {
			authData.Provider = trimmedSessionProvider
		}
		effectivePortal := trimmedSessionProvider
		hasExplicitHint := false
		for _, key := range []string{"oauth_provider", "portal"} {
			if authData.Attributes != nil {
				if v := strings.ToLower(strings.TrimSpace(authData.Attributes[key])); v != "" {
					effectivePortal = v
					hasExplicitHint = true
					break
				}
			}
			if authData.Metadata != nil {
				if raw, ok := authData.Metadata[key].(string); ok {
					if v := strings.ToLower(strings.TrimSpace(raw)); v != "" {
						effectivePortal = v
						hasExplicitHint = true
						break
					}
				}
			}
		}
		if !hasExplicitHint && ojson.ValidBytes(authData.StorageJSON) {
			for _, key := range []string{"oauth_provider", "portal"} {
				value := ojson.GetBytes(authData.StorageJSON, key)
				if value.Type == ojson.String {
					if hint := strings.ToLower(strings.TrimSpace(value.String())); hint != "" {
						effectivePortal = hint
						hasExplicitHint = true
						break
					}
				}
			}
		}
		isMultiEntry := host.HasMultipleAuthProviders(effectivePortal) || host.HasMultipleAuthProviders(authData.Provider)
		if effectivePortal != "" && (!strings.EqualFold(strings.TrimSpace(authData.Provider), effectivePortal) || hasExplicitHint || isMultiEntry) {
			if authData.Metadata == nil {
				authData.Metadata = make(map[string]any)
			}
			authData.Metadata["oauth_provider"] = effectivePortal
			if authData.Attributes == nil {
				authData.Attributes = make(map[string]string)
			}
			authData.Attributes["oauth_provider"] = effectivePortal
		}
		record := host.AuthDataToCoreAuth(authData, "", "")
		if record == nil {
			return nil
		}
		records = append(records, record)
	}
	return records
}

var authIdentityAccountIDKeys = []string{"account_id", "account_uuid", "sub", "user_id", "user_name"}

func authIdentityEmailAndAccountID(auth *coreauth.Auth) (email string, accountID string) {
	if auth == nil {
		return "", ""
	}
	if auth.Metadata != nil {
		for _, key := range authIdentityAccountIDKeys {
			if raw, ok := auth.Metadata[key].(string); ok {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					accountID = trimmed
					break
				}
			}
		}
	}
	if accountID == "" && auth.Attributes != nil {
		for _, key := range authIdentityAccountIDKeys {
			if trimmed := strings.TrimSpace(auth.Attributes[key]); trimmed != "" {
				accountID = trimmed
				break
			}
		}
	}
	email = strings.TrimSpace(authEmail(auth))
	if auth.Storage != nil {
		switch storage := auth.Storage.(type) {
		case *codex.CodexTokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.AccountID)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *claude.ClaudeTokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.AccountUUID)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *xaiauth.TokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.Subject)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *metaauth.MetaTokenStorage:
			if storage != nil && email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	}
	if (accountID == "" || email == "") && auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if accountID == "" {
						for _, key := range authIdentityAccountIDKeys {
							if rawAcc, okAcc := rawMap[key].(string); okAcc {
								if trimmed := strings.TrimSpace(rawAcc); trimmed != "" {
									accountID = trimmed
									break
								}
							}
						}
					}
					if email == "" {
						rawEmail, _ := rawMap["email"].(string)
						email = strings.TrimSpace(rawEmail)
					}
				}
			}
		}
	}
	return email, accountID
}

func authIdentityOrganizationID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if raw, ok := auth.Metadata["organization_uuid"].(string); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				return trimmed
			}
		}
	}
	if auth.Attributes != nil {
		if trimmed := strings.TrimSpace(auth.Attributes["organization_uuid"]); trimmed != "" {
			return trimmed
		}
	}
	if storage, ok := auth.Storage.(*claude.ClaudeTokenStorage); ok && storage != nil {
		if trimmed := strings.TrimSpace(storage.OrganizationUUID); trimmed != "" {
			return trimmed
		}
	}
	if auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if rawOrg, okOrg := rawMap["organization_uuid"].(string); okOrg {
						if trimmed := strings.TrimSpace(rawOrg); trimmed != "" {
							return trimmed
						}
					}
				}
			}
		}
	}
	return ""
}

func applyPluginOAuthRecoveryTarget(target oauthRecoveryTarget, provider string, records []*coreauth.Auth) bool {
	if len(records) != 1 || records[0] == nil {
		return false
	}
	record := records[0]
	if !applyOAuthRecoveryTargetToRecord(target, record) {
		return false
	}
	if trimmedProvider := strings.ToLower(strings.TrimSpace(provider)); trimmedProvider != "" {
		if record.Metadata == nil {
			record.Metadata = make(map[string]any)
		}
		record.Metadata["oauth_provider"] = trimmedProvider
		record.Attributes["oauth_provider"] = trimmedProvider
		if setter, ok := record.Storage.(interface{ SetMetadata(map[string]any) }); ok {
			setter.SetMetadata(record.Metadata)
		}
	}
	return true
}

type savedPluginRecordRollback struct {
	savedPath          string
	diskPath           string
	existedOnDisk      bool
	prevDiskBytes      []byte
	savedDiskBytes     []byte
	hadRuntimeAuth     bool
	hadRecordIDAuth    bool
	hadFileDerivedAuth bool
	prevAuth           *coreauth.Auth
	record             *coreauth.Auth
}

func (h *Handler) candidatePluginRecordPath(record *coreauth.Auth) string {
	if h == nil || record == nil {
		return ""
	}
	if record.Attributes != nil {
		if p := strings.TrimSpace(record.Attributes[coreauth.AttributePath]); p != "" {
			return p
		}
	}
	name := coreauth.EnsureAuthJSONFileName(firstNonEmpty(strings.TrimSpace(record.FileName), strings.TrimSpace(record.ID)))
	if name == "" {
		return ""
	}
	if filepath.IsAbs(name) {
		return name
	}
	if cfg := h.configSnapshot(); cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
		return filepath.Join(cfg.AuthDir, name)
	}
	return ""
}

func (h *Handler) savePluginLoginRecords(ctx context.Context, records []*coreauth.Auth) error {
	if h != nil {
		h.pluginLoginSaveMu.Lock()
		defer h.pluginLoginSaveMu.Unlock()
	}
	rollbacks := make([]savedPluginRecordRollback, 0, len(records))
	for _, record := range records {
		var rb savedPluginRecordRollback
		candidatePath := h.candidatePluginRecordPath(record)
		if candidatePath != "" {
			prevBytes, errRead := os.ReadFile(candidatePath)
			if errRead == nil {
				rb.existedOnDisk = true
				rb.prevDiskBytes = prevBytes
			} else if !os.IsNotExist(errRead) {
				h.rollbackSavedPluginLoginRecords(ctx, rollbacks)
				return fmt.Errorf("read existing auth file %s: %w", candidatePath, errRead)
			}
		}
		if h != nil && h.authManager != nil && record != nil {
			if recID := strings.TrimSpace(record.ID); recID != "" {
				if _, ok := h.authManager.GetByID(recID); ok {
					rb.hadRecordIDAuth = true
				}
			}
			if fileID := h.authIDForPath(candidatePath); fileID != "" {
				if _, ok := h.authManager.GetByID(fileID); ok {
					rb.hadFileDerivedAuth = true
				}
			}
			for _, candidateID := range []string{strings.TrimSpace(record.ID), h.authIDForPath(candidatePath)} {
				if candidateID == "" {
					continue
				}
				if existing, ok := h.authManager.GetByID(candidateID); ok && existing != nil {
					rb.hadRuntimeAuth = true
					rb.prevAuth = existing.Clone()
					break
				}
			}
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		rb.savedPath = strings.TrimSpace(savedPath)
		rb.diskPath = firstNonEmpty(rb.savedPath, candidatePath)
		rb.record = record
		if record != nil && record.Storage != nil {
			if rawer, ok := record.Storage.(interface{ RawJSON() []byte }); ok {
				rb.savedDiskBytes = rawer.RawJSON()
			}
		}
		if rb.savedPath != "" || rb.existedOnDisk || rb.hadRuntimeAuth {
			rollbacks = append(rollbacks, rb)
		}
		if errSave != nil {
			h.rollbackSavedPluginLoginRecords(ctx, rollbacks)
			return errSave
		}
	}
	return nil
}

func jsonPayloadsEqualOrBytesEqual(left, right []byte) bool {
	if strings.TrimSpace(string(left)) == strings.TrimSpace(string(right)) {
		return true
	}
	var leftVal, rightVal any
	if json.Unmarshal(left, &leftVal) != nil || json.Unmarshal(right, &rightVal) != nil {
		return false
	}
	return reflect.DeepEqual(leftVal, rightVal)
}

var errPluginRollbackSuperseded = errors.New("plugin login rollback superseded")

const maxPluginRollbackSymlinkDepth = 40

func splitRawPathParentAndBase(rawPath string) (parent, base string, ok bool) {
	if rawPath == "" || os.IsPathSeparator(rawPath[len(rawPath)-1]) {
		return "", "", false
	}
	volLen := len(filepath.VolumeName(rawPath))
	sepIdx := -1
	for i := len(rawPath) - 1; i >= volLen; i-- {
		if os.IsPathSeparator(rawPath[i]) {
			sepIdx = i
			break
		}
	}
	if sepIdx < volLen {
		base = rawPath[volLen:]
		if base == "" || base == "." || base == ".." {
			return "", "", false
		}
		if volLen > 0 {
			return rawPath[:volLen] + ".", base, true
		}
		return ".", base, true
	}
	base = rawPath[sepIdx+1:]
	if base == "" || base == "." || base == ".." {
		return "", "", false
	}
	return rawPath[:sepIdx+1], base, true
}

func resolveParentThenJoinBase(baseDir, rawPath string) (string, error) {
	rawParent, base, ok := splitRawPathParentAndBase(rawPath)
	if !ok {
		return "", fmt.Errorf("invalid rollback target path %q", rawPath)
	}
	candidateParent := rawParent
	if !filepath.IsAbs(rawPath) && len(filepath.VolumeName(rawPath)) == 0 && !os.IsPathSeparator(rawPath[0]) {
		if baseDir == "" {
			baseDir = "."
		}
		if rawParent == "." {
			candidateParent = baseDir
		} else if os.IsPathSeparator(baseDir[len(baseDir)-1]) {
			candidateParent = baseDir + rawParent
		} else {
			candidateParent = baseDir + string(os.PathSeparator) + rawParent
		}
	}
	resolvedParent, errParent := filepath.EvalSymlinks(candidateParent)
	if errParent != nil {
		return "", errParent
	}
	parentInfo, errStat := os.Stat(resolvedParent)
	if errStat != nil {
		return "", errStat
	}
	if !parentInfo.IsDir() {
		return "", fmt.Errorf("parent path %q is not a directory", resolvedParent)
	}
	return filepath.Join(resolvedParent, base), nil
}

func resolvePluginRollbackTargetPath(diskPath string) (string, error) {
	info, errLstat := os.Lstat(diskPath)
	if errLstat != nil {
		if os.IsNotExist(errLstat) {
			if resolved, errParent := resolveParentThenJoinBase("", diskPath); errParent == nil {
				return resolved, nil
			}
			return diskPath, nil
		}
		return "", errLstat
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if resolved, errParent := resolveParentThenJoinBase("", diskPath); errParent == nil {
			return resolved, nil
		}
		return diskPath, nil
	}
	resolved, errEval := filepath.EvalSymlinks(diskPath)
	if errEval == nil {
		return resolved, nil
	}
	if !os.IsNotExist(errEval) {
		return "", errEval
	}

	current, errInit := resolveParentThenJoinBase("", diskPath)
	if errInit != nil {
		return "", errInit
	}
	for depth := 0; depth < maxPluginRollbackSymlinkDepth; depth++ {
		stepInfo, errStep := os.Lstat(current)
		if errStep != nil {
			if os.IsNotExist(errStep) {
				return current, nil
			}
			return "", errStep
		}
		if stepInfo.Mode()&os.ModeSymlink == 0 {
			return current, nil
		}
		linkTarget, errReadlink := os.Readlink(current)
		if errReadlink != nil {
			return "", errReadlink
		}
		nextPath, errNext := resolveParentThenJoinBase(filepath.Dir(current), linkTarget)
		if errNext != nil {
			return "", errNext
		}
		current = nextPath
	}
	return "", fmt.Errorf("too many symbolic links resolving %s", diskPath)
}

func (h *Handler) restoreOverwrittenPluginRecord(ctx context.Context, rb savedPluginRecordRollback, diskPath string) {
	diskPath = strings.TrimSpace(diskPath)
	if diskPath != "" && len(rb.prevDiskBytes) > 0 {
		targetPath, errResolve := resolvePluginRollbackTargetPath(diskPath)
		if errResolve != nil {
			log.WithError(errResolve).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token")
		} else if errWrite := misc.WriteFileAtomic(targetPath, rb.prevDiskBytes, 0o600); errWrite != nil {
			log.WithError(errWrite).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token")
		}
	}
	if h == nil || (rb.prevAuth == nil && len(rb.prevDiskBytes) == 0) {
		return
	}
	store := h.tokenStoreWithBaseDir()
	if store == nil {
		return
	}
	if _, isFileStore := store.(*sdkAuth.FileTokenStore); isFileStore && diskPath != "" && len(rb.prevDiskBytes) > 0 {
		return
	}
	var diskMeta map[string]any
	if len(rb.prevDiskBytes) > 0 {
		_ = json.Unmarshal(rb.prevDiskBytes, &diskMeta)
	}
	var restoreRecord *coreauth.Auth
	if rb.prevAuth != nil {
		restoreRecord = rb.prevAuth.Clone()
		if len(diskMeta) > 0 {
			restoreRecord.Metadata = diskMeta
		}
	} else {
		provider := ""
		if diskMeta != nil {
			provider, _ = diskMeta["type"].(string)
		}
		if provider == "" && rb.record != nil {
			provider = rb.record.Provider
		}
		fileName := filepath.Base(diskPath)
		id := h.authIDForPath(diskPath)
		if rb.record != nil {
			if fileName == "" || fileName == "." {
				fileName = rb.record.FileName
			}
			if id == "" {
				id = rb.record.ID
			}
		}
		restoreRecord = &coreauth.Auth{
			ID:       firstNonEmpty(id, fileName),
			FileName: fileName,
			Provider: provider,
			Metadata: diskMeta,
			Attributes: map[string]string{
				coreauth.AttributePath: diskPath,
			},
		}
	}
	if len(diskMeta) > 0 {
		if disabled, ok := diskMeta["disabled"].(bool); ok {
			restoreRecord.Disabled = disabled
			if disabled {
				restoreRecord.Status = coreauth.StatusDisabled
			} else if restoreRecord.Status == coreauth.StatusDisabled {
				restoreRecord.Status = coreauth.StatusActive
			}
		}
	}
	if host := h.pluginHostSnapshot(); len(rb.prevDiskBytes) > 0 && host != nil {
		if restored := host.AuthDataToCoreAuth(pluginapi.AuthData{
			Provider:    restoreRecord.Provider,
			ID:          restoreRecord.ID,
			FileName:    restoreRecord.FileName,
			Label:       restoreRecord.Label,
			Prefix:      restoreRecord.Prefix,
			ProxyURL:    restoreRecord.ProxyURL,
			Disabled:    restoreRecord.Disabled,
			StorageJSON: rb.prevDiskBytes,
			Metadata:    restoreRecord.Metadata,
			Attributes:  restoreRecord.Attributes,
		}, diskPath, restoreRecord.FileName); restored != nil {
			restoreRecord.Storage = restored.Storage
		}
	}
	if _, errRestore := store.Save(ctx, restoreRecord); errRestore != nil {
		log.WithError(errRestore).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token in store")
	}
}

func (h *Handler) rollbackSavedPluginLoginRecords(ctx context.Context, rollbacks []savedPluginRecordRollback) {
	for i := len(rollbacks) - 1; i >= 0; i-- {
		rb := rollbacks[i]
		diskPath := strings.TrimSpace(rb.diskPath)
		savedPath := strings.TrimSpace(rb.savedPath)
		if rb.hadRuntimeAuth && rb.prevAuth != nil && h != nil && h.authManager != nil {
			_, _, errModify := h.authManager.Modify(coreauth.WithSkipPersist(ctx), rb.prevAuth.ID, 0, func(current *coreauth.Auth) error {
				currFP := authGrantFingerprint(current)
				if currFP != "" && currFP != authGrantFingerprint(rb.record) && currFP != authGrantFingerprint(rb.prevAuth) {
					return errPluginRollbackSuperseded
				}
				if rb.existedOnDisk && diskPath != "" {
					currentBytes, errRead := os.ReadFile(diskPath)
					if errRead != nil {
						return errPluginRollbackSuperseded
					}
					matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
					if !matchesSaved && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
						return errPluginRollbackSuperseded
					}
					if matchesSaved {
						h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
					}
				} else if savedPath != "" {
					if diskPath != "" {
						if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
							return errPluginRollbackSuperseded
						}
					}
					h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
				}
				*current = *rb.prevAuth.Clone()
				return nil
			})
			if !errors.Is(errModify, errPluginRollbackSuperseded) {
				removeNewID := func(extraID string) {
					if extraID == "" || extraID == rb.prevAuth.ID {
						return
					}
					_ = h.authManager.RemoveIf(ctx, extraID, func(current *coreauth.Auth) bool {
						if current == nil {
							return false
						}
						currFP := authGrantFingerprint(current)
						return currFP == "" || currFP == authGrantFingerprint(rb.record)
					})
				}
				if !rb.hadFileDerivedAuth {
					removeNewID(h.authIDForPath(savedPath))
				}
				if !rb.hadRecordIDAuth && rb.record != nil {
					removeNewID(strings.TrimSpace(rb.record.ID))
				}
			}
			continue
		}

		if !rb.hadRuntimeAuth && h != nil && h.authManager != nil && rb.record != nil {
			primaryID := firstNonEmpty(h.authIDForPath(savedPath), strings.TrimSpace(rb.record.ID))
			if primaryID != "" {
				superseded := false
				diskHandled := false
				removeMatching := func(current *coreauth.Auth) bool {
					if current != nil {
						currFP := authGrantFingerprint(current)
						if currFP != "" && currFP != authGrantFingerprint(rb.record) {
							superseded = true
							return false
						}
					}
					if !diskHandled {
						if rb.existedOnDisk && diskPath != "" {
							if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil {
								matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
								if !matchesSaved && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
									superseded = true
									return false
								}
								if matchesSaved {
									h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
								}
							}
						} else if savedPath != "" {
							if diskPath != "" {
								if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
									superseded = true
									return false
								}
							}
							if errDelete := h.deleteTokenRecord(ctx, savedPath); errDelete != nil {
								log.WithError(errDelete).WithField("path", savedPath).Warn("failed to roll back plugin auth token")
							}
						}
						diskHandled = true
					}
					return current != nil
				}
				_ = h.authManager.RemoveIf(ctx, primaryID, removeMatching)
				if !superseded {
					if altID := strings.TrimSpace(rb.record.ID); altID != "" && altID != primaryID {
						_ = h.authManager.RemoveIf(ctx, altID, removeMatching)
					}
				}
				continue
			}
		}

		diskSuperseded := false
		if rb.existedOnDisk && diskPath != "" {
			currentBytes, errRead := os.ReadFile(diskPath)
			if errRead == nil {
				matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
				if !matchesSaved {
					if !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
						diskSuperseded = true
					}
				} else {
					h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
				}
			}
		} else if savedPath != "" {
			if diskPath != "" {
				if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
					diskSuperseded = true
				}
			}
			if !diskSuperseded {
				if errDelete := h.deleteTokenRecord(ctx, savedPath); errDelete != nil {
					log.WithError(errDelete).WithField("path", savedPath).Warn("failed to roll back plugin auth token")
				}
			}
		}
		if !diskSuperseded && !rb.hadRuntimeAuth && savedPath != "" {
			h.removeAuthsForPath(ctx, savedPath, savedPath)
		}
	}
}

// RequestGoogleUltraToken initiates the Google AI Ultra OAuth flow with PKCE and RFC 9449 DPoP.
func (h *Handler) RequestGoogleUltraToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Google AI Ultra authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}
	login, errLogin := sdkAuth.BeginBrowserLogin(ctx, cfg, "google-ultra", state, cfg != nil && googleultra.ShouldForceReconsent(cfg.AuthDir))
	if errLogin != nil {
		if errors.Is(errLogin, sdkAuth.ErrLoginNotConfigured) {
			c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": errLogin.Error()})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization URL"})
		}
		return
	}
	RegisterOAuthSessionWithProxy(state, "google-ultra", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": login.URL, "state": state, "expires_in": int(login.Lifetime.Seconds())}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/google-ultra/callback")
		if errTarget != nil {
			CancelOAuthSession(state)
			log.WithError(errTarget).Error("failed to compute google-ultra callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(googleultra.CallbackPort, "google-ultra", targetURL); errStart != nil {
			CancelOAuthSession(state)
			log.WithError(errStart).Error("failed to start google-ultra callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(googleultra.CallbackPort, forwarder)
		}

		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-google-ultra-%s.oauth", state))
		defer func() {
			if errRemove := os.Remove(waitFile); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
				log.Warn("Failed to clean up Google AI Ultra OAuth callback file")
			}
		}()

		deadline := time.Now().Add(login.Lifetime)
		var authCode string
		for {
			if !IsOAuthSessionPending(state, "google-ultra") {
				return
			}
			if time.Now().After(deadline) {
				log.Error("google-ultra oauth flow timed out")
				SetOAuthSessionError(state, "OAuth flow timed out")
				return
			}
			if data, errReadFile := os.ReadFile(waitFile); errReadFile == nil {
				var payload map[string]string
				_ = json.Unmarshal(data, &payload)
				_ = os.Remove(waitFile)
				if errStr := strings.TrimSpace(payload["error"]); errStr != "" {
					SetOAuthSessionError(state, "Authentication failed")
					return
				}
				if payloadState := strings.TrimSpace(payload["state"]); payloadState != "" && payloadState != state {
					log.Errorf("google-ultra authentication failed: state mismatch")
					SetOAuthSessionError(state, "Authentication failed: state mismatch")
					return
				}
				authCode = strings.TrimSpace(payload["code"])
				if authCode == "" {
					log.Error("google-ultra authentication failed: code not found")
					SetOAuthSessionError(state, "Authentication failed: code not found")
					return
				}
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		record, errExchange := sdkAuth.CompleteBrowserLogin(ctx, cfg, login.SessionProvider, state, authCode, login.SessionData, nil)
		if errExchange != nil {
			if errors.Is(errExchange, googleultra.ErrScopeMissing) || errors.Is(errExchange, googleultra.ErrMissingRefreshToken) {
				googleultra.MarkReconsentRequired(cfg.AuthDir)
			}
			log.Error("google-ultra token exchange failed")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}
		googleultra.ClearReconsentRequired(cfg.AuthDir)

		if _, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "google-ultra", sessionProxyURL, record, "Failed to save token to file", false); okSaved {
			fmt.Println("Google AI Ultra authentication successful")
		}
	}()

	c.JSON(http.StatusOK, respPayload)
}

// PopulateAuthContext extracts request info and adds it to the context
func PopulateAuthContext(ctx context.Context, c *gin.Context) context.Context {
	info := &coreauth.RequestInfo{
		Query:   c.Request.URL.Query(),
		Headers: c.Request.Header,
	}
	return coreauth.WithRequestInfo(ctx, info)
}
