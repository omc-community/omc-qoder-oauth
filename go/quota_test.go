package main

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// quotaSender answers every usage request with one status and body.
func quotaSender(status int, body string) *fakeSender {
	return &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{StatusCode: status, Body: []byte(body)}, nil
	}}
}

func TestQuotaFetchReadsUsageWithTheDeviceToken(t *testing.T) {
	sender := quotaSender(200, `{"displayMode":"qoder","qoderUsage":{}}`)
	if _, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: testCredential(siteQoder)}, sender); err != nil {
		t.Fatal(err)
	}
	if sender.count() != 1 {
		t.Fatalf("usage requests = %d, want 1", sender.count())
	}
	req := sender.calls[0]
	if req.Method != "GET" || req.URL != "https://openapi.qoder.sh/sash/api/v2/me/usage" {
		t.Fatalf("request = %s %s", req.Method, req.URL)
	}
	if req.Headers.Get("Authorization") != "Bearer dt-test-token" {
		t.Fatalf("authorization = %q", req.Headers.Get("Authorization"))
	}
	// the usage endpoint's headers are set as written, not through Header.Set
	if got := req.Headers["Cosy-ClientType"]; len(got) != 1 || got[0] != "10" {
		t.Fatalf("client type = %v", got)
	}
	if req.Headers.Get("User-Agent") != "Qoder" || req.Headers.Get("Accept") != "application/json" {
		t.Fatalf("headers = %v", req.Headers)
	}
}

func withQuotaNow(t *testing.T, now time.Time) {
	t.Helper()
	prev := quotaNow
	quotaNow = func() time.Time { return now }
	t.Cleanup(func() { quotaNow = prev })
}

