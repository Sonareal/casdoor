// Copyright 2026 The Casdoor Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package object

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/casdoor/casdoor/util"
)

func initIsolatedSQLiteForReferralTests(t *testing.T) {
	t.Helper()
	prevOrmer := ormer
	dbPath := filepath.Join(t.TempDir(), "casdoor_referral_v23.db")
	adapter, err := NewAdapter("sqlite", dbPath, "")
	if err != nil {
		t.Fatalf("new sqlite adapter: %v", err)
	}
	// SQLite handles concurrent writers cleanly with single connection pool.
	adapter.Engine.SetMaxOpenConns(1)
	if err := adapter.Engine.Sync2(
		new(Organization),
		new(User),
		new(Role),
		new(Permission),
		new(Plan),
		new(Subscription),
		new(Invitation),
		new(Transaction),
		new(ReferralPolicy),
		new(ReferralRewardClaim),
		new(Event),
	); err != nil {
		t.Fatalf("sync sqlite tables: %v", err)
	}
	ormer = adapter
	t.Cleanup(func() {
		if adapter.Engine != nil {
			_ = adapter.Engine.Close()
		}
		ormer = prevOrmer
	})
}

func seedOrgWithProPlanAndUsers(t *testing.T, org string) (inviter *User, invitee *User, inv *Invitation, role *Role, plan *Plan) {
	t.Helper()
	now := util.GetCurrentTime()
	if _, err := ormer.Engine.Insert(&Organization{
		Owner:           "admin",
		Name:            org,
		DisplayName:     org,
		CreatedTime:     now,
		BalanceCurrency: "CNY",
	}); err != nil {
		t.Fatalf("insert org %s: %v", org, err)
	}
	role = &Role{
		Owner:       org,
		Name:        org + "-pro",
		CreatedTime: now,
		DisplayName: "Pro Member",
		Users:       []string{},
		Roles:       []string{},
		Domains:     []string{},
		IsEnabled:   true,
	}
	if _, err := ormer.Engine.Insert(role); err != nil {
		t.Fatalf("insert role: %v", err)
	}
	plan = &Plan{
		Owner:       org,
		Name:        "plan-pro-monthly",
		CreatedTime: now,
		DisplayName: "Pro Monthly",
		Price:       29.9,
		Currency:    "CNY",
		Period:      PeriodMonthly,
		IsEnabled:   true,
		Role:        role.Name,
	}
	if _, err := ormer.Engine.Insert(plan); err != nil {
		t.Fatalf("insert plan: %v", err)
	}
	inviter = &User{
		Owner:             org,
		Name:              "alice",
		Id:                util.GenerateId(),
		CreatedTime:       now,
		BalanceCurrency:   "CNY",
		SignupApplication: "app-obtune",
		Properties:        map[string]string{"owner_key": "u:alice_uid"},
	}
	if _, err := ormer.Engine.Insert(inviter); err != nil {
		t.Fatalf("insert inviter: %v", err)
	}
	var err error
	inv, err = EnsurePersonalInvitation(inviter)
	if err != nil {
		t.Fatalf("ensure personal invitation: %v", err)
	}
	invitee = &User{
		Owner:             org,
		Name:              "bob",
		Id:                util.GenerateId(),
		CreatedTime:       now,
		BalanceCurrency:   "CNY",
		SignupApplication: "app-obtune",
		Invitation:        inv.Name,
		InvitationCode:    inv.Code,
		Properties:        map[string]string{},
	}
	if _, err := ormer.Engine.Insert(invitee); err != nil {
		t.Fatalf("insert invitee: %v", err)
	}
	return inviter, invitee, inv, role, plan
}

func roleHasUser(t *testing.T, owner, roleName, userId string) bool {
	t.Helper()
	r, err := GetRole(util.GetId(owner, roleName))
	if err != nil || r == nil {
		t.Fatalf("get role %s/%s: %v", owner, roleName, err)
	}
	for _, u := range r.Users {
		if u == userId {
			return true
		}
	}
	return false
}

