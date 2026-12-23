package auth

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func executePooledAlias(t *testing.T, f aliasAvailabilityFixture, count int) []string {
	t.Helper()
	got := make([]string, 0, count)
	for range count {
		payload, err := f.run(t, "execute", "unwrapped")
		if err != nil {
			t.Fatalf("execute pooled alias: %v", err)
		}
		got = append(got, payload)
	}
	return got
}

func TestOAuthAliasPoolRotatesTargets(t *testing.T) {
	f := newAliasAvailabilityFixture(t, &RoundRobinSelector{}, "oauth-glm", false)
	first, second := f.auth.ID+":glm-5.3", f.auth.ID+":glm-5.3-flash"

	got := executePooledAlias(t, f, 4)

	if want := []string{first, second, first, second}; !slices.Equal(got, want) {
		t.Fatalf("pooled alias calls = %v, want %v", got, want)
	}
}

func TestOAuthAliasPoolFailsOverToHealthyTarget(t *testing.T) {
	withQuotaCooldownEnabled(t)
	targets := []string{"glm-5.3", "glm-5.3-flash"}
	for index, failing := range targets {
		t.Run(failing, func(t *testing.T) {
			f := newAliasAvailabilityFixture(t, &RoundRobinSelector{}, "oauth-glm", false)
			f.executor.failFor = map[string]error{failing: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "synthetic quota"}}
			healthy := f.auth.ID + ":" + targets[1-index]

			got := executePooledAlias(t, f, 4)

			if want := []string{healthy, healthy, healthy, healthy}; !slices.Equal(got, want) {
				t.Fatalf("pooled alias calls = %v, want %v", got, want)
			}
			if calls := f.executor.ExecuteCalls(); len(calls) != 5 {
				t.Fatalf("upstream calls = %v, want the cooling target tried once", calls)
			}
		})
	}
}

func TestOAuthAliasPoolSkipsExcludedTarget(t *testing.T) {
	f := newAliasAvailabilityFixture(t, &RoundRobinSelector{}, "oauth-glm", false)
	stored, _ := f.manager.GetByID(f.auth.ID)
	stored.Attributes = map[string]string{"excluded_models": "glm-5.3"}
	if _, err := f.manager.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	allowed := f.auth.ID + ":glm-5.3-flash"

	got := executePooledAlias(t, f, 2)

	if want := []string{allowed, allowed}; !slices.Equal(got, want) {
		t.Fatalf("pooled alias calls = %v, want %v", got, want)
	}
}

func TestOAuthAliasPoolSendsNothingWhenEveryTargetExcluded(t *testing.T) {
	f := newAliasAvailabilityFixture(t, &RoundRobinSelector{}, "oauth-glm", false)
	stored, _ := f.manager.GetByID(f.auth.ID)
	stored.Attributes = map[string]string{"excluded_models": "glm-5.3,glm-5.3-flash"}
	if _, err := f.manager.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}

	if payload, err := f.run(t, "execute", "unwrapped"); err == nil {
		t.Fatalf("excluded pool served payload %q, want an error", payload)
	}
	if calls := f.executor.ExecuteCalls(); len(calls) != 0 {
		t.Fatalf("upstream calls = %v, want none", calls)
	}
	if selected, err := f.manager.SelectAuth(context.Background(), f.auth.Provider, f.route, cliproxyexecutor.Options{}); err == nil {
		t.Fatalf("excluded pool selected %v, want no eligible credential", selected.ID)
	}
	current, _ := f.manager.GetByID(f.auth.ID)
	if projection := f.manager.clientModelProjectionForAuth(current, f.route, time.Now()); !projection.Suspended {
		t.Fatalf("excluded pool projection = %+v, want suspended", projection)
	}
}

