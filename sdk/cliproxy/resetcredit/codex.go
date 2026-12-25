package resetcredit

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	codexCreditsURL = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	codexConsumeURL = codexCreditsURL + "/consume"
)

type codexCredit struct {
	ID              string `json:"id"`
	ResetType       string `json:"reset_type"`
	Status          string `json:"status"`
	ExpiresAt       string `json:"expires_at"`
	SupportedByPlan *bool  `json:"is_supported_by_plan"`
}

// codexHeaders identify the call as a Codex client, which also makes the
// executor use the original ChatGPT OAuth token.
func codexHeaders(auth *coreauth.Auth) http.Header {
	headers := http.Header{
		"User-Agent":   {"codex-tui/0.149.1 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.149.1)"},
		"Content-Type": {"application/json"},
		"Accept":       {"application/json"},
		"Openai-Beta":  {"codex-1"},
		"Originator":   {"Codex Desktop"},
	}
	if account, _ := auth.Metadata["account_id"].(string); strings.TrimSpace(account) != "" {
		headers.Set("Chatgpt-Account-Id", strings.TrimSpace(account))
	}
	return headers
}

func (s *Scheduler) sweepCodex(ctx context.Context, auth *coreauth.Auth) error {
	code, body, err := s.call(ctx, auth, http.MethodGet, codexCreditsURL, codexHeaders(auth), nil)
	if err != nil {
		return fmt.Errorf("read codex reset credits: %w", err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("read codex reset credits: status %d", code)
	}
	var doc struct {
		Credits *[]codexCredit `json:"credits"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("parse codex reset credits: %w", err)
	}
	if doc.Credits == nil {
		return fmt.Errorf("codex reset credit response has no credits list")
	}

	now := s.now()
	window := s.config().Window()
	available := make(map[string]bool, len(*doc.Credits))
	type candidate struct {
		id        string
		expiresAt time.Time
	}
	var expiring []candidate
	for _, credit := range *doc.Credits {
		if credit.ID == "" || credit.ResetType != "codex_rate_limits" || credit.Status != "available" {
			continue
		}
		available[credit.ID] = true
		expiresAt, errTime := time.Parse(time.RFC3339, credit.ExpiresAt)
		if errTime != nil || !expiresAt.After(now) || expiresAt.Sub(now) > window {
			continue
		}
		if credit.SupportedByPlan != nil && !*credit.SupportedByPlan {
			continue
		}
		if c := s.claims[claimKey(auth, credit.ID)]; c != nil && c.done {
			continue
		}
		expiring = append(expiring, candidate{credit.ID, expiresAt})
	}

	// An unresolved claim whose credit is no longer available landed.
	if id, c := s.unresolved(auth, available); c != nil {
		return s.markSpent(ctx, auth, id, c.expiresAt)
	}

	if len(expiring) == 0 {
		return nil
	}
	sort.Slice(expiring, func(i, j int) bool { return expiring[i].expiresAt.Before(expiring[j].expiresAt) })
	// One claim per sweep: the next read shows what is left to clear.
	return s.claimCodex(ctx, auth, expiring[0].id, expiring[0].expiresAt)
}

func (s *Scheduler) claimCodex(ctx context.Context, auth *coreauth.Auth, creditID string, expiresAt time.Time) error {
	key := claimKey(auth, creditID)
	pending := s.claims[key]
	requestID := ""
	if pending != nil {
		requestID = pending.requestID
	} else {
		requestID = s.newID()
	}
	payload, err := json.Marshal(map[string]string{"redeem_request_id": requestID, "credit_id": creditID})
	if err != nil {
		return fmt.Errorf("encode codex reset claim: %w", err)
	}
	// The option may have been switched off while status was being read.
	if !s.config().Codex || ctx.Err() != nil {
		return nil
	}

	code, body, errCall := s.call(ctx, auth, http.MethodPost, codexConsumeURL, codexHeaders(auth), payload)
	result := ""
	if errCall == nil && code >= 200 && code < 300 {
		var answer struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(body, &answer) == nil {
			result = answer.Code
		}
	}
	switch result {
	case "reset", "already_redeemed":
		return s.markSpent(ctx, auth, creditID, expiresAt)
	case "nothing_to_reset", "no_credit":
	default:
		if !refused(code) {
			if pending == nil {
				s.claims[key] = &claim{requestID: requestID, expiresAt: expiresAt}
			}
			return fmt.Errorf("codex credit %q: claim outcome unknown (status %d), will retry with the same request id: %v", creditID, code, errCall)
		}
		result = fmt.Sprintf("status %d", code)
	}
	return fmt.Errorf("codex credit %q was not spent: %s", creditID, result)
}
