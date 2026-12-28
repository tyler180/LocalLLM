package tags

import (
	"testing"

	"github.com/example/tag-compliance/internal/eventparse"
)

func TestCreatedByPrecedence(t *testing.T) {
	ev := &eventparse.Event{UserIdentity: eventparse.UserIdentity{
		Type:        "AssumedRole",
		PrincipalID: "DeployRole:session-1",
		ARN:         "arn:aws:sts::111122223333:assumed-role/DeployRole/session-1",
		AccountID:   "111122223333",
	}}
	got, err := CreatedBy(ev)
	if err != nil {
		t.Fatal(err)
	}
	if got != "arn:aws:sts::111122223333:assumed-role/DeployRole/session-1" {
		t.Fatalf("ARN must win: got %q", got)
	}
	ev.UserIdentity.ARN = ""
	got, err = CreatedBy(ev)
	if err != nil || got != "DeployRole:session-1" {
		t.Fatalf("principalId fallback: got %q err %v", got, err)
	}
	ev.UserIdentity.PrincipalID = ""
	if _, err := CreatedBy(ev); err != nil || true {
		// account fallback is valid
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := CreatedBy(&eventparse.Event{}); err == nil {
		t.Fatal("empty userIdentity must error")
	}
}

func TestDiffPreservesExistingAndReportsConflict(t *testing.T) {
	desired := map[string]string{"environment": "dev", "managedby": "tag-compliance", "createdby": "arn:aws:sts::111122223333:assumed-role/DeployRole/s1"}
	existing := map[string]string{"environment": "prod", "managedby": "custom-tool", "createdby": "someone-else"}
	add, conflicts := Diff(desired, existing)
	if len(add) != 0 {
		t.Fatalf("all tags present: add must be empty, got %v", add)
	}
	if len(conflicts) != 1 {
		t.Fatalf("want exactly one environment conflict, got %v", conflicts)
	}
}

func TestDiffAddsMissingOnly(t *testing.T) {
	desired := map[string]string{"environment": "qa", "managedby": "tag-compliance", "createdby": "alice"}
	add, conflicts := Diff(desired, map[string]string{"managedby": "existing"})
	if len(conflicts) != 0 {
		t.Fatalf("no conflict expected, got %v", conflicts)
	}
	if add["environment"] != "qa" || add["createdby"] != "alice" {
		t.Fatalf("add = %v", add)
	}
	if _, ok := add["managedby"]; ok {
		t.Fatal("existing managedby must be preserved, not overwritten")
	}
	// Empty-string existing value counts as missing.
	add, _ = Diff(desired, map[string]string{"environment": ""})
	if add["environment"] != "qa" {
		t.Fatalf("empty environment must be filled: add = %v", add)
	}
}

func TestHasASGTag(t *testing.T) {
	if !HasASGTag([]eventparse.KeyValue{{Key: "aws:autoscaling:groupName", Value: "web-asg"}}) {
		t.Fatal("ASG tag must be detected")
	}
	if HasASGTag([]eventparse.KeyValue{{Key: "Name", Value: "web-1"}}) {
		t.Fatal("ordinary tags must not be ASG")
	}
}
