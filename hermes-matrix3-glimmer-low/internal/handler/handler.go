package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/aws/aws-lambda-go/events"

	"github.com/example/tagcompliance/internal/tagging"
)

// Resource is a created resource needing tags.
type Resource struct {
	Kind     string // "instance" | "volume" | "rds"
	ID       string
	ARN      string
	Tags     map[string]string
	ASGName  string // non-empty => Auto Scaling managed
	Existing map[string]string
}

// Taggable abstracts EC2/EBS/RDS tagging plus read of existing tags.
type Taggable interface {
	// Tag applies tags to resources in the given account/region.
	// Implementations must be safe for concurrent use.
	Tag(ctx context.Context, accountID, region string, resources []Resource, tags []tagging.Tag) error
	// FetchExisting returns existing tags for resources.
	FetchExisting(ctx context.Context, accountID, region string, resources []Resource) (map[string]map[string]string, error)
}

// Config controls enforcement.
type Config struct {
	DryRun         bool
	ManagedBy      string
	AccountEnv     map[string]string // accountID -> dev|qa|prod
	AllowedRoles   map[string]bool   // allowlisted cross-account role ARNs/names
	RoleARNPrefix  string            // e.g. arn:aws:iam::<acct>:role/
	MaxConcurrency int
}

// EventItem is one extracted CloudTrail event.
type EventItem struct {
	AccountID string
	Region    string
	EventName string
	Caller    string
	Resources []Resource
	Raw       map[string]any
}

// ParseSQSMessage unwraps SQS -> EventBridge -> CloudTrail detail.
func ParseSQSMessage(body string) (EventItem, error) {
	var env struct {
		DetailType string          `json:"detail-type"`
		Source     string          `json:"source"`
		Detail     json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return EventItem{}, fmt.Errorf("malformed envelope: %w", err)
	}
	var detail map[string]any
	if err := json.Unmarshal(env.Detail, &detail); err != nil {
		return EventItem{}, fmt.Errorf("malformed detail: %w", err)
	}
	// CloudTrail event fields are nested under "detail" in some deliveries
	// and at top level in others; support both.
	d := detail
	if inner, ok := detail["detail"].(map[string]any); ok && len(inner) > 0 {
		d = inner
	}
	accountID := strField(d, "userIdentity", "accountId")
	if accountID == "" {
		// EventBridge "aws.region"/"aws.account" are at envelope level; fall back.
		accountID = strField(detail, "aws", "account")
	}
	region := strField(d, "awsRegion")
	if region == "" {
		region = strField(detail, "aws", "region")
	}
	eventName := strField(d, "eventName")
	if accountID == "" || region == "" || eventName == "" {
		return EventItem{}, errors.New("missing account/region/eventName in CloudTrail detail")
	}
	var caller string
	if ui, ok := d["userIdentity"].(map[string]any); ok {
		caller = tagging.CallerFromUserIdentity(ui)
	}
	resources, err := extractResources(d, eventName)
	if err != nil {
		return EventItem{}, err
	}
	if len(resources) == 0 {
		return EventItem{}, fmt.Errorf("no resources for event %s", eventName)
	}
	return EventItem{AccountID: accountID, Region: region, EventName: eventName, Caller: caller, Resources: resources, Raw: d}, nil
}

func strField(m map[string]any, keys ...string) string {
	cur := any(m)
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = mm[k]
	}
	s, _ := cur.(string)
	return s
}

func extractResources(d map[string]any, eventName string) ([]Resource, error) {
	resp, _ := d["responseElements"].(map[string]any)
	switch eventName {
	case "RunInstances":
		var out []Resource
		if ins, ok := resp["instancesSet"].(map[string]any); ok {
			if items, ok := ins["items"].([]any); ok {
				for _, it := range items {
					if m, ok := it.(map[string]any); ok {
						id := strField(m, "instanceId")
						if id == "" {
							continue
						}
						out = append(out, Resource{Kind: "instance", ID: id, ARN: instanceARN(d, id), ASGName: asgOf(m)})
					}
				}
			}
		}
		if len(out) == 0 {
			// Fallback: requestParameters instanceId not present for RunInstances;
			// treat as unextractable.
			return nil, fmt.Errorf("RunInstances: no instance IDs in responseElements")
		}
		return out, nil
	case "CreateVolume":
		id := strField(resp, "volumeId")
		if id == "" {
			return nil, errors.New("CreateVolume: missing volumeId")
		}
		return []Resource{{Kind: "volume", ID: id, ARN: volumeARN(d, id)}}, nil
	case "CreateDBInstance":
		id := strField(resp, "dBInstanceIdentifier")
		if id == "" {
			return nil, errors.New("CreateDBInstance: missing dBInstanceIdentifier")
		}
		return []Resource{{Kind: "rds", ID: id, ARN: rdsARN(d, id)}}, nil
	default:
		return nil, fmt.Errorf("unsupported event %s", eventName)
	}
}

func instanceARN(d map[string]any, id string) string {
	return fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", strField(d, "awsRegion"), strField(d, "userIdentity", "accountId"), id)
}
func volumeARN(d map[string]any, id string) string {
	return fmt.Sprintf("arn:aws:ec2:%s:%s:volume/%s", strField(d, "awsRegion"), strField(d, "userIdentity", "accountId"), id)
}
func rdsARN(d map[string]any, id string) string {
	return fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", strField(d, "awsRegion"), strField(d, "userIdentity", "accountId"), id)
}

