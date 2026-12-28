package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const MaxConcurrency = 5

type Kind string

const (
	KindEC2 Kind = "ec2"
	KindEBS Kind = "ebs"
	KindRDS Kind = "rds"
)

type Resource struct {
	Kind Kind
	ID   string
}

type Config struct {
	AccountEnvironments map[string]string `json:"account_environments"`
	RoleAllowlist       map[string]string `json:"role_allowlist"`
	DryRun              bool              `json:"dry_run"`
	// ManagedBy value applied when missing.
	ManagedBy string `json:"managed_by"`
}

func (c Config) managedBy() string {
	if c.ManagedBy == "" {
		return "tag-compliance"
	}
	return c.ManagedBy
}

type Message struct {
	MessageID string
	Body      string
}

// Tagger abstracts AWS tagging APIs (mocked in tests).
type Tagger interface {
	GetTags(ctx context.Context, accountID, region string, r Resource) (map[string]string, error)
	ApplyTags(ctx context.Context, accountID, region string, r Resource, tags map[string]string) error
}

type Result struct {
	Failures []string `json:"batchItemFailures"`
	Applied  int
	Skipped  int
	DryRun   int
}

type Handler struct {
	cfg    Config
	tagger Tagger
	log    *slog.Logger
}

func New(cfg Config, t Tagger, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	if cfg.AccountEnvironments == nil {
		cfg.AccountEnvironments = map[string]string{}
	}
	return &Handler{cfg: cfg, tagger: t, log: log}
}

func (h *Handler) ProcessBatch(ctx context.Context, msgs []Message) Result {
	var res Result
	var mu sync.Mutex
	seen := map[string]struct{}{}
	sem := make(chan struct{}, MaxConcurrency)
	var wg sync.WaitGroup
	for _, m := range msgs {
		wg.Add(1)
		go func(m Message) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				res.Failures = append(res.Failures, m.MessageID)
				mu.Unlock()
				return
			}
			out := h.processOne(ctx, m, seen, &mu)
			mu.Lock()
			switch out.status {
			case "failure":
				res.Failures = append(res.Failures, m.MessageID)
			case "applied":
				res.Applied++
			case "dryrun":
				res.DryRun++
			case "skipped":
				res.Skipped++
			}
			mu.Unlock()
		}(m)
	}
	wg.Wait()
	return res
}

type outcome struct{ status string }

func (h *Handler) processOne(ctx context.Context, m Message, seen map[string]struct{}, mu *sync.Mutex) outcome {
	ev, err := parseEvent(m.Body)
	if err != nil {
		h.log.Error("malformed message", "message_id", m.MessageID, "error", err)
		return outcome{"failure"}
	}
	if ev.EventName != "RunInstances" && ev.EventName != "CreateVolume" && ev.EventName != "CreateDBInstance" {
		h.log.Info("ignored event", "event_name", ev.EventName, "message_id", m.MessageID)
		return outcome{"skipped"}
	}
	if isAutoScalingManaged(ev) {
		h.log.Info("skipping auto-scaling managed resource", "event_name", ev.EventName, "message_id", m.MessageID)
		return outcome{"skipped"}
	}
	accountID := ev.RecipientAccountID
	if accountID == "" && ev.UserIdentity != nil {
		accountID = ev.UserIdentity.AccountID
	}
	if accountID == "" {
		h.log.Error("missing source account", "message_id", m.MessageID)
		return outcome{"failure"}
	}
	env, ok := h.cfg.AccountEnvironments[accountID]
	if !ok || env == "" {
		h.log.Error("account not in environment mapping", "account_id", accountID, "message_id", m.MessageID)
		return outcome{"failure"}
	}
	if env != "dev" && env != "qa" && env != "prod" {
		h.log.Error("invalid environment mapping", "account_id", accountID, "env", env)
		return outcome{"failure"}
	}
	createdBy, err := deriveCreatedBy(ev.UserIdentity)
	if err != nil {
		h.log.Error("cannot derive createdby", "error", err, "message_id", m.MessageID)
		return outcome{"failure"}
	}
	resources := extractResources(ev)
	if len(resources) == 0 {
		h.log.Error("no resources extracted", "event_name", ev.EventName, "message_id", m.MessageID)
		return outcome{"failure"}
	}
	// Role allowlist: if cross-account handling configured, the source
	// account must be allowlisted. Same-account events are allowed when
	// the allowlist is empty (single-account test mode).
	if len(h.cfg.RoleAllowlist) > 0 {
		if _, ok := h.cfg.RoleAllowlist[accountID]; !ok {
			h.log.Error("source account not in role allowlist", "account_id", accountID, "message_id", m.MessageID)
			return outcome{"failure"}
		}
	}
	for _, r := range resources {
		key := ev.EventID + "|" + string(r.Kind) + "|" + r.ID
		mu.Lock()
		if _, dup := seen[key]; dup {
			mu.Unlock()
			h.log.Info("duplicate delivery skipped", "resource", r.ID, "event_id", ev.EventID)
			continue
		}
		seen[key] = struct{}{}
		mu.Unlock()
		if err := h.tagResource(ctx, accountID, ev.AWSRegion, r, env, createdBy); err != nil {
			h.log.Error("tagging failed", "resource", r.ID, "kind", r.Kind, "error", err, "message_id", m.MessageID)
			return outcome{"failure"}
		}
	}
	if h.cfg.DryRun {
		return outcome{"dryrun"}
	}
	return outcome{"applied"}
}

