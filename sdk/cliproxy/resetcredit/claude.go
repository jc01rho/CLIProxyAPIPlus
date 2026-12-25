package resetcredit

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	claudeOrigin     = "https://api.anthropic.com"
	claudeStatusURL  = claudeOrigin + "/api/oauth/usage?cedar_ember=1&skip_spend=1"
	claudeProfileURL = claudeOrigin + "/api/oauth/profile"
	// claudeProgram is the upstream reset-grant program name.
	claudeProgram = "cedar_ember"
)

type claudeStatus struct {
	Eligible      bool          `json:"eligible"`
	AtLimit       bool          `json:"at_limit"`
	CooldownUntil string        `json:"cooldown_until"`
	Grants        []claudeGrant `json:"grants"`
}

type claudeGrant struct {
	ID         string   `json:"id"`
	ResetsLeft int      `json:"resets_left"`
	StartsAt   string   `json:"starts_at"`
	EndsAt     string   `json:"ends_at"`
	Clears     []string `json:"clears"`
	Paused     bool     `json:"paused"`
	// Missing usability flags mean "do not spend".
	UsableNow        *bool              `json:"usable_now"`
	UseRequiresLimit *bool              `json:"use_requires_limit"`
	PercentUsed      map[string]float64 `json:"percent_used"`
	GivesBackWeekly  bool               `json:"gives_back_weekly"`
}

func claudeHeaders() http.Header {
	return http.Header{
		"User-Agent":     {"claude-cli/2.1.280 (external, cli)"},
		"Content-Type":   {"application/json"},
		"Anthropic-Beta": {"oauth-2025-04-20"},
	}
}

