package pipeline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"

	"tag-compliance/internal/pipeline"
)

// throttleError mimics a smithy.APIError throttling response.
type throttleError struct{}

func (e throttleError) Error() string     { return "ThrottlingException: rate exceeded" }
func (e throttleError) ErrorCode() string { return "ThrottlingException" }

// fakeEC2 is an offline EC2Tagger double.
type fakeEC2 struct {
	mu              sync.Mutex
	instances       map[string]pipeline.ResourceInfo
	volumes         map[string]pipeline.ResourceInfo
	describeDelay   time.Duration
	describeErr     error
	addThrottleLeft int
	addErr          error
	added           map[string][]pipeline.Tag
	describeCalls   int
	addCalls        int
	cur             int
	maxConcurrent   int
}

func newFakeEC2() *fakeEC2 {
	return &fakeEC2{
		instances: make(map[string]pipeline.ResourceInfo),
		volumes:   make(map[string]pipeline.ResourceInfo),
		added:     make(map[string][]pipeline.Tag),
	}
}

func (f *fakeEC2) enter() {
	f.mu.Lock()
	f.cur++
	if f.cur > f.maxConcurrent {
		f.maxConcurrent = f.cur
	}
	f.mu.Unlock()
}

func (f *fakeEC2) leave() {
	f.mu.Lock()
	f.cur--
	f.mu.Unlock()
}

func (f *fakeEC2) DescribeInstances(_ context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	f.enter()
	defer f.leave()
	f.mu.Lock()
	f.describeCalls++
	delay, derr := f.describeDelay, f.describeErr
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if derr != nil {
		return nil, nil, derr
	}
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, id := range ids {
		if info, ok := f.instances[id]; ok {
			infos = append(infos, info)
		} else {
			missing = append(missing, id)
		}
	}
	return infos, missing, nil
}

func (f *fakeEC2) DescribeVolumes(_ context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	f.enter()
	defer f.leave()
	f.mu.Lock()
	f.describeCalls++
	delay, derr := f.describeDelay, f.describeErr
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if derr != nil {
		return nil, nil, derr
	}
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, id := range ids {
		if info, ok := f.volumes[id]; ok {
			infos = append(infos, info)
		} else {
			missing = append(missing, id)
		}
	}
	return infos, missing, nil
}

func (f *fakeEC2) AddEC2Tags(_ context.Context, resourceID string, tags []pipeline.Tag) error {
	f.enter()
	defer f.leave()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addCalls++
	if f.addErr != nil {
		return f.addErr
	}
	if f.addThrottleLeft > 0 {
		f.addThrottleLeft--
		return throttleError{}
	}
	f.added[resourceID] = append(f.added[resourceID], tags...)
	return nil
}

// fakeRDS is an offline RDSTagger double.
type fakeRDS struct {
	mu            sync.Mutex
	instances     map[string]pipeline.ResourceInfo
	addThrottle   int
	addErr        error
	added         map[string][]pipeline.Tag
	describeCalls int
}

func newFakeRDS() *fakeRDS {
	return &fakeRDS{instances: make(map[string]pipeline.ResourceInfo), added: make(map[string][]pipeline.Tag)}
}

func (f *fakeRDS) DescribeDBInstances(_ context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.describeCalls++
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, id := range ids {
		if info, ok := f.instances[id]; ok {
			infos = append(infos, info)
		} else {
			missing = append(missing, id)
		}
	}
	return infos, missing, nil
}

func (f *fakeRDS) AddRDSTags(_ context.Context, instanceID string, tags []pipeline.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addErr != nil {
		return f.addErr
	}
	if f.addThrottle > 0 {
		f.addThrottle--
		return throttleError{}
	}
	f.added[instanceID] = append(f.added[instanceID], tags...)
	return nil
}

// fakeFactory records the account/region clients are requested for.
type fakeFactory struct {
	mu          sync.Mutex
	ec2         *fakeEC2
	rds         *fakeRDS
	lastAccount string
	lastRegion  string
	calls       int
}

func (f *fakeFactory) EC2(_ context.Context, accountID, region string) (pipeline.EC2Tagger, error) {
	f.mu.Lock()
	f.calls++
	f.lastAccount, f.lastRegion = accountID, region
	f.mu.Unlock()
	return f.ec2, nil
}

