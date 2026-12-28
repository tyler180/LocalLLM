package tagging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"
)

// Config is the environment/account policy. Account IDs map to environments;
// role ARNs are the only cross-account roles the Lambda may assume.
type Config struct {
	AccountEnvironments map[string]string `json:"account_environments"`
	RoleARNs            map[string]string `json:"role_arns"`
	ManagedBy           string            `json:"managed_by"`
	DryRun              bool              `json:"dry_run"`
	MaxConcurrency      int               `json:"max_concurrency"`
	MaxRetries          int               `json:"max_retries"`
}

// ResourceClient abstracts EC2/EBS/RDS tagging for one account+region.
// Real implementations live in internal/client; tests use fakes.
type ResourceClient interface {
	// GetTags returns existing tags; notFound=true when the resource is gone.
	GetTags(ctx context.Context, kind, id string) (map[string]string, bool, error)
	// ApplyTags sets the given tags (create-or-replace for these keys only).
	ApplyTags(ctx context.Context, kind, id string, tags map[string]string) error
}

// ClientFactory returns a client for an account/region. Implementations must
// refuse accounts whose role ARN is not in cfg.RoleARNs.
type ClientFactory func(ctx context.Context, account, region string) (ResourceClient, error)

type ResourceKind string

const (
	KindInstance ResourceKind = "instance"
	KindVolume   ResourceKind = "volume"
	KindDB       ResourceKind = "dbinstance"
)

type Target struct {
	Kind ResourceKind
	ID   string
}

type cloudTrailEvent struct {
	EventID          string          `json:"eventID"`
	EventName        string          `json:"eventName"`
	AWSRegion        string          `json:"awsRegion"`
	Source           string          `json:"source"`
	UserIdentity     json.RawMessage `json:"userIdentity"`
	RequestParams    json.RawMessage `json:"requestParameters"`
	ResponseElements json.RawMessage `json:"responseElements"`
	// EventBridge wraps CloudTrail in "detail"; SQS body may be the envelope
	// or the bare CloudTrail event.
}

type envelope struct {
	Detail json.RawMessage `json:"detail"`
	Body   json.RawMessage `json:"Body"`
}

// ParseEvent extracts targets, account, region and createdby from one SQS body.
func ParseEvent(body []byte) (targets []Target, account, region, createdBy string, err error) {
	var env envelope
	if json.Unmarshal(body, &env) == nil && len(env.Detail) > 0 {
		body = env.Detail
	}
	var ev cloudTrailEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, "", "", "", fmt.Errorf("malformed cloudtrail event: %w", err)
	}
	// Account is carried in userIdentity.accountId and/or detail. Fall back
	// to the ARN of the caller.
	var ui struct {
		AccountID      string `json:"accountId"`
		Type           string `json:"type"`
		PrincipalID    string `json:"principalId"`
		ARN            string `json:"arn"`
		SessionContext *struct {
			SessionIssuer *struct {
				UserName string `json:"userName"`
			} `json:"sessionIssuer"`
		} `json:"sessionContext"`
	}
	if len(ev.UserIdentity) > 0 {
		_ = json.Unmarshal(ev.UserIdentity, &ui)
	}
	account = ui.AccountID
	if account == "" && ui.ARN != "" {
		parts := strings.Split(ui.ARN, ":")
		if len(parts) >= 5 {
			account = parts[4]
		}
	}
	region = ev.AWSRegion
	createdBy = deriveCreatedBy(ui, account)

	switch {
	case ev.Source == "ec2.amazonaws.com" && ev.EventName == "RunInstances":
		var resp struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(ev.ResponseElements, &resp); err != nil {
			return nil, "", "", "", err
		}
		for _, it := range resp.InstancesSet.Items {
			if it.InstanceID != "" {
				targets = append(targets, Target{Kind: KindInstance, ID: it.InstanceID})
			}
		}
		if ui.Type == "AWSService" && strings.Contains(ui.PrincipalID, "autoscaling") {
			return nil, account, region, createdBy, errAutoScaling
		}
	case ev.Source == "ec2.amazonaws.com" && ev.EventName == "CreateVolume":
		var resp struct {
			VolumeID string `json:"volumeId"`
		}
		if err := json.Unmarshal(ev.ResponseElements, &resp); err == nil && resp.VolumeID != "" {
			targets = append(targets, Target{Kind: KindVolume, ID: resp.VolumeID})
		}
	case ev.Source == "rds.amazonaws.com" && ev.EventName == "CreateDBInstance":
		var resp struct {
			DBInstance struct {
				DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
				DBInstanceArn        string `json:"DBInstanceArn"`
			} `json:"DBInstance"`
			// Some deliveries carry the identifier at the top level.
			DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
		}
		if err := json.Unmarshal(ev.ResponseElements, &resp); err == nil {
			id := resp.DBInstance.DBInstanceIdentifier
			if id == "" {
				id = resp.DBInstanceIdentifier
			}
			if id == "" {
				id = resp.DBInstance.DBInstanceArn
			}
			if id != "" {
				targets = append(targets, Target{Kind: KindDB, ID: id})
			}
		}
	default:
		return nil, account, region, createdBy, fmt.Errorf("unsupported event %s %s", ev.Source, ev.EventName)
	}
	if len(targets) == 0 {
		return nil, account, region, createdBy, fmt.Errorf("no resource identifiers in %s response", ev.EventName)
	}
	return targets, account, region, createdBy, nil
}

