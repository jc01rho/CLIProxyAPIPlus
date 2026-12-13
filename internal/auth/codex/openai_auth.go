// Package codex provides authentication and token management for OpenAI's Codex API.
// It handles the OAuth2 flow, including generating authorization URLs, exchanging
// authorization codes for tokens, and refreshing expired tokens. The package also
// defines data structures for storing and managing Codex authentication credentials.
package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/oauthform"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

// OAuth configuration constants for OpenAI Codex
const (
	AuthURL             = "https://auth.openai.com/oauth/authorize"
	TokenURL            = "https://auth.openai.com/oauth/token"
	ClientID            = "app_EMoamEEZ73f0CkXaXp7hrann"
	RedirectURI         = "http://localhost:1455/auth/callback"
	codexRefreshTimeout = 30 * time.Second
)

// CodexAuth handles the OpenAI OAuth2 authentication flow.
// It manages the HTTP client and provides methods for generating authorization URLs,
// exchanging authorization codes for tokens, and refreshing access tokens.
type CodexAuth struct {
	httpClient        *http.Client
	cfg               *config.Config
	siwcAgentNameHint string
	refreshJournal    RefreshJournal
}

var codexRefreshGroup sync.Map // refresh token -> *outerRefreshCall

type outerRefreshCall struct {
	done   chan struct{}
	tokens *CodexTokenData
	err    error
}

// NewCodexAuth creates a new CodexAuth service instance.
// It initializes an HTTP client with proxy settings from the provided configuration.
func NewCodexAuth(cfg *config.Config) *CodexAuth {
	return NewCodexAuthWithProxyURL(cfg, "")
}

// NewCodexAuthWithProxyURL creates a new CodexAuth service instance.
// proxyURL takes precedence over cfg.ProxyURL when non-empty.
func NewCodexAuthWithProxyURL(cfg *config.Config, proxyURL string) *CodexAuth {
	effectiveProxyURL := strings.TrimSpace(proxyURL)
	var sdkCfg config.SDKConfig
	agentNameHint := SIWCAgentNameHint
	if cfg != nil {
		sdkCfg = cfg.SDKConfig
		if effectiveProxyURL == "" {
			effectiveProxyURL = strings.TrimSpace(cfg.ProxyURL)
		}
		agentNameHint = cfg.Codex.EffectiveSignInWithChatGPTIdentifier()
	}
	sdkCfg.ProxyURL = effectiveProxyURL
	var journal RefreshJournal
	if cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
		journal = &FileRefreshJournal{Dir: cfg.AuthDir}
	}
	return &CodexAuth{
		httpClient:        util.SetProxy(&sdkCfg, &http.Client{}),
		cfg:               cfg,
		siwcAgentNameHint: agentNameHint,
		refreshJournal:    journal,
	}
}

// authEndpoint returns the authorization endpoint, checking for config override.
func (o *CodexAuth) authEndpoint() string {
	if o.cfg != nil {
		if ep := o.cfg.GetOAuthEndpointOverride("codex").AuthorizeURL; ep != "" {
			return ep
		}
	}
	return AuthURL
}

// tokenEndpoint returns the token endpoint, checking for config override.
// For refresh operations, RefreshURL is used if set; otherwise TokenURL is used.
func (o *CodexAuth) tokenEndpoint(forRefresh bool) string {
	if o.cfg != nil {
		override := o.cfg.GetOAuthEndpointOverride("codex")
		if forRefresh && override.RefreshURL != "" {
			return override.RefreshURL
		}
		if override.TokenURL != "" {
			return override.TokenURL
		}
	}
	return TokenURL
}

