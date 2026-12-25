package resetcredit

import (
	"context"
	"errors"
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

func (s *Scheduler) checkCodex(ctx context.Context, auth *coreauth.Auth, state *credential) error {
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
	type candidate struct {
		id        string
		expiresAt time.Time
	}
	var expiring []candidate
	for _, credit := range *doc.Credits {
		if credit.ID == "" || credit.ResetType != "codex_rate_limits" {
			continue
		}
		known := state.claims[credit.ID]
		if known != nil && known.pending && credit.Status == "redeemed" {
			return s.markSpent(ctx, auth, state, credit.ID, known)
		}
		if credit.Status != "available" || (known != nil && (known.spent || known.pending)) {
			continue
		}
		expiresAt, errTime := time.Parse(time.RFC3339, credit.ExpiresAt)
		if errTime != nil || !expiresAt.After(now) || expiresAt.Sub(now) > window {
			continue
		}
		if credit.SupportedByPlan != nil && !*credit.SupportedByPlan {
			continue
		}
		expiring = append(expiring, candidate{credit.ID, expiresAt})
	}

	// An unresolved claim is repeated with its own request id, listed or not,
	// until the upstream confirms it. Only a refused repeat lets another credit
	// be tried in the same check.
	for id, known := range state.claims {
		if !known.pending {
			continue
		}
		err := s.claimCodex(ctx, auth, state, id, known)
		if !errors.Is(err, errRefused) {
			return err
		}
		logFor(auth).Warnf("reset credit auto-use: %v", err)
	}

	if len(expiring) == 0 {
		return nil
	}
	// Refused credits go last so that one of them cannot starve the others.
	refusals := func(id string) int {
		if known := state.claims[id]; known != nil {
			return known.refusals
		}
		return 0
	}
	sort.Slice(expiring, func(i, j int) bool {
		if a, b := refusals(expiring[i].id), refusals(expiring[j].id); a != b {
			return a < b
		}
		return expiring[i].expiresAt.Before(expiring[j].expiresAt)
	})
	// One claim per check: the next read shows what is left to clear.
	next := expiring[0]
	claimed := state.claims[next.id]
	if claimed == nil {
		claimed = &claim{expiresAt: next.expiresAt}
	}
	return s.claimCodex(ctx, auth, state, next.id, claimed)
}

func (s *Scheduler) claimCodex(ctx context.Context, auth *coreauth.Auth, state *credential, creditID string, claimed *claim) error {
	account, _ := auth.Metadata["account_id"].(string)
	id := requestID(account, creditID, claimed.remaining, claimed.refusals)
	payload, err := json.Marshal(map[string]string{"redeem_request_id": id, "credit_id": creditID})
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
		return s.markSpent(ctx, auth, state, creditID, claimed)
	case "nothing_to_reset", "no_credit":
		settle(state, creditID, claimed, true)
		return fmt.Errorf("codex credit %q %w: %s", creditID, errRefused, result)
	}
	if refused(code) {
		settle(state, creditID, claimed, true)
		return fmt.Errorf("codex credit %q %w: status %d", creditID, errRefused, code)
	}
	settle(state, creditID, claimed, false)
	return fmt.Errorf("codex credit %q: claim outcome unknown (status %d), will retry with the same request id: %v", creditID, code, errCall)
}
