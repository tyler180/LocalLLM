// Package aws defines the narrow AWS API surface the pipeline needs plus a
// concrete AWS SDK v2 implementation. The processing engine depends only on
// the Lister/Tagger interfaces, so unit tests substitute fakes and never
// contact AWS.
package aws

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Tag is a single tag key/value pair.
type Tag struct {
	Key   string
	Value string
}

// ResourceRef identifies one created resource together with the tags observed
// on it at discovery time.
type ResourceRef struct {
	Service  string // "ec2" or "rds"
	ID       string // instance id, volume id, or DB instance ARN
	Region   string
	Account  string
	Existing []Tag
}

// Lister discovers the resources created by an API call and returns their
// current tags. eventName allows implementations to route to the right
// service (e.g. RDS vs EC2) without inspecting the payload shape.
type Lister interface {
	ListCreatedResources(ctx context.Context, account, region, eventName string, responseElements map[string]any) ([]ResourceRef, error)
}

// Tagger applies tags to resources of one service.
type Tagger interface {
	ApplyTags(ctx context.Context, account, region, service string, resourceIDs []string, tags []Tag) error
}

// Session holds SDK clients bound to one account/region credential set.
type Session struct {
	EC2 *ec2.Client
	RDS *rds.Client
}

// SessionProvider returns SDK clients for an account/region pair. The default
// implementation assumes a configured cross-account role when one exists for
// the account and passes the allowlist check; otherwise it uses the Lambda
// execution role's default credential chain.
type SessionProvider interface {
	Session(ctx context.Context, account, region string) (Session, error)
}

// ---------------------------------------------------------------------------
// SDK implementation
// ---------------------------------------------------------------------------

// RoleConfig describes cross-account role assumption for a SessionProvider.
type RoleConfig struct {
	// AccountRoles maps account ID -> role ARN to assume for that account.
	AccountRoles map[string]string
	// AllowedRolePatterns globs ("*" spans "/"); a role is only assumed when
	// its ARN matches at least one pattern.
	AllowedRolePatterns []string
	// SessionName is the sts RoleSessionName.
	SessionName string
	// ExternalID is optional and passed to sts:AssumeRole.
	ExternalID string
}

// SDKSessionProvider is the production SessionProvider.
type SDKSessionProvider struct {
	cfg  RoleConfig
	mu   sync.Mutex
	sess map[string]Session // key: account|region
}

// NewSDKSessionProvider builds a provider with an in-memory session cache.
func NewSDKSessionProvider(cfg RoleConfig) *SDKSessionProvider {
	return &SDKSessionProvider{cfg: cfg, sess: map[string]Session{}}
}

// Session returns cached or freshly built clients for the account/region.
func (p *SDKSessionProvider) Session(ctx context.Context, account, region string) (Session, error) {
	key := account + "|" + region
	p.mu.Lock()
	if s, ok := p.sess[key]; ok {
		p.mu.Unlock()
		return s, nil
	}
	p.mu.Unlock()

	credsProvider, err := p.resolveCredentials(ctx, account, region)
	if err != nil {
		return Session{}, err
	}
	loadOpts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	if credsProvider != nil {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(credsProvider))
	}
	base, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return Session{}, fmt.Errorf("load aws config: %w", err)
	}
	s := Session{EC2: ec2.NewFromConfig(base), RDS: rds.NewFromConfig(base)}

	p.mu.Lock()
	p.sess[key] = s
	p.mu.Unlock()
	return s, nil
}

// resolveCredentials implements the real logic (kept separate so the session
// caching path stays readable): assume an allowlisted role when configured,
// otherwise fall back to the default credential chain.
func (p *SDKSessionProvider) resolveCredentials(ctx context.Context, account, region string) (aws.CredentialsProvider, error) {
	roleARN, hasRole := p.cfg.AccountRoles[account]
	if !hasRole {
		return nil, nil // nil means "use LoadDefaultConfig defaults"
	}
	if len(p.cfg.AllowedRolePatterns) == 0 || !matchAny(p.cfg.AllowedRolePatterns, roleARN) {
		return nil, fmt.Errorf("role %s for account %s is not in the allowlist", roleARN, account)
	}
	stsClient := sts.NewFromConfig(aws.Config{Region: region}, func(o *sts.Options) {})
	provider := stscreds.NewAssumeRoleProvider(stsClient, roleARN, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = p.cfg.SessionName
		if p.cfg.ExternalID != "" {
			o.ExternalID = aws.String(p.cfg.ExternalID)
		}
	})
	if _, err := provider.Retrieve(ctx); err != nil {
		return nil, fmt.Errorf("assume role %s: %w", roleARN, err)
	}
	return provider, nil
}

