package policy

import (
	"encoding/json"
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	doc := `{
	  "pipeline_account_id": "111111111111",
	  "dry_run": true,
	  "required_tags": ["managedby", "createdby"],
	  "default_managed_by": "tag-compliance-pipeline",
	  "account_mappings": {
	    "111111111111": {"environment": "dev"},
	    "222222222222": {"environment": "qa"},
	    "333333333333": {"environment": "prod", "role_arn": "arn:aws:iam::333333333333:role/TagComplianceRole"}
	  },
	  "cross_account_role_arns": ["arn:aws:iam::*:role/TagComplianceRole"]
	}`
	cfg, err := ParseConfig([]byte(doc))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	return cfg
}

func resource(account, id string, tags ...events.Tag) events.Resource {
	return events.Resource{
		Type:          events.ResourceInstance,
		ID:            id,
		AccountID:     account,
		Region:        "us-east-1",
		Caller:        events.Caller{Type: "AssumedRole", RoleName: "DeployRole", SessionName: "s-1", PrincipalARN: "arn:aws:sts::" + account + ":assumed-role/DeployRole/s-1"},
		RequestedTags: tags,
	}
}

func TestEvaluateHomeAccountAddsRequiredTags(t *testing.T) {
	e := NewEvaluator(testConfig(t))
	res := resource("111111111111", "i-1",
		events.Tag{Key: "Name", Value: "web"},
		events.Tag{Key: "managedby", Value: "terraform"},
	)
	got := e.Evaluate(res, nil)
	if got.SkipReason != "" {
		t.Fatalf("unexpected skip: %s", got.SkipReason)
	}
	want := map[string]ActionKind{
		"environment": ActionCreate,   // dev
		"managedby":   ActionPreserve, // already terraform... wait, desired is terraform, absent -> create
		"createdby":   ActionCreate,
	}
	// managedby requested == default? requested is "terraform", desired managedby = requested -> create.
	_ = want
	actions := map[string]ActionKind{}
	for _, a := range got.Plan.Actions {
		actions[a.Key] = a.Kind
	}
	if actions["environment"] != ActionCreate {
		t.Errorf("environment action = %v", actions["environment"])
	}
	if actions["createdby"] != ActionCreate {
		t.Errorf("createdby action = %v", actions["createdby"])
	}
	if actions["managedby"] != ActionCreate {
		t.Errorf("managedby action = %v", actions["managedby"])
	}
	// Values
	for _, a := range got.Plan.Actions {
		switch a.Key {
		case "environment":
			if a.Value != "dev" {
				t.Errorf("environment value = %q", a.Value)
			}
		case "createdby":
			if a.Value != "assumed-role/DeployRole/s-1" {
				t.Errorf("createdby value = %q", a.Value)
			}
		case "managedby":
			if a.Value != "terraform" {
				t.Errorf("managedby value = %q", a.Value)
			}
		}
	}
	// Role: home account needs none.
	if got.RoleARN != "" {
		t.Errorf("RoleARN = %q, want empty", got.RoleARN)
	}
}

func TestEvaluatePreservesExistingTagsAndReportsConflicts(t *testing.T) {
	e := NewEvaluator(testConfig(t))
	res := resource("222222222222", "i-2")
	existing := []events.Tag{
		{Key: "environment", Value: "qa"},    // matches -> preserve
		{Key: "managedby", Value: "someone"}, // conflicts with default_managed_by
		{Key: "owner", Value: "team-a"},      // unmanaged -> preserved
		{Key: "aws:ec2:foo", Value: "x"},     // aws: prefixed ignored
	}
	got := e.Evaluate(res, existing)
	if got.SkipReason != "" {
		t.Fatalf("unexpected skip: %s", got.SkipReason)
	}
	actions := map[string]TagAction{}
	for _, a := range got.Plan.Actions {
		actions[a.Key] = a
	}
	if actions["environment"].Kind != ActionPreserve {
		t.Errorf("environment should be preserved (matches), got %v", actions["environment"])
	}
	// managedby: desired = default_managed_by ("tag-compliance-pipeline"),
	// existing = "someone" -> conflict, existing preserved.
	if actions["managedby"].Kind != ActionConflict || actions["managedby"].Existing != "someone" {
		t.Errorf("managedby should conflict with existing value, got %+v", actions["managedby"])
	}
	if actions["createdby"].Kind != ActionCreate {
		t.Errorf("createdby should be created, got %v", actions["createdby"].Kind)
	}
	if actions["owner"].Kind != ActionPreserve || actions["owner"].Reason != "not policy-managed" {
		t.Errorf("unmanaged tag should be preserved: %+v", actions["owner"])
	}
	if _, ok := actions["aws:ec2:foo"]; ok {
		t.Errorf("aws: prefixed tags should be ignored: %+v", actions["aws:ec2:foo"])
	}
}

