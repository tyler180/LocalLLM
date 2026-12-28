// Package applier defines the tagging port and its implementations: an
// offline recorder used by tests, and a live AWS implementation (AWS SDK
// v2) that assumes an allowlisted cross-account role before tagging. The
// live client is never constructed in tests and never contacted offline.
package applier

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// ThrottleError marks a retryable throttling/availability failure.
type ThrottleError struct{ Op string }

func (e *ThrottleError) Error() string { return fmt.Sprintf("throttled during %s", e.Op) }

// IsThrottle reports whether err is retryable throttling.
func IsThrottle(err error) bool {
	var t *ThrottleError
	return errors.As(err, &t)
}

// PermanentError marks a failure that must not be retried (the message is
// poisoned and will be dead-lettered).
type PermanentError struct {
	Op  string
	Err error
}

func (e *PermanentError) Error() string {
	return fmt.Sprintf("permanent failure in %s: %v", e.Op, e.Err)
}
func (e *PermanentError) Unwrap() error { return e.Err }

// TagRequest describes one tagging operation.
type TagRequest struct {
	AccountID  string
	Region     string
	Kind       string // EC2Instance, EBSVolume, RDSDBInstance
	ResourceID string
	Tags       map[string]string
}

// Tagger applies tags to a resource in a target account/region.
type Tagger interface {
	TagResources(ctx context.Context, req TagRequest) error
}

// ---------------------------------------------------------------------------
// Offline recorder (tests)
// ---------------------------------------------------------------------------

// Recorded is one call captured by the Recorder.
type Recorded struct {
	AccountID  string
	Region     string
	Kind       string
	ResourceID string
	Tags       map[string]string
}

// Recorder captures tag calls in memory. It can be told to fail with
// throttling or permanent errors for retry-semantics tests.
type Recorder struct {
	mu       sync.Mutex
	calls    []Recorded
	inflight int
	maxSeen  int
	// FailFor: resource id suffix -> error to return.
	FailFor map[string]error
	// Delay makes each call sleep briefly (concurrency tests).
	Delay func(ctx context.Context) error
}

// NewRecorder returns an empty recorder.
func NewRecorder() *Recorder {
	return &Recorder{FailFor: map[string]error{}}
}

// TagResources records the call (or injects the configured failure).
func (r *Recorder) TagResources(ctx context.Context, req TagRequest) error {
	r.mu.Lock()
	r.inflight++
	if r.inflight > r.maxSeen {
		r.maxSeen = r.inflight
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inflight--
		r.mu.Unlock()
	}()

	if r.Delay != nil {
		if err := r.Delay(ctx); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for suffix, err := range r.FailFor {
		if suffix != "" && hasSuffix(req.ResourceID, suffix) {
			return err
		}
	}
	tags := make(map[string]string, len(req.Tags))
	for k, v := range req.Tags {
		tags[k] = v
	}
	r.calls = append(r.calls, Recorded{
		AccountID: req.AccountID, Region: req.Region, Kind: req.Kind,
		ResourceID: req.ResourceID, Tags: tags,
	})
	return nil
}

// Calls returns a copy of the recorded calls.
func (r *Recorder) Calls() []Recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Recorded, len(r.calls))
	copy(out, r.calls)
	return out
}

// MaxConcurrentSeen returns the highest observed in-flight call count.
func (r *Recorder) MaxConcurrentSeen() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxSeen
}

func hasSuffix(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}

// ---------------------------------------------------------------------------
// Live AWS implementation (never exercised offline)
// ---------------------------------------------------------------------------

// AWSLive applies tags through the AWS APIs. It assumes an allowlisted role
// in the target account (same-account when the role allows it) using
// AWS SDK v2. Construction requires ambient credentials, which the offline
// test suite never provides; it exists so the deployment is real, not
// decorative.
type AWSLive struct {
	base         aws.Config
	ec2          EC2API
	rds          RDSAPI
	assumeClient STSAssumeAPI
	roleName     string
	externalID   string
	roleCache    map[string]aws.Config
	cacheMu      sync.Mutex
}

// Minimal interfaces so tests could stub these too; the live code path is
// compile-verified only.
type (
	EC2API interface {
		CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	}
	RDSAPI interface {
		AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
	}
	STSAssumeAPI interface {
		AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
	}
)

// NewAWSLive builds the live tagger from ambient configuration.
func NewAWSLive(ctx context.Context, roleName, externalID string) (*AWSLive, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return &AWSLive{
		base:         cfg,
		ec2:          ec2.NewFromConfig(cfg),
		rds:          rds.NewFromConfig(cfg),
		assumeClient: sts.NewFromConfig(cfg),
		roleName:     roleName,
		externalID:   externalID,
		roleCache:    map[string]aws.Config{},
	}, nil
}

// TagResources assumes the target-account role and applies the tags.
func (a *AWSLive) TagResources(ctx context.Context, req TagRequest) error {
	creds, err := a.credsFor(ctx, req.AccountID, req.Region)
	if err != nil {
		return &PermanentError{Op: "assume-role", Err: err}
	}
	switch req.Kind {
	case "EC2Instance", "EBSVolume":
		client := ec2.NewFromConfig(creds)
		_, err := client.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{req.ResourceID},
			Tags:      toEC2Tags(req.Tags),
		})
		if err != nil {
			return classifyAWS(err, "ec2:CreateTags")
		}
		return nil
	case "RDSDBInstance":
		client := rds.NewFromConfig(creds)
		arn := dbARN(req)
		_, err := client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(arn),
			Tags:         toRDSTags(req.Tags),
		})
		if err != nil {
			return classifyAWS(err, "rds:AddTagsToResource")
		}
		return nil
	default:
		return &PermanentError{Op: "tag", Err: fmt.Errorf("unknown kind %q", req.Kind)}
	}
}

func (a *AWSLive) credsFor(ctx context.Context, accountID, region string) (aws.Config, error) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	key := accountID + "/" + region
	if c, ok := a.roleCache[key]; ok {
		return c, nil
	}
	roleARN := fmt.Sprintf("arn:aws:iam::%s:role/%s", accountID, a.roleName)
	in := &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance"),
	}
	if a.externalID != "" {
		in.ExternalId = aws.String(a.externalID)
	}
	out, err := a.assumeClient.AssumeRole(ctx, in)
	if err != nil {
		return aws.Config{}, err
	}
	c := a.base
	c.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return aws.Credentials{
			AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
			SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
			SessionToken:    aws.ToString(out.Credentials.SessionToken),
		}, nil
	})
	c.Region = region
	a.roleCache[key] = c
	return c, nil
}

func classifyAWS(err error, op string) error {
	// Smithy exposes throttling via operation error codes; keep it simple
	// and string-based so we do not take a hard dependency on internals.
	if err != nil {
		msg := err.Error()
		for _, code := range []string{"ThrottlingException", "RequestLimitExceeded", "SlowDown", "RequestThrottled", "ThrottledException"} {
			if contains(msg, code) {
				return &ThrottleError{Op: op}
			}
		}
	}
	return &PermanentError{Op: op, Err: err}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func toEC2Tags(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func toRDSTags(m map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func dbARN(req TagRequest) string {
	if len(req.ResourceID) > 3 && req.ResourceID[:3] == "arn" {
		return req.ResourceID
	}
	return fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", req.Region, req.AccountID, req.ResourceID)
}
