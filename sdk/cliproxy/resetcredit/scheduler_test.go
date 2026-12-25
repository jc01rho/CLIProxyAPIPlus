package resetcredit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const testOrg = "0f8fad5b-d9cb-469f-a165-70867728950e"

var testNow = time.Date(2026, 12, 25, 7, 40, 0, 0, time.UTC)

type reply struct {
	status int
	body   string
	err    error
}

type sent struct {
	authID, method, path, body string
	header                     http.Header
}

type fakeManager struct {
	auths []*coreauth.Auth
	// replies are consumed in order per "METHOD path"; the last one repeats.
	replies map[string][]reply
	sent    []sent
	resets  []string

	mu       sync.Mutex
	resetErr []error
	// gate blocks every request of one credential until it is closed.
	gate   map[string]chan struct{}
	posted chan string
}

func (f *fakeManager) List() []*coreauth.Auth { return append([]*coreauth.Auth(nil), f.auths...) }

func (f *fakeManager) ResetQuota(_ context.Context, id string) (*coreauth.Auth, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets = append(f.resets, id)
	var err error
	if len(f.resetErr) > 0 {
		err, f.resetErr = f.resetErr[0], f.resetErr[1:]
	}
	return nil, nil, err
}

func (f *fakeManager) HttpRequest(_ context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	if gate := f.gate[auth.ID]; gate != nil {
		<-gate
	}
	if req.Method == http.MethodPost && f.posted != nil {
		f.posted <- auth.ID
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	f.sent = append(f.sent, sent{auth.ID, req.Method, req.URL.Path, string(body), req.Header})
	key := req.Method + " " + req.URL.Path
	queue := f.replies[key]
	if len(queue) == 0 {
		return nil, fmt.Errorf("unexpected request %s", key)
	}
	next := queue[0]
	if len(queue) > 1 {
		f.replies[key] = queue[1:]
	}
	if next.err != nil {
		return nil, next.err
	}
	return &http.Response{StatusCode: next.status, Body: io.NopCloser(strings.NewReader(next.body))}, nil
}

func (f *fakeManager) claims() []map[string]string {
	var out []map[string]string
	for _, s := range f.sent {
		if s.method != http.MethodPost {
			continue
		}
		var body map[string]string
		if err := json.Unmarshal([]byte(s.body), &body); err != nil {
			panic(err)
		}
		out = append(out, body)
	}
	return out
}

func oauth(provider string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:       provider + "-a.json",
		Provider: provider,
		Metadata: map[string]any{"type": provider, "email": "a@example.com", "access_token": "token", "account_id": "acct-1"},
	}
}

func run(s *Scheduler) {
	s.tick(context.Background())
	s.running.Wait()
}

func testScheduler(f *fakeManager, cfg *config.ResetCreditAutoUseConfig) (*Scheduler, *time.Time) {
	s := NewScheduler(f, func() config.ResetCreditAutoUseConfig { return *cfg })
	now := testNow
	s.now = func() time.Time { return now }
	return s, &now
}

const (
	claudeGet     = "GET /api/oauth/usage"
	claudeProfile = "GET /api/oauth/profile"
	claudePost    = "POST /api/organizations/" + testOrg + "/reset_rate_limits"
	codexGet      = "GET /backend-api/wham/rate-limit-reset-credits"
	codexPost     = "POST /backend-api/wham/rate-limit-reset-credits/consume"
)

type grantOpts struct {
	endsIn        time.Duration
	left          int
	atLimit       bool
	requiresLimit bool
	usable        bool
	paused        bool
	used          int
	cooldownIn    time.Duration
}

func usableGrant() grantOpts {
	return grantOpts{endsIn: 20 * time.Minute, left: 1, usable: true, used: 59}
}

func grantBody(o grantOpts) string {
	cooldown := "null"
	if o.cooldownIn != 0 {
		cooldown = `"` + testNow.Add(o.cooldownIn).Format(time.RFC3339) + `"`
	}
	return fmt.Sprintf(`{"cedar_ember":{"eligible":true,"at_limit":%t,"cooldown_until":%s,"grants":[{"id":"full-reset","resets_left":%d,`+
		`"ends_at":"%s","clears":["seven_day"],"paused":%t,"usable_now":%t,"use_requires_limit":%t,"percent_used":{"seven_day":%d}}]}}`,
		o.atLimit, cooldown, o.left, testNow.Add(o.endsIn).Format(time.RFC3339), o.paused, o.usable, o.requiresLimit, o.used)
}