func matchAny(patterns []string, s string) bool {
	for _, pat := range patterns {
		if simpleGlob(pat, s) {
			return true
		}
	}
	return false
}

// simpleGlob is an iterative wildcard matcher supporting '*' (spans any
// characters, including "/") and '?' (exactly one character). It uses the
// classic two-pointer backtracking algorithm so trailing and consecutive
// stars are handled correctly.
func simpleGlob(pattern, s string) bool {
	pi, si := 0, 0
	star, mark := -1, 0
	for si < len(s) {
		switch {
		case pi < len(pattern) && pattern[pi] == '*':
			star = pi
			mark = si
			pi++
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[si]):
			pi++
			si++
		case star != -1:
			// Backtrack: the last star consumes one more character.
			mark++
			si = mark
			pi = star + 1
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// ---------------------------------------------------------------------------
// EC2 lister / tagger
// ---------------------------------------------------------------------------

// EC2Lister discovers EC2 instances and EBS volumes created by an API call.
type EC2Lister struct{ provider SessionProvider }

// NewEC2Lister builds an EC2 lister on top of a session provider.
func NewEC2Lister(provider SessionProvider) *EC2Lister { return &EC2Lister{provider: provider} }

// ListCreatedResources returns instance and volume refs with current tags.
// eventName is accepted for interface compatibility and ignored: EC2 handles
// both RunInstances and CreateVolume.
func (l *EC2Lister) ListCreatedResources(ctx context.Context, account, region, _ string, responseElements map[string]any) ([]ResourceRef, error) {
	sess, err := l.provider.Session(ctx, account, region)
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}

	var refs []ResourceRef

	if ids := extractInstanceIDs(responseElements); len(ids) > 0 {
		out, err := sess.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: ids})
		if err != nil {
			return nil, fmt.Errorf("describe instances: %w", err)
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				if inst.InstanceId == nil {
					continue
				}
				refs = append(refs, ResourceRef{
					Service:  "ec2",
					ID:       *inst.InstanceId,
					Region:   region,
					Account:  account,
					Existing: tagsFromEC2(inst.Tags),
				})
			}
		}
	}

	if ids := extractVolumeIDs(responseElements); len(ids) > 0 {
		out, err := sess.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: ids})
		if err != nil {
			return nil, fmt.Errorf("describe volumes: %w", err)
		}
		for _, vol := range out.Volumes {
			if vol.VolumeId == nil {
				continue
			}
			refs = append(refs, ResourceRef{
				Service:  "ec2",
				ID:       *vol.VolumeId,
				Region:   region,
				Account:  account,
				Existing: tagsFromEC2(vol.Tags),
			})
		}
	}

	return refs, nil
}

// EC2Tagger applies tags to EC2 instances and volumes.
type EC2Tagger struct{ provider SessionProvider }

// NewEC2Tagger builds an EC2 tagger on top of a session provider.
func NewEC2Tagger(provider SessionProvider) *EC2Tagger { return &EC2Tagger{provider: provider} }

