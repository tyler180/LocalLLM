// Package tagger orchestrates the pipeline: parse events, resolve account
// access (cross-account role assumption from an allowlist), reconcile tags,
// and apply them with bounded concurrency and per-resource error reporting.
package tagger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"tagpipeline/internal/events"
	"tagpipeline/internal/policy"
)

// ResourceTagger applies tags to a concrete resource kind.
type ResourceTagger interface {
	// Kind returns the resource kind this tagger handles, e.g. "ec2:instance".
	Kind() string
	// EnsureTags creates any missing tags; it must preserve existing tags
	// and must return a ThrottleError when AWS is throttling.
	EnsureTags(ctx context.Context, account, region, resourceID string, tags map[string]string, dryRun bool) error
}

// ErrMissingResource indicates the resource no longer exists (deleted
// between the API call and tagging). Permanent: no retry will help.
var ErrMissingResource = errors.New("resource not found")

// ErrNotFound is a sentinel for "resource does not exist".
var ErrNotFound = errors.New("not found")

// ThrottleError indicates a retryable AWS throttle.
type ThrottleError struct{ Service string }

func (e *ThrottleError) Error() string { return fmt.Sprintf("%s: request throttled", e.Service) }

// throttleCodes are AWS error codes that mean "retry later".
var throttleCodes = map[string]bool{
	"RequestLimitExceeded":           true,
	"Throttling":                     true,
	"ThrottlingException":            true,
	"ThrottledException":             true,
	"SlowDown":                       true,
	"TooManyRequestsException":       true,
	"TransactionInProgressException": true,
}

// apiError matches any smithy-style API error without importing smithy here.
type apiError interface{ ErrorCode() string }

// IsThrottle reports whether err is a retryable throttle.
func IsThrottle(err error) bool {
	var t *ThrottleError
	if errors.As(err, &t) {
		return true
	}
	var ae apiError
	if errors.As(err, &ae) {
		return throttleCodes[ae.ErrorCode()]
	}
	return false
}

// IsPermanent reports whether an error should not be retried.
func IsPermanent(err error) bool {
	return errors.Is(err, events.ErrMalformed) || errors.Is(err, ErrMissingResource) || errors.Is(err, ErrNotFound)
}

// AccountAccess describes how to reach an account's APIs.
type AccountAccess struct {
	Account string
	Region  string
	// RoleArn is the cross-account role to assume, if any.
	RoleArn string
	// Direct means call the API with the pipeline's own credentials.
	Direct bool
}

// RoleResolver maps (account, region) to credentials/access method.
type RoleResolver interface {
	Resolve(account, region string) (AccountAccess, error)
}

// AllowlistResolver only permits cross-account roles whose ARNs are listed.
type AllowlistResolver struct {
	// PipelineAccount is the account the Lambda itself runs in.
	PipelineAccount string
	// Roles maps account -> role ARN that may be assumed in that account.
	Roles map[string]string
}

// Resolve implements RoleResolver.
func (r *AllowlistResolver) Resolve(account, region string) (AccountAccess, error) {
	if account == "" {
		return AccountAccess{}, fmt.Errorf("%w: empty account", events.ErrMalformed)
	}
	if account == r.PipelineAccount {
		return AccountAccess{Account: account, Region: region, Direct: true}, nil
	}
	roleArn, ok := r.Roles[account]
	if !ok || roleArn == "" {
		return AccountAccess{}, fmt.Errorf("no allowlisted role for account %s", account)
	}
	return AccountAccess{Account: account, Region: region, RoleArn: roleArn}, nil
}

// Options configures the tagger.
type Options struct {
	Policy         policy.Config
	Handlers       map[string]ResourceTagger
	Resolver       RoleResolver
	MaxConcurrency int
	DryRun         bool
	Logger         *slog.Logger
	// MaxRetries for throttle retries within one batch invocation.
	MaxRetries int
	// RetryBaseDelay for exponential backoff.
	RetryBaseDelay time.Duration
}