// GenerateAuthURL creates the OAuth authorization URL with PKCE (Proof Key for Code Exchange).
// It constructs the URL with the necessary parameters, including the client ID,
// response type, redirect URI, scopes, and PKCE challenge.
func (o *CodexAuth) GenerateAuthURL(state string, pkceCodes *PKCECodes) (string, error) {
	if pkceCodes == nil {
		return "", fmt.Errorf("PKCE codes are required")
	}

	query := oauthform.Encode(
		oauthform.Pair{Key: "response_type", Value: "code"},
		oauthform.Pair{Key: "client_id", Value: ClientID},
		oauthform.Pair{Key: "redirect_uri", Value: RedirectURI},
		oauthform.Pair{Key: "scope", Value: "openid profile email offline_access"},
		oauthform.Pair{Key: "code_challenge", Value: pkceCodes.CodeChallenge},
		oauthform.Pair{Key: "code_challenge_method", Value: "S256"},
		oauthform.Pair{Key: "id_token_add_organizations", Value: "true"},
		oauthform.Pair{Key: "codex_cli_simplified_flow", Value: "true"},
		oauthform.Pair{Key: "state", Value: state},
		oauthform.Pair{Key: "originator", Value: "opencode"},
	)

	authURL := fmt.Sprintf("%s?%s", o.authEndpoint(), query)
	return authURL, nil
}

// extractAccountIDAndEmail parses an ID token and returns the account ID and email.
// Returns empty strings when the token is missing or unparseable.
func extractAccountIDAndEmail(idToken string) (accountID, email string) {
	if idToken == "" {
		return "", ""
	}
	claims, err := ParseJWTToken(idToken)
	if err != nil {
		log.Warnf("Failed to parse ID token: %v", err)
		return "", ""
	}
	if claims == nil {
		return "", ""
	}
	return claims.GetAccountID(), claims.GetUserEmail()
}

// ExchangeCodeForTokens exchanges an authorization code for access and refresh tokens.
// It performs an HTTP POST request to the OpenAI token endpoint with the provided
// authorization code and PKCE verifier.
func (o *CodexAuth) ExchangeCodeForTokens(ctx context.Context, code string, pkceCodes *PKCECodes) (*CodexAuthBundle, error) {
	return o.ExchangeCodeForTokensWithRedirect(ctx, code, RedirectURI, pkceCodes)
}

// ExchangeCodeForTokensWithRedirect exchanges an authorization code for tokens using
// a caller-provided redirect URI. This supports alternate auth flows such as device
// login while preserving the existing token parsing and storage behavior.
func (o *CodexAuth) ExchangeCodeForTokensWithRedirect(ctx context.Context, code, redirectURI string, pkceCodes *PKCECodes) (*CodexAuthBundle, error) {
	if pkceCodes == nil {
		return nil, fmt.Errorf("PKCE codes are required for token exchange")
	}
	if strings.TrimSpace(redirectURI) == "" {
		return nil, fmt.Errorf("redirect URI is required for token exchange")
	}

	// Field order mirrors cortexkit/openai-auth exchangeCodeForTokens():
	// grant_type, code, redirect_uri, client_id, code_verifier.
	reqBody := oauthform.Encode(
		oauthform.Pair{Key: "grant_type", Value: "authorization_code"},
		oauthform.Pair{Key: "code", Value: code},
		oauthform.Pair{Key: "redirect_uri", Value: strings.TrimSpace(redirectURI)},
		oauthform.Pair{Key: "client_id", Value: ClientID},
		oauthform.Pair{Key: "code_verifier", Value: pkceCodes.CodeVerifier},
	)

	req, err := http.NewRequestWithContext(ctx, "POST", o.tokenEndpoint(false), strings.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create token request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read token response: %w", err)
	}
	// log.Debugf("Token response: %s", string(body))

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token exchange failed with status %d: %s", resp.StatusCode, sanitizeOAuthErrorBody(body))
	}

	// Parse token response
	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}

	if err = json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w", err)
	}

	accountID, email := extractAccountIDAndEmail(tokenResp.IDToken)

	planType := DefaultPlanType
	if claims, errClaims := ParseJWTToken(tokenResp.IDToken); errClaims == nil && claims != nil {
		planType = claims.GetPlanType()
	}
	if accountID == "" && tokenResp.AccessToken != "" {
		// Fallback: try to extract account ID from access token
		if claims, err := ParseJWTToken(tokenResp.AccessToken); err == nil && claims != nil {
			accountID = claims.GetAccountID()
		}
	}

	// Create token data
	tokenData := CodexTokenData{
		IDToken:      tokenResp.IDToken,
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		AccountID:    accountID,
		Email:        email,
		PlanType:     planType,
		Expire:       time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}

	// Create auth bundle
	bundle := &CodexAuthBundle{
		TokenData:   tokenData,
		LastRefresh: time.Now().Format(time.RFC3339),
	}

	return bundle, nil
}

