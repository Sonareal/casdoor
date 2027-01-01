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
	"errors"
	"fmt"
	"strings"

	"github.com/casdoor/casdoor/util"
	"github.com/xorm-io/core"
)

const (
	ReferralRewardModeCashCommission     = "cash_commission"
	ReferralRewardModeProTrialAndMinutes = "pro_trial_and_minutes"
	ReferralRewardModeBoth               = "both"

	maxReferralTrialDays    = 3650
	maxReferralBonusMinutes = 1000000
)

// ReferralTier is one auto-upgrade tier: reaching MinInvites paid invites grants Rate.
type ReferralTier struct {
	Name       string  `json:"name"`
	MinInvites int     `json:"minInvites"`
	Rate       float64 `json:"rate"`
}

// ReferralPolicy is the per-organization referral-commission and growth-reward policy.
// One row per organization, Name fixed to "default".
type ReferralPolicy struct {
	Owner       string `xorm:"varchar(100) notnull pk" json:"owner"`
	Name        string `xorm:"varchar(100) notnull pk" json:"name"`
	CreatedTime string `xorm:"varchar(100)" json:"createdTime"`
	UpdatedTime string `xorm:"varchar(100)" json:"updatedTime"`

	Enabled     bool    `json:"enabled"`     // master switch
	DefaultRate float64 `json:"defaultRate"` // fallback rate

	GroupRates map[string]float64 `xorm:"mediumtext" json:"groupRates"` // tier label -> rate (group management)

	AutoUpgradeEnabled bool            `json:"autoUpgradeEnabled"`               // toggle: auto-upgrade rate by invite count
	UpgradeBasis       string          `xorm:"varchar(100)" json:"upgradeBasis"` // "paid" (default) | "signup"
	Tiers              []*ReferralTier `xorm:"mediumtext" json:"tiers"`

	MaxRate float64 `json:"maxRate"` // upper bound for any configured rate (safety, e.g. 0.5)

	// Per-org optional growth rewards (v2.3): Pro trial subscriptions and bonus transcribe minutes.
	// RewardMode defaults to "cash_commission" for 100% backwards compatibility.
	RewardMode             string `xorm:"varchar(50)" json:"rewardMode"`              // "cash_commission" | "pro_trial_and_minutes" | "both"
	TrialPlan              string `xorm:"varchar(100)" json:"trialPlan"`              // optional Plan name for trial Subscription (auto-resolved if empty)
	InviterTrialDays       int    `json:"inviterTrialDays"`                           // Pro trial days granted to inviter (0 = disabled)
	InviteeTrialDays       int    `json:"inviteeTrialDays"`                           // Pro trial days granted to invitee (0 = disabled)
	InviterBonusMinutes    int    `json:"inviterBonusMinutes"`                        // bonus minutes granted to inviter via ConsoleGrantWebhookUrl
	InviteeBonusMinutes    int    `json:"inviteeBonusMinutes"`                        // bonus minutes granted to invitee via ConsoleGrantWebhookUrl
	ConsoleGrantWebhookUrl string `xorm:"varchar(500)" json:"consoleGrantWebhookUrl"` // HTTPS webhook endpoint for feiyu-console grant-minutes
	ConsoleGrantSecret     string `xorm:"varchar(255)" json:"consoleGrantSecret"`     // shared secret sent in X-Referral-Secret header
}

const referralPolicyName = "default"

// EffectiveRewardMode returns the normalized reward mode, defaulting empty legacy values to cash_commission.
func (policy *ReferralPolicy) EffectiveRewardMode() string {
	if policy == nil {
		return ReferralRewardModeCashCommission
	}
	mode := strings.TrimSpace(policy.RewardMode)
	if mode == "" {
		return ReferralRewardModeCashCommission
	}
	return mode
}

// CashCommissionEnabled reports whether cash commission payouts are enabled for this policy.
func (policy *ReferralPolicy) CashCommissionEnabled() bool {
	if policy == nil || !policy.Enabled {
		return false
	}
	mode := policy.EffectiveRewardMode()
	return mode == ReferralRewardModeCashCommission || mode == ReferralRewardModeBoth
}

// ProTrialAndMinutesEnabled reports whether Pro trial and bonus minutes rewards are enabled for this policy.
func (policy *ReferralPolicy) ProTrialAndMinutesEnabled() bool {
	if policy == nil || !policy.Enabled {
		return false
	}
	mode := policy.EffectiveRewardMode()
	return mode == ReferralRewardModeProTrialAndMinutes || mode == ReferralRewardModeBoth
}

// GetMaskedReferralPolicy returns a copy of policy with ConsoleGrantSecret replaced by "***" when set.
func GetMaskedReferralPolicy(policy *ReferralPolicy) *ReferralPolicy {
	if policy == nil {
		return nil
	}
	cp := *policy
	if cp.ConsoleGrantSecret != "" {
		cp.ConsoleGrantSecret = "***"
	}
	return &cp
}

