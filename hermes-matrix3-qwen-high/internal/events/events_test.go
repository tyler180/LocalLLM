package events

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("load fixture %s: %v", name, err)
	}
	return data
}

func TestParseRunInstancesMultipleInstances(t *testing.T) {
	ev, err := Parse(loadFixture(t, "run_instances.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ev.EventName != "RunInstances" {
		t.Errorf("EventName = %q", ev.EventName)
	}
	if ev.AccountID != "111111111111" {
		t.Errorf("AccountID = %q", ev.AccountID)
	}
	if ev.Region != "us-east-1" {
		t.Errorf("Region = %q", ev.Region)
	}
	if len(ev.Resources) != 2 {
		t.Fatalf("expected 2 resources, got %d", len(ev.Resources))
	}
	ids := []string{ev.Resources[0].ID, ev.Resources[1].ID}
	if ids[0] != "i-0123456789abcdef0" || ids[1] != "i-0abcdef0123456789" {
		t.Errorf("unexpected instance IDs: %v", ids)
	}
	for _, r := range ev.Resources {
		if r.Type != ResourceInstance {
			t.Errorf("resource type = %q", r.Type)
		}
		if r.AccountID != "111111111111" {
			t.Errorf("resource account = %q", r.AccountID)
		}
		if r.Region != "us-east-1" {
			t.Errorf("resource region = %q", r.Region)
		}
		// Caller is an assumed role; createdby must include role and session.
		want := "assumed-role/PlatformDeployRole/session-deploy-01"
		if got := r.Caller.CreatedBy(); got != want {
			t.Errorf("CreatedBy() = %q, want %q", got, want)
		}
		// Requested tags parsed from tagSpecifications.
		found := map[string]string{}
		for _, tag := range r.RequestedTags {
			found[tag.Key] = tag.Value
		}
		if found["managedby"] != "terraform" || found["Name"] != "web-server" || found["team"] != "platform" {
			t.Errorf("requested tags = %v", r.RequestedTags)
		}
	}
}

func TestParseCreateVolume(t *testing.T) {
	ev, err := Parse(loadFixture(t, "create_volume.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(ev.Resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(ev.Resources))
	}
	r := ev.Resources[0]
	if r.Type != ResourceVolume || r.ID != "vol-0987654321fedcba0" {
		t.Errorf("resource = %+v", r)
	}
	if r.AccountID != "222222222222" || r.Region != "eu-west-1" {
		t.Errorf("account/region = %s/%s", r.AccountID, r.Region)
	}
	if got, want := r.Caller.CreatedBy(), "iam-user/bob"; got != want {
		t.Errorf("CreatedBy() = %q, want %q", got, want)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	ev, err := Parse(loadFixture(t, "create_db_instance.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(ev.Resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(ev.Resources))
	}
	r := ev.Resources[0]
	if r.Type != ResourceDBInstance {
		t.Errorf("type = %q", r.Type)
	}
	// ARN present: ID, region and account come from the ARN.
	wantARN := "arn:aws:rds:us-west-2:333333333333:db:orders-db-prod"
	if r.ID != wantARN {
		t.Errorf("ID = %q, want %q", r.ID, wantARN)
	}
	if r.Region != "us-west-2" || r.AccountID != "333333333333" {
		t.Errorf("region/account = %s/%s", r.Region, r.AccountID)
	}
	if got, want := r.Caller.CreatedBy(), "assumed-role/CIRole/ci-session"; got != want {
		t.Errorf("CreatedBy() = %q, want %q", got, want)
	}
	// RDS request tags parsed from the flat "tags" list.
	found := map[string]string{}
	for _, tag := range r.RequestedTags {
		found[tag.Key] = tag.Value
	}
	if found["managedby"] != "ci-pipeline" {
		t.Errorf("requested tags = %v", r.RequestedTags)
	}
}

func TestParseASGInstanceCarriesASGTag(t *testing.T) {
	ev, err := Parse(loadFixture(t, "run_instances_asg.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(ev.Resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(ev.Resources))
	}
	r := ev.Resources[0]
	hasASG := false
	for _, tag := range r.RequestedTags {
		if tag.Key == "aws:autoscaling:groupName" && tag.Value == "web-asg" {
			hasASG = true
		}
	}
	if !hasASG {
		t.Errorf("ASG tag missing from requested tags: %v", r.RequestedTags)
	}
	// Service-invoked call: createdby should be service/...
	if got := r.Caller.CreatedBy(); got != "service/application-autoscaling.amazonaws.com" {
		t.Errorf("CreatedBy() = %q", got)
	}
}

func TestParseMalformed(t *testing.T) {
	cases := map[string]string{
		"not json":            `{"version": "0", `,
		"no detail":           `{"id": "x", "account": "1"}`,
		"detail null":         `{"id": "x", "detail": null}`,
		"no eventName":        `{"id": "x", "detail": {"awsRegion": "us-east-1"}}`,
		"empty body":          ``,
		"run instances empty": `{"id":"x","detail":{"eventName":"RunInstances","responseElements":{"instancesSet":{"items":[]}}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(body))
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("err = %v, want ErrMalformed", err)
			}
		})
	}
}

func TestParseUnsupported(t *testing.T) {
	body := `{"id":"x","detail":{"eventName":"DescribeInstances","eventSource":"ec2.amazonaws.com"}}`
	_, err := Parse([]byte(body))
	if !errors.Is(err, ErrUnsupported) {
		t.Errorf("err = %v, want ErrUnsupported", err)
	}
}

func TestCreatedByDerivedForms(t *testing.T) {
	cases := []struct {
		caller Caller
		want   string
	}{
		{Caller{Type: "AssumedRole", RoleName: "deploy", SessionName: "s1"}, "assumed-role/deploy/s1"},
		{Caller{Type: "AssumedRole", RoleName: "deploy"}, "assumed-role/deploy"},
		{Caller{Type: "AssumedRole", PrincipalARN: "arn:aws:sts::1:assumed-role/x/y"}, "arn:aws:sts::1:assumed-role/x/y"},
		{Caller{Type: "IAMUser", PrincipalARN: "arn:aws:iam::1:user/alice"}, "iam-user/alice"},
		{Caller{InvokedBy: "cloudformation.amazonaws.com"}, "service/cloudformation.amazonaws.com"},
		{Caller{Type: "Root"}, "root"},
		{Caller{AccountID: "123456789012"}, "account/123456789012"},
		{Caller{}, "unknown"},
	}
	for _, c := range cases {
		if got := c.caller.CreatedBy(); got != c.want {
			t.Errorf("CreatedBy(%+v) = %q, want %q", c.caller, got, c.want)
		}
	}
}