func TestQuotaFetchNormalizesUsage(t *testing.T) {
	withQuotaNow(t, time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC))
	resetFromEpoch := time.UnixMilli(1790000000000).UTC().Format(time.RFC3339)
	cases := []struct {
		name string
		body string
		want pluginapi.QuotaFetchResponse
	}{
		{
			name: "qoder usage",
			body: `{"displayMode":"qoder","qoderUsage":{"userType":"personal_pro","expiresAt":"2026-02-03T04:05:06.789Z","userQuota":{"name":"Credits","total":2000,"used":1880,"remaining":120,"unit":"credits"}}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "personal_pro", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets: []pluginapi.QuotaBucket{
						{Window: "Monthly credits", RemainingFraction: 0.06, ResetTime: "2026-02-03T04:05:06Z", Description: "120 / 2,000 credits left"},
					},
				}},
			},
		},
		{
			name: "refreshAt takes precedence over subscription expiresAt",
			body: `{"displayMode":"qoder","qoderUsage":{"userType":"personal_ultra","refreshAt":"2026-02-02T00:00:00Z","expiresAt":"2027-01-02T00:00:00Z","userQuota":{"total":20000,"used":550,"remaining":19450,"unit":"credits"}}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "personal_ultra", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets: []pluginapi.QuotaBucket{
						{Window: "Monthly credits", RemainingFraction: 0.9725, ResetTime: "2026-02-02T00:00:00Z", Description: "19,450 / 20,000 credits left"},
					},
				}},
			},
		},
		{
			name: "add-on shared and dedicated pools",
			body: `{"displayMode":"qoder","qoderUsage":{"userType":"personal_pro","userQuota":{"total":1000,"used":1000,"unit":"credits"},"addOnQuota":{"total":500,"used":100},"orgResourcePackage":{"name":"Team credits","cap":250,"remaining":50},"dedicatedResourcePackages":[{"total":40,"used":10}]}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "personal_pro", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets: []pluginapi.QuotaBucket{
						{Window: "Monthly credits", RemainingFraction: 0, Description: "0 / 1,000 credits left"},
						{Window: "Add-on credits", RemainingFraction: 0.8, Description: "400 / 500 credits left"},
						{Window: "Team credits", RemainingFraction: 0.2, Description: "50 / 250 credits left"},
						{Window: "Dedicated credits", RemainingFraction: 0.75, Description: "30 / 40 credits left"},
					},
				}},
			},
		},
		{
			name: "enterprise",
			body: `{"displayMode":"enterprise","qoderUsage":{"userType":"enterprise_pro","userQuota":{"total":1000,"used":200}}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "Enterprise", TierName: "Qoder"},
			},
		},
		{
			name: "free account counts as out of credits",
			body: `{"displayMode":"qoder","qoderUsage":{"userType":"personal_standard","expiresAt":1790000000000,"userQuota":{"name":"Credits","total":0,"cap":0,"used":0,"remaining":0}}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "personal_standard", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets: []pluginapi.QuotaBucket{
						{Window: "Monthly credits", RemainingFraction: 0, ResetTime: resetFromEpoch, Description: "0 credits left"},
					},
				}},
			},
		},
		{
			name: "absent pools count as out of credits",
			body: `{"displayMode":"qoder","qoderUsage":{"userType":"personal_standard"}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "personal_standard", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets:     []pluginapi.QuotaBucket{{Window: "Monthly credits", RemainingFraction: 0, Description: "0 credits left"}},
				}},
			},
		},
		{
			name: "snake case envelope",
			body: `{"display_mode":"qoder","qoder_usage":{"user_type":"personal_ultra","expires_at":"2026-05-06T07:08:09Z","user_quota":{"total":2000,"used":1400,"unit":"credits"},"add_on_quota":{"total":300,"used":300,"unit":"credits"},"org_resource_package":{"name":"Org credits","total":100,"used":25},"dedicated_resource_packages":[{"name":"Dedicated A","total":40,"used":10}]}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "personal_ultra", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets: []pluginapi.QuotaBucket{
						{Window: "Monthly credits", RemainingFraction: 0.3, ResetTime: "2026-05-06T07:08:09Z", Description: "600 / 2,000 credits left"},
						{Window: "Add-on credits", RemainingFraction: 0, Description: "0 / 300 credits left"},
						{Window: "Org credits", RemainingFraction: 0.75, Description: "75 / 100 credits left"},
						{Window: "Dedicated A", RemainingFraction: 0.75, Description: "30 / 40 credits left"},
					},
				}},
			},
		},
		{
			name: "missing plan name and unit fall back",
			body: `{"displayMode":"qoder","qoderUsage":{"userQuota":{"total":12.5,"used":2.5}}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "Qoder", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets: []pluginapi.QuotaBucket{
						{Window: "Monthly credits", RemainingFraction: 0.8, Description: "10 / 12.5 credits left"},
					},
				}},
			},
		},
		{
			name: "custom userQuota name is preserved",
			body: `{"displayMode":"qoder","qoderUsage":{"userType":"personal_pro","refreshAt":"2026-02-01T00:00:00Z","userQuota":{"name":"Pro Credits","total":1000,"used":250,"unit":"credits"}}}`,
			want: pluginapi.QuotaFetchResponse{
				Subscription: &pluginapi.QuotaSubscription{Plan: "personal_pro", TierName: "Qoder"},
				Groups: []pluginapi.QuotaGroup{{
					DisplayName: "Qoder",
					Buckets: []pluginapi.QuotaBucket{
						{Window: "Pro Credits", RemainingFraction: 0.75, ResetTime: "2026-02-01T00:00:00Z", Description: "750 / 1,000 credits left"},
					},
				}},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sender := quotaSender(200, c.body)
			got, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: testCredential(siteQoder)}, sender)
			if err != nil {
				t.Fatalf("quotaFetch: %v", err)
			}
			if !reflect.DeepEqual(got.Subscription, c.want.Subscription) {
				t.Errorf("subscription = %+v, want %+v", got.Subscription, c.want.Subscription)
			}
			if !reflect.DeepEqual(got.Summary, c.want.Summary) {
				t.Errorf("summary = %+v, want %+v", got.Summary, c.want.Summary)
			}
			if !reflect.DeepEqual(got.Groups, c.want.Groups) {
				t.Errorf("groups = %+v, want %+v", got.Groups, c.want.Groups)
			}
		})
	}
}