func claudeFake(o grantOpts, posts ...reply) *fakeManager {
	return &fakeManager{
		auths: []*coreauth.Auth{oauth("claude")},
		replies: map[string][]reply{
			claudeGet:     {{status: 200, body: grantBody(o)}},
			claudeProfile: {{status: 200, body: `{"organization":{"uuid":"` + testOrg + `"}}`}},
			claudePost:    posts,
		},
	}
}

func TestClaudeSpendsExpiringGrantOnceAndClearsCooldown(t *testing.T) {
	f := claudeFake(usableGrant(), reply{status: 200, body: `{"result":"reset"}`})
	s, now := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})

	run(s)
	*now = now.Add(10 * time.Minute)
	run(s)

	claims := f.claims()
	if len(claims) != 1 || claims[0]["grant_id"] != "full-reset" || claims[0]["program"] != "cedar_ember" || claims[0]["request_id"] != requestID(testOrg, "full-reset", 1, 0) {
		t.Fatalf("claims = %v", claims)
	}
	if len(f.resets) != 1 || f.resets[0] != "claude-a.json" {
		t.Fatalf("cooldown resets = %v", f.resets)
	}
}

func TestClaudeLeavesGrantAlone(t *testing.T) {
	cases := map[string]func(*grantOpts){
		"outside the window":    func(o *grantOpts) { o.endsIn = 31 * time.Minute },
		"already expired":       func(o *grantOpts) { o.endsIn = -time.Minute },
		"no uses left":          func(o *grantOpts) { o.left = 0 },
		"paused":                func(o *grantOpts) { o.paused = true },
		"not usable":            func(o *grantOpts) { o.usable = false },
		"needs the limit":       func(o *grantOpts) { o.requiresLimit = true },
		"nothing used":          func(o *grantOpts) { o.used = 0 },
		"cooldown still active": func(o *grantOpts) { o.cooldownIn = time.Hour },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			o := usableGrant()
			change(&o)
			f := claudeFake(o)
			s, _ := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})
			run(s)
			if len(f.claims()) != 0 || len(f.resets) != 0 {
				t.Fatalf("claims = %v, resets = %v", f.claims(), f.resets)
			}
		})
	}
}

func TestClaudeSpendsLimitOnlyGrantAtTheLimit(t *testing.T) {
	o := usableGrant()
	o.requiresLimit, o.atLimit = true, true
	f := claudeFake(o, reply{status: 200, body: `{"result":"reset"}`})
	s, _ := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})
	run(s)
	if len(f.claims()) != 1 {
		t.Fatalf("claims = %v", f.claims())
	}
}

func TestClaudeRetriesUnknownOutcomeWithSameRequestID(t *testing.T) {
	o := usableGrant()
	o.left = 2
	f := claudeFake(o, reply{err: errors.New("connection reset")}, reply{status: 429}, reply{status: 500})
	s, now := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})

	for range 3 {
		run(s)
		*now = now.Add(5 * time.Minute)
		s.lastSweep = time.Time{}
	}
	claims := f.claims()
	if len(claims) != 3 {
		t.Fatalf("claims = %v", claims)
	}
	for _, c := range claims {
		if c["request_id"] != requestID(testOrg, "full-reset", 2, 0) {
			t.Fatalf("retry changed the request id: %v", claims)
		}
	}

	// The next read shows one use gone: the first claim landed.
	o.left = 1
	f.replies[claudeGet] = []reply{{status: 200, body: grantBody(o)}}
	s.lastSweep = time.Time{}
	run(s)
	if len(f.claims()) != 3 || len(f.resets) != 1 {
		t.Fatalf("claims = %v, resets = %v", f.claims(), f.resets)
	}
}

