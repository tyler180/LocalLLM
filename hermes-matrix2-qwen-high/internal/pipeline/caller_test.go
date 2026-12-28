package pipeline_test

import (
	"testing"

	"tag-compliance/internal/pipeline"
)

func TestDeriveCreatedby(t *testing.T) {
	cases := []struct {
		name string
		id   pipeline.UserIdentity
		want string
	}{
		{
			name: "assumed role",
			id: pipeline.UserIdentity{
				Type: "AssumedRole",
				ARN:  "arn:aws:sts::111111111111:assumed-role/PlatformDeployer/deploy-session-1",
			},
			want: "assumed-role/PlatformDeployer/deploy-session-1",
		},
		{
			name: "assumed role with slashes in session",
			id: pipeline.UserIdentity{
				Type: "AssumedRole",
				ARN:  "arn:aws:sts::111111111111:assumed-role/ci-role/build/42",
			},
			want: "assumed-role/ci-role/build/42",
		},
		{
			name: "iam user",
			id: pipeline.UserIdentity{
				Type: "IAMUser",
				ARN:  "arn:aws:iam::222222222222:user/alice",
			},
			want: "iam-user/alice",
		},
		{
			name: "root",
			id:   pipeline.UserIdentity{Type: "Root", AccountID: "333333333333"},
			want: "root",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pipeline.DeriveCreatedby(tc.id)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("createdby = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDeriveCreatedbyErrors(t *testing.T) {
	cases := []struct {
		name string
		id   pipeline.UserIdentity
	}{
		{"service principal", pipeline.UserIdentity{Type: "AWSService", ARN: "arn:aws:iam::aws:service/ec2.amazonaws.com"}},
		{"federated", pipeline.UserIdentity{Type: "Federated", ARN: "arn:aws:sts::111111111111:federated-user/corp\\bob"}},
		{"unknown type", pipeline.UserIdentity{Type: ""}},
		{"assumed role bad arn", pipeline.UserIdentity{Type: "AssumedRole", ARN: "not-an-arn"}},
		{"assumed role missing session", pipeline.UserIdentity{Type: "AssumedRole", ARN: "arn:aws:sts::111111111111:assumed-role/role-only"}},
		{"iam user bad arn", pipeline.UserIdentity{Type: "IAMUser", ARN: "alice"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pipeline.DeriveCreatedby(tc.id); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
}

func TestDeriveActorARN(t *testing.T) {
	id := pipeline.UserIdentity{
		Type: "AssumedRole",
		ARN:  "arn:aws:sts::111111111111:assumed-role/R/s",
		SessionContext: &pipeline.SessionContext{
			Issuer: &pipeline.Issuer{ARN: "arn:aws:iam::111111111111:user/admin"},
		},
	}
	if got := pipeline.DeriveActorARN(id); got != "arn:aws:iam::111111111111:user/admin" {
		t.Errorf("actor = %q", got)
	}
	createdby, err := pipeline.DeriveCreatedby(id)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if createdby != "assumed-role/R/s" {
		t.Errorf("createdby = %q", createdby)
	}
	if got := pipeline.DeriveActorARN(pipeline.UserIdentity{Type: "IAMUser"}); got != "" {
		t.Errorf("expected empty actor, got %q", got)
	}
}