func isValidReferralRewardMode(mode string) bool {
	switch mode {
	case ReferralRewardModeCashCommission, ReferralRewardModeProTrialAndMinutes, ReferralRewardModeBoth:
		return true
	default:
		return false
	}
}

func getReferralPolicy(owner string) (*ReferralPolicy, error) {
	if owner == "" {
		return nil, nil
	}
	policy := ReferralPolicy{Owner: owner, Name: referralPolicyName}
	existed, err := ormer.Engine.Get(&policy)
	if err != nil {
		return nil, err
	}
	if existed {
		policy.RewardMode = policy.EffectiveRewardMode()
		return &policy, nil
	}
	return nil, nil
}

// GetReferralPolicy returns the org policy, or a safe in-memory default if none configured.
// The default has Enabled=true, RewardMode=cash_commission, and DefaultRate=0,
// so nothing pays out until an admin explicitly configures rates or trial/minute rewards.
func GetReferralPolicy(owner string) (*ReferralPolicy, error) {
	policy, err := getReferralPolicy(owner)
	if err != nil {
		return nil, err
	}
	if policy != nil {
		return policy, nil
	}
	return &ReferralPolicy{
		Owner:              owner,
		Name:               referralPolicyName,
		Enabled:            true,
		DefaultRate:        0,
		GroupRates:         map[string]float64{},
		AutoUpgradeEnabled: false,
		UpgradeBasis:       "paid",
		Tiers:              []*ReferralTier{},
		MaxRate:            0.5,
		RewardMode:         ReferralRewardModeCashCommission,
	}, nil
}

func (policy *ReferralPolicy) effectiveMaxRate() float64 {
	if policy.MaxRate > 0 {
		return policy.MaxRate
	}
	return 0.5
}

// UpdateReferralPolicy upserts the org policy (creates the row if absent).
// Validates rates against MaxRate, reward mode, trial/minute bounds, and webhook URL safety.
func UpdateReferralPolicy(owner string, policy *ReferralPolicy, lang string) (bool, error) {
	policy.Owner = owner
	policy.Name = referralPolicyName
	policy.UpdatedTime = util.GetCurrentTime()

	policy.RewardMode = policy.EffectiveRewardMode()
	if !isValidReferralRewardMode(policy.RewardMode) {
		return false, fmt.Errorf("invalid rewardMode: %s", policy.RewardMode)
	}
	if policy.InviterTrialDays < 0 || policy.InviterTrialDays > maxReferralTrialDays ||
		policy.InviteeTrialDays < 0 || policy.InviteeTrialDays > maxReferralTrialDays {
		return false, errors.New("trial days must be between 0 and 3650")
	}
	if policy.InviterBonusMinutes < 0 || policy.InviterBonusMinutes > maxReferralBonusMinutes ||
		policy.InviteeBonusMinutes < 0 || policy.InviteeBonusMinutes > maxReferralBonusMinutes {
		return false, errors.New("bonus minutes must be between 0 and 1000000")
	}
	policy.TrialPlan = strings.TrimSpace(policy.TrialPlan)
	policy.ConsoleGrantWebhookUrl = strings.TrimSpace(policy.ConsoleGrantWebhookUrl)
	if policy.ConsoleGrantWebhookUrl != "" {
		if err := ValidateReferralWebhookURL(policy.ConsoleGrantWebhookUrl); err != nil {
			return false, fmt.Errorf("invalid consoleGrantWebhookUrl: %w", err)
		}
	}

	max := policy.effectiveMaxRate()
	if policy.DefaultRate < 0 || policy.DefaultRate > max {
		return false, errCommissionRate(lang)
	}
	for _, r := range policy.GroupRates {
		if r < 0 || r > max {
			return false, errCommissionRate(lang)
		}
	}
	for _, t := range policy.Tiers {
		if t.Rate < 0 || t.Rate > max {
			return false, errCommissionRate(lang)
		}
	}

	existing, err := getReferralPolicy(owner)
	if err != nil {
		return false, err
	}
	if existing == nil {
		if policy.ConsoleGrantSecret == "***" {
			policy.ConsoleGrantSecret = ""
		}
		policy.CreatedTime = util.GetCurrentTime()
		affected, err := ormer.Engine.Insert(policy)
		if err != nil {
			return false, err
		}
		return affected != 0, nil
	}

	if policy.ConsoleGrantSecret == "***" {
		policy.ConsoleGrantSecret = existing.ConsoleGrantSecret
	}
	if policy.CreatedTime == "" {
		policy.CreatedTime = existing.CreatedTime
	}

	affected, err := ormer.Engine.ID(core.PK{owner, referralPolicyName}).AllCols().Update(policy)
	if err != nil {
		return false, err
	}
	return affected != 0, nil
}