func TestReferralPolicyBackwardsCompatAndSecretMasking(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	org := "org-compat"
	inviter, invitee, _, _, _ := seedOrgWithProPlanAndUsers(t, org)

	// Default policy must be cash_commission (100% backwards compatible)
	defPolicy, err := GetReferralPolicy(org)
	if err != nil {
		t.Fatalf("get default policy: %v", err)
	}
	if defPolicy.EffectiveRewardMode() != ReferralRewardModeCashCommission {
		t.Fatalf("want default rewardMode cash_commission, got %q", defPolicy.EffectiveRewardMode())
	}
	if !defPolicy.CashCommissionEnabled() || defPolicy.ProTrialAndMinutesEnabled() {
		t.Fatalf("unexpected default mode flags: cash=%v trial=%v", defPolicy.CashCommissionEnabled(), defPolicy.ProTrialAndMinutesEnabled())
	}

	// Claim under default cash_commission mode is a clean no-op
	res, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{}, "en")
	if err != nil {
		t.Fatalf("claim under default mode: %v", err)
	}
	if res.Claimed || res.Reason != "reward_mode_disabled" {
		t.Fatalf("expected reward_mode_disabled, got %+v", res)
	}

	// Validation: invalid rewardMode & negative days/minutes must fail
	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{Enabled: true, RewardMode: "unknown_mode"}, "en"); err == nil {
		t.Fatalf("expected error for invalid rewardMode")
	}
	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{Enabled: true, RewardMode: ReferralRewardModeBoth, InviterTrialDays: -1}, "en"); err == nil {
		t.Fatalf("expected error for negative trial days")
	}
	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{Enabled: true, RewardMode: ReferralRewardModeBoth, InviteeBonusMinutes: -5}, "en"); err == nil {
		t.Fatalf("expected error for negative bonus minutes")
	}

	// Save valid policy with secret, verify masking and "***" preservation
	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{
		Enabled:                true,
		DefaultRate:            0.15,
		MaxRate:                0.5,
		RewardMode:             ReferralRewardModeProTrialAndMinutes,
		InviterTrialDays:       7,
		InviteeTrialDays:       7,
		InviterBonusMinutes:    60,
		InviteeBonusMinutes:    60,
		ConsoleGrantWebhookUrl: "https://app.elejoai.cn/api/v1/internal/referral/grant-minutes",
		ConsoleGrantSecret:     "super-secret-xyz",
	}, "en"); err != nil {
		t.Fatalf("update valid policy: %v", err)
	}

	// In pro_trial_and_minutes mode, cash commission rate resolves as disabled
	rate, src, err := ResolveCommissionRate(inviter)
	if err != nil || rate != 0 || src != "disabled" {
		t.Fatalf("want 0/disabled in pro_trial_and_minutes mode, got %v/%q err=%v", rate, src, err)
	}

	loaded, err := GetReferralPolicy(org)
	if err != nil {
		t.Fatalf("reload policy: %v", err)
	}
	masked := GetMaskedReferralPolicy(loaded)
	if masked.ConsoleGrantSecret != "***" {
		t.Fatalf("expected masked secret '***', got %q", masked.ConsoleGrantSecret)
	}

	// Updating with masked "***" must preserve original stored secret, and "both" re-enables cash commission
	masked.RewardMode = ReferralRewardModeBoth
	if _, err := UpdateReferralPolicy(org, masked, "en"); err != nil {
		t.Fatalf("update with masked secret: %v", err)
	}
	reloaded, _ := GetReferralPolicy(org)
	if reloaded.ConsoleGrantSecret != "super-secret-xyz" {
		t.Fatalf("expected preserved secret, got %q", reloaded.ConsoleGrantSecret)
	}
	rate, src, err = ResolveCommissionRate(inviter)
	if err != nil || rate != 0.15 || src != "default" {
		t.Fatalf("want 0.15/default in both mode, got %v/%q err=%v", rate, src, err)
	}
}