func (s *Scheduler) sweepClaude(ctx context.Context, auth *coreauth.Auth) error {
	code, body, err := s.call(ctx, auth, http.MethodGet, claudeStatusURL, claudeHeaders(), nil)
	if err != nil {
		return fmt.Errorf("read claude reset grants: %w", err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("read claude reset grants: status %d", code)
	}
	var doc struct {
		Status *claudeStatus `json:"cedar_ember"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("parse claude reset grants: %w", err)
	}
	if doc.Status == nil {
		return nil
	}
	status := doc.Status

	now := s.now()
	window := s.config().Window()
	type candidate struct {
		grant  claudeGrant
		endsAt time.Time
	}
	var expiring []candidate
	listed := make(map[string]bool, len(status.Grants))
	for _, grant := range status.Grants {
		listed[grant.ID] = true
		endsAt, errTime := time.Parse(time.RFC3339, grant.EndsAt)
		if errTime != nil || !endsAt.After(now) {
			continue
		}
		pending := s.claims[claimKey(auth, grant.ID)]
		if pending != nil && pending.done {
			continue
		}
		// Fewer uses left than when an unresolved claim was sent: it landed.
		if pending != nil && grant.ResetsLeft < pending.remaining {
			return s.markSpent(ctx, auth, grant.ID, endsAt)
		}
		if endsAt.Sub(now) <= window && grant.ResetsLeft > 0 {
			expiring = append(expiring, candidate{grant, endsAt})
		}
	}
	// An eligible account no longer listing a grant with an unresolved claim
	// means the claim landed. An ineligible answer lists nothing and proves none.
	if status.Eligible {
		if id, c := s.unresolved(auth, listed); c != nil {
			return s.markSpent(ctx, auth, id, c.expiresAt)
		}
	}
	sort.Slice(expiring, func(i, j int) bool { return expiring[i].endsAt.Before(expiring[j].endsAt) })

	for _, c := range expiring {
		if reason := claudeBlocker(status, c.grant, now); reason != "" {
			logFor(auth).Infof("reset credit auto-use: not spending claude grant %q: %s", c.grant.ID, reason)
			continue
		}
		// One claim per sweep: the next read shows what is left to clear.
		return s.claimClaude(ctx, auth, c.grant, c.endsAt)
	}
	return nil
}

// claudeBlocker explains why a grant must not be spent now, or returns "".
func claudeBlocker(status *claudeStatus, grant claudeGrant, now time.Time) string {
	switch {
	case !status.Eligible:
		return "account is not eligible"
	case grant.Paused:
		return "grant is paused"
	case grant.UsableNow == nil || !*grant.UsableNow:
		return "grant is not usable now"
	case (grant.UseRequiresLimit == nil || *grant.UseRequiresLimit) && !status.AtLimit:
		return "grant can only be used at the usage limit"
	}
	if t, err := time.Parse(time.RFC3339, grant.StartsAt); err == nil && t.After(now) {
		return "grant has not started"
	}
	if t, err := time.Parse(time.RFC3339, status.CooldownUntil); err == nil && t.After(now) {
		return "reset cooldown is active"
	}
	// Spending a grant with nothing used gains nothing. A grant that gives back
	// weekly usage benefits every reported window, others only the cleared ones.
	known, used := 0, 0
	for window, percent := range grant.PercentUsed {
		if !grant.GivesBackWeekly && len(grant.Clears) > 0 && !slices.Contains(grant.Clears, window) {
			continue
		}
		known++
		if percent > 0 {
			used++
		}
	}
	if known > 0 && used == 0 {
		return "no usage to clear"
	}
	return ""
}

func (s *Scheduler) claimClaude(ctx context.Context, auth *coreauth.Auth, grant claudeGrant, endsAt time.Time) error {
	organization, err := s.claudeOrganization(ctx, auth)
	if err != nil {
		return err
	}
	key := claimKey(auth, grant.ID)
	pending := s.claims[key]
	requestID := ""
	if pending != nil {
		requestID = pending.requestID
	} else {
		requestID = s.newID()
	}
	payload, err := json.Marshal(map[string]string{"program": claudeProgram, "grant_id": grant.ID, "request_id": requestID})
	if err != nil {
		return fmt.Errorf("encode claude reset claim: %w", err)
	}
	// The option may have been switched off while status was being read.
	if !s.config().Claude || ctx.Err() != nil {
		return nil
	}

	target := claudeOrigin + "/api/organizations/" + organization + "/reset_rate_limits"
	code, body, errCall := s.call(ctx, auth, http.MethodPost, target, claudeHeaders(), payload)
	result := ""
	if errCall == nil && code >= 200 && code < 300 {
		var answer struct {
			Result string `json:"result"`
		}
		if json.Unmarshal(body, &answer) == nil {
			result = answer.Result
		}
	}
	switch result {
	case "reset", "already_used":
		return s.markSpent(ctx, auth, grant.ID, endsAt)
	case "not_limited", "cooldown", "ineligible", "unavailable":
	default:
		if !refused(code) {
			if pending == nil {
				s.claims[key] = &claim{requestID: requestID, remaining: grant.ResetsLeft, expiresAt: endsAt}
			}
			return fmt.Errorf("claude grant %q: claim outcome unknown (status %d), will retry with the same request id: %v", grant.ID, code, errCall)
		}
		result = fmt.Sprintf("status %d", code)
	}
	// A refused retry does not prove the earlier unresolved claim failed, so the
	// pending entry stays. A refused first attempt leaves nothing to remember.
	return fmt.Errorf("claude grant %q was not spent: %s", grant.ID, result)
}

func (s *Scheduler) claudeOrganization(ctx context.Context, auth *coreauth.Auth) (string, error) {
	code, body, err := s.call(ctx, auth, http.MethodGet, claudeProfileURL, claudeHeaders(), nil)
	if err != nil {
		return "", fmt.Errorf("read claude profile: %w", err)
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("read claude profile: status %d", code)
	}
	var doc struct {
		Organization struct {
			UUID string `json:"uuid"`
		} `json:"organization"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", fmt.Errorf("parse claude profile: %w", err)
	}
	// The id becomes a URL path segment, so only a well-formed UUID is accepted.
	id, err := uuid.Parse(strings.TrimSpace(doc.Organization.UUID))
	if err != nil {
		return "", fmt.Errorf("claude profile has no usable organization id")
	}
	return id.String(), nil
}