// ApplyTags tags the given instances/volumes in one CreateTags call.
func (t *EC2Tagger) ApplyTags(ctx context.Context, account, region, service string, resourceIDs []string, tags []Tag) error {
	if len(resourceIDs) == 0 || len(tags) == 0 {
		return nil
	}
	sess, err := t.provider.Session(ctx, account, region)
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if _, err := sess.EC2.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: resourceIDs,
		Tags:      tagsToEC2(tags),
	}); err != nil {
		return fmt.Errorf("create tags: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// RDS lister / tagger
// ---------------------------------------------------------------------------

// RDSLister discovers the RDS instance created by CreateDBInstance.
type RDSLister struct{ provider SessionProvider }

// NewRDSLister builds an RDS lister on top of a session provider.
func NewRDSLister(provider SessionProvider) *RDSLister { return &RDSLister{provider: provider} }

// ListCreatedResources returns the DB instance ref with current tags.
// eventName is accepted for interface compatibility and ignored.
func (l *RDSLister) ListCreatedResources(ctx context.Context, account, region, _ string, responseElements map[string]any) ([]ResourceRef, error) {
	identifier := extractString(responseElements, "dBInstanceIdentifier")
	arn := extractString(responseElements, "dBInstanceArn")
	if identifier == "" && arn != "" {
		identifier = identifierFromARN(arn)
	}
	if identifier == "" {
		return nil, errors.New("no dBInstanceIdentifier or dBInstanceArn in responseElements")
	}

	sess, err := l.provider.Session(ctx, account, region)
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	out, err := sess.RDS.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(identifier),
	})
	if err != nil {
		return nil, fmt.Errorf("describe db instance: %w", err)
	}
	if len(out.DBInstances) == 0 {
		return nil, nil
	}
	db := out.DBInstances[0]
	ref := ResourceRef{
		Service:  "rds",
		ID:       aws.ToString(db.DBInstanceArn),
		Region:   region,
		Account:  account,
		Existing: tagsFromRDS(db.TagList),
	}
	if ref.ID == "" {
		ref.ID = fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, identifier)
	}
	return []ResourceRef{ref}, nil
}

// RDSAddTagger applies tags to RDS instances.
type RDSAddTagger struct{ provider SessionProvider }

// NewRDSAddTagger builds an RDS tagger on top of a session provider.
func NewRDSAddTagger(provider SessionProvider) *RDSAddTagger {
	return &RDSAddTagger{provider: provider}
}

// ApplyTags tags DB instances via AddTagsToResource (one call per resource).
func (t *RDSAddTagger) ApplyTags(ctx context.Context, account, region, service string, resourceIDs []string, tags []Tag) error {
	if len(resourceIDs) == 0 || len(tags) == 0 {
		return nil
	}
	sess, err := t.provider.Session(ctx, account, region)
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	tagList := make([]rdstypes.Tag, 0, len(tags))
	for _, tag := range tags {
		tagList = append(tagList, rdstypes.Tag{Key: aws.String(tag.Key), Value: aws.String(tag.Value)})
	}
	for _, id := range resourceIDs {
		if _, err := sess.RDS.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(id),
			Tags:         tagList,
		}); err != nil {
			return fmt.Errorf("add tags to %s: %w", id, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func tagsFromEC2(tags []ec2types.Tag) []Tag {
	out := make([]Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return out
}

func tagsFromRDS(tags []rdstypes.Tag) []Tag {
	out := make([]Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return out
}

func tagsToEC2(tags []Tag) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, ec2types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return out
}

func identifierFromARN(arn string) string {
	// arn:aws:rds:region:acct:db:identifier -> identifier
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return ""
	}
	return parts[5]
}

// IsThrottle reports whether an error is an AWS throttling error, which the
// pipeline treats as retryable.
func IsThrottle(err error) bool {
	if err == nil {
		return false
	}
	var re interface{ Code() string }
	if errors.As(err, &re) {
		switch re.Code() {
		case "ThrottlingException", "Throttling", "RequestLimitExceeded",
			"SlowDown", "RequestThrottled", "ThrottledException",
			"TooManyRequestsException", "TransactionInProgressException":
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "ThrottlingException") ||
		strings.Contains(msg, "Rate exceeded") ||
		strings.Contains(msg, "slow down")
}

// IsNotFound reports whether an error means the resource no longer exists.
// Such resources are skipped rather than retried.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	var re interface{ Code() string }
	if errors.As(err, &re) {
		switch re.Code() {
		case "InvalidDBInstanceID.NotFound", "InvalidVolume.NotFound",
			"InvalidInstanceID.NotFound", "InvalidInstanceIDNotFound":
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "NotFound") || strings.Contains(msg, "not found")
}

// JoinTags renders tags as "k=v,k=v" for log messages.
func JoinTags(tags []Tag) string {
	var b strings.Builder
	for i, t := range tags {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(t.Key)
		b.WriteString("=")
		b.WriteString(t.Value)
	}
	return b.String()
}