func TestValidateReferralWebhookURL_SSRFAndHTTPS(t *testing.T) {
	t.Setenv("referralWebhookAllowedHosts", "")

	valid := []string{
		"https://app.elejoai.cn/api/v1/internal/referral/grant-minutes",
		"https://console.example.com:8443/hook",
	}
	for _, u := range valid {
		if err := ValidateReferralWebhookURL(u); err != nil {
			t.Errorf("expected valid URL %q, got error: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"http://app.elejoai.cn/api/v1/internal/referral/grant-minutes",
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"https://user:pass@app.elejoai.cn/hook",
		"https://app.elejoai.cn/hook#frag",
		"https://localhost/hook",
		"https://sub.localhost/hook",
		"https://service.local/hook",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://127.0.0.1/hook",
		"https://[::1]/hook",
		"https://169.254.169.254/latest/meta-data/",
		"https://10.0.0.1/hook",
		"https://172.16.0.10/hook",
		"https://192.168.2.12/hook",
		"https://100.64.0.5/hook",
		"https://0.0.0.0/hook",
		"https://app.elejoai.cn/hook\nX-Injected: 1",
	}
	for _, u := range invalid {
		if err := ValidateReferralWebhookURL(u); err == nil {
			t.Errorf("expected SSRF/HTTPS rejection for %q, got nil", u)
		}
	}

	// Explicit allowlist permits specific internal HTTPS host when configured
	t.Setenv("referralWebhookAllowedHosts", "127.0.0.1,console.internal")
	if err := ValidateReferralWebhookURL("https://127.0.0.1:8443/api/v1/internal/referral/grant-minutes"); err != nil {
		t.Errorf("expected allowlisted host to pass, got %v", err)
	}
	// HTTP still forbidden even if host is allowlisted
	if err := ValidateReferralWebhookURL("http://127.0.0.1:8443/api/v1/internal/referral/grant-minutes"); err == nil {
		t.Errorf("expected non-HTTPS scheme to remain rejected even when allowlisted")
	}
}

func TestClaimReferralReward_ProTrialRolesWebhookAndIdempotency(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	org := "obtune_ai"
	inviter, invitee, _, role, _ := seedOrgWithProPlanAndUsers(t, org)

	var webhookCalls atomic.Int32
	var mu sync.Mutex
	var gotSecret string
	var gotIdemKey string
	var gotPayload ConsoleGrantMinutesPayload

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookCalls.Add(1)
		mu.Lock()
		gotSecret = r.Header.Get("X-Referral-Secret")
		gotIdemKey = r.Header.Get("X-Idempotency-Key")
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok"}`))
	}))
	defer srv.Close()

	t.Setenv("referralWebhookAllowedHosts", "127.0.0.1")
	prevClient := referralWebhookHTTPClientOverride
	referralWebhookHTTPClientOverride = srv.Client()
	t.Cleanup(func() { referralWebhookHTTPClientOverride = prevClient })

	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{
		Enabled:                true,
		RewardMode:             ReferralRewardModeProTrialAndMinutes,
		InviterTrialDays:       7,
		InviteeTrialDays:       14,
		InviterBonusMinutes:    60,
		InviteeBonusMinutes:    90,
		ConsoleGrantWebhookUrl: srv.URL + "/api/v1/internal/referral/grant-minutes",
		ConsoleGrantSecret:     "whsec_v23_test",
	}, "en"); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	// First claim succeeds and grants both trials, roles, and webhook minutes
	res1, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{
		InviteeOwnerKey: "u:bob_uid",
		ProductCode:     "obtune_ai",
	}, "en")
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if !res1.Claimed || res1.AlreadyClaimed {
		t.Fatalf("want claimed=true alreadyClaimed=false, got %+v", res1)
	}
	if res1.State != ReferralClaimStateCompleted || res1.MinutesStatus != ReferralMinutesStateGranted {
		t.Fatalf("want Completed/granted, got state=%q minutes=%q", res1.State, res1.MinutesStatus)
	}
	if res1.InviterSubscriptionName == "" || res1.InviteeSubscriptionName == "" {
		t.Fatalf("expected both subscriptions created, got %+v", res1)
	}

	// Verify active trial subscriptions & durations
	inviterSubs, err := GetSubscriptionsByUser(org, inviter.Name)
	if err != nil || len(inviterSubs) != 1 || inviterSubs[0].State != SubStateActive {
		t.Fatalf("inviter subs: err=%v subs=%+v", err, inviterSubs)
	}
	inviteeSubs, err := GetSubscriptionsByUser(org, invitee.Name)
	if err != nil || len(inviteeSubs) != 1 || inviteeSubs[0].State != SubStateActive {
		t.Fatalf("invitee subs: err=%v subs=%+v", err, inviteeSubs)
	}
	startInvitee, _ := time.Parse(time.RFC3339, inviteeSubs[0].StartTime)
	endInvitee, _ := time.Parse(time.RFC3339, inviteeSubs[0].EndTime)
	if days := endInvitee.Sub(startInvitee).Hours() / 24; days < 13.5 || days > 14.5 {
		t.Fatalf("expected ~14d invitee trial, got %.2f days", days)
	}

	// Verify syncUserMembershipRoles granted Pro role to BOTH inviter and invitee
	if !roleHasUser(t, org, role.Name, inviter.GetId()) {
		t.Fatalf("inviter missing Pro role %s", role.Name)
	}
	if !roleHasUser(t, org, role.Name, invitee.GetId()) {
		t.Fatalf("invitee missing Pro role %s", role.Name)
	}

	// Verify exact webhook payload & headers
	if webhookCalls.Load() != 1 {
		t.Fatalf("want 1 webhook call, got %d", webhookCalls.Load())
	}
	if gotSecret != "whsec_v23_test" {
		t.Fatalf("want X-Referral-Secret whsec_v23_test, got %q", gotSecret)
	}
	if gotIdemKey != res1.ReferralEventId || gotPayload.ReferralEventId != res1.ReferralEventId {
		t.Fatalf("event id mismatch: header=%q payload=%q result=%q", gotIdemKey, gotPayload.ReferralEventId, res1.ReferralEventId)
	}
	if gotPayload.InviterOwnerKey != "u:alice_uid" || gotPayload.InviteeOwnerKey != "u:bob_uid" ||
		gotPayload.InviterMinutes != 60 || gotPayload.InviteeMinutes != 90 || gotPayload.ProductCode != "obtune_ai" {
		t.Fatalf("unexpected webhook payload: %+v", gotPayload)
	}

	// Second sequential claim & concurrent claims MUST be 100% idempotent (zero duplicate subs or webhooks)
	res2, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{
		InviteeOwnerKey: "u:bob_uid",
		ProductCode:     "obtune_ai",
	}, "en")
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if res2.Claimed || !res2.AlreadyClaimed {
		t.Fatalf("expected alreadyClaimed=true on repeat, got %+v", res2)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, cerr := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob_uid"}, "en")
			if cerr != nil {
				t.Errorf("concurrent claim err: %v", cerr)
				return
			}
			if !r.AlreadyClaimed {
				t.Errorf("expected alreadyClaimed=true in concurrent repeat, got %+v", r)
			}
		}()
	}
	wg.Wait()

	if webhookCalls.Load() != 1 {
		t.Fatalf("double-claim detected! webhook calls=%d want 1", webhookCalls.Load())
	}
	if subs, _ := GetSubscriptionsByUser(org, inviter.Name); len(subs) != 1 {
		t.Fatalf("inviter subscription duplicated: len=%d", len(subs))
	}
	if subs, _ := GetSubscriptionsByUser(org, invitee.Name); len(subs) != 1 {
		t.Fatalf("invitee subscription duplicated: len=%d", len(subs))
	}
}

func TestClaimReferralReward_WebhookRetryWithoutDuplicateTrial(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	org := "org-retry"
	inviter, invitee, _, _, _ := seedOrgWithProPlanAndUsers(t, org)

	var attempt atomic.Int32
	var seenEventIDs []string
	var mu sync.Mutex
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempt.Add(1)
		var p ConsoleGrantMinutesPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		seenEventIDs = append(seenEventIDs, p.ReferralEventId)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream down"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200}`))
	}))
	defer srv.Close()

	t.Setenv("referralWebhookAllowedHosts", "127.0.0.1")
	prevClient := referralWebhookHTTPClientOverride
	referralWebhookHTTPClientOverride = srv.Client()
	t.Cleanup(func() { referralWebhookHTTPClientOverride = prevClient })

	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{
		Enabled:                true,
		RewardMode:             ReferralRewardModeBoth,
		InviterTrialDays:       5,
		InviteeTrialDays:       5,
		InviterBonusMinutes:    30,
		InviteeBonusMinutes:    30,
		ConsoleGrantWebhookUrl: srv.URL + "/grant",
		ConsoleGrantSecret:     "sec",
	}, "en"); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	// Attempt 1: trials succeed, webhook fails -> Partial
	r1, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob1"}, "en")
	if err != nil {
		t.Fatalf("attempt 1: %v", err)
	}
	if r1.State != ReferralClaimStatePartial || r1.MinutesStatus != ReferralMinutesStateFailed {
		t.Fatalf("want Partial/failed, got %s/%s", r1.State, r1.MinutesStatus)
	}

	// Attempt 2: retries ONLY webhook with same eventId, zero extra subscriptions
	r2, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob1"}, "en")
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if r2.State != ReferralClaimStateCompleted || r2.MinutesStatus != ReferralMinutesStateGranted {
		t.Fatalf("want Completed/granted on retry, got %s/%s", r2.State, r2.MinutesStatus)
	}

	// Attempt 3: completed -> alreadyClaimed, no more webhook calls
	r3, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob1"}, "en")
	if err != nil || !r3.AlreadyClaimed {
		t.Fatalf("attempt 3: err=%v res=%+v", err, r3)
	}

	if attempt.Load() != 2 {
		t.Fatalf("expected exactly 2 webhook attempts, got %d", attempt.Load())
	}
	if len(seenEventIDs) != 2 || seenEventIDs[0] != seenEventIDs[1] {
		t.Fatalf("retry must reuse identical referral_event_id: %+v", seenEventIDs)
	}
	if subs, _ := GetSubscriptionsByUser(org, inviter.Name); len(subs) != 1 {
		t.Fatalf("retry duplicated inviter trial subscription: %d", len(subs))
	}
	if subs, _ := GetSubscriptionsByUser(org, invitee.Name); len(subs) != 1 {
		t.Fatalf("retry duplicated invitee trial subscription: %d", len(subs))
	}
}

