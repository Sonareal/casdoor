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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/beego/beego/v2/core/logs"
	"github.com/casdoor/casdoor/conf"
	"github.com/casdoor/casdoor/util"
	"github.com/xorm-io/core"
)

const (
	ReferralClaimStatePending   = "Pending"
	ReferralClaimStatePartial   = "Partial"
	ReferralClaimStateCompleted = "Completed"

	ReferralMinutesStatePending = "pending"
	ReferralMinutesStateSending = "sending"
	ReferralMinutesStateGranted = "granted"
	ReferralMinutesStateSkipped = "skipped"
	ReferralMinutesStateFailed  = "failed"

	referralWebhookTimeout = 10 * time.Second
)

var validLicenseOwnerKeyRe = regexp.MustCompile(`^(u:|lic:)[A-Za-z0-9_.:-]{1,120}$`)

// IsValidLicenseOwnerKey reports whether s is a canonical license owner key (`u:<uid>` or `lic:<license_id>`).
func IsValidLicenseOwnerKey(s string) bool {
	return validLicenseOwnerKeyRe.MatchString(strings.TrimSpace(s))
}

// ReferralRewardClaim is the per-invitee deduplication ledger for Pro trial and bonus minutes rewards.
// Composite PK (Owner, Name) with Name = "claim_" + InviteeUser atomically prevents double-claims.
type ReferralRewardClaim struct {
	Owner       string `xorm:"varchar(100) notnull pk" json:"owner"`
	Name        string `xorm:"varchar(100) notnull pk" json:"name"`
	CreatedTime string `xorm:"varchar(100)" json:"createdTime"`
	UpdatedTime string `xorm:"varchar(100)" json:"updatedTime"`

	EventId     string `xorm:"varchar(160) index" json:"eventId"`
	InviterUser string `xorm:"varchar(100) index" json:"inviterUser"`
	InviteeUser string `xorm:"varchar(100) index" json:"inviteeUser"`
	Invitation  string `xorm:"varchar(100)" json:"invitation"`
	ProductCode string `xorm:"varchar(100)" json:"productCode"`
	RewardMode  string `xorm:"varchar(50)" json:"rewardMode"`

	InviterOwnerKey string `xorm:"varchar(160)" json:"inviterOwnerKey"`
	InviteeOwnerKey string `xorm:"varchar(160) index" json:"inviteeOwnerKey"`

	InviterTrialDays        int    `json:"inviterTrialDays"`
	InviteeTrialDays        int    `json:"inviteeTrialDays"`
	InviterSubscriptionName string `xorm:"varchar(100)" json:"inviterSubscriptionName"`
	InviteeSubscriptionName string `xorm:"varchar(100)" json:"inviteeSubscriptionName"`
	TrialGranted            bool   `json:"trialGranted"`

	InviterBonusMinutes int    `json:"inviterBonusMinutes"`
	InviteeBonusMinutes int    `json:"inviteeBonusMinutes"`
	MinutesStatus       string `xorm:"varchar(32)" json:"minutesStatus"`
	MinutesError        string `xorm:"varchar(500)" json:"minutesError"`

	State string `xorm:"varchar(32)" json:"state"`
}

// ClaimReferralRewardRequest contains optional context sent when claiming referral rewards.
// Note: inviter owner_key is NEVER accepted from client input; it is always resolved server-side.
type ClaimReferralRewardRequest struct {
	InvitationCode  string `json:"invitationCode"`
	InviteeOwnerKey string `json:"inviteeOwnerKey"`
	ProductCode     string `json:"productCode"`
}

// ClaimReferralRewardResult summarizes the outcome of an idempotent reward claim.
type ClaimReferralRewardResult struct {
	Claimed                 bool                 `json:"claimed"`
	AlreadyClaimed          bool                 `json:"alreadyClaimed"`
	Reason                  string               `json:"reason,omitempty"`
	ReferralEventId         string               `json:"referralEventId,omitempty"`
	RewardMode              string               `json:"rewardMode,omitempty"`
	InviterTrialDays        int                  `json:"inviterTrialDays"`
	InviteeTrialDays        int                  `json:"inviteeTrialDays"`
	InviterSubscriptionName string               `json:"inviterSubscriptionName,omitempty"`
	InviteeSubscriptionName string               `json:"inviteeSubscriptionName,omitempty"`
	InviterBonusMinutes     int                  `json:"inviterBonusMinutes"`
	InviteeBonusMinutes     int                  `json:"inviteeBonusMinutes"`
	MinutesStatus           string               `json:"minutesStatus,omitempty"`
	State                   string               `json:"state,omitempty"`
	Claim                   *ReferralRewardClaim `json:"claim,omitempty"`
}