func TestClaudeRefusedFirstClaimGetsNewRequestID(t *testing.T) {
	f := claudeFake(usableGrant(), reply{status: 200, body: `{"result":"cooldown"}`}, reply{status: 200, body: `{"result":"reset"}`})
	s, now := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})
	run(s)
	*now = now.Add(10 * time.Minute)
	run(s)
	claims := f.claims()
	if len(claims) != 2 || claims[0]["request_id"] == claims[1]["request_id"] || len(f.resets) != 1 {
		t.Fatalf("claims = %v, resets = %v", claims, f.resets)
	}
}

func codexBody(credits ...string) string { return `{"credits":[` + strings.Join(credits, ",") + `]}` }

func codexItem(id string, expiresIn time.Duration, status string) string {
	return fmt.Sprintf(`{"id":"%s","reset_type":"codex_rate_limits","status":"%s","expires_at":"%s"}`,
		id, status, testNow.Add(expiresIn).Format(time.RFC3339Nano))
}

func codexFake(credits string, posts ...reply) *fakeManager {
	return &fakeManager{
		auths:   []*coreauth.Auth{oauth("codex")},
		replies: map[string][]reply{codexGet: {{status: 200, body: credits}}, codexPost: posts},
	}
}

func TestCodexSpendsTheEarliestExpiringCredit(t *testing.T) {
	f := codexFake(codexBody(
		codexItem("later", 25*time.Minute, "available"),
		codexItem("soon", 10*time.Minute, "available"),
		codexItem("far", 24*time.Hour, "available"),
		codexItem("used", 5*time.Minute, "redeemed"),
	), reply{status: 200, body: `{"code":"reset"}`})
	s, _ := testScheduler(f, &config.ResetCreditAutoUseConfig{Codex: true})
	run(s)

	claims := f.claims()
	if len(claims) != 1 || claims[0]["credit_id"] != "soon" || claims[0]["redeem_request_id"] != requestID("acct-1", "soon", 0, 0) {
		t.Fatalf("claims = %v", claims)
	}
	if got := f.sent[0].header.Get("Chatgpt-Account-Id"); got != "acct-1" {
		t.Fatalf("account header = %q", got)
	}
	if len(f.resets) != 1 {
		t.Fatalf("resets = %v", f.resets)
	}
}

func TestCodexNothingToResetIsNotSpentAndIsTriedAgain(t *testing.T) {
	f := codexFake(codexBody(codexItem("soon", 25*time.Minute, "available")), reply{status: 200, body: `{"code":"nothing_to_reset"}`})
	s, now := testScheduler(f, &config.ResetCreditAutoUseConfig{Codex: true})
	run(s)
	*now = now.Add(10 * time.Minute)
	run(s)
	claims := f.claims()
	if len(claims) != 2 || claims[0]["redeem_request_id"] == claims[1]["redeem_request_id"] || len(f.resets) != 0 {
		t.Fatalf("claims = %v, resets = %v", claims, f.resets)
	}
}

func TestOnlyEnabledFirstPartyOAuthCredentialsAreRead(t *testing.T) {
	disabled := oauth("claude")
	disabled.ID, disabled.Disabled = "disabled.json", true
	thirdParty := oauth("codex")
	thirdParty.ID, thirdParty.Attributes = "relay.json", map[string]string{"base_url": "https://relay.example.com/v1"}
	apiKey := &coreauth.Auth{ID: "key", Provider: "claude", Attributes: map[string]string{"api_key": "sk"}}
	f := &fakeManager{auths: []*coreauth.Auth{disabled, thirdParty, apiKey, oauth("gemini")}, replies: map[string][]reply{}}
	s, _ := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true, Codex: true})
	run(s)
	if len(f.sent) != 0 {
		t.Fatalf("requests = %+v", f.sent)
	}
}

func TestProviderSwitchesAreIndependentAndDefaultOff(t *testing.T) {
	f := claudeFake(usableGrant(), reply{status: 200, body: `{"result":"reset"}`})
	cfg := &config.ResetCreditAutoUseConfig{}
	s, _ := testScheduler(f, cfg)
	run(s)
	cfg.Codex = true
	run(s)
	if len(f.sent) != 0 {
		t.Fatalf("requests with claude off = %+v", f.sent)
	}
}