func (f *fakeFactory) RDS(_ context.Context, accountID, region string) (pipeline.RDSTagger, error) {
	f.mu.Lock()
	f.calls++
	f.lastAccount, f.lastRegion = accountID, region
	f.mu.Unlock()
	return f.rds, nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

const (
	devAccount  = "111111111111"
	qaAccount   = "222222222222"
	prodAccount = "333333333333"
)

func testConfig() pipeline.Config {
	return pipeline.Config{
		EnvAccountMap: map[string]string{
			devAccount:  "dev",
			qaAccount:   "qa",
			prodAccount: "prod",
		},
		RequiredTags:     []string{"managedby", "createdby"},
		ManagedByDefault: "platform-team",
		DryRun:           false,
		MaxInFlight:      5,
		DedupTTL:         time.Minute,
		MaxRetries:       2,
	}
}

type countingSleeper struct {
	mu    sync.Mutex
	calls int
}

func (s *countingSleeper) Sleep(_ context.Context, _ time.Duration) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return nil
}

func (s *countingSleeper) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func newTestHandler(t *testing.T, cfg pipeline.Config, f *fakeFactory) (*pipeline.Handler, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := pipeline.NewHandler(cfg, f, log)
	h.SetSleeper(func(ctx context.Context, d time.Duration) error { return nil })
	return h, &buf
}

func runInstancesBody(account, region string, ids ...string) string {
	items := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		items = append(items, map[string]string{"instanceId": id})
	}
	detail := map[string]any{
		"eventVersion": "1.09",
		"eventID":      "evt-" + strings.Join(ids, "-"),
		"eventTime":    "2026-01-02T03:04:05Z",
		"eventSource":  "ec2.amazonaws.com",
		"eventName":    "RunInstances",
		"awsRegion":    region,
		"userIdentity": map[string]any{
			"type":      "AssumedRole",
			"arn":       "arn:aws:sts::" + account + ":assumed-role/PlatformDeployer/deploy-session-1",
			"accountId": account,
			"sessionContext": map[string]any{
				"issuer": map[string]any{"arn": "arn:aws:iam::" + account + ":root"},
			},
		},
		"responseElements": map[string]any{
			"instancesSet": map[string]any{"items": items},
		},
	}
	env := map[string]any{
		"version":     "0",
		"id":          "eb-test",
		"detail-type": "AWS API Call via CloudTrail",
		"source":      "aws.ec2",
		"account":     account,
		"detail":      detail,
	}
	b, err := json.Marshal(env)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func createVolumeBody(account, region, volumeID string) string {
	detail := map[string]any{
		"eventVersion": "1.09",
		"eventID":      "evt-" + volumeID,
		"eventTime":    "2026-01-03T10:15:00Z",
		"eventSource":  "ec2.amazonaws.com",
		"eventName":    "CreateVolume",
		"awsRegion":    region,
		"userIdentity": map[string]any{
			"type":      "IAMUser",
			"arn":       "arn:aws:iam::" + account + ":user/alice",
			"accountId": account,
		},
		"responseElements": map[string]any{"volumeId": volumeID},
	}
	env := map[string]any{"version": "0", "id": "eb-test", "detail-type": "AWS API Call via CloudTrail", "source": "aws.ec2", "account": account, "detail": detail}
	b, _ := json.Marshal(env)
	return string(b)
}

func createDBInstanceBody(account, region, dbID string) string {
	detail := map[string]any{
		"eventVersion": "1.09",
		"eventID":      "evt-" + dbID,
		"eventTime":    "2026-01-04T08:29:59Z",
		"eventSource":  "rds.amazonaws.com",
		"eventName":    "CreateDBInstance",
		"awsRegion":    region,
		"userIdentity": map[string]any{
			"type":      "IAMUser",
			"arn":       "arn:aws:iam::" + account + ":user/bob",
			"accountId": account,
		},
		"responseElements": map[string]any{"dBInstanceIdentifier": dbID},
	}
	env := map[string]any{"version": "0", "id": "eb-test", "detail-type": "AWS API Call via CloudTrail", "source": "aws.rds", "account": account, "detail": detail}
	b, _ := json.Marshal(env)
	return string(b)
}

func sqsEvent(msgs ...struct {
	id   string
	body string
}) events.SQSEvent {
	var ev events.SQSEvent
	for _, m := range msgs {
		ev.Records = append(ev.Records, events.SQSMessage{
			MessageId: m.id,
			Body:      m.body,
		})
	}
	return ev
}

func msg(id, body string) struct {
	id   string
	body string
} {
	return struct {
		id   string
		body string
	}{id: id, body: body}
}

func tagsByKey(tags []pipeline.Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		out[t.Key] = t.Value
	}
	return out
}
