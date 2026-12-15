package policy_test

import (
	"errors"
	"testing"
	"time"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
)

func sampleBundle(version int64) policy.PolicyBundle {
	return policy.PolicyBundle{
		Version:       version,
		UpdatedAt:     time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		DefaultAction: policy.ActionDeny,
		Tenants: map[string]policy.TenantPolicy{
			"tenant-a": {
				AllowedMethods:  []string{"tools/call", "tools/list", "sampling/createMessage", "model/invoke"},
				DeniedMethods:   []string{"admin/*"},
				AllowedTools:    []string{"search_*", "sql_read"},
				DeniedTools:     []string{"search_secret"},
				AllowedModels:   []string{"gemini-2.5-*", "claude-sonnet"},
				DeniedModels:    []string{"gemini-2.5-internal"},
				MaxPayloadBytes: 4096,
				CrossTenantGrants: []policy.CrossTenantGrant{
					{
						TargetTenant:  "tenant-b",
						AllowedTools:  []string{"shared_lookup"},
						AllowedModels: []string{"shared-embed-*"},
					},
				},
			},
			"tenant-b": {
				AllowedTools:  []string{"*"},
				AllowedModels: []string{"*"},
			},
		},
	}
}

func TestEngineEvaluateCrossTenantAndRules(t *testing.T) {
	eng := policy.NewEngine()

	// Fail-closed before any policy is loaded.
	dec := eng.Evaluate(policy.RequestContext{
		CallerTenantID: "tenant-a",
		Method:         "tools/call",
		ToolName:       "sql_read",
	})
	if dec.Allowed {
		t.Fatalf("expected fail-closed denial before policy load, got allow")
	}

	if _, err := eng.Update(sampleBundle(1)); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	cases := []struct {
		name      string
		req       policy.RequestContext
		wantAllow bool
	}{
		{
			name: "same-tenant allowed tool exact",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				Method:         "tools/call",
				ToolName:       "sql_read",
				PayloadBytes:   128,
			},
			wantAllow: true,
		},
		{
			name: "same-tenant allowed tool prefix wildcard",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				Method:         "tools/call",
				ToolName:       "search_docs",
			},
			wantAllow: true,
		},
		{
			name: "explicit deny overrides prefix allow",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				Method:         "tools/call",
				ToolName:       "search_secret",
			},
			wantAllow: false,
		},
		{
			name: "same-tenant allowed model prefix wildcard",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				Method:         "sampling/createMessage",
				ModelName:      "gemini-2.5-flash",
			},
			wantAllow: true,
		},
		{
			name: "same-tenant denied model overrides allow",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				Method:         "sampling/createMessage",
				ModelName:      "gemini-2.5-internal",
			},
			wantAllow: false,
		},
		{
			name: "cross-tenant tool allowed by explicit grant",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				TargetTenantID: "tenant-b",
				Method:         "tools/call",
				ToolName:       "shared_lookup",
			},
			wantAllow: true,
		},
		{
			name: "cross-tenant tool not in grant denied",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				TargetTenantID: "tenant-b",
				Method:         "tools/call",
				ToolName:       "private_billing",
			},
			wantAllow: false,
		},
		{
			name: "cross-tenant model allowed by explicit grant wildcard",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				TargetTenantID: "tenant-b",
				Method:         "model/invoke",
				ModelName:      "shared-embed-v2",
			},
			wantAllow: true,
		},
		{
			name: "cross-tenant denied when no grant exists for target",
			req: policy.RequestContext{
				CallerTenantID: "tenant-b",
				TargetTenantID: "tenant-a",
				Method:         "tools/call",
				ToolName:       "sql_read",
			},
			wantAllow: false,
		},
		{
			name: "missing caller tenant denied",
			req: policy.RequestContext{
				Method:   "tools/call",
				ToolName: "sql_read",
			},
			wantAllow: false,
		},
		{
			name: "unknown tenant denied by default_action",
			req: policy.RequestContext{
				CallerTenantID: "tenant-unknown",
				Method:         "tools/call",
				ToolName:       "sql_read",
			},
			wantAllow: false,
		},
		{
			name: "payload exceeding tenant limit denied",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				Method:         "tools/call",
				ToolName:       "sql_read",
				PayloadBytes:   8192,
			},
			wantAllow: false,
		},
		{
			name: "denied method rejected",
			req: policy.RequestContext{
				CallerTenantID: "tenant-a",
				Method:         "admin/delete",
			},
			wantAllow: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := eng.Evaluate(tc.req)
			if d.Allowed != tc.wantAllow {
				t.Errorf("Evaluate() allowed=%v (reason=%q), want %v", d.Allowed, d.Reason, tc.wantAllow)
			}
			if d.PolicyVersion != 1 {
				t.Errorf("expected policy version 1, got %d", d.PolicyVersion)
			}
			if d.PolicyDigest == "" {
				t.Errorf("expected non-empty policy digest")
			}
			if d.Latency > 2*time.Millisecond {
				t.Errorf("evaluation latency %v exceeded 2ms guardrail", d.Latency)
			}
		})
	}
}

func TestEngineRejectsStaleVersionAndDigestMismatch(t *testing.T) {
	eng := policy.NewEngine()
	b2 := sampleBundle(2)
	snap, err := eng.Update(b2)
	if err != nil {
		t.Fatalf("Update v2 failed: %v", err)
	}

	// Stale version should be rejected.
	if _, err := eng.Update(sampleBundle(1)); !errors.Is(err, policy.ErrStaleVersion) {
		t.Fatalf("expected ErrStaleVersion, got %v", err)
	}

	// Tampered digest should be rejected.
	b3 := sampleBundle(3)
	b3.Digest = "deadbeef"
	if _, err := eng.Update(b3); !errors.Is(err, policy.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch, got %v", err)
	}

	// Active snapshot must remain v2.
	if cur := eng.Snapshot(); cur.Version != 2 || cur.Digest != snap.Digest {
		t.Fatalf("unexpected active snapshot: version=%d digest=%s", cur.Version, cur.Digest)
	}
}

func BenchmarkEngineEvaluate(b *testing.B) {
	eng := policy.NewEngine()
	if _, err := eng.Update(sampleBundle(1)); err != nil {
		b.Fatalf("Update failed: %v", err)
	}
	req := policy.RequestContext{
		CallerTenantID: "tenant-a",
		TargetTenantID: "tenant-b",
		Method:         "tools/call",
		ToolName:       "shared_lookup",
		PayloadBytes:   256,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dec := eng.Evaluate(req)
		if !dec.Allowed {
			b.Fatal("expected allow")
		}
	}
}