func (o *Options) withDefaults() {
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewJSONHandler(defaultWriter{}, nil))
	}
	if o.MaxConcurrency <= 0 || o.MaxConcurrency > 5 {
		o.MaxConcurrency = 5
	}
	if o.MaxRetries <= 0 {
		o.MaxRetries = 3
	}
	if o.RetryBaseDelay <= 0 {
		o.RetryBaseDelay = 200 * time.Millisecond
	}
	if o.DryRun {
		o.Policy.DryRun = true
	}
}

type defaultWriter struct{}

func (defaultWriter) Write(p []byte) (int, error) { return len(p), nil }

// ResourceResult is the outcome for one resource in one message.
type ResourceResult struct {
	ResourceID string
	Kind       string
	Applied    map[string]string
	Skipped    bool
	Violations []policy.Violation
	Err        error
	Retried    int
}

// MessageResult is the outcome for one SQS message.
type MessageResult struct {
	MessageID  string
	EventID    string
	EventName  string
	Resources  []ResourceResult
	Violations []policy.Violation
	Err        error
}

// BatchResult is the outcome for one SQS batch.
type BatchResult struct {
	Results   []MessageResult
	FailedIDs []string // message IDs to report as partial batch failures
}

// Tagger is the pipeline entry point.
type Tagger struct{ opts Options }

// New builds a Tagger with validated options.
func New(opts Options) (*Tagger, error) {
	opts.withDefaults()
	if len(opts.Handlers) == 0 {
		return nil, errors.New("no resource handlers configured")
	}
	if opts.Resolver == nil {
		return nil, errors.New("no role resolver configured")
	}
	return &Tagger{opts: opts}, nil
}

// Process handles a batch of SQS messages, enforcing bounded concurrency and
// honoring context cancellation. It returns partial failure message IDs so
// the Lambda function response mapping can redeliver only the failed ones.
func (t *Tagger) Process(ctx context.Context, messages []SQSMessage) BatchResult {
	res := BatchResult{}
	sem := make(chan struct{}, t.opts.MaxConcurrency)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, msg := range messages {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(msg SQSMessage) {
			defer wg.Done()
			defer func() { <-sem }()
			mr := t.processOne(ctx, msg)
			mu.Lock()
			res.Results = append(res.Results, mr)
			if mr.Err != nil {
				res.FailedIDs = append(res.FailedIDs, mr.MessageID)
			}
			mu.Unlock()
		}(msg)
	}
	wg.Wait()
	// deterministic order
	sort.Slice(res.Results, func(i, j int) bool {
		return res.Results[i].MessageID < res.Results[j].MessageID
	})
	return res
}

// SQSMessage is the subset of an SQS record the tagger needs.
type SQSMessage struct {
	MessageID string
	Body      string
}

func (t *Tagger) processOne(ctx context.Context, msg SQSMessage) MessageResult {
	log := t.opts.Logger.With("message_id", msg.MessageID)
	parsed, err := events.FromSQSBody(msg.MessageID, msg.Body)
	if err != nil {
		log.Error("parse failed", "err", err)
		return MessageResult{MessageID: msg.MessageID, Err: err}
	}
	mr := MessageResult{MessageID: msg.MessageID, EventID: parsed.EventID, EventName: parsed.EventName}
	log = log.With("event_id", parsed.EventID, "event_name", parsed.EventName,
		"account", parsed.Account, "region", parsed.Region, "createdby", parsed.CreatedBy)
	ctx = context.WithValue(ctx, loggerKey{}, log)

	if parsed.AsManaged {
		log.Info("skipping managed-service resource", "reason", "aws:autoscaling tag present")
		mr.Resources = []ResourceResult{{Skipped: true, Kind: "managed"}}
		mr.Violations = append(mr.Violations, policy.Violation{Code: "asg_managed",
			Message: "skipped: created by Auto Scaling or other managed service"})
		return mr
	}

	access, err := t.opts.Resolver.Resolve(parsed.Account, parsed.Region)
	if err != nil {
		log.Error("role resolution failed", "err", err)
		mr.Err = err
		return mr
	}
	log = log.With("role_arn", access.RoleArn, "direct", access.Direct)

	for _, r := range parsed.Resources {
		rr := t.tagResource(ctx, log, access, parsed, r)
		mr.Resources = append(mr.Resources, rr)
		mr.Violations = append(mr.Violations, rr.Violations...)
		if rr.Err != nil && mr.Err == nil {
			// Any resource failure fails the message so SQS can redeliver it.
			// Transient (throttle/unexpected) errors are retried in-handler
			// first; permanent errors (e.g. resource deleted) skip in-handler
			// retries and land in the DLQ after redrive attempts are exhausted.
			mr.Err = rr.Err
			if IsPermanent(rr.Err) {
				log.Error("permanent resource failure; message will redrive to DLQ", "err", rr.Err)
			}
		}
	}
	policy.SortViolations(mr.Violations)
	for _, v := range mr.Violations {
		log.Warn("compliance violation", "code", v.Code, "resource", v.ResourceID, "msg", v.Message)
	}
	if len(mr.Violations) > 0 && mr.Err == nil {
		log.Info("resource(s) reported with violations; not retried", "count", len(mr.Violations))
	}
	return mr
}

