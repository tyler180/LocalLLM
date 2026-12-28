package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// ResourceKind distinguishes EC2, EBS and RDS.
type ResourceKind string

const (
	KindEC2    ResourceKind = "ec2"
	KindVolume ResourceKind = "ebs"
	KindRDS    ResourceKind = "rds"
)

// Target is one resource needing tags.
type Target struct {
	Kind    ResourceKind
	ID      string
	Region  string
	Account string
}

// ParsedEvent is the normalized CloudTrail event.
type ParsedEvent struct {
	EventName     string
	SourceAccount string
	Region        string
	CreatedBy     string
	Targets       []Target
	Raw           json.RawMessage
}

// ErrUnsupported is returned for events we deliberately ignore.
var ErrUnsupported = errors.New("unsupported event")

// Parse extracts targets from an EventBridge-wrapped CloudTrail event.
// Input is the SQS message body, which is the EventBridge envelope JSON.
func Parse(body string) (*ParsedEvent, error) {
	var env struct {
		DetailType string          `json:"detail-type"`
		Detail     json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, fmt.Errorf("malformed envelope: %w", err)
	}
	var detail struct {
		EventName         string          `json:"eventName"`
		AWSRegion         string          `json:"awsRegion"`
		UserIdentity      json.RawMessage `json:"userIdentity"`
		RequestParameters json.RawMessage `json:"requestParameters"`
		ResponseElements  json.RawMessage `json:"responseElements"`
	}
	if err := json.Unmarshal(env.Detail, &detail); err != nil {
		return nil, fmt.Errorf("malformed detail: %w", err)
	}
	createdBy, account := deriveCaller(detail.UserIdentity)
	if account == "" {
		return nil, fmt.Errorf("missing caller account")
	}
	var targets []Target
	switch detail.EventName {
	case "RunInstances":
		// responseElements.instancesSet.items[].instanceId
		var resp struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(detail.ResponseElements, &resp); err != nil {
			return nil, fmt.Errorf("RunInstances response: %w", err)
		}
		for _, it := range resp.InstancesSet.Items {
			if it.InstanceID != "" {
				targets = append(targets, Target{Kind: KindEC2, ID: it.InstanceID, Region: detail.AWSRegion, Account: account})
			}
		}
	case "CreateVolume":
		var resp struct {
			VolumeID string `json:"volumeId"`
		}
		if err := json.Unmarshal(detail.ResponseElements, &resp); err != nil {
			return nil, fmt.Errorf("CreateVolume response: %w", err)
		}
		if resp.VolumeID != "" {
			targets = append(targets, Target{Kind: KindVolume, ID: resp.VolumeID, Region: detail.AWSRegion, Account: account})
		}
	case "CreateDBInstance":
		var resp struct {
			DBInstance struct {
				DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
			} `json:"DBInstance"`
		}
		if err := json.Unmarshal(detail.ResponseElements, &resp); err != nil {
			return nil, fmt.Errorf("CreateDBInstance response: %w", err)
		}
		if resp.DBInstance.DBInstanceIdentifier != "" {
			targets = append(targets, Target{Kind: KindRDS, ID: resp.DBInstance.DBInstanceIdentifier, Region: detail.AWSRegion, Account: account})
		}
	default:
		return nil, ErrUnsupported
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("%s: no resource identifiers in responseElements", detail.EventName)
	}
	return &ParsedEvent{EventName: detail.EventName, SourceAccount: account, Region: detail.AWSRegion, CreatedBy: createdBy, Targets: targets, Raw: env.Detail}, nil
}

