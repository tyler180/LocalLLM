package identity

import (
	"strings"
	"testing"

	"tagcompliance/internal/events"
)

func TestDerivedBy(t *testing.T) {
	cases := []struct {
		name   string
		caller events.Caller
		want   string
	}{
		{
			name: "assumed role",
			caller: events.Caller{
				Type: "AssumedRole",
				ARN:  "arn:aws:sts::111111111111:assumed-role/PlatformDeployRole/deploy-session",
			},
			want: "assumed-role/PlatformDeployRole",
		},
		{
			name: "role chaining prefers session issuer",
			caller: events.Caller{
				Type:             "AssumedRole",
				ARN:              "arn:aws:sts::333333333333:assumed-role/WorkforceRole/cs-session",
				SessionIssuerARN: "arn:aws:iam::333333333333:role/OrgBaselineRole",
			},
			want: "assumed-role/OrgBaselineRole",
		},
		{
			name:   "iam user",
			caller: events.Caller{Type: "IAMUser", UserName: "alice", ARN: "arn:aws:iam::222222222222:user/alice"},
			want:   "iam-user/alice",
		},
		{
			name:   "iam user without userName falls back to principalId",
			caller: events.Caller{Type: "IAMUser", PrincipalID: "AIDA123"},
			want:   "iam-user/AIDA123",
		},
		{
			name:   "service invocation",
			caller: events.Caller{InvokedBy: "autoscaling.amazonaws.com"},
			want:   "service/autoscaling.amazonaws.com",
		},
		{
			name:   "root",
			caller: events.Caller{Type: "Root", ARN: "arn:aws:iam::111111111111:root"},
			want:   "root",
		},
		{
			name:   "unknown",
			caller: events.Caller{},
			want:   "unknown",
		},
		{
			name:   "sanitize illegal characters",
			caller: events.Caller{Type: "IAMUser", UserName: "bad user/name*!"},
			want:   "iam-user/bad user/name__",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DerivedBy(tc.caller)
			if got != tc.want {
				t.Errorf("DerivedBy() = %q, want %q", got, tc.want)
			}
			if len(got) > 256 {
				t.Errorf("value too long: %d", len(got))
			}
		})
	}
}

func TestSanitizeTruncates(t *testing.T) {
	long := strings.Repeat("a", 300)
	got := sanitize(long)
	if len(got) != 256 {
		t.Errorf("len = %d, want 256", len(got))
	}
}
