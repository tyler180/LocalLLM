package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

type fakeClient struct {
	mu            sync.Mutex
	tags          map[string]map[string]string
	found         map[string]bool
	applyErr      error
	throttleTimes int
	applied       []string
}

func (f *fakeClient) Existing(ctx context.Context, t Target) (map[string]string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.throttleTimes > 0 {
		f.throttleTimes--
		return nil, false, errors.New("ThrottlingException: rate exceeded")
	}
	if f.found != nil {
		if !f.found[t.ID] {
			return nil, false, nil
		}
	}
	return f.tags[t.ID], true, nil
}
func (f *fakeClient) Apply(ctx context.Context, t Target, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyErr != nil {
		return f.applyErr
	}
	if f.tags[t.ID] == nil {
		f.tags[t.ID] = map[string]string{}
	}
	for k, v := range tags {
		f.tags[t.ID][k] = v
	}
	f.applied = append(f.applied, fmt.Sprintf("%s:%s", t.Kind, t.ID))
	return nil
}

func envelope(eventName, account, region, createdByJSON, response string) string {
	return fmt.Sprintf(`{"detail-type":"AWS API Call via CloudTrail","source":"aws.ec2","detail":{"eventName":%q,"awsRegion":%q,"userIdentity":%s,"responseElements":%s}}`, eventName, region, createdByJSON, response)
}

func assumedRoleJSON(account, principal string) string {
	return fmt.Sprintf(`{"type":"AssumedRole","accountId":%q,"arn":"arn:aws:sts::%s:assumed-role/TagRole/%s","principalId":%q}`, account, account, principal, "AROA123:"+principal)
}
func userJSON(account, user string) string {
	return fmt.Sprintf(`{"type":"AWSAccount","accountId":%q,"userName":%q,"arn":"arn:aws:iam::%s:user/%s"}`, account, user, account, user)
}

func TestRunInstancesMultipleAndAssumedRole(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{"i-1": {}, "i-2": {}}}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc}, AccountEnvironments: map[string]string{"111": "dev"}, ManagedBy: "tag-pipeline", DryRun: false}
	body := envelope("RunInstances", "111", "us-east-1", assumedRoleJSON("111", "alice"), `{"instancesSet":{"items":[{"instanceId":"i-1"},{"instanceId":"i-2"}]}}`)
	r := p.Process(context.Background(), "m1", body)
	if r.Outcome != "applied" {
		t.Fatalf("outcome=%s detail=%s", r.Outcome, r.Detail)
	}
	if fc.tags["i-1"]["environment"] != "dev" || fc.tags["i-1"]["createdby"] != "alice" || fc.tags["i-1"]["managedby"] != "tag-pipeline" {
		t.Fatalf("tags=%v", fc.tags["i-1"])
	}
}

func TestCreateVolumeAndRDS(t *testing.T) {
	vc := &fakeClient{tags: map[string]map[string]string{"vol-1": {}}}
	rc := &fakeClient{tags: map[string]map[string]string{"db-1": {}}}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindVolume: vc, KindRDS: rc}, AccountEnvironments: map[string]string{"222": "prod"}, ManagedBy: "tag-pipeline", DryRun: false}
	if r := p.Process(context.Background(), "v1", envelope("CreateVolume", "222", "us-west-2", userJSON("222", "bob"), `{"volumeId":"vol-1"}`)); r.Outcome != "applied" {
		t.Fatalf("volume outcome=%s %s", r.Outcome, r.Detail)
	}
	if r := p.Process(context.Background(), "r1", envelope("CreateDBInstance", "222", "us-west-2", userJSON("222", "carol"), `{"DBInstance":{"DBInstanceIdentifier":"db-1"}}`)); r.Outcome != "applied" {
		t.Fatalf("rds outcome=%s %s", r.Outcome, r.Detail)
	}
	if vc.tags["vol-1"]["environment"] != "prod" || rc.tags["db-1"]["createdby"] != "carol" {
		t.Fatalf("vc=%v rc=%v", vc.tags, rc.tags)
	}
}

func TestPreserveValidAndConflict(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{"i-9": {"environment": "qa", "managedby": "other"}}}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc}, AccountEnvironments: map[string]string{"333": "dev"}, ManagedBy: "tag-pipeline", DryRun: false}
	r := p.Process(context.Background(), "c1", envelope("RunInstances", "333", "us-east-1", userJSON("333", "dave"), `{"instancesSet":{"items":[{"instanceId":"i-9"}]}}`))
	if r.Outcome != "conflict" {
		t.Fatalf("outcome=%s detail=%s", r.Outcome, r.Detail)
	}
	if fc.tags["i-9"]["environment"] != "qa" || fc.tags["i-9"]["managedby"] != "other" || fc.tags["i-9"]["createdby"] != "dave" {
		t.Fatalf("tags=%v", fc.tags["i-9"])
	}
}