// ConsoleGrantMinutesPayload is the idempotent webhook body POSTed to feiyu-console.
type ConsoleGrantMinutesPayload struct {
	ReferralEventId string `json:"referral_event_id"`
	InviterOwnerKey string `json:"inviter_owner_key"`
	InviteeOwnerKey string `json:"invitee_owner_key"`
	InviterMinutes  int    `json:"inviter_minutes"`
	InviteeMinutes  int    `json:"invitee_minutes"`
	ProductCode     string `json:"product_code"`
}

type consoleGrantItem struct {
	Role    string `json:"role"`
	Skipped bool   `json:"skipped"`
	Reason  string `json:"reason"`
}

type consoleGrantResponse struct {
	Code   int                `json:"code"`
	Msg    string             `json:"msg"`
	Grants []consoleGrantItem `json:"grants"`
	Data   *struct {
		Grants []consoleGrantItem `json:"grants"`
	} `json:"data"`
}

// referralWebhookHTTPClientOverride allows unit tests to supply a TLS-capable http.Client
// (e.g. httptest.NewTLSServer().Client()) without bypassing ValidateReferralWebhookURL.
var referralWebhookHTTPClientOverride *http.Client

var (
	_, cgnatCIDR, _       = net.ParseCIDR("100.64.0.0/10")
	_, benchmarkCIDR, _   = net.ParseCIDR("198.18.0.0/15")
	_, docTestNet1CIDR, _ = net.ParseCIDR("192.0.2.0/24")
	_, docTestNet2CIDR, _ = net.ParseCIDR("198.51.100.0/24")
	_, docTestNet3CIDR, _ = net.ParseCIDR("203.0.113.0/24")
)

func isBlockedWebhookIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		!ip.IsGlobalUnicast() {
		return true
	}
	if ip.To4() != nil {
		if cgnatCIDR.Contains(ip) || benchmarkCIDR.Contains(ip) ||
			docTestNet1CIDR.Contains(ip) || docTestNet2CIDR.Contains(ip) || docTestNet3CIDR.Contains(ip) {
			return true
		}
	}
	return false
}

