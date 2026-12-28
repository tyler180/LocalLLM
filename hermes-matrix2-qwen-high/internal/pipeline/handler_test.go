package pipeline_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tag-compliance/internal/pipeline"
)

func TestRunInstancesMultipleInstancesTagged(t *testing.T) {
	ec2 := newFakeEC2()
	// i-a: untagged -> fully tagged
	// i-b: already fully compliant -> no changes
	// i-c: ASG-managed -> skipped
	ec2.instances["i-a"] = pipeline.ResourceInfo{ID: "i-a"}
	ec2.instances["i-b"] = pipeline.ResourceInfo{ID: "i-b", Tags: []pipeline.Tag{
		{Key: "createdby", Value: "assumed-role/PlatformDeployer/deploy-session-1"},
		{Key: "environment", Value: "dev"},
		{Key: "managedby", Value: "platform-team"},
	}}
	ec2.instances["i-c"] = pipeline.ResourceInfo{ID: "i-c", Tags: []pipeline.Tag{
		{Key: pipeline.ASGTagKey, Value: "web-asg"},
	}}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	cfg := testConfig()
	h, logBuf := newTestHandler(t, cfg, f)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-a", "i-b", "i-c")),
	))
	if err != nil {
		t.Fatalf("HandleSQS returned error: %v", err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("expected no batch failures, got %+v", resp.BatchItemFailures)
	}

	if _, ok := ec2.added["i-a"]; !ok {
		t.Fatalf("expected i-a to be tagged; added=%v", ec2.added)
	}
	got := tagsByKey(ec2.added["i-a"])
	want := map[string]string{
		"createdby":   "assumed-role/PlatformDeployer/deploy-session-1",
		"environment": "dev",
		"managedby":   "platform-team",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("i-a tag %s = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := ec2.added["i-b"]; ok {
		t.Errorf("compliant instance i-b must not be re-tagged")
	}
	if _, ok := ec2.added["i-c"]; ok {
		t.Errorf("ASG-managed instance i-c must be skipped")
	}
	if !strings.Contains(logBuf.String(), "asg-managed") {
		t.Errorf("expected asg-managed skip in logs, got: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "no_changes") {
		t.Errorf("expected no_changes for compliant instance, got: %s", logBuf.String())
	}
	// Client must be resolved for the event's account and region.
	if f.lastAccount != devAccount || f.lastRegion != "us-east-1" {
		t.Errorf("client resolved for %s/%s, want %s/us-east-1", f.lastAccount, f.lastRegion, devAccount)
	}
}

func TestDryRunLogsPlanWithoutWrites(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-dry"] = pipeline.ResourceInfo{ID: "i-dry"}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	cfg := testConfig()
	cfg.DryRun = true
	h, logBuf := newTestHandler(t, cfg, f)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-dry")),
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected outcome: resp=%+v err=%v", resp, err)
	}
	if ec2.addCalls != 0 {
		t.Errorf("dry run must not call write APIs; addCalls=%d", ec2.addCalls)
	}
	if !strings.Contains(logBuf.String(), "dry_run_plan") {
		t.Errorf("expected dry_run_plan log, got: %s", logBuf.String())
	}
}

func TestExistingValidTagsPreservedAndConflictsReported(t *testing.T) {
	ec2 := newFakeEC2()
	// environment and createdby conflict with policy values; managedby
	// matches; an unrelated tag must be preserved (never removed).
	ec2.instances["i-conf"] = pipeline.ResourceInfo{ID: "i-conf", Tags: []pipeline.Tag{
		{Key: "environment", Value: "prod"},
		{Key: "createdby", Value: "assumed-role/OldRole/old-session"},
		{Key: "managedby", Value: "platform-team"},
		{Key: "cost-center", Value: "42"},
	}}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, logBuf := newTestHandler(t, testConfig(), f)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-conf")),
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("conflicts must not fail the item: resp=%+v err=%v", resp, err)
	}
	if ec2.addCalls != 0 {
		t.Errorf("conflicting tags must not be overwritten; addCalls=%d added=%v", ec2.addCalls, ec2.added)
	}
	out := logBuf.String()
	if strings.Count(out, "tag_conflict") != 2 {
		t.Errorf("expected 2 tag_conflict logs (environment, createdby), got: %s", out)
	}
	if !strings.Contains(out, "not-overwriting-existing-tag") {
		t.Errorf("expected conflict policy note in logs: %s", out)
	}
}