func TestEvaluateConflictNeverOverwrites(t *testing.T) {
	doc := `{
	  "pipeline_account_id": "111111111111",
	  "default_managed_by": "platform",
	  "account_mappings": {"111111111111": {"environment": "dev"}},
	  "cross_account_role_arns": []
	}`
	cfg, err := ParseConfig([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	e2 := NewEvaluator(cfg)
	res := resource("111111111111", "i-3")
	existing := []events.Tag{
		{Key: "managedby", Value: "legacy-team"},
		{Key: "createdby", Value: "someone-else"},
	}
	got := e2.Evaluate(res, existing)
	for _, a := range got.Plan.Actions {
		if a.Key == "managedby" || a.Key == "createdby" {
			if a.Kind != ActionConflict {
				t.Errorf("%s kind = %v, want conflict", a.Key, a.Kind)
			}
			if a.Existing == "" {
				t.Errorf("%s conflict should record existing value", a.Key)
			}
		}
	}
	// Violations reported for both conflicts.
	codes := map[string]bool{}
	for _, v := range got.Violations {
		codes[v.Code] = true
	}
	if !codes["tag_conflict"] {
		t.Errorf("expected tag_conflict violations, got %+v", got.Violations)
	}
}

func TestEvaluateUnmappedAccountSkippedByDefault(t *testing.T) {
	e := NewEvaluator(testConfig(t))
	res := resource("999999999999", "i-4")
	got := e.Evaluate(res, nil)
	if got.SkipReason != "unmapped_account" {
		t.Errorf("SkipReason = %q", got.SkipReason)
	}
	if len(got.Violations) == 0 || got.Violations[0].Code != "unmapped_account" {
		t.Errorf("violations = %+v", got.Violations)
	}
}

func TestEvaluateUnmappedAccountAllowedWithFlag(t *testing.T) {
	cfg := testConfig(t)
	cfg.AllowUnmappedAccounts = true
	e := NewEvaluator(cfg)
	res := resource("999999999999", "i-5")
	got := e.Evaluate(res, nil)
	if got.SkipReason != "" {
		t.Fatalf("unexpected skip: %s", got.SkipReason)
	}
	// environment must NOT be planned (no mapping), createdby must be.
	for _, a := range got.Plan.Actions {
		if a.Key == "environment" {
			t.Errorf("environment should not be planned for unmapped account")
		}
		if a.Key == "createdby" && a.Kind != ActionCreate {
			t.Errorf("createdby kind = %v", a.Kind)
		}
	}
	foundUnmapped := false
	for _, v := range got.Violations {
		if v.Code == "unmapped_account" {
			foundUnmapped = true
		}
	}
	if !foundUnmapped {
		t.Errorf("expected unmapped_account violation, got %+v", got.Violations)
	}
}

func TestEvaluateCrossAccountRoleFromMapping(t *testing.T) {
	e := NewEvaluator(testConfig(t))
	res := resource("333333333333", "i-6")
	got := e.Evaluate(res, nil)
	if got.SkipReason != "" {
		t.Fatalf("unexpected skip: %s", got.SkipReason)
	}
	if got.RoleARN != "arn:aws:iam::333333333333:role/TagComplianceRole" {
		t.Errorf("RoleARN = %q", got.RoleARN)
	}
	for _, a := range got.Plan.Actions {
		if a.Key == "environment" && a.Value != "prod" {
			t.Errorf("environment = %q, want prod", a.Value)
		}
	}
}

func TestEvaluateCrossAccountRoleNotAllowlisted(t *testing.T) {
	// 444444444444 has no mapping; the default role tag-compliance-pipeline
	// is NOT in testConfig's allowlist (only TagComplianceRole is).
	cfg := testConfig(t)
	cfg.DefaultCrossAccountRoleName = "SomeOtherRole"
	e2 := NewEvaluator(cfg)
	res := resource("444444444444", "i-7")
	got := e2.Evaluate(res, nil)
	if got.SkipReason != "role_not_allowlisted" {
		t.Errorf("SkipReason = %q", got.SkipReason)
	}
}

func TestEvaluateASGManagedSkipped(t *testing.T) {
	e := NewEvaluator(testConfig(t))
	// Via requested tags at creation time.
	res := resource("111111111111", "i-8",
		events.Tag{Key: "aws:autoscaling:groupName", Value: "web-asg"})
	got := e.Evaluate(res, nil)
	if got.SkipReason != "autoscaling_managed" {
		t.Errorf("SkipReason = %q", got.SkipReason)
	}
	// Via existing tags.
	res2 := resource("111111111111", "i-9")
	got2 := e.Evaluate(res2, []events.Tag{{Key: "aws:autoscaling:groupName", Value: "web-asg"}})
	if got2.SkipReason != "autoscaling_managed" {
		t.Errorf("SkipReason = %q", got2.SkipReason)
	}
}

func TestParseConfigValidation(t *testing.T) {
	bad := []string{
		`{"account_mappings": {"1": {"environment": "staging"}}}`, // invalid env
		`{"account_mappings": {"1": {}}}`,                         // missing env
		`{"account_mappings": {"": {"environment": "dev"}}}`,      // empty account
		`{not json`,
	}
	for i, doc := range bad {
		if _, err := ParseConfig([]byte(doc)); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
	// Empty document yields safe defaults (dry-run on).
	cfg, err := ParseConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsDryRun() {
		t.Error("default config must be dry-run")
	}
	if len(cfg.RequiredTags) != 2 {
		t.Errorf("default required tags = %v", cfg.RequiredTags)
	}
}

func TestConfigRoundTrip(t *testing.T) {
	cfg := testConfig(t)
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.PipelineAccountID != cfg.PipelineAccountID {
		t.Errorf("round trip mismatch: %+v vs %+v", got, cfg)
	}
	if len(got.AccountMappings) != len(cfg.AccountMappings) {
		t.Errorf("round trip mismatch: %+v vs %+v", got.AccountMappings, cfg.AccountMappings)
	}
}