func isAllowedReferralWebhookHost(host string) bool {
	raw := strings.TrimSpace(conf.GetConfigString("referralWebhookAllowedHosts"))
	if raw == "" {
		return false
	}
	hostLower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	ip := net.ParseIP(hostLower)
	for _, item := range strings.Split(raw, ",") {
		entry := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(item), "."))
		if entry == "" {
			continue
		}
		if entry == hostLower {
			return true
		}
		if ip != nil {
			if _, cidr, err := net.ParseCIDR(entry); err == nil && cidr.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// ValidateReferralWebhookURL enforces HTTPS and blocks SSRF targets (loopback, private,
// link-local/cloud metadata, non-HTTPS schemes, userinfo, and local-only domain suffixes)
// unless explicitly allowlisted via `referralWebhookAllowedHosts`.
func ValidateReferralWebhookURL(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("webhook URL is empty")
	}
	for _, r := range rawURL {
		if r <= 0x20 || r == 0x7f {
			return errors.New("webhook URL contains control or whitespace characters")
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse webhook URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("webhook URL must use https scheme")
	}
	if u.User != nil {
		return errors.New("webhook URL must not contain userinfo")
	}
	if u.Fragment != "" {
		return errors.New("webhook URL must not contain fragment")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return errors.New("webhook URL missing host")
	}

	if isAllowedReferralWebhookHost(host) {
		return nil
	}

	if host == "localhost" ||
		host == "metadata" ||
		host == "metadata.google.internal" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".localdomain") {
		return fmt.Errorf("webhook host %q is not allowed", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedWebhookIP(ip) {
			return fmt.Errorf("webhook IP %q is not allowed", host)
		}
	}
	return nil
}

func newSafeReferralWebhookClient() *http.Client {
	if referralWebhookHTTPClientOverride != nil {
		return referralWebhookHTTPClientOverride
	}
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy: nil, // never route through an untrusted proxy or bypass IP checks
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			hostLower := strings.ToLower(strings.TrimSuffix(host, "."))
			allowlisted := isAllowedReferralWebhookHost(hostLower)
			if ip := net.ParseIP(hostLower); ip != nil {
				if !allowlisted && isBlockedWebhookIP(ip) {
					return nil, fmt.Errorf("blocked SSRF target IP %s", ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, hostLower)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", hostLower)
			}
			var lastErr error
			for _, ipAddr := range ips {
				if !allowlisted && isBlockedWebhookIP(ipAddr.IP) {
					return nil, fmt.Errorf("blocked SSRF resolved IP %s for host %s", ipAddr.IP.String(), hostLower)
				}
			}
			for _, ipAddr := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   referralWebhookTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func postConsoleGrantMinutes(webhookURL, secret string, payload *ConsoleGrantMinutesPayload) error {
	if err := ValidateReferralWebhookURL(webhookURL); err != nil {
		return err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, webhookURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Idempotency-Key", payload.ReferralEventId)
	if secret != "" {
		req.Header.Set("X-Referral-Secret", secret)
	}

	client := newSafeReferralWebhookClient()
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("console grant webhook returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	// Inspect JSON envelope if present: reject non-200 business codes and skipped grants
	// so uncredited rewards stay retryable rather than being permanently burned.
	trimmed := bytes.TrimSpace(respBody)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var parsed consoleGrantResponse
		if json.Unmarshal(trimmed, &parsed) == nil {
			if parsed.Code != 0 && parsed.Code != 200 {
				return fmt.Errorf("console grant webhook returned code=%d msg=%s", parsed.Code, parsed.Msg)
			}
			grants := parsed.Grants
			if parsed.Data != nil && len(parsed.Data.Grants) > 0 {
				grants = parsed.Data.Grants
			}
			if len(grants) > 0 {
				var skippedReasons []string
				for _, g := range grants {
					if g.Skipped {
						reason := g.Reason
						if reason == "" {
							reason = "skipped"
						}
						skippedReasons = append(skippedReasons, fmt.Sprintf("%s:%s", g.Role, reason))
					}
				}
				if len(skippedReasons) > 0 {
					return fmt.Errorf("console grant webhook skipped grants (%s)", strings.Join(skippedReasons, ","))
				}
			}
		}
	}
	return nil
}

func referralClaimName(inviteeName string) string {
	return "claim_" + inviteeName
}

func referralEventId(owner, inviterName, inviteeName string) string {
	return fmt.Sprintf("ref:%s:%s:%s", owner, inviterName, inviteeName)
}

func shortEventHash(eventId string) string {
	sum := sha256.Sum256([]byte(eventId))
	return hex.EncodeToString(sum[:6])
}

func GetReferralRewardClaim(owner, inviteeName string) (*ReferralRewardClaim, error) {
	if owner == "" || inviteeName == "" {
		return nil, nil
	}
	claim := ReferralRewardClaim{Owner: owner, Name: referralClaimName(inviteeName)}
	existed, err := ormer.Engine.Get(&claim)
	if err != nil {
		return nil, err
	}
	if existed {
		return &claim, nil
	}
	return nil, nil
}

func userPropertyOwnerKey(user *User) string {
	if user == nil || user.Properties == nil {
		return ""
	}
	for _, k := range []string{"owner_key", "ownerKey"} {
		if s := strings.TrimSpace(user.Properties[k]); IsValidLicenseOwnerKey(s) {
			return s
		}
	}
	return ""
}

// resolveInviterOwnerKey strictly resolves the inviter's owner_key from persisted claim state
// or server-side inviter user properties — NEVER from untrusted caller request input.
func resolveInviterOwnerKey(inviter *User, persisted string) string {
	if s := strings.TrimSpace(persisted); IsValidLicenseOwnerKey(s) {
		return s
	}
	return userPropertyOwnerKey(inviter)
}

// resolveInviteeOwnerKey prefers persisted claim state and server-side invitee properties first.
// Only accepts caller-supplied requested key when neither is set yet, and enforces canonical `u:`/`lic:` syntax.
func resolveInviteeOwnerKey(invitee *User, persisted string, requested string) (string, error) {
	if s := strings.TrimSpace(persisted); IsValidLicenseOwnerKey(s) {
		return s, nil
	}
	if s := userPropertyOwnerKey(invitee); s != "" {
		return s, nil
	}
	reqTrimmed := strings.TrimSpace(requested)
	if reqTrimmed == "" {
		return "", nil
	}
	if !IsValidLicenseOwnerKey(reqTrimmed) {
		return "", errors.New("invalid inviteeOwnerKey format: must match ^(u:|lic:)[A-Za-z0-9_.:-]{1,120}$")
	}
	return reqTrimmed, nil
}

func hasAnotherClaimWithInviteeOwnerKey(owner, inviteeOwnerKey, currentClaimName string) (bool, error) {
	if owner == "" || inviteeOwnerKey == "" {
		return false, nil
	}
	cnt, err := ormer.Engine.Where("owner = ? AND invitee_owner_key = ? AND name <> ?", owner, inviteeOwnerKey, currentClaimName).
		Count(&ReferralRewardClaim{})
	if err != nil {
		return false, err
	}
	return cnt > 0, nil
}

func resolveTrialPlanName(owner string, policy *ReferralPolicy) string {
	if policy != nil && strings.TrimSpace(policy.TrialPlan) != "" {
		return strings.TrimSpace(policy.TrialPlan)
	}
	plans, err := GetPlans(owner)
	if err == nil && len(plans) > 0 {
		for _, p := range plans {
			if p.IsEnabled && p.Role != "" &&
				(strings.Contains(strings.ToLower(p.Name), "pro") || strings.Contains(strings.ToLower(p.Role), "pro")) {
				return p.Name
			}
		}
		for _, p := range plans {
			if p.IsEnabled && p.Role != "" {
				return p.Name
			}
		}
		for _, p := range plans {
			if p.Role != "" {
				return p.Name
			}
		}
	}
	return "referral-pro-trial"
}

func activateReferralTrialSubscription(target *User, planName string, days int, eventId string, roleTag string) (string, error) {
	if target == nil || days <= 0 {
		return "", nil
	}
	subName := fmt.Sprintf("sub_ref_%s_%s", roleTag, shortEventHash(eventId))
	existing, err := getSubscription(target.Owner, subName)
	if err != nil {
		return "", err
	}
	if existing != nil {
		syncUserMembershipRoles(target)
		return existing.Name, nil
	}

	now := time.Now().UTC()
	baseEnd := now
	if subs, serr := GetSubscriptionsByUser(target.Owner, target.Name); serr == nil {
		for _, s := range subs {
			if s.Plan != planName {
				continue
			}
			if s.State != SubStateActive && s.State != SubStateUpcoming {
				continue
			}
			if parsedEnd, perr := time.Parse(time.RFC3339, s.EndTime); perr == nil && parsedEnd.After(baseEnd) {
				baseEnd = parsedEnd
			}
		}
	}

	endTime := baseEnd.AddDate(0, 0, days)
	period := fmt.Sprintf("%dd", days)
	sub := &Subscription{
		Owner:       target.Owner,
		Name:        subName,
		DisplayName: fmt.Sprintf("Referral Pro Trial (%dd)", days),
		CreatedTime: util.GetCurrentTime(),
		Description: fmt.Sprintf("Referral reward %s (%s)", eventId, roleTag),
		User:        target.Name,
		Plan:        planName,
		Payment:     "",
		StartTime:   now.Format(time.RFC3339),
		EndTime:     endTime.Format(time.RFC3339),
		Period:      period,
		State:       SubStateActive,
	}
	if _, err := AddSubscription(sub); err != nil {
		// Handle rare PK race cleanly
		if retryExisting, rerr := getSubscription(target.Owner, subName); rerr == nil && retryExisting != nil {
			syncUserMembershipRoles(target)
			return retryExisting.Name, nil
		}
		return "", err
	}

	syncUserMembershipRoles(target)
	TrackServerEvent(target.Owner, "subscription_activated", target.Name, target.SignupApplication, map[string]interface{}{
		"plan":    planName,
		"period":  period,
		"source":  "referral_trial",
		"role":    roleTag,
		"eventId": eventId,
	})
	return subName, nil
}

func bindInvitationCodeIfMissing(invitee *User, invitationCode string, lang string) error {
	invitationCode = strings.TrimSpace(invitationCode)
	if invitee == nil || invitationCode == "" || invitee.Invitation != "" {
		return nil
	}
	inv, msg := GetInvitationByCode(invitationCode, invitee.Owner, lang)
	if inv == nil {
		if msg == "" {
			msg = "Invitation code is invalid"
		}
		return errors.New(msg)
	}
	if inv.Inviter == "" {
		return errors.New("Invitation code is not a personal referral code")
	}
	refOwner, refName := util.GetOwnerAndNameFromIdNoCheck(inv.Inviter)
	if refOwner == invitee.Owner && refName == invitee.Name {
		return errors.New("Self-referral is not allowed")
	}
	// Atomically bind only if invitation is still empty.
	affected, err := ormer.Engine.ID(core.PK{invitee.Owner, invitee.Name}).
		Cols("invitation", "invitation_code").
		Where("invitation = '' OR invitation IS NULL").
		Update(&User{Invitation: inv.Name, InvitationCode: invitationCode})
	if err != nil {
		return err
	}
	if affected > 0 {
		invitee.Invitation = inv.Name
		invitee.InvitationCode = invitationCode
		inv.UsedCount += 1
		inv.UpdatedTime = util.GetCurrentTime()
		_, _ = ormer.Engine.ID(core.PK{inv.Owner, inv.Name}).Cols("used_count", "updated_time").Update(inv)
	}
	return nil
}

func truncateErrorMsg(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func buildClaimResult(claim *ReferralRewardClaim, claimed bool, alreadyClaimed bool, reason string) *ClaimReferralRewardResult {
	if claim == nil {
		return &ClaimReferralRewardResult{
			Claimed:        claimed,
			AlreadyClaimed: alreadyClaimed,
			Reason:         reason,
		}
	}
	return &ClaimReferralRewardResult{
		Claimed:                 claimed,
		AlreadyClaimed:          alreadyClaimed,
		Reason:                  reason,
		ReferralEventId:         claim.EventId,
		RewardMode:              claim.RewardMode,
		InviterTrialDays:        claim.InviterTrialDays,
		InviteeTrialDays:        claim.InviteeTrialDays,
		InviterSubscriptionName: claim.InviterSubscriptionName,
		InviteeSubscriptionName: claim.InviteeSubscriptionName,
		InviterBonusMinutes:     claim.InviterBonusMinutes,
		InviteeBonusMinutes:     claim.InviteeBonusMinutes,
		MinutesStatus:           claim.MinutesStatus,
		State:                   claim.State,
		Claim:                   claim,
	}
}

// ClaimReferralReward idempotently claims Pro trial subscriptions and optional console bonus minutes
// for an invited user and their referrer according to the organization's ReferralPolicy.
// Guaranteed at-most-once via composite PK (owner, "claim_"+inviteeName) in referral_reward_claim.
func ClaimReferralReward(invitee *User, req *ClaimReferralRewardRequest, lang string) (*ClaimReferralRewardResult, error) {
	if invitee == nil {
		return nil, errors.New("user is nil")
	}
	if req == nil {
		req = &ClaimReferralRewardRequest{}
	}

	// Reload fresh user from DB so Invitation / Properties are authoritative.
	freshInvitee, err := getUser(invitee.Owner, invitee.Name)
	if err != nil {
		return nil, err
	}
	if freshInvitee != nil {
		invitee = freshInvitee
	}

	policy, err := GetReferralPolicy(invitee.Owner)
	if err != nil {
		return nil, err
	}
	if !policy.ProTrialAndMinutesEnabled() {
		return &ClaimReferralRewardResult{
			Claimed:        false,
			AlreadyClaimed: false,
			Reason:         "reward_mode_disabled",
			RewardMode:     policy.EffectiveRewardMode(),
		}, nil
	}

	if err := bindInvitationCodeIfMissing(invitee, req.InvitationCode, lang); err != nil {
		return nil, err
	}

	inviter, err := GetReferrerOfUser(invitee)
	if err != nil {
		return nil, err
	}
	if inviter == nil {
		return &ClaimReferralRewardResult{
			Claimed:        false,
			AlreadyClaimed: false,
			Reason:         "no_eligible_referrer",
			RewardMode:     policy.EffectiveRewardMode(),
		}, nil
	}
	if inviter.Owner == invitee.Owner && inviter.Name == invitee.Name {
		return &ClaimReferralRewardResult{
			Claimed:        false,
			AlreadyClaimed: false,
			Reason:         "self_referral_not_allowed",
			RewardMode:     policy.EffectiveRewardMode(),
		}, nil
	}

	// Check existing dedup ledger row first (fast path for repeat calls).
	existing, err := GetReferralRewardClaim(invitee.Owner, invitee.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.State == ReferralClaimStateCompleted {
		return buildClaimResult(existing, false, true, "already_claimed"), nil
	}

	now := util.GetCurrentTime()
	claimName := referralClaimName(invitee.Name)
	eventId := referralEventId(invitee.Owner, inviter.Name, invitee.Name)
	productCode := strings.TrimSpace(req.ProductCode)
	if productCode == "" && existing != nil {
		productCode = existing.ProductCode
	}
	if productCode == "" {
		productCode = invitee.SignupApplication
	}

	persistedInviterKey := ""
	persistedInviteeKey := ""
	if existing != nil {
		persistedInviterKey = existing.InviterOwnerKey
		persistedInviteeKey = existing.InviteeOwnerKey
	}

	// Strictly resolve inviterOwnerKey server-side (never from caller input) and
	// resolve inviteeOwnerKey preferring persisted/server-side properties over caller input.
	inviterOwnerKey := resolveInviterOwnerKey(inviter, persistedInviterKey)
	inviteeOwnerKey, err := resolveInviteeOwnerKey(invitee, persistedInviteeKey, req.InviteeOwnerKey)
	if err != nil {
		return nil, err
	}
	if inviterOwnerKey != "" && inviteeOwnerKey != "" && inviterOwnerKey == inviteeOwnerKey {
		return nil, errors.New("inviter and invitee owner_key must be distinct")
	}
	if inviteeOwnerKey != "" && inviteeOwnerKey != persistedInviteeKey {
		dup, derr := hasAnotherClaimWithInviteeOwnerKey(invitee.Owner, inviteeOwnerKey, claimName)
		if derr != nil {
			return nil, derr
		}
		if dup {
			return nil, errors.New("invitee owner_key has already claimed a referral reward")
		}
	}

	wantsMinutes := (policy.InviterBonusMinutes > 0 || policy.InviteeBonusMinutes > 0) &&
		strings.TrimSpace(policy.ConsoleGrantWebhookUrl) != ""
	hasRequiredOwnerKeys := (!wantsMinutes) ||
		((policy.InviterBonusMinutes <= 0 || IsValidLicenseOwnerKey(inviterOwnerKey)) &&
			(policy.InviteeBonusMinutes <= 0 || IsValidLicenseOwnerKey(inviteeOwnerKey)))

	var claim *ReferralRewardClaim
	insertedByMe := false

	if existing == nil {
		initMinutesStatus := ReferralMinutesStateSkipped
		initMinutesError := ""
		if wantsMinutes {
			if hasRequiredOwnerKeys {
				initMinutesStatus = ReferralMinutesStateSending
			} else {
				initMinutesStatus = ReferralMinutesStatePending
				initMinutesError = "waiting for valid license owner_key"
			}
		}
		candidate := &ReferralRewardClaim{
			Owner:               invitee.Owner,
			Name:                claimName,
			CreatedTime:         now,
			UpdatedTime:         now,
			EventId:             eventId,
			InviterUser:         inviter.Name,
			InviteeUser:         invitee.Name,
			Invitation:          invitee.Invitation,
			ProductCode:         productCode,
			RewardMode:          policy.EffectiveRewardMode(),
			InviterOwnerKey:     inviterOwnerKey,
			InviteeOwnerKey:     inviteeOwnerKey,
			InviterTrialDays:    policy.InviterTrialDays,
			InviteeTrialDays:    policy.InviteeTrialDays,
			TrialGranted:        false,
			InviterBonusMinutes: policy.InviterBonusMinutes,
			InviteeBonusMinutes: policy.InviteeBonusMinutes,
			MinutesStatus:       initMinutesStatus,
			MinutesError:        initMinutesError,
			State:               ReferralClaimStatePending,
		}
		if _, insErr := ormer.Engine.Insert(candidate); insErr != nil {
			// Concurrent claim race: reload authoritative row from DB.
			existing, err = GetReferralRewardClaim(invitee.Owner, invitee.Name)
			if err != nil {
				return nil, err
			}
			if existing == nil {
				return nil, insErr
			}
			claim = existing
		} else {
			claim = candidate
			insertedByMe = true
		}
	} else {
		claim = existing
	}

	// If another request already completed it while we raced, return idempotently.
	if !insertedByMe && claim.State == ReferralClaimStateCompleted {
		return buildClaimResult(claim, false, true, "already_claimed"), nil
	}

	// Recompute effective immutable owner keys against authoritative claim row (never overwrite non-empty persisted keys).
	effectiveInviterKey := resolveInviterOwnerKey(inviter, claim.InviterOwnerKey)
	effectiveInviteeKey, err := resolveInviteeOwnerKey(invitee, claim.InviteeOwnerKey, req.InviteeOwnerKey)
	if err != nil {
		return nil, err
	}
	if effectiveInviterKey != "" && effectiveInviteeKey != "" && effectiveInviterKey == effectiveInviteeKey {
		return nil, errors.New("inviter and invitee owner_key must be distinct")
	}
	if effectiveInviteeKey != "" && effectiveInviteeKey != claim.InviteeOwnerKey {
		dup, derr := hasAnotherClaimWithInviteeOwnerKey(invitee.Owner, effectiveInviteeKey, claimName)
		if derr != nil {
			return nil, derr
		}
		if dup {
			return nil, errors.New("invitee owner_key has already claimed a referral reward")
		}
	}
	hasRequiredOwnerKeys = (!wantsMinutes) ||
		((claim.InviterBonusMinutes <= 0 || IsValidLicenseOwnerKey(effectiveInviterKey)) &&
			(claim.InviteeBonusMinutes <= 0 || IsValidLicenseOwnerKey(effectiveInviteeKey)))

	// Step (1): Activate trial Subscriptions + syncUserMembershipRoles (only if not yet granted).
	if !claim.TrialGranted {
		planName := resolveTrialPlanName(invitee.Owner, policy)
		if claim.InviterTrialDays > 0 && claim.InviterSubscriptionName == "" {
			subName, serr := activateReferralTrialSubscription(inviter, planName, claim.InviterTrialDays, claim.EventId, "inviter")
			if serr != nil {
				return nil, serr
			}
			claim.InviterSubscriptionName = subName
		}
		if claim.InviteeTrialDays > 0 && claim.InviteeSubscriptionName == "" {
			subName, serr := activateReferralTrialSubscription(invitee, planName, claim.InviteeTrialDays, claim.EventId, "invitee")
			if serr != nil {
				return nil, serr
			}
			claim.InviteeSubscriptionName = subName
		}
		claim.TrialGranted = true
		claim.UpdatedTime = util.GetCurrentTime()
		_, _ = ormer.Engine.ID(core.PK{claim.Owner, claim.Name}).
			Cols("inviter_subscription_name", "invitee_subscription_name", "trial_granted", "updated_time").
			Update(claim)
	}

	// Step (2): Optionally POST idempotent minutes grant webhook to feiyu-console
	// ONLY when all required owner_keys are valid `u:`/`lic:` keys.
	shouldSendWebhook := false
	if wantsMinutes {
		if !hasRequiredOwnerKeys {
			// Keep pending/partial so a subsequent claim after device/license binding can complete minutes grant.
			if claim.MinutesStatus != ReferralMinutesStateGranted && claim.MinutesStatus != ReferralMinutesStateSending {
				claim.MinutesStatus = ReferralMinutesStatePending
				claim.MinutesError = "waiting for valid license owner_key"
				if claim.InviterOwnerKey == "" && effectiveInviterKey != "" {
					claim.InviterOwnerKey = effectiveInviterKey
				}
				if claim.InviteeOwnerKey == "" && effectiveInviteeKey != "" {
					claim.InviteeOwnerKey = effectiveInviteeKey
				}
			}
		} else if insertedByMe && claim.MinutesStatus == ReferralMinutesStateSending {
			shouldSendWebhook = true
		} else if !insertedByMe && (claim.MinutesStatus == ReferralMinutesStateFailed || claim.MinutesStatus == ReferralMinutesStatePending) {
			nextInviterKey := claim.InviterOwnerKey
			if nextInviterKey == "" {
				nextInviterKey = effectiveInviterKey
			}
			nextInviteeKey := claim.InviteeOwnerKey
			if nextInviteeKey == "" {
				nextInviteeKey = effectiveInviteeKey
			}
			// Atomically claim retry slot so concurrent retries never double-POST.
			affected, uerr := ormer.Engine.ID(core.PK{claim.Owner, claim.Name}).
				Cols("minutes_status", "inviter_owner_key", "invitee_owner_key", "product_code", "updated_time").
				Where("minutes_status IN (?, ?)", ReferralMinutesStateFailed, ReferralMinutesStatePending).
				Update(&ReferralRewardClaim{
					MinutesStatus:   ReferralMinutesStateSending,
					InviterOwnerKey: nextInviterKey,
					InviteeOwnerKey: nextInviteeKey,
					ProductCode:     productCode,
					UpdatedTime:     util.GetCurrentTime(),
				})
			if uerr == nil && affected > 0 {
				claim.MinutesStatus = ReferralMinutesStateSending
				claim.InviterOwnerKey = nextInviterKey
				claim.InviteeOwnerKey = nextInviteeKey
				claim.ProductCode = productCode
				shouldSendWebhook = true
			}
		}
	} else if insertedByMe {
		claim.MinutesStatus = ReferralMinutesStateSkipped
	}

	if shouldSendWebhook {
		payload := &ConsoleGrantMinutesPayload{
			ReferralEventId: claim.EventId,
			InviterOwnerKey: claim.InviterOwnerKey,
			InviteeOwnerKey: claim.InviteeOwnerKey,
			InviterMinutes:  claim.InviterBonusMinutes,
			InviteeMinutes:  claim.InviteeBonusMinutes,
			ProductCode:     claim.ProductCode,
		}
		if werr := postConsoleGrantMinutes(policy.ConsoleGrantWebhookUrl, policy.ConsoleGrantSecret, payload); werr != nil {
			claim.MinutesStatus = ReferralMinutesStateFailed
			claim.MinutesError = truncateErrorMsg(werr.Error(), 480)
		} else {
			claim.MinutesStatus = ReferralMinutesStateGranted
			claim.MinutesError = ""
		}
	}

	if claim.TrialGranted && (claim.MinutesStatus == ReferralMinutesStateGranted || claim.MinutesStatus == ReferralMinutesStateSkipped) {
		claim.State = ReferralClaimStateCompleted
	} else {
		claim.State = ReferralClaimStatePartial
	}
	claim.UpdatedTime = util.GetCurrentTime()
	if _, err := ormer.Engine.ID(core.PK{claim.Owner, claim.Name}).
		Cols("inviter_owner_key", "invitee_owner_key", "product_code", "minutes_status", "minutes_error", "state", "updated_time").
		Update(claim); err != nil {
		return nil, err
	}

	if insertedByMe || shouldSendWebhook {
		TrackServerEvent(invitee.Owner, "referral_reward_claimed", invitee.Name, invitee.SignupApplication, map[string]interface{}{
			"eventId":          claim.EventId,
			"inviter":          inviter.GetId(),
			"rewardMode":       claim.RewardMode,
			"inviterTrialDays": claim.InviterTrialDays,
			"inviteeTrialDays": claim.InviteeTrialDays,
			"inviterMinutes":   claim.InviterBonusMinutes,
			"inviteeMinutes":   claim.InviteeBonusMinutes,
			"minutesStatus":    claim.MinutesStatus,
			"state":            claim.State,
		})
	}

	return buildClaimResult(claim, insertedByMe || shouldSendWebhook, !insertedByMe && !shouldSendWebhook, ""), nil
}

// TriggerSignupReferralReward hooks into signup/invitation activation as a non-fatal best-effort trigger.
// Errors are logged and never break user registration.
func TriggerSignupReferralReward(user *User, productCode string, lang string) {
	if user == nil || user.Invitation == "" {
		return
	}
	if _, err := ClaimReferralReward(user, &ClaimReferralRewardRequest{ProductCode: productCode}, lang); err != nil {
		logs.Warning(fmt.Sprintf("TriggerSignupReferralReward(%s) failed: %v", user.GetId(), err))
	}
}

// TriggerSignupReferralRewardAsync dispatches TriggerSignupReferralReward in a background goroutine
// using an immutable copy of user identity fields so Signup/Login never stall on outbound HTTP.
func TriggerSignupReferralRewardAsync(user *User, productCode string, lang string) {
	if user == nil || user.Invitation == "" {
		return
	}
	userSnapshot := User{
		Owner:             user.Owner,
		Name:              user.Name,
		Invitation:        user.Invitation,
		SignupApplication: user.SignupApplication,
	}
	go TriggerSignupReferralReward(&userSnapshot, productCode, lang)
}