func TestQuotaFetchRefusesWhatItCannotRead(t *testing.T) {
	cases := []struct {
		name      string
		storage   []byte
		status    int
		body      string
		wantHTTP  int
		wantCode  string
		wantInMsg string
		wantCalls int
	}{
		{
			name:      "unknown credential",
			storage:   []byte(`{"site":"qoder","access":"jt-test-token"}`),
			status:    200,
			body:      `{}`,
			wantHTTP:  401,
			wantCode:  "invalid_auth",
			wantInMsg: "invalid Qoder credential",
		},
		{
			name:      "no usage token",
			storage:   storageOf(credential{Site: siteQoder, Access: "jt-test-token", UID: "user-1", MachineID: "machine-1"}),
			status:    200,
			body:      `{}`,
			wantHTTP:  401,
			wantCode:  "invalid_auth",
			wantInMsg: "sign in again",
		},
		{
			name:      "upstream refuses the token",
			status:    401,
			body:      `{"message":"unauthorized"}`,
			wantHTTP:  401,
			wantCode:  "usage_error",
			wantInMsg: "HTTP 401",
			wantCalls: 2,
		},
		{
			name:      "upstream refuses a device-chat token without retrying the same token",
			storage:   storageOf(credential{Site: siteQoderCN, Access: "dt-test-token", DeviceToken: "dt-test-token", DeviceChat: true, UID: "user-1", MachineID: "machine-1"}),
			status:    401,
			body:      `{"message":"unauthorized"}`,
			wantHTTP:  401,
			wantCode:  "usage_error",
			wantInMsg: "HTTP 401",
			wantCalls: 1,
		},
		{
			name:      "upstream failure",
			status:    500,
			body:      `{"message":"boom"}`,
			wantHTTP:  500,
			wantCode:  "usage_error",
			wantInMsg: "HTTP 500",
			wantCalls: 1,
		},
		{
			name:      "malformed json",
			status:    200,
			body:      `{"displayMode":`,
			wantHTTP:  502,
			wantCode:  "usage_error",
			wantInMsg: "invalid usage response",
			wantCalls: 1,
		},
		{
			name:      "refusal envelope",
			status:    200,
			body:      `{"message":"unauthorized"}`,
			wantHTTP:  502,
			wantCode:  "usage_error",
			wantInMsg: "unknown usage display mode",
			wantCalls: 1,
		},
		{
			name:      "qoder mode without usage",
			status:    200,
			body:      `{"displayMode":"qoder"}`,
			wantHTTP:  502,
			wantCode:  "usage_error",
			wantInMsg: "no quota data",
			wantCalls: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			storage := c.storage
			if storage == nil {
				storage = testCredential(siteQoder)
			}
			sender := quotaSender(c.status, c.body)
			resp, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: storage}, sender)
			if err == nil {
				t.Fatalf("accepted: %+v", resp)
			}
			var e *pluginabi.Error
			if !errors.As(err, &e) {
				t.Fatalf("error %v is not a pluginabi error", err)
			}
			if e.HTTPStatus != c.wantHTTP || e.Code != c.wantCode {
				t.Fatalf("error = %+v, want status %d code %s", e, c.wantHTTP, c.wantCode)
			}
			if !strings.Contains(e.Message, c.wantInMsg) {
				t.Fatalf("message = %q, want it to mention %q", e.Message, c.wantInMsg)
			}
			if resp.Subscription != nil || len(resp.Groups) != 0 || len(resp.Summary) != 0 {
				t.Fatalf("a refusal invented a plan: %+v", resp)
			}
			if sender.count() != c.wantCalls {
				t.Fatalf("usage requests = %d, want %d", sender.count(), c.wantCalls)
			}
		})
	}
}

func TestQuotaFetchFallsBackToAccessWhenDeviceTokenRefused(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cred       credential
		failStatus int
	}{
		{
			name: "401 with live job token",
			cred: credential{
				Site:          siteQoderCN,
				Access:        "jt-live",
				Refresh:       "rt-live",
				Expires:       time.Now().Add(time.Hour).UnixMilli(),
				DeviceToken:   "dt-expired",
				DeviceRefresh: "dr-live",
				UID:           "user-1",
				MachineID:     "machine-1",
			},
			failStatus: 401,
		},
		{
			name: "403 with recorded expiry elapsed",
			cred: credential{
				Site:          siteQoder,
				Access:        "jt-live",
				Refresh:       "rt-live",
				Expires:       time.Now().Add(-time.Minute).UnixMilli(),
				DeviceToken:   "dt-expired",
				DeviceRefresh: "dr-live",
				UID:           "user-1",
				MachineID:     "machine-1",
			},
			failStatus: 403,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
				if strings.Contains(req.URL, "Refresh") || strings.Contains(req.URL, "refresh") {
					t.Fatalf("quotaFetch must not spend refresh tokens: %s", req.URL)
				}
				switch req.Headers.Get("Authorization") {
				case "Bearer dt-expired":
					return pluginapi.HTTPResponse{StatusCode: tc.failStatus, Body: []byte(`{"code":"TOKEN_EXPIRE","message":"token is not active"}`)}, nil
				case "Bearer jt-live":
					return jsonResponse(`{"displayMode":"qoder","qoderUsage":{"userType":"personal_pro","userQuota":{"total":2000,"used":500,"unit":"credits"}}}`), nil
				default:
					t.Fatalf("unexpected authorization %q", req.Headers.Get("Authorization"))
					return pluginapi.HTTPResponse{}, nil
				}
			}}
			resp, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: storageOf(tc.cred)}, sender)
			if err != nil {
				t.Fatalf("quotaFetch: %v", err)
			}
			if sender.count() != 2 {
				t.Fatalf("usage requests = %d, want 2", sender.count())
			}
			if resp.Subscription == nil || resp.Subscription.Plan != "personal_pro" {
				t.Fatalf("subscription = %+v", resp.Subscription)
			}
			if len(resp.Groups) != 1 || resp.Groups[0].DisplayName != "Qoder" || len(resp.Groups[0].Buckets) != 1 || resp.Groups[0].Buckets[0].RemainingFraction != 0.75 {
				t.Fatalf("groups = %+v", resp.Groups)
			}
			if len(resp.Summary) != 0 {
				t.Fatalf("summary = %+v, want empty", resp.Summary)
			}
		})
	}
}