func TestSwitchingOffDuringAReadStopsTheClaim(t *testing.T) {
	f := claudeFake(usableGrant(), reply{status: 200, body: `{"result":"reset"}`})
	reads := 0
	s := NewScheduler(f, nil)
	s.now = func() time.Time { return testNow }
	s.config = func() config.ResetCreditAutoUseConfig {
		reads++
		return config.ResetCreditAutoUseConfig{Claude: len(f.sent) < 2}
	}
	run(s)
	if len(f.sent) != 2 || len(f.claims()) != 0 {
		t.Fatalf("requests = %+v (config reads %d)", f.sent, reads)
	}
}

func TestClaimFailureLogOmitsOrganizationID(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	cause := &url.Error{Op: "Post", URL: "https://api.anthropic.com/api/organizations/" + testOrg + "/reset_rate_limits", Err: errors.New("connection reset")}
	f := claudeFake(usableGrant(), reply{err: cause})
	s, _ := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})
	run(s)

	logged := ""
	for _, entry := range hook.AllEntries() {
		logged += entry.Message + "\n"
	}
	if !strings.Contains(logged, "connection reset") || strings.Contains(logged, testOrg) {
		t.Fatalf("log = %q", logged)
	}
}

func TestCodexUnknownOutcomeIsConfirmedByTheSameRequest(t *testing.T) {
	f := codexFake(codexBody(codexItem("soon", 25*time.Minute, "available")), reply{status: 502}, reply{status: 200, body: `{"code":"already_redeemed"}`})
	s, now := testScheduler(f, &config.ResetCreditAutoUseConfig{Codex: true})
	run(s)

	// The credit expires and leaves the list: that alone proves nothing.
	f.replies[codexGet] = []reply{{status: 200, body: codexBody()}}
	*now = now.Add(26 * time.Minute)
	run(s)
	claims := f.claims()
	if len(claims) != 2 || claims[0]["redeem_request_id"] != claims[1]["redeem_request_id"] || len(f.resets) != 1 {
		t.Fatalf("claims = %v, resets = %v", claims, f.resets)
	}
}

func TestVanishedCreditWithRefusedRetryKeepsTheCooldown(t *testing.T) {
	f := claudeFake(usableGrant(), reply{err: errors.New("connection reset")}, reply{status: 200, body: `{"result":"unavailable"}`})
	s, now := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})
	run(s)
	f.replies[claudeGet] = []reply{{status: 200, body: `{"cedar_ember":{"eligible":true}}`}}
	for range 2 {
		*now = now.Add(10 * time.Minute)
		run(s)
	}
	if len(f.resets) != 0 {
		t.Fatalf("resets = %v", f.resets)
	}
}

func TestClaudeRequestIDSurvivesRestart(t *testing.T) {
	o := usableGrant()
	o.left = 3
	f := claudeFake(o, reply{err: errors.New("connection reset")})
	cfg := &config.ResetCreditAutoUseConfig{Claude: true}
	first, _ := testScheduler(f, cfg)
	run(first)
	second, _ := testScheduler(f, cfg)
	run(second)
	claims := f.claims()
	if len(claims) != 2 || claims[0]["request_id"] != claims[1]["request_id"] {
		t.Fatalf("claims = %v", claims)
	}
}

func TestClaudeSpendsTheNextUseOfAMultiUseGrant(t *testing.T) {
	o := usableGrant()
	o.left = 2
	f := claudeFake(o, reply{status: 200, body: `{"result":"reset"}`})
	s, now := testScheduler(f, &config.ResetCreditAutoUseConfig{Claude: true})
	run(s)

	// The listing has not caught up yet: nothing more is spent.
	*now = now.Add(10 * time.Minute)
	run(s)
	if len(f.claims()) != 1 {
		t.Fatalf("claims = %v", f.claims())
	}

	o.left = 1
	f.replies[claudeGet] = []reply{{status: 200, body: grantBody(o)}}
	*now = now.Add(5 * time.Minute)
	s.lastSweep = time.Time{}
	run(s)
	claims := f.claims()
	if len(claims) != 2 || claims[0]["request_id"] == claims[1]["request_id"] {
		t.Fatalf("claims = %v", claims)
	}
}

