package policy

import (
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/cloudtrail"
)

func TestBuildDesired(t *testing.T) {
	d := BuildDesired("dev", "platform-team", "iam-user/deployer")
	if len(d) != 3 || d[TagEnvironment] != "dev" || d[TagManagedBy] != "platform-team" || d[TagCreatedBy] != "iam-user/deployer" {
		t.Errorf("BuildDesired = %v", d)
	}
	// Empty inputs are dropped rather than written as empty tags.
	d = BuildDesired("", "", "")
	if len(d) != 0 {
		t.Errorf("BuildDesired with empties = %v", d)
	}
}

func TestPlanTags(t *testing.T) {
	existing := map[string]string{
		"Name":        "web",          // unrelated: preserved untouched
		"environment": "dev",          // matches desired: preserved
		"managedby":   "",             // empty: treated as missing, added
		"createdby":   "iam-user/bob", // conflict: existing wins
	}
	desired := map[string]string{
		"environment": "dev",
		"managedby":   "platform-team",
		"createdby":   "iam-user/alice",
	}
	plan := PlanTags(existing, desired)

	if _, ok := plan.Add[TagManagedBy]; !ok {
		t.Errorf("managedby should be added (was empty), add = %v", plan.Add)
	}
	if _, ok := plan.Add[TagEnvironment]; ok {
		t.Errorf("environment matched; should not be in Add")
	}
	if _, ok := plan.Add[TagCreatedBy]; ok {
		t.Errorf("createdby conflicts; must not be overwritten via Add")
	}
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Key != TagCreatedBy ||
		plan.Conflicts[0].Existing != "iam-user/bob" || plan.Conflicts[0].Desired != "iam-user/alice" {
		t.Errorf("conflicts = %v", plan.Conflicts)
	}
	if plan.Preserved[TagEnvironment] != "dev" || plan.Preserved["Name"] != "web" {
		t.Errorf("preserved = %v", plan.Preserved)
	}
	if _, ok := plan.Preserved[TagManagedBy]; ok {
		t.Errorf("empty managedby should not appear as preserved")
	}
}

func TestPlanTagsIdempotent(t *testing.T) {
	desired := map[string]string{"environment": "prod", "managedby": "m", "createdby": "c"}
	plan := PlanTags(desired, desired)
	if len(plan.Add) != 0 || len(plan.Conflicts) != 0 {
		t.Errorf("identical tags should be a no-op: add=%v conflicts=%v", plan.Add, plan.Conflicts)
	}
	if len(plan.Preserved) != 3 {
		t.Errorf("preserved = %v", plan.Preserved)
	}
}

func TestCreatedBy(t *testing.T) {
	cases := []struct {
		name string
		id   cloudtrail.UserIdentity
		want string
	}{
		{
			name: "assumed role issued by IAM user",
			id: cloudtrail.UserIdentity{
				Type: "AssumedRole",
				ARN:  "arn:aws:sts::111111111111:assumed-role/AdminRole/sess",
				SessionContext: &cloudtrail.SessionContext{
					SessionIssuer: &cloudtrail.Issuer{
						Type: "IAMUser",
						ARN:  "arn:aws:iam::999999999999:user/deployer",
					},
				},
			},
			want: "iam-user/deployer",
		},
		{
			name: "assumed role issued by another role",
			id: cloudtrail.UserIdentity{
				Type: "AssumedRole",
				ARN:  "arn:aws:sts::111111111111:assumed-role/AdminRole/sess",
				SessionContext: &cloudtrail.SessionContext{
					SessionIssuer: &cloudtrail.Issuer{
						Type: "Role",
						ARN:  "arn:aws:iam::111111111111:role/TerraformExecutionRole",
					},
				},
			},
			want: "iam-role/TerraformExecutionRole",
		},
		{
			name: "assumed role without issuer info falls back to role name",
			id: cloudtrail.UserIdentity{
				Type: "AssumedRole",
				ARN:  "arn:aws:sts::111111111111:assumed-role/PlatformAdminRole/sess",
			},
			want: "iam-role/PlatformAdminRole",
		},
		{
			name: "plain IAM user",
			id: cloudtrail.UserIdentity{
				Type: "IAMUser",
				ARN:  "arn:aws:iam::222222222222:user/ci-deployer",
			},
			want: "iam-user/ci-deployer",
		},
		{
			name: "root account",
			id: cloudtrail.UserIdentity{
				Type: "Root",
				ARN:  "arn:aws:iam::111111111111:root",
			},
			want: "root-account",
		},
		{
			name: "unknown identity falls back to principal id",
			id: cloudtrail.UserIdentity{
				Type:        "Service",
				PrincipalID: "autoscaling.amazonaws.com",
			},
			want: "autoscaling.amazonaws.com",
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