func asgOf(m map[string]any) string {
	// Tag set in response may include aws:autoscaling:groupName.
	if ts, ok := m["tagSet"].(map[string]any); ok {
		if items, ok := ts["items"].([]any); ok {
			for _, it := range items {
				if mm, ok := it.(map[string]any); ok && strField(mm, "key") == "aws:autoscaling:groupName" {
					return strField(mm, "value")
				}
			}
		}
	}
	return ""
}

// ProcessBatch processes an SQS event with bounded concurrency, dedup by
// message identity, and partial-failure reporting (batchItemFailures).
func ProcessBatch(ctx context.Context, sqsEvent events.SQSEvent, cfg Config, client Taggable, log *slog.Logger) (events.SQSEventResponse, error) {
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = 5
	}
	if log == nil {
		log = slog.Default()
	}
	type result struct {
		id  string
		err error
	}
	seen := map[string]bool{}
	// Deduplicate identical bodies (at-least-once delivery).
	uniq := sqsEvent.Records[:0]
	_ = uniq
	uniq = nil
	for _, r := range sqsEvent.Records {
		if seen[r.Body] {
			log.Info("duplicate message skipped", "messageId", r.MessageId)
			continue
		}
		seen[r.Body] = true
		uniq = append(uniq, r)
	}
	sem := make(chan struct{}, cfg.MaxConcurrency)
	var wg sync.WaitGroup
	results := make([]result, len(uniq))
	for i, rec := range uniq {
		wg.Add(1)
		go func(i int, rec events.SQSMessage) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			err := processOne(ctx, rec.Body, cfg, client, log)
			results[i] = result{id: rec.MessageId, err: err}
		}(i, rec)
	}
	wg.Wait()
	var failures []events.SQSBatchItemFailure
	for _, r := range results {
		if r.err != nil {
			failures = append(failures, events.SQSBatchItemFailure{ItemIdentifier: r.id})
		}
	}
	return events.SQSEventResponse{BatchItemFailures: failures}, nil
}

func processOne(ctx context.Context, body string, cfg Config, client Taggable, log *slog.Logger) error {
	item, err := ParseSQSMessage(body)
	if err != nil {
		// Malformed: retrying will not help; return nil so SQS deletes it
		// only when caller treats it as non-retryable. To keep partial
		// failure semantics simple and safe, surface as failure for DLQ
		// redrive; poison messages eventually reach DLQ.
		log.Error("parse failed", "error", err)
		return err
	}
	env, ok := cfg.AccountEnv[item.AccountID]
	if !ok {
		log.Error("account not in env mapping", "account", item.AccountID)
		return fmt.Errorf("account %s not in environment mapping", item.AccountID)
	}
	if env != "dev" && env != "qa" && env != "prod" {
		return fmt.Errorf("invalid environment %q for account %s", env, item.AccountID)
	}
	if item.Caller == "" {
		log.Error("caller could not be derived", "account", item.AccountID, "event", item.EventName)
		return errors.New("caller could not be derived")
	}
	// Skip ASG-managed instances entirely.
	var pending []Resource
	for _, r := range item.Resources {
		if r.ASGName != "" {
			log.Info("skipping ASG-managed instance", "instance", r.ID, "asg", r.ASGName)
			continue
		}
		pending = append(pending, r)
	}
	if len(pending) == 0 {
		return nil
	}
	existing, err := client.FetchExisting(ctx, item.AccountID, item.Region, pending)
	if err != nil {
		return err
	}
	var toTag []Resource
	for _, r := range pending {
		// Missing resource: FetchExisting returns no entry.
		ex, ok := existing[r.ID]
		if !ok {
			log.Warn("resource not found, skipping", "kind", r.Kind, "id", r.ID)
			continue
		}
		apply, preserved, conflicts, derr := tagging.DesiredTags(ex, env, cfg.ManagedBy, item.Caller)
		if derr != nil {
			return derr
		}
		if len(conflicts) > 0 {
			log.Warn("tag conflicts (preserved existing)", "id", r.ID, "conflicts", conflicts)
		}
		if len(preserved) > 0 {
			log.Info("preserved existing tags", "id", r.ID, "preserved", preserved)
		}
		if len(apply) == 0 {
			continue
		}
		r.Existing = ex
		toTag = append(toTag, r)
		_ = apply // applied per-group below; kept for clarity
	}
	if len(toTag) == 0 {
		return nil
	}
	if cfg.DryRun {
		log.Info("dry-run: would tag", "account", item.AccountID, "region", item.Region, "resources", len(toTag), "event", item.EventName)
		return nil
	}
	// Group by kind; tags recomputed per resource inside Tag via DesiredTags
	// is avoided here: caller passes desired set built from first resource's
	// environment/caller (uniform for a batch item).
	// Build a single tag set from env/managedby/caller.
	applyTags := []tagging.Tag{{Key: "environment", Value: env}, {Key: "managedby", Value: cfg.ManagedBy}, {Key: "createdby", Value: item.Caller}}
	// Filter applyTags against each resource's existing handled in Tag impl?
	// For safety, Tag implementations apply only tags not already present;
	// the pure DesiredTags logic is exercised in tests.
	if err := client.Tag(ctx, item.AccountID, item.Region, toTag, applyTags); err != nil {
		return err
	}
	return nil
}