func TestPreservesUnrelatedExistingTags(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-mix"] = pipeline.ResourceInfo{ID: "i-mix", Tags: []pipeline.Tag{
		{Key: "managedby", Value: "platform-team"}, // compliant
		{Key: "cost-center", Value: "42"},          // unrelated
	}}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, _ := newTestHandler(t, testConfig(), f)

	if _, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-mix")),
	)); err != nil {
		t.Fatal(err)
	}
	got := tagsByKey(ec2.added["i-mix"])
	if len(got) != 2 {
		t.Fatalf("expected only createdby+environment added, got %v", ec2.added)
	}
	if got["createdby"] != "assumed-role/PlatformDeployer/deploy-session-1" || got["environment"] != "dev" {
		t.Errorf("unexpected added tags: %v", ec2.added)
	}
	if _, ok := got["cost-center"]; ok {
		t.Errorf("unrelated tag must never appear in write calls: %v", ec2.added)
	}
	if _, ok := got["managedby"]; ok {
		t.Errorf("already-compliant managedby must not be re-applied: %v", ec2.added)
	}
}

func TestEnvironmentEnforcedFromAccountMapping(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.volumes["vol-qa"] = pipeline.ResourceInfo{ID: "vol-qa"}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, _ := newTestHandler(t, testConfig(), f)

	if _, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", createVolumeBody(qaAccount, "us-west-2", "vol-qa")),
	)); err != nil {
		t.Fatal(err)
	}
	got := tagsByKey(ec2.added["vol-qa"])
	if got["environment"] != "qa" {
		t.Errorf("environment = %q, want qa (from account mapping)", got["environment"])
	}
	if got["createdby"] != "iam-user/alice" {
		t.Errorf("createdby = %q, want iam-user/alice", got["createdby"])
	}
}

func TestCreateDBInstanceTagged(t *testing.T) {
	rds := newFakeRDS()
	rds.instances["orders-prod-1"] = pipeline.ResourceInfo{ID: "orders-prod-1"}
	f := &fakeFactory{ec2: newFakeEC2(), rds: rds}
	h, _ := newTestHandler(t, testConfig(), f)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", createDBInstanceBody(prodAccount, "eu-west-1", "orders-prod-1")),
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unexpected outcome: resp=%+v err=%v", resp, err)
	}
	got := tagsByKey(rds.added["orders-prod-1"])
	want := map[string]string{
		"createdby":   "iam-user/bob",
		"environment": "prod",
		"managedby":   "platform-team",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("db tag %s = %q, want %q", k, got[k], v)
		}
	}
}

func TestMalformedMessageFailsOnlyThatItem(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-ok"] = pipeline.ResourceInfo{ID: "i-ok"}
	ec2.volumes["vol-ok"] = pipeline.ResourceInfo{ID: "vol-ok"}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, _ := newTestHandler(t, testConfig(), f)

	unsupported := `{"version":"0","detail":{"eventName":"TerminateInstances","awsRegion":"us-east-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111111111111:user/x","accountId":"111111111111"},"responseElements":{}}}`

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m-ok-instance", runInstancesBody(devAccount, "us-east-1", "i-ok")),
		msg("m-malformed", `{"detail": {"broken": `),
		msg("m-unsupported", unsupported),
		msg("m-missing-resource", runInstancesBody(devAccount, "us-east-1", "i-gone")),
		msg("m-ok-volume", createVolumeBody(devAccount, "us-east-1", "vol-ok")),
	))
	if err != nil {
		t.Fatalf("HandleSQS must not return a top-level error: %v", err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "m-malformed" {
		t.Fatalf("expected exactly one failure (m-malformed), got %+v", resp.BatchItemFailures)
	}
	if _, ok := ec2.added["i-ok"]; !ok {
		t.Errorf("healthy message in same batch must still be processed: %v", ec2.added)
	}
	if _, ok := ec2.added["vol-ok"]; !ok {
		t.Errorf("healthy volume message must still be processed: %v", ec2.added)
	}
}

func TestFailedAPIEventSkipped(t *testing.T) {
	ec2 := newFakeEC2()
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, logBuf := newTestHandler(t, testConfig(), f)

	body := readFixture(t, "apierror.json")
	resp, err := h.HandleSQS(context.Background(), sqsEvent(msg("m1", body)))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("API-error events must skip, not fail: resp=%+v err=%v", resp, err)
	}
	if ec2.describeCalls != 0 {
		t.Errorf("no API lookups expected for failed events, got %d", ec2.describeCalls)
	}
	if !strings.Contains(logBuf.String(), "api-error:AccessDenied") {
		t.Errorf("expected api-error skip reason in logs: %s", logBuf.String())
	}
}

func TestUnmappedAccountSkipped(t *testing.T) {
	ec2 := newFakeEC2()
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, logBuf := newTestHandler(t, testConfig(), f)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody("999999999999", "us-east-1", "i-x")),
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("unmapped accounts must skip without failure: resp=%+v err=%v", resp, err)
	}
	if ec2.describeCalls != 0 {
		t.Errorf("no lookups expected for unmapped account, got %d", ec2.describeCalls)
	}
	if !strings.Contains(logBuf.String(), "unmapped-account") {
		t.Errorf("expected unmapped-account skip: %s", logBuf.String())
	}
}

func TestMissingResourceSkippedNotFailed(t *testing.T) {
	ec2 := newFakeEC2() // no instances registered -> all missing
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, logBuf := newTestHandler(t, testConfig(), f)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-gone")),
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("missing resources must not fail the item: resp=%+v err=%v", resp, err)
	}
	if !strings.Contains(logBuf.String(), "resource_missing") || !strings.Contains(logBuf.String(), "resources-missing") {
		t.Errorf("expected missing-resource logs: %s", logBuf.String())
	}
}

func TestThrottlingRetriedThenSucceeds(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-thr"] = pipeline.ResourceInfo{ID: "i-thr"}
	ec2.addThrottleLeft = 1
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, _ := newTestHandler(t, testConfig(), f)
	sleep := &countingSleeper{}
	h.SetSleeper(sleep.Sleep)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-thr")),
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("throttling should be retried and succeed: resp=%+v err=%v", resp, err)
	}
	if sleep.count() != 1 {
		t.Errorf("expected 1 backoff sleep, got %d", sleep.count())
	}
	if _, ok := ec2.added["i-thr"]; !ok {
		t.Errorf("expected tags applied after retry: %v", ec2.added)
	}
}

func TestThrottlingExhaustedFailsItem(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-thr"] = pipeline.ResourceInfo{ID: "i-thr"}
	ec2.addThrottleLeft = 99
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	cfg := testConfig()
	cfg.MaxRetries = 1
	h, _ := newTestHandler(t, cfg, f)
	sleep := &countingSleeper{}
	h.SetSleeper(sleep.Sleep)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-thr")),
	))
	if err != nil {
		t.Fatalf("top-level error must stay nil: %v", err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "m1" {
		t.Fatalf("expected m1 to be reported as batch failure: %+v", resp.BatchItemFailures)
	}
	if sleep.count() != 1 { // MaxRetries=1 -> one backoff between two attempts
		t.Errorf("expected 1 backoff sleep, got %d", sleep.count())
	}
}

func TestSequentialDuplicateSuppressed(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-dup"] = pipeline.ResourceInfo{ID: "i-dup"}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, logBuf := newTestHandler(t, testConfig(), f)

	body := runInstancesBody(devAccount, "us-east-1", "i-dup")
	for i := 0; i < 2; i++ {
		resp, err := h.HandleSQS(context.Background(), sqsEvent(msg("m-dup", body)))
		if err != nil || len(resp.BatchItemFailures) != 0 {
			t.Fatalf("delivery %d: resp=%+v err=%v", i, resp, err)
		}
	}
	if len(ec2.added["i-dup"]) != 3 { // createdby+environment+managedby, applied once
		t.Errorf("expected tags applied exactly once (3 tags), got %v", ec2.added["i-dup"])
	}
	if !strings.Contains(logBuf.String(), "duplicate_suppressed") {
		t.Errorf("expected duplicate_suppressed log: %s", logBuf.String())
	}
}

func TestConcurrentDuplicateDeliveryTagsOnce(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-cdup"] = pipeline.ResourceInfo{ID: "i-cdup"}
	ec2.describeDelay = 50 * time.Millisecond
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, logBuf := newTestHandler(t, testConfig(), f)

	body := runInstancesBody(devAccount, "us-east-1", "i-cdup")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.HandleSQS(context.Background(), sqsEvent(msg("m-cdup", body))); err != nil {
				t.Errorf("concurrent delivery error: %v", err)
			}
		}()
	}
	wg.Wait()

	total := 0
	for _, tags := range ec2.added {
		total += len(tags)
	}
	if total != 3 {
		t.Errorf("concurrent duplicates must tag exactly once (3 tags), got %d tags: %v", total, ec2.added)
	}
	if !strings.Contains(logBuf.String(), "duplicate_suppressed") {
		t.Errorf("expected duplicate_suppressed log: %s", logBuf.String())
	}
}

