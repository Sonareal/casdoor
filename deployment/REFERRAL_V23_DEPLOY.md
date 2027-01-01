# Casdoor v2.3 Referral Pro Trial & Bonus Minutes Deployment Notes

## 1. Summary of Changes
- Extended per-organization `ReferralPolicy` (`object/referral_policy.go`) with optional fields:
  - `rewardMode`: `cash_commission` (default, 100% backwards-compatible) | `pro_trial_and_minutes` | `both`
  - `trialPlan`: optional Plan name for trial `Subscription` (auto-detects an enabled Plan with a `pro` role/name if empty)
  - `inviterTrialDays`, `inviteeTrialDays`: Pro trial duration in days (`0` = disabled)
  - `inviterBonusMinutes`, `inviteeBonusMinutes`: bonus transcribe minutes granted via `feiyu-console`
  - `consoleGrantWebhookUrl`: HTTPS webhook URL (`POST /api/v1/internal/referral/grant-minutes`) validated against SSRF
  - `consoleGrantSecret`: shared secret sent in `X-Referral-Secret` header (masked as `***` on read unless `withSecret=1` by human admin; preserved on save when `***`)
- Added idempotent dedup ledger table `referral_reward_claim` (`ReferralRewardClaim`, composite PK `(owner, "claim_"+invitee_user)`) synced in `object/ormer.go`.
- Added `POST /api/claim-referral-reward` (`controllers/referral.go`, `routers/router.go`, `authz/authz.go`) and non-fatal signup/invitation activation hooks (`controllers/account.go`, `controllers/auth.go`).

## 2. Production Nginx Attack-Surface Allowlist Update (Wave 4 — DO NOT APPLY BEFORE VERIFIER AUDIT)

Existing public endpoints required by v2.3 (`/api/get-my-referral-*`, `/api/buy-product`, `/api/redeem-gift-card`, `/api/validate-coupon`, `/api/userinfo`) are already whitelisted in `/etc/nginx/conf.d/00-casdoor-surface.conf`.

Only `claim-referral-reward` needs to be added to `$cas_api_public`. The exact unified diff is stored in `deployment/00-casdoor-surface.v23.patch`.

### Apply on Primary (`192.168.2.12`) & Sync Standbys (`192.168.2.30`, `192.168.2.18`)
```bash
# 1. On 192.168.2.12 (primary): backup, apply patch, validate nginx syntax, reload
sudo cp -a /etc/nginx/conf.d/00-casdoor-surface.conf /etc/nginx/conf.d/00-casdoor-surface.conf.bak.$(date +%Y%m%d%H%M%S)
sudo patch -p0 < deployment/00-casdoor-surface.v23.patch
sudo nginx -t && sudo systemctl reload nginx

# 2. Sync byte-for-byte to every standby listed in /root/casdoor-standbys.list (192.168.2.30, 192.168.2.18)
for host in root@192.168.2.30 root@192.168.2.18; do
  sudo scp -i /root/.ssh/id_ed25519 /etc/nginx/conf.d/00-casdoor-surface.conf \
    "$host:/etc/nginx/conf.d/00-casdoor-surface.conf.standby"
done

# 3. Verify identical md5sum across primary + standbys
md5sum /etc/nginx/conf.d/00-casdoor-surface.conf
for host in root@192.168.2.30 root@192.168.2.18; do
  echo -n "$host: "
  sudo ssh -i /root/.ssh/id_ed25519 "$host" 'md5sum /etc/nginx/conf.d/00-casdoor-surface.conf.standby'
done
```

### Verification After Wave 4 Deploy
- Unauthenticated `POST https://auth.elejoai.cn/api/claim-referral-reward` must reach Casdoor (HTTP 200 JSON `{"status":"error","msg":"Please login first"}`), NOT Nginx `403`.
- Existing management APIs (e.g. `GET https://auth.elejoai.cn/api/get-referral-policy`) remain Nginx `403` from public internet.
- Optional env/conf var `referralWebhookAllowedHosts`: only set if `consoleGrantWebhookUrl` targets an internal HTTPS hostname/IP (default empty = strict public HTTPS only, blocking all private/loopback/link-local/metadata IPs).
