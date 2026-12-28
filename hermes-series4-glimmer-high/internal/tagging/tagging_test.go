package tagging_test

import (
	"errors"
	"testing"

	"tagcompliance/internal/tagging"
)

func TestDesiredTagsSetsAllWhenAbsent(t *testing.T) {
	apply, conflict := tagging.DesiredTags(nil, "dev", "tag-compliance-pipeline", "alice")
	if conflict != "" {
		t.Errorf("unexpected conflict: %s", conflict)
	}
	want := map[string]string{"environment": "dev", "managedby": "tag-compliance-pipeline", "createdby": "alice"}
	if len(apply) != len(want) {
		t.Fatalf("apply = %v", apply)
	}
	for _, tg := range apply {
		if want[tg.Key] != tg.Value {
			t.Errorf("tag %s = %q, want %q", tg.Key, tg.Value, want[tg.Key])
		}
	}
}

func TestDesiredTagsPreservesExisting(t *testing.T) {
	existing := map[string]string{
		"environment": "qa",
		"createdby":   "original-user",
		"Name":        "keep-me",
	}
	apply, conflict := tagging.DesiredTags(existing, "qa", "tag-compliance-pipeline", "new-user")
	if conflict != "" {
		t.Errorf("unexpected conflict: %s", conflict)
	}
	// environment and createdby preserved; only managedby is new.
	if len(apply) != 1 || apply[0].Key != "managedby" {
		t.Errorf("apply = %v, want only managedby", apply)
	}
}

func TestDesiredTagsEnvironmentConflict(t *testing.T) {
	existing := map[string]string{"environment": "prod"}
	apply, conflict := tagging.DesiredTags(existing, "dev", "m", "alice")
	if conflict == "" {
		t.Fatal("expected environment conflict")
	}
	for _, tg := range apply {
		if tg.Key == "environment" {
			t.Error("environment must not be overwritten on conflict")
		}
	}
}

func TestDesiredTagsAlreadyTagged(t *testing.T) {
	existing := map[string]string{"environment": "dev", "managedby": "x", "createdby": "y"}
	apply, conflict := tagging.DesiredTags(existing, "dev", "x", "y")
	if len(apply) != 0 || conflict != "" {
		t.Errorf("apply=%v conflict=%q, want empty/none", apply, conflict)
	}
}

func TestIsAutoscalingManaged(t *testing.T) {
	if !tagging.IsAutoscalingManaged(map[string]string{"aws:autoscaling:groupName": "my-asg"}) {
		t.Error("expected ASG-managed")
	}
	if tagging.IsAutoscalingManaged(map[string]string{"Name": "x"}) {
		t.Error("plain instance should not be ASG-managed")
	}
}

func TestIsThrottling(t *testing.T) {
	if !tagging.IsThrottling(&tagging.ThrottleError{Err: errors.New("boom")}) {
		t.Error("ThrottleError should be detected")
	}
	if !tagging.IsThrottling(errors.New("RequestLimitExceeded: slow down")) {
		t.Error("string throttling code should be detected")
	}
	if tagging.IsThrottling(errors.New("AccessDenied")) {
		t.Error("AccessDenied is not throttling")
	}
}