func (h *Handler) tagResource(ctx context.Context, accountID, region string, r Resource, env, createdBy string) error {
	existing, err := retryThrottled(ctx, func() (map[string]string, error) {
		return h.tagger.GetTags(ctx, accountID, region, r)
	})
	if err != nil {
		return err
	}
	desired := map[string]string{
		"environment": env,
		"managedby":   h.cfg.managedBy(),
		"createdby":   createdBy,
	}
	toApply := map[string]string{}
	var conflicts []string
	for k, v := range desired {
		if cur, ok := existing[k]; ok {
			if cur != v {
				conflicts = append(conflicts, fmt.Sprintf("%s: existing=%q desired=%q", k, cur, v))
			}
			continue // preserve existing valid tags
		}
		toApply[k] = v
	}
	if len(conflicts) > 0 {
		h.log.Warn("tag conflict, preserving existing", "resource", r.ID, "kind", r.Kind, "conflicts", strings.Join(conflicts, "; "))
	}
	if len(toApply) == 0 {
		h.log.Info("tags already compliant", "resource", r.ID, "kind", r.Kind)
		return nil
	}
	if h.cfg.DryRun {
		h.log.Info("dry-run would apply tags", "resource", r.ID, "kind", r.Kind, "tags", toApply, "dry_run", true)
		return nil
	}
	return retryThrottledVoid(ctx, func() error {
		return h.tagger.ApplyTags(ctx, accountID, region, r, toApply)
	})
}

func isThrottling(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "Throttling") || strings.Contains(s, "RequestLimitExceeded") ||
		strings.Contains(s, "TooManyRequests") || strings.Contains(s, "Throttled")
}

func retryThrottled(ctx context.Context, fn func() (map[string]string, error)) (map[string]string, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		v, err := fn()
		if err == nil || !isThrottling(err) {
			return v, err
		}
		last = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(100<<attempt) * time.Millisecond):
		}
	}
	return nil, last
}

func retryThrottledVoid(ctx context.Context, fn func() error) error {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(); err == nil || !isThrottling(err) {
			return err
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(100<<attempt) * time.Millisecond):
		}
	}
	return last
}

// --- Event parsing ---

type userIdentity struct {
	Type           string `json:"type"`
	AccountID      string `json:"accountId"`
	ARN            string `json:"arn"`
	UserName       string `json:"userName"`
	PrincipalID    string `json:"principalId"`
	SessionContext *struct {
		SessionName string `json:"sessionName"`
	} `json:"sessionContext"`
}

type cloudTrailEvent struct {
	EventName          string          `json:"eventName"`
	EventID            string          `json:"eventID"`
	AWSRegion          string          `json:"awsRegion"`
	RecipientAccountID string          `json:"recipientAccountId"`
	UserIdentity       *userIdentity   `json:"userIdentity"`
	RequestParameters  json.RawMessage `json:"requestParameters"`
	ResponseElements   json.RawMessage `json:"responseElements"`
	raw                string
}

type envelope struct {
	Detail cloudTrailEvent `json:"detail"`
}

func parseEvent(body string) (*cloudTrailEvent, error) {
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, fmt.Errorf("unmarshal envelope: %w", err)
	}
	if env.Detail.EventName == "" {
		return nil, errors.New("missing detail.eventName")
	}
	env.Detail.raw = body
	return &env.Detail, nil
}

func isAutoScalingManaged(ev *cloudTrailEvent) bool {
	// CloudTrail RunInstances via Auto Scaling carries AutoScalingGroup info
	// in request/response; heuristic documented in README.
	return strings.Contains(string(ev.RequestParameters), "AutoScalingGroup") ||
		strings.Contains(string(ev.ResponseElements), "AutoScalingGroup")
}

func extractResources(ev *cloudTrailEvent) []Resource {
	switch ev.EventName {
	case "RunInstances":
		var resp struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(ev.ResponseElements, &resp); err != nil {
			return nil
		}
		var out []Resource
		for _, it := range resp.InstancesSet.Items {
			if it.InstanceID != "" {
				out = append(out, Resource{Kind: KindEC2, ID: it.InstanceID})
			}
		}
		return out
	case "CreateVolume":
		var resp struct {
			VolumeID string `json:"volumeId"`
		}
		if err := json.Unmarshal(ev.ResponseElements, &resp); err != nil || resp.VolumeID == "" {
			return nil
		}
		return []Resource{{Kind: KindEBS, ID: resp.VolumeID}}
	case "CreateDBInstance":
		var resp struct {
			DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
		}
		if err := json.Unmarshal(ev.ResponseElements, &resp); err != nil || resp.DBInstanceIdentifier == "" {
			return nil
		}
		return []Resource{{Kind: KindRDS, ID: resp.DBInstanceIdentifier}}
	}
	return nil
}

func deriveCreatedBy(ui *userIdentity) (string, error) {
	if ui == nil {
		return "", errors.New("missing userIdentity")
	}
	switch ui.Type {
	case "AssumedRole":
		if ui.SessionContext != nil && ui.SessionContext.SessionName != "" {
			return ui.SessionContext.SessionName, nil
		}
		if ui.ARN != "" {
			parts := strings.Split(ui.ARN, "/")
			if len(parts) >= 2 {
				return parts[len(parts)-2] + "/" + parts[len(parts)-1], nil
			}
			return ui.ARN, nil
		}
		if ui.PrincipalID != "" {
			return ui.PrincipalID, nil
		}
	case "IAMUser":
		if ui.UserName != "" {
			return ui.UserName, nil
		}
		if ui.ARN != "" {
			return ui.ARN, nil
		}
	case "Root":
		return "root", nil
	case "AWSService":
		if ui.ARN != "" {
			return ui.ARN, nil
		}
	}
	return "", fmt.Errorf("cannot derive createdby from userIdentity type %q", ui.Type)
}