var errAutoScaling = errors.New("autoscaling-managed instance; skipping")

func deriveCreatedBy(ui struct {
	AccountID      string `json:"accountId"`
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	ARN            string `json:"arn"`
	SessionContext *struct {
		SessionIssuer *struct {
			UserName string `json:"userName"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}, account string) string {
	if ui.SessionContext != nil && ui.SessionContext.SessionIssuer != nil && ui.SessionContext.SessionIssuer.UserName != "" {
		return ui.SessionContext.SessionIssuer.UserName
	}
	if ui.PrincipalID != "" {
		// Assumed-role principalIds look like "AROA123:session-name".
		if i := strings.Index(ui.PrincipalID, ":"); i >= 0 {
			return ui.PrincipalID[:i]
		}
		return ui.PrincipalID
	}
	if ui.ARN != "" {
		if i := strings.Index(ui.ARN, "/"); i >= 0 {
			return ui.ARN[i+1:]
		}
	}
	return account
}

func isThrottling(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Throttling") || strings.Contains(msg, "RequestLimitExceeded") ||
		strings.Contains(msg, "TooManyRequests") || strings.Contains(msg, "ServiceUnavailable")
}

// Processor handles one SQS batch, bounded concurrency, per-message outcomes.
type Processor struct {
	cfg     Config
	factory ClientFactory
	log     *slog.Logger
	seen    sync.Map // eventID -> struct{} (in-flight or done)
	locks   sync.Map // eventID -> *sync.Mutex
	rand    *rand.Rand
	randMu  sync.Mutex
}

func NewProcessor(cfg Config, factory ClientFactory, log *slog.Logger) *Processor {
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = 5
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 3
	}
	if log == nil {
		log = slog.Default()
	}
	return &Processor{cfg: cfg, factory: factory, log: log, rand: rand.New(rand.NewSource(time.Now().UnixNano()))}
}

// Message is one SQS record.
type Message struct {
	MessageID string
	Body      string
}

// Result reports the message ID and whether it failed (for batch-item-failure).
type Result struct {
	MessageID string
	Err       error
}

func (p *Processor) ProcessBatch(ctx context.Context, msgs []Message) []Result {
	sem := make(chan struct{}, p.cfg.MaxConcurrency)
	results := make([]Result, len(msgs))
	var wg sync.WaitGroup
	for i, m := range msgs {
		wg.Add(1)
		go func(i int, m Message) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = Result{m.MessageID, ctx.Err()}
				return
			}
			if err := ctx.Err(); err != nil {
				results[i] = Result{m.MessageID, err}
				return
			}
			results[i] = Result{MessageID: m.MessageID, Err: p.processOne(ctx, m)}
		}(i, m)
	}
	wg.Wait()
	return results
}

func (p *Processor) processOne(ctx context.Context, m Message) error {
	targets, account, region, createdBy, err := ParseEvent([]byte(m.Body))
	if err != nil {
		if errors.Is(err, errAutoScaling) {
			p.log.Info("skip autoscaling-managed", "message_id", m.MessageID, "account", account, "region", region)
			return nil
		}
		p.log.Warn("unparseable or unsupported event", "message_id", m.MessageID, "error", err)
		return err
	}
	if account == "" || region == "" {
		return fmt.Errorf("event missing account or region")
	}
	env, ok := p.cfg.AccountEnvironments[account]
	if !ok {
		p.log.Warn("account not in environment mapping", "account", account, "region", region)
		return fmt.Errorf("account %s not in environment mapping", account)
	}
	roleARN, ok := p.cfg.RoleARNs[account]
	if !ok {
		return fmt.Errorf("no allowlisted role for account %s", account)
	}
	_ = roleARN // factory re-validates against its own allowlist; fail closed there too.
	client, err := p.factory(ctx, account, region)
	if err != nil {
		return err
	}
	// Duplicate delivery: only the first concurrent handler for an event
	// processes; later ones wait on the per-event mutex and then see `seen`.
	for _, t := range targets {
		key := account + "/" + region + "/" + string(t.Kind) + "/" + t.ID + "/" + createdBy + "/" + env
		if err := p.processTarget(ctx, client, t, account, region, env, createdBy, key, m.MessageID); err != nil {
			return err
		}
	}
	return nil
}

func (p *Processor) processTarget(ctx context.Context, client ResourceClient, t Target, account, region, env, createdBy, dedupKey, msgID string) error {
	muIface, _ := p.locks.LoadOrStore(dedupKey, &sync.Mutex{})
	mu := muIface.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if _, done := p.seen.Load(dedupKey); done {
		p.log.Info("duplicate delivery skipped", "kind", t.Kind, "id", t.ID, "account", account)
		return nil
	}
	var existing map[string]string
	var notFound bool
	err := p.retry(ctx, "get_tags", func() error {
		var e error
		existing, notFound, e = client.GetTags(ctx, string(t.Kind), t.ID)
		return e
	})
	if err != nil {
		return err
	}
	if notFound {
		p.log.Warn("resource not found", "kind", t.Kind, "id", t.ID, "account", account, "region", region)
		return fmt.Errorf("resource %s %s not found", t.Kind, t.ID)
	}
	// Build desired tags, preserving existing non-empty values.
	desired := map[string]string{}
	if v := existing["environment"]; v != "" {
		if v != env {
			p.log.Warn("environment conflict; preserving existing", "kind", t.Kind, "id", t.ID,
				"existing", v, "mapped", env, "account", account)
		}
		desired["environment"] = v
	} else {
		desired["environment"] = env
	}
	if v := existing["managedby"]; v != "" {
		desired["managedby"] = v
	} else if p.cfg.ManagedBy != "" {
		desired["managedby"] = p.cfg.ManagedBy
	}
	if v := existing["createdby"]; v != "" {
		desired["createdby"] = v
	} else if createdBy != "" {
		desired["createdby"] = createdBy
	}
	if len(desired) == 0 {
		return nil
	}
	// ASG-managed instances are detected via the aws:autoscaling tag too.
	if t.Kind == KindInstance {
		if _, asg := existing["aws:autoscaling:groupName"]; asg {
			p.log.Info("skip autoscaling-managed", "id", t.ID)
			return nil
		}
	}
	if p.cfg.DryRun {
		p.log.Info("dry-run: would apply tags", "kind", t.Kind, "id", t.ID, "account", account,
			"region", region, "tags", desired)
		p.seen.Store(dedupKey, struct{}{})
		return nil
	}
	if err := p.retry(ctx, "apply_tags", func() error {
		return client.ApplyTags(ctx, string(t.Kind), t.ID, desired)
	}); err != nil {
		return err
	}
	p.log.Info("tags applied", "kind", t.Kind, "id", t.ID, "account", account, "region", region, "tags", desired)
	p.seen.Store(dedupKey, struct{}{})
	return nil
}

// retry runs fn with exponential backoff + jitter, only on throttling errors.
func (p *Processor) retry(ctx context.Context, op string, fn func() error) error {
	var err error
	for attempt := 0; attempt <= p.cfg.MaxRetries; attempt++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		err = fn()
		if err == nil || !isThrottling(err) {
			return err
		}
		if attempt == p.cfg.MaxRetries {
			break
		}
		delay := time.Duration(100<<attempt) * time.Millisecond
		p.randMu.Lock()
		delay += time.Duration(p.rand.Int63n(int64(delay / 2)))
		p.randMu.Unlock()
		p.log.Warn("throttled; backing off", "op", op, "attempt", attempt+1, "delay", delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}