func TestQuotaFetchReportsTransportFailure(t *testing.T) {
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return pluginapi.HTTPResponse{}, errors.New("dial failed")
	}}
	_, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: testCredential(siteQoder)}, sender)
	var e *pluginabi.Error
	if !errors.As(err, &e) || e.HTTPStatus != 502 || e.Code != "usage_error" {
		t.Fatalf("err = %v", err)
	}
}

func TestFormatAmountWritesCreditCounts(t *testing.T) {
	cases := map[float64]string{
		0:       "0",
		120:     "120",
		2000:    "2,000",
		1234567: "1,234,567",
		1234.5:  "1,234.5",
	}
	for value, want := range cases {
		if got := formatAmount(value); got != want {
			t.Errorf("formatAmount(%v) = %q, want %q", value, got, want)
		}
	}
}

// Qoder names some pools with an activation code. It is an identifier, not
// display text, so the bucket is named for what the pool is and the code is
// dropped rather than printed beside the bar.
func TestQuotaFetchHidesOpaquePoolNames(t *testing.T) {
	body := `{"displayMode":"qoder","qoderUsage":{"userType":"personal_standard","userQuota":{"name":"Credits","total":100,"remaining":100},"addOnQuota":{"name":"act-20261105-316","total":50,"remaining":50}}}`
	resp, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: testCredential(siteQoder)}, quotaSender(200, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Groups) != 1 || resp.Groups[0].DisplayName != "Qoder" || len(resp.Groups[0].Buckets) != 2 {
		t.Fatalf("groups = %+v", resp.Groups)
	}
	buckets := resp.Groups[0].Buckets
	if buckets[0].Window != "Monthly credits" || buckets[1].Window != "Add-on credits" {
		t.Fatalf("windows = %q, %q", buckets[0].Window, buckets[1].Window)
	}
	if strings.Contains(buckets[1].Description, "act-") {
		t.Fatalf("description leaks the activation code: %q", buckets[1].Description)
	}
	if buckets[1].Description != "50 / 50 credits left" {
		t.Fatalf("description = %q", buckets[1].Description)
	}
}