func TestFailedCooldownClearIsRetriedWithoutSpendingAgain(t *testing.T) {
	f := claudeFake(usableGrant(), reply{status: 200, body: `{"result":"reset"}`})
	f.resetErr = []error{errors.New("store unavailable")}
	cfg := &config.ResetCreditAutoUseConfig{Claude: true}
	s, now := testScheduler(f, cfg)
	run(s)
	cfg.Claude = false
	for range 2 {
		*now = now.Add(10 * time.Minute)
		run(s)
	}
	if len(f.claims()) != 1 || len(f.resets) != 2 {
		t.Fatalf("claims = %v, resets = %v", f.claims(), f.resets)
	}
}

func TestSlowCredentialDoesNotDelayTheOthers(t *testing.T) {
	f := codexFake(codexBody(codexItem("soon", 25*time.Minute, "available")), reply{status: 200, body: `{"code":"reset"}`})
	slow, fast := oauth("codex"), oauth("codex")
	slow.ID, fast.ID = "a-slow.json", "b-fast.json"
	f.auths = []*coreauth.Auth{slow, fast}
	release := make(chan struct{})
	f.gate = map[string]chan struct{}{slow.ID: release}
	f.posted = make(chan string, 2)
	s, _ := testScheduler(f, &config.ResetCreditAutoUseConfig{Codex: true})

	s.tick(context.Background())
	select {
	case id := <-f.posted:
		if id != fast.ID {
			t.Fatalf("first claim = %s", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the fast credential waited for the slow one")
	}
	// A second sweep must not start another check of the blocked credential.
	s.lastSweep = time.Time{}
	s.tick(context.Background())
	close(release)
	s.running.Wait()
	slowReads := 0
	for _, r := range f.sent {
		if r.authID == slow.ID && r.method == http.MethodGet {
			slowReads++
		}
	}
	if slowReads != 1 {
		t.Fatalf("slow credential reads = %d", slowReads)
	}
}

func TestRefusedCreditDoesNotStarveTheOthers(t *testing.T) {
	credits := codexBody(codexItem("first", 10*time.Minute, "available"), codexItem("second", 25*time.Minute, "available"))
	cases := map[string]struct {
		posts []reply
		want  []string
	}{
		"refused first try": {
			posts: []reply{{status: 200, body: `{"code":"no_credit"}`}, {status: 200, body: `{"code":"reset"}`}},
			want:  []string{"first", "second"},
		},
		"refused repeat of an unknown claim": {
			posts: []reply{{status: 502}, {status: 200, body: `{"code":"no_credit"}`}, {status: 200, body: `{"code":"reset"}`}},
			want:  []string{"first", "first", "second"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := codexFake(credits, tc.posts...)
			s, _ := testScheduler(f, &config.ResetCreditAutoUseConfig{Codex: true})
			run(s)
			s.lastSweep = time.Time{}
			run(s)
			var got []string
			for _, c := range f.claims() {
				got = append(got, c["credit_id"])
			}
			if !slices.Equal(got, tc.want) || len(f.resets) != 1 {
				t.Fatalf("claimed %v, want %v; resets = %v", got, tc.want, f.resets)
			}
		})
	}
}

// A multi-use grant keeps one request id through a refusal, a lost answer and a
// restart, so the two claims cannot both be carried out.
func TestMultiUseGrantKeepsRequestIDAcrossRefusalAndRestart(t *testing.T) {
	o := usableGrant()
	o.left = 2
	f := claudeFake(o, reply{status: 429}, reply{err: errors.New("connection reset")})
	cfg := &config.ResetCreditAutoUseConfig{Claude: true}
	first, _ := testScheduler(f, cfg)
	run(first)
	first.lastSweep = time.Time{}
	run(first)
	restarted, _ := testScheduler(f, cfg)
	run(restarted)

	claims := f.claims()
	if len(claims) != 3 || claims[1]["request_id"] != claims[2]["request_id"] {
		t.Fatalf("claims = %v", claims)
	}
}
