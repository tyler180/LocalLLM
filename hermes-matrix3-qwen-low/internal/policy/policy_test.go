package policy

import (
	"strings"
	"testing"
)

func TestDesiredTags(t *testing.T) {
	cfg := Config{
		AccountEnvironment: map[string]string{"111122223333": "prod", "222233334444": "dev"},
		ManagedBy:          "tag-pipeline",
	}
	tags, err := DesiredTags(cfg, "111122223333", "role:deployer")
	if err != nil {
		t.Fatal(err)
	}
	if tags["environment"] != "prod" || tags["managedby"] != "tag-pipeline" || tags["createdby"] != "role:deployer" {
		t.Fatalf("unexpected tags: %v", tags)
	}
}

func TestDesiredTagsErrors(t *testing.T) {
	cfg := Config{
		AccountEnvironment: map[string]string{"111122223333": "staging"}, // invalid env
		ManagedBy:          "x",
	}
	if _, err := DesiredTags(cfg, "111122223333", "role:a"); err == nil {
		t.Error("invalid environment should fail")
	}
	if _, err := DesiredTags(cfg, "999999999999", "role:a"); err == nil {
		t.Error("unmapped account should fail")
	}
	cfg2 := Config{AccountEnvironment: map[string]string{"1": "dev"}}
	if _, err := DesiredTags(cfg2, "1", ""); err == nil {
		t.Error("empty createdby should fail")
	}
	cfg3 := Config{AccountEnvironment: map[string]string{"1": "dev"}, ManagedBy: "  "}
	if _, err := DesiredTags(cfg3, "1", "role:a"); err == nil {
		t.Error("blank managedby should fail")
	}
}

func TestSortViolationsDeterministic(t *testing.T) {
	vs := []Violation{
		{Code: "conflict", ResourceID: "b", Message: "z"},
		{Code: "missing_tag", ResourceID: "a", Message: "y"},
		{Code: "conflict", ResourceID: "a", Message: "x"},
	}
	SortViolations(vs)
	if vs[0].Code != "conflict" || vs[0].ResourceID != "a" {
		t.Fatalf("sort wrong: %+v", vs)
	}
	if !strings.Contains(vs[0].String(), "conflict") {
		t.Fatal("String() should include code")
	}
}

func TestIsProtected(t *testing.T) {
	if !isProtected("aws:cloudformation:stack-name") {
		t.Error("aws: prefix must be protected")
	}
	if isProtected("Environment") {
		t.Error("non-aws keys must not be protected")
	}
}