type loggerKey struct{}

func (t *Tagger) tagResource(ctx context.Context, log *slog.Logger, access AccountAccess, parsed *events.Parsed, r events.Resource) ResourceResult {
	log = log.With("resource_id", r.ID, "kind", r.Kind)
	rr := ResourceResult{ResourceID: r.ID, Kind: r.Kind}
	handler, ok := t.opts.Handlers[r.Kind]
	if !ok {
		rr.Err = fmt.Errorf("no handler for resource kind %q", r.Kind)
		log.Error("missing handler", "err", rr.Err)
		return rr
	}
	desired, err := policy.DesiredTags(t.opts.Policy, parsed.Account, parsed.CreatedBy)
	if err != nil {
		rr.Err = err
		rr.Violations = append(rr.Violations, policy.Violation{ResourceID: r.ID, Kind: r.Kind,
			Code: "unmanaged_account", Message: err.Error()})
		log.Error("desired tag computation failed", "err", err)
		return rr
	}
	// Merge request/response tags already set at creation time with the
	// desired set; conflicts are reported, never silently overwritten.
	merged := map[string]string{}
	for _, t := range append(append([]events.Tag{}, r.RequestTags...), r.ResponseTags...) {
		merged[strings.ToLower(t.Key)] = t.Value
	}
	var violations []policy.Violation
	for k, want := range desired {
		if have, ok := merged[k]; ok && have != want {
			violations = append(violations, policy.Violation{ResourceID: r.ID, Kind: r.Kind,
				Code:    "conflict",
				Message: fmt.Sprintf("tag %s is %q but policy requires %q; preserving existing value", k, have, want)})
			continue
		}
		merged[k] = want
	}
	if len(violations) > 0 {
		log.Warn("tag conflicts detected", "count", len(violations))
	}
	rr.Violations = violations

	// Apply with bounded retry on throttling only.
	delay := t.opts.RetryBaseDelay
	var applyErr error
	for attempt := 0; attempt <= t.opts.MaxRetries; attempt++ {
		if ctx.Err() != nil {
			rr.Err = ctx.Err()
			log.Info("cancelled during tagging", "attempt", attempt)
			return rr
		}
		applyErr = handler.EnsureTags(ctx, access.Account, access.Region, r.ID, merged, t.opts.DryRun)
		if applyErr == nil {
			break
		}
		if IsPermanent(applyErr) {
			log.Error("permanent apply failure", "err", applyErr)
			rr.Err = applyErr
			return rr
		}
		if !IsThrottle(applyErr) {
			log.Error("apply failure", "err", applyErr)
			rr.Err = applyErr
			return rr
		}
		rr.Retried = attempt + 1
		log.Warn("throttled; backing off", "attempt", attempt+1, "delay", delay.String())
		select {
		case <-ctx.Done():
			rr.Err = ctx.Err()
			return rr
		case <-time.After(delay):
		}
		delay *= 2
	}
	if applyErr != nil {
		rr.Err = applyErr
		return rr
	}
	rr.Applied = merged
	if t.opts.DryRun {
		log.Info("dry-run: planned tags", "tags", len(merged))
	} else {
		log.Info("tags applied", "tags", len(merged))
	}
	return rr
}