// RefreshTokens refreshes an access token using a refresh token.
// This method is called when an access token has expired. It makes a request to the
// token endpoint to obtain a new set of tokens.
func (o *CodexAuth) RefreshTokens(ctx context.Context, refreshToken string) (*CodexTokenData, error) {
	if refreshToken == "" {
		return nil, fmt.Errorf("refresh token is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	call := &outerRefreshCall{done: make(chan struct{})}
	active, joined := codexRefreshGroup.LoadOrStore(refreshToken, call)
	if joined {
		other := active.(*outerRefreshCall)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-other.done:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return other.tokens, other.err
		}
	}
	defer func() { close(call.done); codexRefreshGroup.Delete(refreshToken) }()
	refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), codexRefreshTimeout)
	defer cancelRefresh()
	call.err = codexRefreshReadiness(refreshCtx, "Codex")
	if call.err == nil {
		call.tokens, call.err = journalRefresh(refreshCtx, o.journal(ctx), ClientID, refreshToken, func() (*CodexTokenData, error) {
			return o.refreshTokensSingleFlight(refreshCtx, refreshToken)
		}, decodeRefreshReceipt)
	}
	return call.tokens, call.err
}

func (o *CodexAuth) refreshTokensSingleFlight(ctx context.Context, refreshToken string) (*CodexTokenData, error) {
	// Field order mirrors cortexkit/openai-auth codexRefreshFn():
	// grant_type, refresh_token, client_id.
	reqBody := oauthform.Encode(
		oauthform.Pair{Key: "grant_type", Value: "refresh_token"},
		oauthform.Pair{Key: "refresh_token", Value: refreshToken},
		oauthform.Pair{Key: "client_id", Value: ClientID},
	)

	req, errReq := http.NewRequestWithContext(ctx, "POST", o.tokenEndpoint(true), strings.NewReader(reqBody))
	if errReq != nil {
		return nil, &RefreshPreSendError{Stage: "request-create", Cause: errReq}
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, errDo := o.doRefreshRequest(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("token refresh response body close error: %v", errClose)
		}
	}()

	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return nil, &RefreshOutcomeUnknownError{Stage: "response-read", Cause: errRead}
	}

	if resp.StatusCode != http.StatusOK {
		errResponse := fmt.Errorf("token refresh failed with status %d: %s", resp.StatusCode, sanitizeOAuthErrorBody(body))
		if isNonRetryableRefreshErr(errResponse) {
			return nil, errResponse
		}
		return nil, &RefreshOutcomeUnknownError{Stage: "response-status", Cause: errResponse}
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}

	if !ojson.ValidBytes(body) {
		return nil, &RefreshOutcomeUnknownError{Stage: "response-decode"}
	}
	response := ojson.ParseBytes(body)
	tokenResp.AccessToken = response.Get("access_token").String()
	tokenResp.RefreshToken = response.Get("refresh_token").String()
	tokenResp.IDToken = response.Get("id_token").String()
	tokenResp.ExpiresIn = int(response.Get("expires_in").Int())
	if response.Get("access_token").Type != ojson.String || strings.TrimSpace(tokenResp.AccessToken) == "" || response.Get("expires_in").Type != ojson.Number || tokenResp.ExpiresIn <= 0 || response.Get("refresh_token").Type != ojson.String || strings.TrimSpace(tokenResp.RefreshToken) == "" {
		return nil, &RefreshOutcomeUnknownError{Stage: "response-decode"}
	}

	// Extract account ID from ID token
	claims, errParseJWT := ParseJWTToken(tokenResp.IDToken)
	if errParseJWT != nil {
		log.Warnf("Failed to parse refreshed ID token: %v", errParseJWT)
	}

	accountID := ""
	email := ""
	planType := DefaultPlanType
	if claims != nil {
		accountID = claims.GetAccountID()
		email = claims.GetUserEmail()
		planType = claims.GetPlanType()
	}

	return &CodexTokenData{
		IDToken:      tokenResp.IDToken,
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		AccountID:    accountID,
		Email:        email,
		PlanType:     planType,
		Expire:       time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}, nil
}

