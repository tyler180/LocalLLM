package identity

import (
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

func TestCreatedBy(t *testing.T) {
	cases := []struct {
		name string
		id   events.UserIdentity
		want string
	}{
		{
			name: "service invoked wins over everything",
			id: events.UserIdentity{
				Type:      "AssumedRole",
				ARN:       "arn:aws:sts::111111111111:assumed-role/Deployer/sess",
				InvokedBy: "ecs-tasks.amazonaws.com",
			},
			want: "service/ecs-tasks.amazonaws.com",
		},
		{
			name: "assumed role",
			id: events.UserIdentity{
				Type: "AssumedRole",
				ARN:  "arn:aws:sts::111111111111:assumed-role/AppDeployer/deploy-session",
			},
			want: "assumed-role/AppDeployer",
		},
		{
			name: "assumed role falls back to session issuer (role chaining)",
			id: events.UserIdentity{
				Type: "AssumedRole",
				ARN:  "malformed",
				SessionContext: &events.SessionContext{
					SessionIssuer: &events.Issuer{
						Type: "Role",
						ARN:  "arn:aws:sts::222222222222:assumed-role/CiCdRunner/build-42",
					},
				},
			},
			want: "assumed-role/CiCdRunner",
		},
		{
			name: "assumed role with no usable arn",
			id:   events.UserIdentity{Type: "AssumedRole"},
			want: "assumed-role/unknown",
		},
		{
			name: "iam user",
			id: events.UserIdentity{
				Type: "IAMUser",
				ARN:  "arn:aws:iam::111111111111:user/dba.ops",
			},
			want: "iam-user/dba.ops",
		},
		{
			name: "iam user principal id fallback",
			id:   events.UserIdentity{Type: "IAMUser", PrincipalID: "AIDAEXAMPLE"},
			want: "iam-user/AIDAEXAMPLE",
		},
		{
			name: "root account via arn",
			id: events.UserIdentity{
				Type: "AWSAccount",
				ARN:  "arn:aws:iam::111111111111:root",
			},
			want: "root-account/111111111111",
		},
		{
			name: "root account via accountId",
			id:   events.UserIdentity{Type: "AWSAccount", AccountID: "222222222222"},
			want: "root-account/222222222222",
		},
		{
			name: "service principal id",
			id:   events.UserIdentity{Type: "Service", PrincipalID: "ecs-tasks.amazonaws.com"},
			want: "service/ecs-tasks.amazonaws.com",
		},
		{
			name: "service-linked role arn",
			id: events.UserIdentity{
				Type: "AWSService",
				ARN:  "arn:aws:iam::111111111111:role/aws-service-role/ecs.amazonaws.com/AWSServiceRoleForECS",
			},
			want: "service/ecs.amazonaws.com",
		},
		{
			name: "federated",
			id:   events.UserIdentity{Type: "Federated", PrincipalID: "google-oauth:12345"},
			want: "federated/google-oauth:12345",
		},
		{
			name: "unknown type",
			id:   events.UserIdentity{Type: "KerberosPrincipal"},
			want: "unknown/KerberosPrincipal",
		},
		{
			name: "missing identity",
			id:   events.UserIdentity{},
			want: "unknown/missing-identity",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CreatedBy(tc.id); got != tc.want {
				t.Errorf("CreatedBy = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChainOf(t *testing.T) {
	u := events.UserIdentity{
		Type: "AssumedRole",
		ARN:  "arn:aws:sts::111111111111:assumed-role/AppDeployer/deploy-session",
		SessionContext: &events.SessionContext{
			SessionIssuer: &events.Issuer{
				Type: "Role",
				ARN:  "arn:aws:iam::111111111111:role/AppDeployer",
			},
		},
	}
	c := ChainOf(u)
	if c.CreatedBy != "assumed-role/AppDeployer" {
		t.Errorf("CreatedBy = %q", c.CreatedBy)
	}
	if c.RoleARN != u.ARN {
		t.Errorf("RoleARN = %q", c.RoleARN)
	}
	if c.IssuerARN != "arn:aws:iam::111111111111:role/AppDeployer" {
		t.Errorf("IssuerARN = %q", c.IssuerARN)
	}
	if c.IssuerType != "Role" {
		t.Errorf("IssuerType = %q", c.IssuerType)
	}
}

func TestChainOfNoSession(t *testing.T) {
	c := ChainOf(events.UserIdentity{Type: "IAMUser", ARN: "arn:aws:iam::111111111111:user/bob"})
	if c.IssuerARN != "" || c.IssuerType != "" {
		t.Errorf("expected empty issuer fields, got %+v", c)
	}
}