func TestClaimReferralReward_OrgIsolationSelfReferralAndSignupHook(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	inviterA, inviteeA, invA, roleA, planA := seedOrgWithProPlanAndUsers(t, "org-a")
	_, inviteeB, _, roleB, _ := seedOrgWithProPlanAndUsers(t, "org-b")

	// Give inviterA an existing 30-day active subscription to verify trial stacking
	now := time.Now().UTC()
	if _, err := AddSubscription(&Subscription{
		Owner:       "org-a",
		Name:        "sub_existing_paid",
		User:        inviterA.Name,
		Plan:        planA.Name,
		StartTime:   now.AddDate(0, 0, -1).Format(time.RFC3339),
		EndTime:     now.AddDate(0, 0, 30).Format(time.RFC3339),
		Period:      PeriodMonthly,
		State:       SubStateActive,
		CreatedTime: util.GetCurrentTime(),
	}); err != nil {
		t.Fatalf("seed existing sub: %v", err)
	}

	// Only org-a enables pro_trial_and_minutes (no webhook configured -> minutes skipped)
	if _, err := UpdateReferralPolicy("org-a", &ReferralPolicy{
		Enabled:          true,
		RewardMode:       ReferralRewardModeProTrialAndMinutes,
		InviterTrialDays: 7,
		InviteeTrialDays: 7,
	}, "en"); err != nil {
		t.Fatalf("update org-a policy: %v", err)
	}

	// Signup hook triggers automatically for org-a invitee
	TriggerSignupReferralReward(inviteeA, "obtune_ai", "en")
	if !roleHasUser(t, "org-a", roleA.Name, inviteeA.GetId()) {
		t.Fatalf("signup hook did not grant Pro role to inviteeA")
	}

	// Verify inviterA's new trial sub stacked on top of the 30-day existing sub (~37d from now)
	subsA, _ := GetSubscriptionsByUser("org-a", inviterA.Name)
	if len(subsA) != 2 {
		t.Fatalf("want 2 subs for inviterA (existing + stacked trial), got %d", len(subsA))
	}
	var trialSub *Subscription
	for _, s := range subsA {
		if s.Name != "sub_existing_paid" {
			trialSub = s
		}
	}
	if trialSub == nil {
		t.Fatalf("missing trial sub for inviterA")
	}
	endT, _ := time.Parse(time.RFC3339, trialSub.EndTime)
	if remainingDays := endT.Sub(now).Hours() / 24; remainingDays < 36.5 || remainingDays > 37.5 {
		t.Fatalf("expected stacked trial ending in ~37 days, got %.2f", remainingDays)
	}

	// Subsequent explicit ClaimReferralReward is idempotent
	repeat, err := ClaimReferralReward(inviteeA, &ClaimReferralRewardRequest{}, "en")
	if err != nil || !repeat.AlreadyClaimed {
		t.Fatalf("expected alreadyClaimed after signup hook, err=%v res=%+v", err, repeat)
	}

	// Org-b remains isolated (default cash_commission -> no trial granted)
	resB, err := ClaimReferralReward(inviteeB, &ClaimReferralRewardRequest{}, "en")
	if err != nil || resB.Claimed || resB.Reason != "reward_mode_disabled" {
		t.Fatalf("org-b should not receive org-a rewards: err=%v res=%+v", err, resB)
	}
	if roleHasUser(t, "org-b", roleB.Name, inviteeB.GetId()) {
		t.Fatalf("org-b invitee must not receive Pro role")
	}

	// Self-referral via late invitationCode binding must be rejected
	selfUser := &User{Owner: "org-a", Name: inviterA.Name}
	if _, err := ClaimReferralReward(selfUser, &ClaimReferralRewardRequest{InvitationCode: invA.Code}, "en"); err == nil {
		t.Fatalf("expected self-referral rejection when binding own invitationCode")
	}
}

