package policy

import (
	"context"
	"os"
	"testing"

	"github.com/example/tag-compliance/internal/event"
)

func TestLoadFromEnvDryRunDefaultsTrue(t *testing.T) {
	os.Unsetenv(EnvDryRun)
	os.Unsetenv(EnvAccountsJSON)
	os.Unsetenv(EnvAllowlistJSON)
	os.Unsetenv(EnvMaxConcurrency)
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Fatal("dry-run must default to true")
	}
	if cfg.MaxConcurrency != DefaultMaxConcurrency {
		t.Fatalf("max concurrency default: %d", cfg.MaxConcurrency)
	}
}

func TestLoadFromEnvExplicitDryRunFalse(t *testing.T) {
	t.Setenv(EnvDryRun, "false")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DryRun {
		t.Fatal("DRY_RUN=false must disable dry-run")
	}
}

func TestLoadFromEnvBadJSON(t *testing.T) {
	t.Setenv(EnvAccountsJSON, "{not json")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("expected error")
	}
	t.Setenv(EnvAccountsJSON, "")
	t.Setenv(EnvAllowlistJSON, "[oops")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("expected error")
	}
}

func TestEnvironmentForAccount(t *testing.T) {
	cfg := &Config{EnvironmentByAcct: map[string]string{"111111111111": "dev"}}
	if env, err := cfg.EnvironmentForAccount("111111111111"); err != nil || env != "dev" {
		t.Fatalf("got %q %v", env, err)
	}
	if _, err := cfg.EnvironmentForAccount("999999999999"); err == nil {
		t.Fatal("unmapped account must error")
	}
	if _, err := cfg.EnvironmentForAccount(""); err == nil {
		t.Fatal("empty account must error")
	}
}

func TestCrossAccountRoleAllowlist(t *testing.T) {
	cfg := &Config{RoleAllowlist: []string{"arn:aws:iam::222222222222:role/TagComplianceRole"}}
	arn, err := cfg.CrossAccountRoleARN("222222222222")
	if err != nil || arn != "arn:aws:iam::222222222222:role/TagComplianceRole" {
		t.Fatalf("got %q %v", arn, err)
	}
	if _, err := cfg.CrossAccountRoleARN("333333333333"); err == nil {
		t.Fatal("non-allowlisted account must be refused")
	}
	// Wildcard entries.
	cfg2 := &Config{RoleAllowlist: []string{"arn:aws:iam::444444444444:role/Tag*"}}
	if !cfg2.RoleAllowed("arn:aws:iam::444444444444:role/TagComplianceRole") {
		t.Fatal("wildcard allowlist failed")
	}
	if cfg2.RoleAllowed("arn:aws:iam::444444444444:role/Other") {
		t.Fatal("wildcard allowlist too broad")
	}
}

func TestDesiredTagsMandated(t *testing.T) {
	cfg := &Config{
		EnvironmentByAcct: map[string]string{"111111111111": "dev"},
		ManagedByDefault:  "platform-team",
	}
	ev := &event.Event{
		AccountID:  "111111111111",
		CallerName: "assumed-role/Deployer",
		EventName:  "RunInstances",
	}
	tags, err := cfg.DesiredTags(ev)
	if err != nil {
		t.Fatal(err)
	}
	if tags[RequiredTagEnv] != "dev" || tags[RequiredTagCreatedBy] != "assumed-role/Deployer" || tags[RequiredTagManagedBy] != "platform-team" {
		t.Fatalf("bad tags: %+v", tags)
	}
}

func TestDesiredTagsRequestManagedByWins(t *testing.T) {
	cfg := &Config{
		EnvironmentByAcct: map[string]string{"111111111111": "dev"},
		ManagedByDefault:  "platform-team",
	}
	ev := &event.Event{
		AccountID:  "111111111111",
		CallerName: "user/tyler",
		RawTags:    []event.Tag{{Key: RequiredTagManagedBy, Value: "data-team"}},
	}
	tags, err := cfg.DesiredTags(ev)
	if err != nil {
		t.Fatal(err)
	}
	if tags[RequiredTagManagedBy] != "data-team" {
		t.Fatalf("request managedby should win: %+v", tags)
	}
}

func TestDesiredTagsUnattributable(t *testing.T) {
	cfg := &Config{EnvironmentByAcct: map[string]string{"111111111111": "dev"}}
	ev := &event.Event{AccountID: "111111111111", EventName: "RunInstances"} // no CallerName
	if _, err := cfg.DesiredTags(ev); err == nil {
		t.Fatal("expected unattributable error")
	}
}

func TestDesiredTagsNoManagedByAnywhere(t *testing.T) {
	cfg := &Config{EnvironmentByAcct: map[string]string{"111111111111": "dev"}} // no default
	ev := &event.Event{AccountID: "111111111111", CallerName: "user/tyler"}
	if _, err := cfg.DesiredTags(ev); err == nil {
		t.Fatal("expected managedby resolution error")
	}
}

func TestPlanPreserveConflictSkip(t *testing.T) {
	desired := map[string]string{"environment": "dev", "managedby": "m", "createdby": "c"}

	// All missing -> add all.
	out := Plan("r1", desired, map[string]string{"Name": "keep"})
	if len(out.Add) != 3 || out.Skipped {
		t.Fatalf("bad plan: %+v", out)
	}
	if _, ok := out.Add["Name"]; ok {
		t.Fatal("must not touch non-mandated keys")
	}

	// Conflict -> preserve, report.
	out = Plan("r2", desired, map[string]string{"environment": "qa"})
	if len(out.Conflicts) != 1 || out.Conflicts[0].Key != RequiredTagEnv {
		t.Fatalf("bad conflicts: %+v", out.Conflicts)
	}
	if _, ok := out.Add[RequiredTagEnv]; ok {
		t.Fatal("conflicting key must not be in Add")
	}

	// Autoscaling -> skip regardless.
	out = Plan("r3", desired, map[string]string{AutoScalingGroupTag: "asg-1"})
	if !out.Skipped || out.SkipCause != "autoscaling" {
		t.Fatalf("expected autoscaling skip: %+v", out)
	}

	// Already compliant.
	out = Plan("r4", desired, desired)
	if !out.Skipped || out.SkipCause != "already-compliant" || len(out.Add) != 0 {
		t.Fatalf("expected compliant skip: %+v", out)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		want ClassKind
	}{
		{nil, ClassOK},
		{&ConfigError{Msg: "x"}, ClassPermanent},
		{errString("InvalidVolume.NotFound: nope"), ClassGone},
		{errString("DBInstanceNotFoundFault"), ClassGone},
		{errString("ThrottlingException: rate"), ClassTransient},
		{errString("EC2ThrottledException: slow"), ClassTransient},
		{errString("RequestLimitExceeded"), ClassTransient},
		{errString("internal service error: InternalError"), ClassTransient},
		{errString("AccessDenied: not allowed"), ClassPermanent},
		{context.Canceled, ClassTransient},
		{context.DeadlineExceeded, ClassTransient},
	}
	for _, c := range cases {
		if got := ClassifyError(c.err); got != c.want {
			t.Errorf("ClassifyError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }
