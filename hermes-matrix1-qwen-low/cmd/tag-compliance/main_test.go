package main

import (
	"context"
	"os"
	"testing"

	"github.com/example/tag-compliance-pipeline/internal/applier"
	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/lambdasqs"
	"github.com/example/tag-compliance-pipeline/internal/logging"
)

type fakeMover struct{ moved int }

func (f *fakeMover) MoveToDLQ(_ context.Context, _, _, _ string) error {
	f.moved++
	return nil
}

func testCfg(t *testing.T, dryRun bool) config.Config {
	t.Helper()
	c, err := config.Load(func(k string) string {
		switch k {
		case "TAG_ACCOUNT_ENV":
			return "111111111111=dev,222222222222=prod"
		case "TAG_ALLOWED_ROLES":
			return "111111111111=arn:aws:iam::111111111111:role/tagger;222222222222=arn:aws:iam::222222222222:role/tagger"
		case "TAG_DRY_RUN":
			if dryRun {
				return "true"
			}
			return "false"
		case "TAG_DLQ_NAME":
			return "dlq"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestHandleMixedBatchPartialFailures: a batch with a valid event, a
// malformed message and a throttled event must report exactly the failed
// messages as batch item failures; the malformed one is dead-lettered and
// must not block the batch.
func TestHandleMixedBatchPartialFailures(t *testing.T) {
	rec := applier.NewRecorder()
	rec.FailFor["vol-0dead1234567dead"] = &applier.ThrottleError{Op: "ec2:CreateTags"}
	mover := &fakeMover{}
	h := NewWithDeps(testCfg(t, false), rec, mover)

	ctx := logging.WithLogger(context.Background(), logging.New(os.Stdout, "error"))
	event := lambdasqs.SQSEvent{Records: []lambdasqs.SQSMessage{
		{MessageID: "ok-1", ReceiptHandle: "rh-1", Body: readFixture(t, "runinstances_multi.json")},
		{MessageID: "bad-1", ReceiptHandle: "rh-2", Body: readFixture(t, "malformed.json")},
		{MessageID: "slow-1", ReceiptHandle: "rh-3", Body: readFixture(t, "createvolume.json")},
		{MessageID: "ok-2", ReceiptHandle: "rh-4", Body: readFixture(t, "createdbinstance.json")},
	}}

	failures, err := h.Handle(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0].ItemIdentifier != "slow-1" {
		t.Errorf("failures = %+v, want exactly [slow-1]", failures)
	}
	if mover.moved != 1 {
		t.Errorf("malformed message should be dead-lettered once, got %d", mover.moved)
	}
	if len(rec.Calls()) != 4 { // 3 instances + 1 db (volume throttled)
		t.Errorf("tagging calls = %d, want 4", len(rec.Calls()))
	}
}

// TestHandleDryRunDefault: default configuration is dry-run; no tagging
// calls happen and no failures are reported for valid events.
func TestHandleDryRunDefault(t *testing.T) {
	rec := applier.NewRecorder()
	h := NewWithDeps(testCfg(t, true), rec, &fakeMover{})
	ctx := logging.WithLogger(context.Background(), logging.New(os.Stdout, "error"))

	event := lambdasqs.SQSEvent{Records: []lambdasqs.SQSMessage{
		{MessageID: "m1", Body: readFixture(t, "runinstances_multi.json")},
	}}
	failures, err := h.Handle(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 0 {
		t.Errorf("failures = %+v", failures)
	}
	if len(rec.Calls()) != 0 {
		t.Errorf("dry run must not tag: %v", rec.Calls())
	}
}

// TestHandleCancellation: a cancelled context yields retryable failures for
// everything not yet processed and no tagging side effects.
func TestHandleCancellation(t *testing.T) {
	rec := applier.NewRecorder()
	h := NewWithDeps(testCfg(t, false), rec, &fakeMover{})
	ctx, cancel := context.WithCancel(logging.WithLogger(context.Background(),
		logging.New(os.Stdout, "error")))
	cancel()

	event := lambdasqs.SQSEvent{Records: []lambdasqs.SQSMessage{
		{MessageID: "c1", Body: readFixture(t, "createvolume.json")},
	}}
	failures, err := h.Handle(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 {
		t.Errorf("cancelled batch should fail all items retryably: %+v", failures)
	}
	if len(rec.Calls()) != 0 {
		t.Errorf("no tagging after cancellation: %v", rec.Calls())
	}
}