func TestOAuthAliasPoolRotatesAccountAliases(t *testing.T) {
	f := newAliasAvailabilityFixture(t, &RoundRobinSelector{}, "oauth-glm", false)
	f.manager.SetOAuthModelAlias(nil)
	stored, _ := f.manager.GetByID(f.auth.ID)
	SetOAuthModelAliasesAttribute(stored, []internalconfig.OAuthModelAlias{
		{Name: "glm-5.3-flash", Alias: "glm", Fork: true},
		{Name: "glm-5.3", Alias: "glm", Fork: true},
	})
	if _, err := f.manager.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	first, second := f.auth.ID+":glm-5.3-flash", f.auth.ID+":glm-5.3"

	got := executePooledAlias(t, f, 3)

	if want := []string{first, second, first}; !slices.Equal(got, want) {
		t.Fatalf("pooled alias calls = %v, want %v", got, want)
	}
}

func TestOAuthModelAliasesForAuthKeepsPoolsAndShadowsChannel(t *testing.T) {
	attributes := map[string]string{}
	auth := &Auth{Attributes: attributes}
	SetOAuthModelAliasesAttribute(auth, []internalconfig.OAuthModelAlias{
		{Name: "account-a", Alias: "pooled"}, {Name: "account-b", Alias: "pooled"},
	})
	global := []internalconfig.OAuthModelAlias{
		{Name: "channel-a", Alias: "pooled"},
		{Name: "channel-b", Alias: "shared"}, {Name: "channel-c", Alias: "shared"},
	}

	merged := OAuthModelAliasesForAuth(auth.Attributes, global)

	names := make([]string, 0, len(merged))
	for _, entry := range merged {
		names = append(names, entry.Name)
	}
	if want := []string{"account-a", "account-b", "channel-b", "channel-c"}; !slices.Equal(names, want) {
		t.Fatalf("merged alias targets = %v, want %v", names, want)
	}
}

func TestOAuthAliasPoolYieldsToAccountAlias(t *testing.T) {
	f := newAliasAvailabilityFixture(t, &RoundRobinSelector{}, "oauth-glm", false)
	stored, _ := f.manager.GetByID(f.auth.ID)
	SetOAuthModelAliasesAttribute(stored, []internalconfig.OAuthModelAlias{{Name: "glm-5.3-flash", Alias: "glm", Fork: true}})
	if _, err := f.manager.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	account := f.auth.ID + ":glm-5.3-flash"

	got := executePooledAlias(t, f, 2)

	if want := []string{account, account}; !slices.Equal(got, want) {
		t.Fatalf("pooled alias calls = %v, want %v", got, want)
	}
}

func TestPublishOAuthAliasesWithPools(t *testing.T) {
	type model struct{ id string }
	pool := []internalconfig.OAuthModelAlias{{Name: "up-a", Alias: "pooled"}, {Name: "up-b", Alias: "pooled"}}
	forked := []internalconfig.OAuthModelAlias{{Name: "up-a", Alias: "pooled", Fork: true}, {Name: "up-b", Alias: "pooled", Fork: true}}
	for name, tc := range map[string]struct {
		aliases []internalconfig.OAuthModelAlias
		catalog []string
		want    []string
	}{
		"alias published once":      {pool, []string{"up-a", "up-b", "other"}, []string{"pooled", "other"}},
		"fork keeps members":        {forked, []string{"up-a", "up-b"}, []string{"up-a", "pooled", "up-b"}},
		"real model owns the name":  {pool, []string{"pooled", "up-a", "up-b"}, []string{"pooled", "up-a", "up-b"}},
		"real model listed between": {pool, []string{"up-a", "pooled", "up-b"}, []string{"pooled"}},
	} {
		t.Run(name, func(t *testing.T) {
			catalog := make([]*model, 0, len(tc.catalog))
			for _, id := range tc.catalog {
				catalog = append(catalog, &model{id})
			}

			published := PublishOAuthAliases(tc.aliases, catalog,
				func(m *model) string { return m.id },
				func(_ *model, _ string, entry internalconfig.OAuthModelAlias) *model { return &model{entry.Alias} })

			ids := make([]string, 0, len(published))
			for _, m := range published {
				ids = append(ids, m.id)
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("published models = %v, want %v", ids, tc.want)
			}
		})
	}
}
