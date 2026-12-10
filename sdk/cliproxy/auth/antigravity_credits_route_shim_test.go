package auth

// The helpers below keep the pre-existing test-facing signatures of the credits
// fallback check. They exist only in test builds: production callers use
// shouldAttemptAntigravityCreditsFallbackForRoute with a required routeModel, so
// no production path can skip the fork guard that keeps a Claude/GPT route out
// of the credits retry (#21).

// shouldAttemptAntigravityCreditsFallback forwards an optional routeModel.
func shouldAttemptAntigravityCreditsFallback(m *Manager, lastErr error, providers []string, routeModel ...string) bool {
	model := ""
	if len(routeModel) > 0 {
		model = routeModel[0]
	}
	return shouldAttemptAntigravityCreditsFallbackForRoute(m, "", lastErr, providers, model)
}

// shouldAttemptAntigravityCreditsFallbackForProvider is upstream's
// four-argument form, called by unmodified upstream tests.
func shouldAttemptAntigravityCreditsFallbackForProvider(m *Manager, provider string, lastErr error, providers []string) bool {
	return shouldAttemptAntigravityCreditsFallbackForRoute(m, provider, lastErr, providers, "")
}
