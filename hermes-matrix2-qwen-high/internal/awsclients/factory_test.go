package awsclients

import "testing"

func TestRoleARN(t *testing.T) {
	got := RoleARN("arn:aws:iam::{account}:role/{role}", "123456789012", "tag-compliance-access")
	want := "arn:aws:iam::123456789012:role/tag-compliance-access"
	if got != want {
		t.Errorf("RoleARN = %q, want %q", got, want)
	}
}

func TestRoleARNCustomTemplate(t *testing.T) {
	got := RoleARN("arn:aws-us-gov:iam::{account}:role/{role}-tagger", "123456789012", "ops")
	want := "arn:aws-us-gov:iam::123456789012:role/ops-tagger"
	if got != want {
		t.Errorf("RoleARN = %q, want %q", got, want)
	}
}
