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

package controllers

import (
	"testing"
)

func TestParseClaimReferralRewardRequest(t *testing.T) {
	// Empty body is valid
	req, err := parseClaimReferralRewardRequest(nil)
	if err != nil {
		t.Fatalf("empty body failed: %v", err)
	}
	if req.InvitationCode != "" || req.InviteeOwnerKey != "" || req.ProductCode != "" {
		t.Fatalf("expected zero struct for empty body, got %+v", req)
	}

	// camelCase body (inviterOwnerKey in untrusted body is ignored)
	camel, err := parseClaimReferralRewardRequest([]byte(`{
		"invitationCode": "ABCD1234",
		"inviterOwnerKey": "u:spoofed_inviter",
		"inviteeOwnerKey": "u:invitee1",
		"productCode": "obtune_ai"
	}`))
	if err != nil {
		t.Fatalf("camelCase parse failed: %v", err)
	}
	if camel.InvitationCode != "ABCD1234" ||
		camel.InviteeOwnerKey != "u:invitee1" || camel.ProductCode != "obtune_ai" {
		t.Fatalf("unexpected camelCase result: %+v", camel)
	}

	// snake_case body (from feiyu-service / mobile clients; inviter_owner_key ignored)
	snake, err := parseClaimReferralRewardRequest([]byte(`{
		"invitation_code": "WXYZ9876",
		"inviter_owner_key": "lic:spoofed_inviter",
		"invitee_owner_key": "lic:200",
		"product_code": "bean_ai"
	}`))
	if err != nil {
		t.Fatalf("snake_case parse failed: %v", err)
	}
	if snake.InvitationCode != "WXYZ9876" ||
		snake.InviteeOwnerKey != "lic:200" || snake.ProductCode != "bean_ai" {
		t.Fatalf("unexpected snake_case result: %+v", snake)
	}

	// Invalid JSON must fail
	if _, err := parseClaimReferralRewardRequest([]byte(`{invalid`)); err == nil {
		t.Fatalf("expected error on invalid JSON")
	}
}
