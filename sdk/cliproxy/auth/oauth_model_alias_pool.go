package auth

import (
	"slices"
	"strings"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Fork: an OAuth alias listed with several upstream models is a model pool,
// rotated and failed over like an OpenAI-compatible alias pool. The first entry
// stays the default mapping for everything that needs a single target.

func appendPoolMember(pool []string, name string) []string {
	if slices.ContainsFunc(pool, func(member string) bool { return strings.EqualFold(member, name) }) {
		return pool
	}
	return append(pool, name)
}

// accountAliasPool returns the models the credential's own aliases list under
// the first matching candidate, and whether any candidate matched.
func accountAliasPool(aliases []internalconfig.OAuthModelAlias, candidates []string) ([]string, bool) {
	for _, candidate := range candidates {
		var members []string
		for _, entry := range aliases {
			if strings.EqualFold(entry.Alias, candidate) {
				members = appendPoolMember(members, entry.Name)
			}
		}
		if len(members) > 0 {
			return members, true
		}
	}
	return nil, false
}

// channelAliasPool returns the pooled models of the first candidate that is an
// alias in the channel table; a single-model alias yields nil.
func (t *OAuthModelAliasTable) channelAliasPool(channel string, candidates []string) []string {
	if t == nil {
		return nil
	}
	for _, candidate := range candidates {
		key := strings.ToLower(strings.TrimSpace(candidate))
		if _, ok := t.reverse[channel][key]; ok {
			return t.pools[channel][key]
		}
	}
	return nil
}

// oauthAliasPool returns the upstream models available to auth for a pooled
// OAuth alias, in configured order and without advancing the rotation. It
// returns nil when requestedModel is not served through a pooled alias.
func (m *Manager) oauthAliasPool(auth *Auth, requestedModel string) []string {
	if m == nil || auth == nil || auth.AuthKind() == AuthKindAPIKey || isConfiguredModelRoutingAuth(auth) ||
		m.usesPublishedModelRoutes(auth) || m.HomeEnabled() {
		return nil
	}
	channel := modelAliasChannel(auth)
	if channel == "" {
		return nil
	}
	requestResult, candidates := modelAliasLookupCandidates(requestedModel)
	members, matched := accountAliasPool(OAuthModelAliasesFromAttributes(authAttributes(auth)), candidates)
	if !matched {
		table, _ := m.oauthModelAlias.Load().(*OAuthModelAliasTable)
		members = table.channelAliasPool(channel, candidates)
	}
	if len(members) < 2 {
		return nil
	}
	// Alias precedence may resolve this request elsewhere, for example when
	// the requested name is itself an upstream model.
	target := routingContextModelKey(m.resolveOAuthUpstreamModel(auth, requestedModel))
	if !slices.ContainsFunc(members, func(member string) bool { return routingContextModelKey(member) == target }) {
		return nil
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	// Despite the name, this resolves the exclusion rules of any OAuth credential.
	excluded := AntigravityExcludedModels(auth, cfg)
	pool := make([]string, 0, len(members))
	for _, member := range members {
		if !AntigravityModelExcluded(member, excluded) {
			pool = append(pool, preserveResolvedModelSuffix(member, requestResult))
		}
	}
	return pool
}

// excludedAliasPool reports an OAuth alias pool whose members are all excluded.
func excludedAliasPool(auth *Auth, pool []string) bool {
	return pool != nil && len(pool) == 0 && !isConfiguredModelRoutingAuth(auth)
}

// poolStateRoute picks the pool member whose state represents the alias: the
// first member that can still serve, so one cooling member never suspends it.
func poolStateRoute(auth *Auth, pool []string, now time.Time) string {
	for _, member := range pool {
		if blocked, _, _ := isAuthBlockedForModel(auth, member, now); !blocked {
			return member
		}
	}
	return pool[0]
}

func oauthModelPoolKey(auth *Auth, requestedModel string) string {
	return "oauth|" + strings.ToLower(auth.ID) + "|" + modelAliasChannel(auth) + "|" + routingContextModelKey(requestedModel)
}