func TestClaimReferralReward_LateInvitationCodeBinding(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	org := "org-late"
	_, _, inv, role, _ := seedOrgWithProPlanAndUsers(t, org)

	// New user signed up without entering invitationCode
	lateUser := &User{
		Owner:             org,
		Name:              "charlie",
		Id:                util.GenerateId(),
		CreatedTime:       util.GetCurrentTime(),
		SignupApplication: "app-obtune",
	}
	if _, err := ormer.Engine.Insert(lateUser); err != nil {
		t.Fatalf("insert charlie: %v", err)
	}

	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{
		Enabled:          true,
		RewardMode:       ReferralRewardModeProTrialAndMinutes,
		InviterTrialDays: 3,
		InviteeTrialDays: 3,
	}, "en"); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	res, err := ClaimReferralReward(lateUser, &ClaimReferralRewardRequest{
		InvitationCode: inv.Code,
	}, "en")
	if err != nil {
		t.Fatalf("late binding claim: %v", err)
	}
	if !res.Claimed || res.State != ReferralClaimStateCompleted {
		t.Fatalf("expected successful late-bound claim, got %+v", res)
	}
	if !roleHasUser(t, org, role.Name, lateUser.GetId()) {
		t.Fatalf("charlie missing Pro role after late-bound claim")
	}
}