func TestOpaquePoolName(t *testing.T) {
	cases := map[string]bool{
		"act-20261105-316":                     true,
		"plan_123456":                          true,
		"20261105":                             true,
		"8f7c2d1e6a4b9c0d":                     true,
		"3f2a6c1e-1234-4abc-9def-0123456789ab": true,
		"Credits":                              false,
		"Add-on credits":                       false,
		"Team credits":                         false,
		"Dedicated A":                          false,
		"个人版":                                  false,
	}
	for name, want := range cases {
		if got := opaquePoolName(name); got != want {
			t.Errorf("opaquePoolName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestQuotaFetchResetTimeResolution(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	withQuotaNow(t, now)

	futureSec := now.Add(24 * time.Hour).Unix()
	futureSecRFC := time.Unix(futureSec, 0).UTC().Format(time.RFC3339)
	futureMs := now.Add(48 * time.Hour).UnixMilli()
	futureMsRFC := time.UnixMilli(futureMs).UTC().Format(time.RFC3339)

	cases := []struct {
		name      string
		usageJSON string
		wantReset string
	}{
		{
			name:      "snake case refresh_at takes precedence over expires_at",
			usageJSON: `{"user_type":"personal_pro","refresh_at":"2026-06-10T00:00:00Z","expires_at":"2027-01-01T00:00:00Z","user_quota":{"total":1000,"used":200}}`,
			wantReset: "2026-06-10T00:00:00Z",
		},
		{
			name:      "numeric unix seconds refreshAt",
			usageJSON: fmt.Sprintf(`{"userType":"personal_pro","refreshAt":%d,"userQuota":{"total":1000,"used":200}}`, futureSec),
			wantReset: futureSecRFC,
		},
		{
			name:      "numeric unix milliseconds refreshAt",
			usageJSON: fmt.Sprintf(`{"userType":"personal_pro","refreshAt":%d,"userQuota":{"total":1000,"used":200}}`, futureMs),
			wantReset: futureMsRFC,
		},
		{
			name:      "empty refreshAt falls back to future expiresAt",
			usageJSON: `{"userType":"personal_pro","refreshAt":"","expiresAt":"2026-07-01T00:00:00Z","userQuota":{"total":1000,"used":200}}`,
			wantReset: "2026-07-01T00:00:00Z",
		},
		{
			name:      "zero refreshAt falls back to future expiresAt",
			usageJSON: `{"userType":"personal_pro","refreshAt":0,"expiresAt":"2026-07-01T00:00:00Z","userQuota":{"total":1000,"used":200}}`,
			wantReset: "2026-07-01T00:00:00Z",
		},
		{
			name:      "invalid refreshAt falls back to future expiresAt",
			usageJSON: `{"userType":"personal_pro","refreshAt":"not-a-timestamp","expiresAt":"2026-07-01T00:00:00Z","userQuota":{"total":1000,"used":200}}`,
			wantReset: "2026-07-01T00:00:00Z",
		},
		{
			name:      "expired refreshAt falls back to future expiresAt",
			usageJSON: `{"userType":"personal_pro","refreshAt":"2026-05-01T00:00:00Z","expiresAt":"2026-07-01T00:00:00Z","userQuota":{"total":1000,"used":200}}`,
			wantReset: "2026-07-01T00:00:00Z",
		},
		{
			name:      "refreshAt equal to now is treated as expired and falls back",
			usageJSON: `{"userType":"personal_pro","refreshAt":"2026-06-01T12:00:00Z","expiresAt":"2026-07-01T00:00:00Z","userQuota":{"total":1000,"used":200}}`,
			wantReset: "2026-07-01T00:00:00Z",
		},
		{
			name:      "both refreshAt and expiresAt expired leaves ResetTime empty",
			usageJSON: `{"userType":"personal_standard","refreshAt":"2026-05-01T00:00:00Z","expiresAt":"2026-06-01T11:59:59Z","userQuota":{"total":0,"used":0}}`,
			wantReset: "",
		},
		{
			name:      "only expired expiresAt leaves ResetTime empty",
			usageJSON: `{"userType":"personal_standard","expiresAt":"2026-05-01T00:00:00Z","userQuota":{"total":1000,"used":1000}}`,
			wantReset: "",
		},
		{
			name:      "year 10000 refreshAt is skipped in favor of valid RFC3339 expiresAt",
			usageJSON: `{"userType":"personal_pro","refreshAt":253402300800000,"expiresAt":"2026-07-01T00:00:00Z","userQuota":{"total":1000,"used":200}}`,
			wantReset: "2026-07-01T00:00:00Z",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := `{"displayMode":"qoder","qoderUsage":` + c.usageJSON + `}`
			got, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: testCredential(siteQoder)}, quotaSender(200, body))
			if err != nil {
				t.Fatalf("quotaFetch: %v", err)
			}
			if len(got.Groups) != 1 || got.Groups[0].DisplayName != "Qoder" || len(got.Groups[0].Buckets) != 1 {
				t.Fatalf("groups = %+v", got.Groups)
			}
			if got.Groups[0].Buckets[0].ResetTime != c.wantReset {
				t.Fatalf("resetTime = %q, want %q", got.Groups[0].Buckets[0].ResetTime, c.wantReset)
			}
		})
	}

	t.Run("sub-second refreshAt that truncates into the past falls back to future expiresAt", func(t *testing.T) {
		withQuotaNow(t, time.Date(2026, 6, 1, 12, 0, 0, 500_000_000, time.UTC))
		body := `{"displayMode":"qoder","qoderUsage":{"userType":"personal_pro","refreshAt":"2026-06-01T12:00:00.789Z","expiresAt":"2026-07-01T00:00:00Z","userQuota":{"total":1000,"used":200}}}`
		got, err := quotaFetch(pluginapi.QuotaFetchRequest{Provider: credentialProvider, StorageJSON: testCredential(siteQoder)}, quotaSender(200, body))
		if err != nil {
			t.Fatalf("quotaFetch: %v", err)
		}
		want := "2026-07-01T00:00:00Z"
		if got.Groups[0].Buckets[0].ResetTime != want {
			t.Fatalf("resetTime = %q, want %q", got.Groups[0].Buckets[0].ResetTime, want)
		}
	})
}