func deriveCaller(raw json.RawMessage) (createdBy, account string) {
	var ui struct {
		Type           string `json:"type"`
		AccountID      string `json:"accountId"`
		UserName       string `json:"userName"`
		PrincipalID    string `json:"principalId"`
		ARN            string `json:"arn"`
		SessionContext struct {
			SessionIssuer struct {
				ARN string `json:"arn"`
			} `json:"sessionIssuer"`
		} `json:"sessionContext"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &ui) != nil {
		return "", ""
	}
	account = ui.AccountID
	// AssumedRole: session issuer is the role; session name is in principalId ("<role-id>:<session>").
	if ui.Type == "AssumedRole" || strings.Contains(ui.ARN, ":assumed-role/") {
		if idx := strings.LastIndex(ui.PrincipalID, ":"); idx >= 0 && idx+1 < len(ui.PrincipalID) {
			return ui.PrincipalID[idx+1:], account
		}
		if ui.ARN != "" {
			parts := strings.Split(ui.ARN, "/")
			return parts[len(parts)-1], account
		}
		return ui.PrincipalID, account
	}
	if ui.UserName != "" {
		return ui.UserName, account
	}
	if ui.ARN != "" {
		parts := strings.Split(ui.ARN, "/")
		return parts[len(parts)-1], account
	}
	return ui.PrincipalID, account
}

// TagClient is implemented per kind by the AWS layer and by fakes in tests.
type TagClient interface {
	// Existing returns current tags; ok=false means resource not found.
	Existing(ctx context.Context, t Target) (map[string]string, bool, error)
	// Apply sets only missing/invalid required tags (never overwrites valid ones).
	Apply(ctx context.Context, t Target, tags map[string]string) error
}

// IsThrottling reports whether err looks like a throttling error.
func IsThrottling(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "throttl") || strings.Contains(s, "requestlimitexceeded") ||
		strings.Contains(s, "request limit exceeded") || strings.Contains(s, "toomanyrequests") ||
		strings.Contains(s, "provisionedthroughputexceeded")
}

// Retry runs fn up to maxAttempts, backing off only on throttling errors.
func Retry(ctx context.Context, maxAttempts int, fn func() error) error {
	var last error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		last = fn()
		if last == nil || !IsThrottling(last) {
			return last
		}
		if attempt == maxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt*100) * time.Millisecond):
		}
	}
	return last
}

// Result summarises one message.
type Result struct {
	MessageID string
	Outcome   string // applied, dry-run, skipped, duplicate, conflict, not-found, failed, unsupported, malformed
	Detail    string
}

// Processor enforces policy against a TagClient.
type Processor struct {
	Clients             map[ResourceKind]TagClient
	AccountEnvironments map[string]string
	AllowedRoles        map[string]bool
	RoleARNByAccount    map[string]string
	ManagedBy           string
	DryRun              bool
	Logger              *slog.Logger
	MaxAttempts         int
	// Dedup tracks message IDs seen in this process lifetime.
	seen    sync.Mutex
	seenIDs map[string]bool
}

func (p *Processor) Process(ctx context.Context, messageID, body string) Result {
	p.seen.Lock()
	if p.seenIDs == nil {
		p.seenIDs = map[string]bool{}
	}
	if p.seenIDs[messageID] {
		p.seen.Unlock()
		return Result{MessageID: messageID, Outcome: "duplicate"}
	}
	p.seenIDs[messageID] = true
	p.seen.Unlock()

	ev, err := Parse(body)
	if errors.Is(err, ErrUnsupported) {
		return Result{MessageID: messageID, Outcome: "unsupported"}
	}
	if err != nil {
		return Result{MessageID: messageID, Outcome: "malformed", Detail: err.Error()}
	}
	env, ok := p.AccountEnvironments[ev.SourceAccount]
	if !ok {
		return Result{MessageID: messageID, Outcome: "failed", Detail: "unmapped account " + ev.SourceAccount}
	}
	// Validate configured role for this account, if one is configured.
	if arn, ok := p.RoleARNByAccount[ev.SourceAccount]; ok && len(p.AllowedRoles) > 0 && !p.AllowedRoles[arn] {
		return Result{MessageID: messageID, Outcome: "failed", Detail: "role not allowlisted: " + arn}
	}
	// Skip all targets if any is missing a client.
	for _, t := range ev.Targets {
		if _, ok := p.Clients[t.Kind]; !ok {
			return Result{MessageID: messageID, Outcome: "failed", Detail: "no client for kind " + string(t.Kind)}
		}
	}
	var conflicts []string
	applied := 0
	for _, t := range ev.Targets {
		client := p.Clients[t.Kind]
		var existing map[string]string
		var found bool
		err = Retry(ctx, p.attempts(), func() error {
			var e error
			existing, found, e = client.Existing(ctx, t)
			return e
		})
		if err != nil {
			if ctx.Err() != nil {
				return Result{MessageID: messageID, Outcome: "failed", Detail: "cancelled: " + err.Error()}
			}
			return Result{MessageID: messageID, Outcome: "failed", Detail: fmt.Sprintf("%s %s: %v", t.Kind, t.ID, err)}
		}
		if !found {
			return Result{MessageID: messageID, Outcome: "not-found", Detail: t.ID}
		}
		if _, asg := existing["aws:autoscaling:groupName"]; asg {
			continue // Auto Scaling managed: skip.
		}
		toSet := map[string]string{}
		if v, ok := existing["environment"]; ok && v != "" && v != env {
			conflicts = append(conflicts, fmt.Sprintf("%s: existing environment=%s, derived=%s", t.ID, v, env))
		} else if !ok || v == "" {
			toSet["environment"] = env
		}
		if v, ok := existing["managedby"]; !ok || v == "" {
			toSet["managedby"] = p.ManagedBy
		}
		if v, ok := existing["createdby"]; !ok || v == "" {
			toSet["createdby"] = ev.CreatedBy
		}
		if len(toSet) == 0 {
			continue
		}
		if p.DryRun {
			applied++
			continue
		}
		if err := Retry(ctx, p.attempts(), func() error { return client.Apply(ctx, t, toSet) }); err != nil {
			return Result{MessageID: messageID, Outcome: "failed", Detail: fmt.Sprintf("%s %s apply: %v", t.Kind, t.ID, err)}
		}
		applied++
	}
	outcome := "applied"
	if p.DryRun {
		outcome = "dry-run"
	}
	if len(conflicts) > 0 {
		outcome = "conflict"
	}
	// Sort for deterministic logs.
	sort.Strings(conflicts)
	if p.Logger != nil {
		p.Logger.Info("processed", "message_id", messageID, "outcome", outcome, "targets", len(ev.Targets), "applied", applied, "conflicts", strings.Join(conflicts, ";"))
	}
	return Result{MessageID: messageID, Outcome: outcome, Detail: strings.Join(conflicts, "; ")}
}

func (p *Processor) attempts() int {
	if p.MaxAttempts <= 0 {
		return 3
	}
	return p.MaxAttempts
}

// ProcessBatch runs messages with bounded concurrency (max 5), respecting ctx.
func (p *Processor) ProcessBatch(ctx context.Context, msgs []Msg) []Result {
	sem := make(chan struct{}, 5)
	var wg sync.WaitGroup
	results := make([]Result, len(msgs))
	for i, m := range msgs {
		wg.Add(1)
		go func(i int, m Msg) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = Result{MessageID: m.ID, Outcome: "failed", Detail: "cancelled"}
				return
			}
			if err := ctx.Err(); err != nil {
				results[i] = Result{MessageID: m.ID, Outcome: "failed", Detail: "cancelled"}
				return
			}
			results[i] = p.Process(ctx, m.ID, m.Body)
		}(i, m)
	}
	wg.Wait()
	return results
}

type Msg struct {
	ID   string
	Body string
}
