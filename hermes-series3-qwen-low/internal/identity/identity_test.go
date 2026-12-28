package identity

import "testing"

func TestCreatedByAssumedRole(t *testing.T) {
	c := Parse(UserIdentity{
		Type: "AssumedRole",
		ARN:  "arn:aws:sts::111122223333:assumed-role/OrgAccessRole/deploy-session",
	})
	if got := c.CreatedBy(); got != "assumed-role/OrgAccessRole/deploy-session" {
		t.Errorf("got %q", got)
	}
}

func TestCreatedByRoleChaining(t *testing.T) {
	// Role chaining: a role assumed via another role still presents the
	// effective STS session ARN; createdby reflects the effective identity.
	c := Parse(UserIdentity{
		Type: "AssumedRole",
		ARN:  "arn:aws:sts::444455556666:assumed-role/DeployRole/chained-session",
		SessionContext: &SessionContext{
			SessionIssuer: &SessionIssuer{
				Type: "Role",
				ARN:  "arn:aws:iam::111122223333:role/BreakGlassRole",
			},
		},
	})
	if got := c.CreatedBy(); got != "assumed-role/DeployRole/chained-session" {
		t.Errorf("got %q", got)
	}
}

func TestCreatedByIAMUser(t *testing.T) {
	c := Parse(UserIdentity{Type: "IAMUser", ARN: "arn:aws:iam::111122223333:user/alice"})
	if got := c.CreatedBy(); got != "iam-user/alice" {
		t.Errorf("got %q", got)
	}
}

func TestCreatedByRolePathUser(t *testing.T) {
	c := Parse(UserIdentity{Type: "IAMUser", ARN: "arn:aws:iam::111122223333:user/path/to/bob"})
	if got := c.CreatedBy(); got != "iam-user/path/to/bob" {
		t.Errorf("got %q, want full user path preserved", got)
	}
}

func TestCreatedByService(t *testing.T) {
	c := Parse(UserIdentity{Type: "Service", PrincipalID: "autoscaling.amazonaws.com"})
	if got := c.CreatedBy(); got != "service/Service" {
		t.Errorf("got %q", got)
	}
}

func TestCreatedByUnknown(t *testing.T) {
	c := Parse(UserIdentity{})
	if got := c.CreatedBy(); got != "unknown" {
		t.Errorf("got %q", got)
	}
}

func TestCreatedByAssumedRoleNoSession(t *testing.T) {
	c := Parse(UserIdentity{Type: "AssumedRole", ARN: "arn:aws:sts::1:assumed-role/RoleOnly"})
	if got := c.CreatedBy(); got != "assumed-role/RoleOnly" {
		t.Errorf("got %q", got)
	}
}