func TestClaimReferralReward_OwnerKeySpoofingGuards(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	org := "org-spoof"
	inviter, invitee, inv, _, _ := seedOrgWithProPlanAndUsers(t, org)

	var seenPayloads []ConsoleGrantMinutesPayload
	var mu sync.Mutex
	var failFirst atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p ConsoleGrantMinutesPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		seenPayloads = append(seenPayloads, p)
		mu.Unlock()
		if failFirst.Swap(false) {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"grants":[{"role":"inviter","idempotent":false},{"role":"invitee","idempotent":false}]}}`))
	}))
	defer srv.Close()

	t.Setenv("referralWebhookAllowedHosts", "127.0.0.1")
	prevClient := referralWebhookHTTPClientOverride
	referralWebhookHTTPClientOverride = srv.Client()
	t.Cleanup(func() { referralWebhookHTTPClientOverride = prevClient })

	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{
		Enabled:                true,
		RewardMode:             ReferralRewardModeProTrialAndMinutes,
		InviterTrialDays:       7,
		InviteeTrialDays:       7,
		InviterBonusMinutes:    60,
		InviteeBonusMinutes:    60,
		ConsoleGrantWebhookUrl: srv.URL + "/api/v1/internal/referral/grant-minutes",
		ConsoleGrantSecret:     "sec-spoof",
	}, "en"); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	// 1) Malformed caller-supplied inviteeOwnerKey MUST be rejected
	for _, badKey := range []string{"org-spoof/bob", "bad key", "u:bad/slash", "lic:", "x:12345"} {
		if _, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: badKey}, "en"); err == nil {
			t.Fatalf("expected invalid format rejection for inviteeOwnerKey=%q", badKey)
		}
	}

	// 2) Same owner_key as inviter MUST be rejected (prevents self-funneling/stealing inviter slot)
	if _, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:alice_uid"}, "en"); err == nil {
		t.Fatalf("expected rejection when inviteeOwnerKey equals inviterOwnerKey")
	}

	// 3) Persist inviteeOwnerKey on partial failure; retry with different caller key MUST NOT overwrite persisted key
	failFirst.Store(true)
	r1, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob_legit"}, "en")
	if err != nil {
		t.Fatalf("initial partial claim: %v", err)
	}
	if r1.State != ReferralClaimStatePartial || r1.MinutesStatus != ReferralMinutesStateFailed {
		t.Fatalf("expected Partial/failed, got %s/%s", r1.State, r1.MinutesStatus)
	}

	r2, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:attacker_overwrite"}, "en")
	if err != nil {
		t.Fatalf("retry claim: %v", err)
	}
	if r2.State != ReferralClaimStateCompleted || r2.Claim.InviteeOwnerKey != "u:bob_legit" {
		t.Fatalf("persisted inviteeOwnerKey must not be overwritten on retry: got %+v", r2.Claim)
	}

	// 4) Second throwaway invitee trying to funnel minutes into already-claimed u:bob_legit MUST be rejected
	throwaway := &User{
		Owner:             org,
		Name:              "throwaway2",
		Id:                util.GenerateId(),
		CreatedTime:       util.GetCurrentTime(),
		SignupApplication: "app-obtune",
		Invitation:        inv.Name,
		InvitationCode:    inv.Code,
	}
	if _, err := ormer.Engine.Insert(throwaway); err != nil {
		t.Fatalf("insert throwaway: %v", err)
	}
	if _, err := ClaimReferralReward(throwaway, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob_legit"}, "en"); err == nil {
		t.Fatalf("expected rejection when second throwaway account reuses claimed inviteeOwnerKey")
	}

	// 5) Server-side invitee.Properties["owner_key"] ALWAYS wins over caller-supplied req.InviteeOwnerKey
	boundInvitee := &User{
		Owner:             org,
		Name:              "dave",
		Id:                util.GenerateId(),
		CreatedTime:       util.GetCurrentTime(),
		SignupApplication: "app-obtune",
		Invitation:        inv.Name,
		InvitationCode:    inv.Code,
		Properties:        map[string]string{"owner_key": "lic:998877"},
	}
	if _, err := ormer.Engine.Insert(boundInvitee); err != nil {
		t.Fatalf("insert dave: %v", err)
	}
	rDave, err := ClaimReferralReward(boundInvitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:spoofed_by_client"}, "en")
	if err != nil {
		t.Fatalf("dave claim: %v", err)
	}
	if rDave.Claim.InviteeOwnerKey != "lic:998877" || rDave.Claim.InviterOwnerKey != "u:alice_uid" {
		t.Fatalf("server-side properties must override caller input: got inviter=%q invitee=%q", rDave.Claim.InviterOwnerKey, rDave.Claim.InviteeOwnerKey)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, p := range seenPayloads {
		if p.InviterOwnerKey != "u:alice_uid" {
			t.Fatalf("inviterOwnerKey was spoofed or altered: %+v", p)
		}
		if p.InviteeOwnerKey == "u:attacker_overwrite" || p.InviteeOwnerKey == "u:spoofed_by_client" {
			t.Fatalf("spoofed inviteeOwnerKey leaked to webhook: %+v", p)
		}
	}
	_ = inviter
}

func TestClaimReferralReward_SignupDefersMinutesAndHandlesSkippedGrants(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	org := "org-signup-defer"
	inviter, invitee, _, role, _ := seedOrgWithProPlanAndUsers(t, org)

	var webhookCalls atomic.Int32
	var seenEventIDs []string
	var mu sync.Mutex
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := webhookCalls.Add(1)
		var p ConsoleGrantMinutesPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		seenEventIDs = append(seenEventIDs, p.ReferralEventId)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if n == 1 {
			// Simulate feiyu-console HTTP 200 where invitee license isn't bound/replicated yet
			_, _ = w.Write([]byte(`{"code":200,"msg":"OK","data":{"referral_event_id":"` + p.ReferralEventId + `","grants":[{"role":"inviter","idempotent":false,"credited_minutes":60},{"role":"invitee","skipped":true,"reason":"license_not_found"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"msg":"OK","data":{"referral_event_id":"` + p.ReferralEventId + `","grants":[{"role":"inviter","idempotent":true,"credited_minutes":60},{"role":"invitee","idempotent":false,"credited_minutes":60}]}}`))
	}))
	defer srv.Close()

	t.Setenv("referralWebhookAllowedHosts", "127.0.0.1")
	prevClient := referralWebhookHTTPClientOverride
	referralWebhookHTTPClientOverride = srv.Client()
	t.Cleanup(func() { referralWebhookHTTPClientOverride = prevClient })

	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{
		Enabled:                true,
		RewardMode:             ReferralRewardModeProTrialAndMinutes,
		InviterTrialDays:       7,
		InviteeTrialDays:       7,
		InviterBonusMinutes:    60,
		InviteeBonusMinutes:    60,
		ConsoleGrantWebhookUrl: srv.URL + "/api/v1/internal/referral/grant-minutes",
		ConsoleGrantSecret:     "sec-defer",
	}, "en"); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	// Step 1: Signup hook runs while invitee has NO license owner_key yet.
	// Pro trials MUST be granted immediately, and webhook MUST NOT be called (minutes stay pending, never burned!).
	TriggerSignupReferralReward(invitee, "obtune_ai", "en")

	if !roleHasUser(t, org, role.Name, inviter.GetId()) || !roleHasUser(t, org, role.Name, invitee.GetId()) {
		t.Fatalf("signup hook must still grant Pro trials/roles immediately")
	}
	if webhookCalls.Load() != 0 {
		t.Fatalf("signup hook must NOT call webhook when invitee owner_key is unset; got %d calls", webhookCalls.Load())
	}
	claimAfterSignup, err := GetReferralRewardClaim(org, invitee.Name)
	if err != nil || claimAfterSignup == nil {
		t.Fatalf("expected claim ledger after signup: err=%v", err)
	}
	if claimAfterSignup.MinutesStatus != ReferralMinutesStatePending || claimAfterSignup.State != ReferralClaimStatePartial || !claimAfterSignup.TrialGranted {
		t.Fatalf("expected TrialGranted=true, MinutesStatus=pending, State=Partial; got %+v", claimAfterSignup)
	}

	// Step 2: App calls ClaimReferralReward after binding license, but console responds HTTP 200 with invitee skipped=true.
	// Casdoor MUST NOT mark granted/Completed (must keep retryable!).
	rSkipped, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob_bound", ProductCode: "obtune_ai"}, "en")
	if err != nil {
		t.Fatalf("claim with skipped grant response: %v", err)
	}
	if rSkipped.MinutesStatus != ReferralMinutesStateFailed || rSkipped.State != ReferralClaimStatePartial {
		t.Fatalf("HTTP 200 with skipped grant must stay failed/Partial, got %s/%s", rSkipped.MinutesStatus, rSkipped.State)
	}

	// Step 3: Retry succeeds once license exists -> Completed, same eventId, zero duplicate trial subscriptions!
	rDone, err := ClaimReferralReward(invitee, &ClaimReferralRewardRequest{InviteeOwnerKey: "u:bob_bound", ProductCode: "obtune_ai"}, "en")
	if err != nil {
		t.Fatalf("claim retry after license ready: %v", err)
	}
	if rDone.MinutesStatus != ReferralMinutesStateGranted || rDone.State != ReferralClaimStateCompleted {
		t.Fatalf("expected granted/Completed on retry, got %s/%s", rDone.MinutesStatus, rDone.State)
	}
	if webhookCalls.Load() != 2 {
		t.Fatalf("expected 2 webhook calls (1 skipped + 1 succeeded), got %d", webhookCalls.Load())
	}
	if len(seenEventIDs) != 2 || seenEventIDs[0] != seenEventIDs[1] {
		t.Fatalf("expected identical referral_event_id across retries: %+v", seenEventIDs)
	}
	if subs, _ := GetSubscriptionsByUser(org, inviter.Name); len(subs) != 1 {
		t.Fatalf("inviter subscription duplicated: %d", len(subs))
	}
	if subs, _ := GetSubscriptionsByUser(org, invitee.Name); len(subs) != 1 {
		t.Fatalf("invitee subscription duplicated: %d", len(subs))
	}
}

func TestTriggerSignupReferralRewardAsync_DoesNotBlockCaller(t *testing.T) {
	initIsolatedSQLiteForReferralTests(t)
	org := "org-async"
	_, invitee, _, role, _ := seedOrgWithProPlanAndUsers(t, org)
	invitee.Properties = map[string]string{"owner_key": "u:bob_async"}
	_, _ = ormer.Engine.ID([]interface{}{invitee.Owner, invitee.Name}).Cols("properties").Update(invitee)

	gate := make(chan struct{})
	done := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"grants":[{"role":"inviter","idempotent":false},{"role":"invitee","idempotent":false}]}}`))
		close(done)
	}))
	defer srv.Close()

	t.Setenv("referralWebhookAllowedHosts", "127.0.0.1")
	prevClient := referralWebhookHTTPClientOverride
	referralWebhookHTTPClientOverride = srv.Client()
	t.Cleanup(func() { referralWebhookHTTPClientOverride = prevClient })

	if _, err := UpdateReferralPolicy(org, &ReferralPolicy{
		Enabled:                true,
		RewardMode:             ReferralRewardModeProTrialAndMinutes,
		InviterTrialDays:       7,
		InviteeTrialDays:       7,
		InviterBonusMinutes:    30,
		InviteeBonusMinutes:    30,
		ConsoleGrantWebhookUrl: srv.URL + "/grant",
		ConsoleGrantSecret:     "sec",
	}, "en"); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	start := time.Now()
	TriggerSignupReferralRewardAsync(invitee, "obtune_ai", "en")
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("TriggerSignupReferralRewardAsync blocked caller for %v", elapsed)
	}

	close(gate)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("async signup referral webhook did not complete in time")
	}

	// Wait briefly for DB update after webhook returns
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c, _ := GetReferralRewardClaim(org, invitee.Name); c != nil && c.State == ReferralClaimStateCompleted {
			if !roleHasUser(t, org, role.Name, invitee.GetId()) {
				t.Fatalf("async signup did not grant Pro role")
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("async signup claim did not reach Completed state")
}