func TestConcurrencyBounded(t *testing.T) {
	ec2 := newFakeEC2()
	for i := 0; i < 6; i++ {
		id := "i-bound-" + string(rune('a'+i))
		ec2.instances[id] = pipeline.ResourceInfo{ID: id}
	}
	ec2.describeDelay = 30 * time.Millisecond
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	cfg := testConfig()
	cfg.MaxInFlight = 2
	h, _ := newTestHandler(t, cfg, f)

	var msgs []struct {
		id   string
		body string
	}
	for i := 0; i < 6; i++ {
		id := "i-bound-" + string(rune('a'+i))
		msgs = append(msgs, msg("m-bound-"+id, runInstancesBody(devAccount, "us-east-1", id)))
	}
	resp, err := h.HandleSQS(context.Background(), sqsEvent(msgs...))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if ec2.maxConcurrent > 2 {
		t.Errorf("concurrency exceeded MAX_INFLIGHT=2: max observed %d", ec2.maxConcurrent)
	}
	if ec2.maxConcurrent < 1 {
		t.Errorf("no work happened")
	}
	if ec2.describeCalls != 6 {
		t.Errorf("expected 6 describe calls, got %d", ec2.describeCalls)
	}
}

func TestCancellationReportsFailuresAndStops(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-cancel"] = pipeline.ResourceInfo{ID: "i-cancel"}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	h, _ := newTestHandler(t, testConfig(), f)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resp, err := h.HandleSQS(ctx, sqsEvent(
		msg("m-c1", runInstancesBody(devAccount, "us-east-1", "i-cancel")),
		msg("m-c2", runInstancesBody(devAccount, "us-east-1", "i-cancel")),
		msg("m-c3", runInstancesBody(devAccount, "us-east-1", "i-cancel")),
	))
	if err != nil {
		t.Fatalf("top-level error must stay nil: %v", err)
	}
	if len(resp.BatchItemFailures) != 3 {
		t.Fatalf("cancelled messages must be reported for redelivery, got %+v", resp.BatchItemFailures)
	}
	if ec2.addCalls != 0 {
		t.Errorf("no writes expected after cancellation, got %d", ec2.addCalls)
	}
}

func TestManagedByViolationWhenNoDefaultConfigured(t *testing.T) {
	ec2 := newFakeEC2()
	ec2.instances["i-nomb"] = pipeline.ResourceInfo{ID: "i-nomb"}
	f := &fakeFactory{ec2: ec2, rds: newFakeRDS()}
	cfg := testConfig()
	cfg.ManagedByDefault = ""
	h, logBuf := newTestHandler(t, cfg, f)

	resp, err := h.HandleSQS(context.Background(), sqsEvent(
		msg("m1", runInstancesBody(devAccount, "us-east-1", "i-nomb")),
	))
	if err != nil || len(resp.BatchItemFailures) != 0 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	got := tagsByKey(ec2.added["i-nomb"])
	if _, ok := got["managedby"]; ok {
		t.Errorf("managedby must not be invented: %v", ec2.added)
	}
	if got["createdby"] == "" || got["environment"] != "dev" {
		t.Errorf("other required tags must still be applied: %v", ec2.added)
	}
	if !strings.Contains(logBuf.String(), "compliance_violation") {
		t.Errorf("expected compliance_violation log: %s", logBuf.String())
	}
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}