// CreateTokenStorage creates a new CodexTokenStorage from a CodexAuthBundle.
// It populates the storage struct with token data, user information, and timestamps.
func (o *CodexAuth) CreateTokenStorage(bundle *CodexAuthBundle) *CodexTokenStorage {
	planType := DefaultPlanType
	if bundle != nil && strings.TrimSpace(bundle.TokenData.PlanType) != "" {
		planType = strings.TrimSpace(bundle.TokenData.PlanType)
	}
	storage := &CodexTokenStorage{
		IDToken:      bundle.TokenData.IDToken,
		AccessToken:  bundle.TokenData.AccessToken,
		RefreshToken: bundle.TokenData.RefreshToken,
		AccountID:    bundle.TokenData.AccountID,
		LastRefresh:  bundle.LastRefresh,
		Email:        bundle.TokenData.Email,
		Expire:       bundle.TokenData.Expire,
		PlanType:     planType,
	}

	return storage
}

// RefreshTokensWithRetry refreshes tokens with a built-in retry mechanism.
// It attempts to refresh the tokens up to a specified maximum number of retries,
// with an exponential backoff strategy to handle transient network errors.
func (o *CodexAuth) RefreshTokensWithRetry(ctx context.Context, refreshToken string, maxRetries int) (*CodexTokenData, error) {
	if maxRetries <= 0 {
		maxRetries = 1
	}
	var lastErr error

	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			// Wait before retry
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}

		tokenData, err := o.RefreshTokens(ctx, refreshToken)
		if err == nil {
			return tokenData, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, ErrSIWCRefreshDeferred) {
			return nil, err
		}
		if isNonRetryableRefreshErr(err) {
			log.Warnf("Token refresh attempt %d failed with non-retryable error: %v", attempt+1, err)
			return nil, err
		}

		lastErr = err
		log.Warnf("Token refresh attempt %d failed: %v", attempt+1, err)
	}

	return nil, fmt.Errorf("token refresh failed after %d attempts: %w", maxRetries, lastErr)
}

func isNonRetryableRefreshErr(err error) bool {
	if err == nil || IsRefreshPreSendError(err) {
		return false
	}
	if IsRefreshOutcomeUnknown(err) {
		return true
	}
	raw := strings.ToLower(err.Error())
	for _, token := range []string{
		"refresh_token_reused",
		"refresh_token_expired",
		"refresh_token_invalidated",
		"token_revoked",
		"invalid_grant",
		"invalid_client",
		"status 401",
		"401 unauthorized",
		"request failed (401)",
	} {
		if strings.Contains(raw, token) {
			return true
		}
	}
	return false
}

// UpdateTokenStorage updates an existing CodexTokenStorage with new token data.
// This is typically called after a successful token refresh to persist the new credentials.
func (o *CodexAuth) UpdateTokenStorage(storage *CodexTokenStorage, tokenData *CodexTokenData) {
	if storage == nil || tokenData == nil {
		return
	}
	storage.IDToken = tokenData.IDToken
	storage.AccessToken = tokenData.AccessToken
	storage.RefreshToken = tokenData.RefreshToken
	storage.AccountID = tokenData.AccountID
	storage.LastRefresh = time.Now().Format(time.RFC3339)
	storage.Email = tokenData.Email
	storage.Expire = tokenData.Expire
	planType := DefaultPlanType
	if strings.TrimSpace(tokenData.PlanType) != "" {
		planType = strings.TrimSpace(tokenData.PlanType)
	}
	storage.PlanType = planType
}

func sanitizeOAuthErrorBody(body []byte) string {
	return oauthform.MaskSensitive(strings.TrimSpace(string(body)))
}

// SetHTTPClient supplies the host credential transport for grant exchanges.
func (o *CodexAuth) SetHTTPClient(client *http.Client) { o.httpClient = client }