func TestDryRunDefaultSkipsApply(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{"i-1": {}}}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc}, AccountEnvironments: map[string]string{"111": "dev"}, ManagedBy: "tag-pipeline", DryRun: true}
	r := p.Process(context.Background(), "d1", envelope("RunInstances", "111", "us-east-1", userJSON("111", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-1"}]}}`))
	if r.Outcome != "dry-run" || len(fc.tags["i-1"]) != 0 {
		t.Fatalf("r=%+v tags=%v", r, fc.tags)
	}
}

func TestMalformedMissingAndASGSkip(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{"i-asg": {"aws:autoscaling:groupName": "asg-1"}}, found: map[string]bool{"i-asg": true, "i-1": true}}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc}, AccountEnvironments: map[string]string{"111": "dev"}, ManagedBy: "tag-pipeline", DryRun: false}
	if r := p.Process(context.Background(), "bad", `{not json`); r.Outcome != "malformed" {
		t.Fatalf("malformed: %+v", r)
	}
	if r := p.Process(context.Background(), "asg", envelope("RunInstances", "111", "us-east-1", userJSON("111", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-asg"}]}}`)); r.Outcome != "applied" {
		// ASG skip still returns applied with zero applied targets.
		t.Fatalf("asg: %+v", r)
	}
	if len(fc.tags["i-asg"]) != 1 {
		t.Fatalf("ASG tags mutated: %v", fc.tags["i-asg"])
	}
	// Missing resource: found=false for unknown ID.
	fc2 := &fakeClient{tags: map[string]map[string]string{}, found: map[string]bool{}}
	p2 := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc2}, AccountEnvironments: map[string]string{"111": "dev"}, ManagedBy: "tag-pipeline", DryRun: false}
	if r := p2.Process(context.Background(), "miss", envelope("RunInstances", "111", "us-east-1", userJSON("111", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-nope"}]}}`)); r.Outcome != "not-found" {
		t.Fatalf("missing: %+v", r)
	}
}

func TestConcurrentDuplicateAndMixedBatch(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{"i-1": {}, "i-2": {}}}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc}, AccountEnvironments: map[string]string{"111": "dev"}, ManagedBy: "tag-pipeline", DryRun: false}
	good := envelope("RunInstances", "111", "us-east-1", userJSON("111", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-1"}]}}`)
	msgs := []Msg{{ID: "dup", Body: good}, {ID: "dup", Body: good}, {ID: "bad", Body: `{bad`}, {ID: "good2", Body: envelope("RunInstances", "111", "us-east-1", userJSON("111", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-2"}]}}`)}}
	results := p.ProcessBatch(context.Background(), msgs)
	// Exactly one of the duplicates should be applied, the other duplicate.
	applied, dup := 0, 0
	for _, r := range results {
		switch r.Outcome {
		case "applied":
			applied++
		case "duplicate":
			dup++
		}
	}
	if applied != 2 || dup != 1 {
		t.Fatalf("results=%+v", results)
	}
	if results[2].Outcome != "malformed" {
		t.Fatalf("bad message outcome=%+v", results[2])
	}
}

func TestThrottlingRetryAndCancellation(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{"i-1": {}}, throttleTimes: 1}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc}, AccountEnvironments: map[string]string{"111": "dev"}, ManagedBy: "tag-pipeline", DryRun: false}
	r := p.Process(context.Background(), "t1", envelope("RunInstances", "111", "us-east-1", userJSON("111", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-1"}]}}`))
	if r.Outcome != "applied" {
		t.Fatalf("throttle retry: %+v", r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Batch with cancelled ctx should not apply.
	fc2 := &fakeClient{tags: map[string]map[string]string{"i-1": {}}}
	p2 := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc2}, AccountEnvironments: map[string]string{"111": "dev"}, ManagedBy: "tag-pipeline", DryRun: false}
	res := p2.ProcessBatch(ctx, []Msg{{ID: "cx", Body: envelope("RunInstances", "111", "us-east-1", userJSON("111", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-1"}]}}`)}})
	if res[0].Outcome != "failed" {
		t.Fatalf("cancelled batch: %+v", res)
	}
}

func TestUnmappedAccount(t *testing.T) {
	fc := &fakeClient{tags: map[string]map[string]string{"i-1": {}}}
	p := &Processor{Clients: map[ResourceKind]TagClient{KindEC2: fc}, AccountEnvironments: map[string]string{}, ManagedBy: "tag-pipeline", DryRun: false}
	r := p.Process(context.Background(), "u1", envelope("RunInstances", "999", "us-east-1", userJSON("999", "eve"), `{"instancesSet":{"items":[{"instanceId":"i-1"}]}}`))
	if r.Outcome != "failed" {
		t.Fatalf("unmapped: %+v", r)
	}
}
