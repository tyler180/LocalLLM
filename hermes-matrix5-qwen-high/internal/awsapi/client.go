// Package awsapi wraps the AWS SDK v2 calls the tag compliance pipeline
// needs behind small interfaces so processing logic is testable offline.
// It classifies transient vs. permanent AWS errors and implements
// allowlisted cross-account role assumption with credential caching.
package awsapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// ResourceKind distinguishes the tagging APIs used per resource type.
type ResourceKind string

const (
	KindEC2 ResourceKind = "ec2" // EC2 instances and EBS volumes
	KindRDS ResourceKind = "rds"
)

// Tag is a key/value pair as accepted by the tagging APIs.
type Tag struct {
	Key   string
	Value string
}

// Sentinel errors.
var (
	// ErrResourceMissing means the resource no longer exists (e.g. the
	// instance was terminated before the event was processed). Permanent:
	// the message is acknowledged, never retried.
	ErrResourceMissing = errors.New("resource not found")
	// ErrUnsupportedAccount means the target account is not on the
	// cross-account role allowlist. Permanent: skip the message.
	ErrUnsupportedAccount = errors.New("account not in cross-account role allowlist")
)

// TagStore is the tagging surface the pipeline needs for one account+region.
// Implementations must return ErrResourceMissing when the resource does not
// exist and wrap retryable failures in *TransientError.
type TagStore interface {
	DescribeTags(ctx context.Context, kind ResourceKind, id string) ([]Tag, error)
	AddTags(ctx context.Context, kind ResourceKind, id string, tags []Tag) error
}

// ClientFactory resolves a TagStore for an account+region pair, assuming the
// allowlisted cross-account role when the account is not the pipeline's own.
type ClientFactory interface {
	StoreFor(ctx context.Context, account, region string) (TagStore, error)
}

// EC2API is the subset of the EC2 client used by the pipeline.
type EC2API interface {
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error)
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	DescribeVolumes(ctx context.Context, params *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error)
}

// RDSAPI is the subset of the RDS client used by the pipeline.
type RDSAPI interface {
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
	DescribeDBInstances(ctx context.Context, params *rds.DescribeDBInstancesInput, optFns ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error)
}

// STSAPI is the subset of the STS client used for cross-account assumption.
type STSAPI interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// ---------------------------------------------------------------------------
// SDK-backed TagStore implementations
// ---------------------------------------------------------------------------

// EC2Store tags EC2 instances and EBS volumes via the EC2 API.
type EC2Store struct {
	client EC2API
}

// NewEC2Store builds an EC2Store from an EC2 client.
func NewEC2Store(client EC2API) *EC2Store { return &EC2Store{client: client} }

// DescribeTags verifies the resource exists, then returns its tags.
func (s *EC2Store) DescribeTags(ctx context.Context, kind ResourceKind, id string) ([]Tag, error) {
	if kind != KindEC2 {
		return nil, fmt.Errorf("EC2Store: unsupported resource kind %q", kind)
	}
	if err := s.exists(ctx, id); err != nil {
		return nil, err
	}
	out, err := s.client.DescribeTags(ctx, &ec2.DescribeTagsInput{
		Filters: []ec2types.Filter{{
			Name:   aws.String("resource-id"),
			Values: []string{id},
		}},
	})
	if err != nil {
		return nil, classifyError(err)
	}
	var tags []Tag
	for _, t := range out.Tags {
		tags = append(tags, Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return tags, nil
}

// AddTags applies tags via CreateTags.
func (s *EC2Store) AddTags(ctx context.Context, kind ResourceKind, id string, tags []Tag) error {
	if kind != KindEC2 {
		return fmt.Errorf("EC2Store: unsupported resource kind %q", kind)
	}
	if len(tags) == 0 {
		return nil
	}
	sdkTags := make([]ec2types.Tag, 0, len(tags))
	for _, t := range tags {
		sdkTags = append(sdkTags, ec2types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	_, err := s.client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{id},
		Tags:      sdkTags,
	})
	return classifyError(err)
}

// exists distinguishes "resource gone" from "resource has no tags".
func (s *EC2Store) exists(ctx context.Context, id string) error {
	switch {
	case strings.HasPrefix(id, "i-"):
		_, err := s.client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{id},
		})
		return classifyError(err)
	case strings.HasPrefix(id, "vol-"):
		_, err := s.client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{id},
		})
		return classifyError(err)
	default:
		return fmt.Errorf("unrecognized EC2 resource id %q", id)
	}
}

// RDSStore tags RDS instances via the RDS API.
type RDSStore struct {
	client RDSAPI
}

// NewRDSStore builds an RDSStore from an RDS client.
func NewRDSStore(client RDSAPI) *RDSStore { return &RDSStore{client: client} }

// DescribeTags verifies the DB instance exists, then returns its tags.
func (s *RDSStore) DescribeTags(ctx context.Context, kind ResourceKind, id string) ([]Tag, error) {
	if kind != KindRDS {
		return nil, fmt.Errorf("RDSStore: unsupported resource kind %q", kind)
	}
	out, err := s.client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(id),
	})
	if err != nil {
		return nil, classifyError(err)
	}
	if len(out.DBInstances) == 0 {
		return nil, ErrResourceMissing
	}
	var tags []Tag
	for _, t := range out.DBInstances[0].TagList {
		tags = append(tags, Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return tags, nil
}

// AddTags applies tags via AddTagsToResource.
func (s *RDSStore) AddTags(ctx context.Context, kind ResourceKind, id string, tags []Tag) error {
	if kind != KindRDS {
		return fmt.Errorf("RDSStore: unsupported resource kind %q", kind)
	}
	if len(tags) == 0 {
		return nil
	}
	rdsTags := make([]rdstypes.Tag, 0, len(tags))
	for _, t := range tags {
		rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	_, err := s.client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(id),
		Tags:         rdsTags,
	})
	return classifyError(err)
}

// ---------------------------------------------------------------------------
// Cross-account factory with credential caching
// ---------------------------------------------------------------------------

// SDKFactory builds and caches TagStores. The hub account uses the default
// credential chain (the Lambda execution role); every other account must be
// present in the roles allowlist and is reached by assuming its role.
type SDKFactory struct {
	hub   string
	roles map[string]string
	sts   STSAPI

	base        aws.Config
	newEC2      func(cfg aws.Config) EC2API
	newRDS      func(cfg aws.Config) RDSAPI
	credRefresh func() aws.CredentialsProvider

	mu     sync.Mutex
	stores map[string]*cachedStore
}

type cachedStore struct {
	store   TagStore
	roleARN string
	expiry  time.Time // when assumed credentials expire; zero = no expiry
}

// NewSDKFactory builds a factory. base is the ambient AWS config (region is
// overridden per store). newEC2/newRDS build service clients; sts performs
// role assumption. Passing nil newEC2/newRDS selects the real SDK builders.
func NewSDKFactory(hub string, roles map[string]string, base aws.Config, stsClient STSAPI, newEC2 func(aws.Config) EC2API, newRDS func(aws.Config) RDSAPI) *SDKFactory {
	if newEC2 == nil {
		newEC2 = func(cfg aws.Config) EC2API { return ec2.NewFromConfig(cfg) }
	}
	if newRDS == nil {
		newRDS = func(cfg aws.Config) RDSAPI { return rds.NewFromConfig(cfg) }
	}
	if stsClient == nil {
		stsClient = sts.NewFromConfig(base)
	}
	roleCopy := make(map[string]string, len(roles))
	for k, v := range roles {
		roleCopy[k] = v
	}
	return &SDKFactory{
		hub:    hub,
		roles:  roleCopy,
		sts:    stsClient,
		base:   base,
		newEC2: newEC2,
		newRDS: newRDS,
		stores: map[string]*cachedStore{},
	}
}

// StoreFor returns a TagStore for the account+region, assuming the
// allowlisted role when needed. It returns ErrUnsupportedAccount for
// accounts outside the allowlist.
func (f *SDKFactory) StoreFor(ctx context.Context, account, region string) (TagStore, error) {
	if strings.TrimSpace(account) == "" || strings.TrimSpace(region) == "" {
		return nil, fmt.Errorf("account and region must be non-empty")
	}
	key := account + "|" + region

	f.mu.Lock()
	defer f.mu.Unlock()

	if entry, ok := f.stores[key]; ok && time.Now().Before(entry.expiry.Add(-5*time.Minute)) {
		return entry.store, nil
	}

	cfg := f.base
	cfg.Region = region

	if account == f.hub {
		// Hub account: default credential chain (Lambda execution role).
		store := ec2RDSStore{ec2: NewEC2Store(f.newEC2(cfg)), rds: NewRDSStore(f.newRDS(cfg))}
		f.stores[key] = &cachedStore{store: store}
		return store, nil
	}

	roleARN, ok := f.roles[account]
	if !ok || strings.TrimSpace(roleARN) == "" {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedAccount, account)
	}
	out, err := f.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance-" + shortID(account)),
		DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		return nil, classifyError(err)
	}
	creds := out.Credentials
	if creds == nil || creds.AccessKeyId == nil {
		return nil, fmt.Errorf("assume role %s returned no credentials", roleARN)
	}
	cfg.Credentials = credentials.NewStaticCredentialsProvider(
		aws.ToString(creds.AccessKeyId),
		aws.ToString(creds.SecretAccessKey),
		aws.ToString(creds.SessionToken),
	)
	expiry := time.Time{}
	if creds.Expiration != nil {
		expiry = *creds.Expiration
	}
	ec2Client := f.newEC2(cfg)
	rdsClient := f.newRDS(cfg)
	store := ec2RDSStore{ec2: NewEC2Store(ec2Client), rds: NewRDSStore(rdsClient)}
	f.stores[key] = &cachedStore{store: store, roleARN: roleARN, expiry: expiry}
	return store, nil
}

// ec2RDSStore routes by resource kind to the EC2 or RDS store.
type ec2RDSStore struct {
	ec2 *EC2Store
	rds *RDSStore
}

func (s ec2RDSStore) DescribeTags(ctx context.Context, kind ResourceKind, id string) ([]Tag, error) {
	switch kind {
	case KindEC2:
		return s.ec2.DescribeTags(ctx, kind, id)
	case KindRDS:
		return s.rds.DescribeTags(ctx, kind, id)
	default:
		return nil, fmt.Errorf("unsupported resource kind %q", kind)
	}
}

func (s ec2RDSStore) AddTags(ctx context.Context, kind ResourceKind, id string, tags []Tag) error {
	switch kind {
	case KindEC2:
		return s.ec2.AddTags(ctx, kind, id, tags)
	case KindRDS:
		return s.rds.AddTags(ctx, kind, id, tags)
	default:
		return fmt.Errorf("unsupported resource kind %q", kind)
	}
}

func shortID(account string) string {
	if len(account) > 12 {
		return account[len(account)-12:]
	}
	return account
}

// ---------------------------------------------------------------------------
// Error classification
// ---------------------------------------------------------------------------

// classifyError maps SDK errors onto the pipeline's error vocabulary and
// marks retryable failures with *TransientError.
func classifyError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		switch code {
		case "InvalidDBInstanceID.NotFound", "DBInstanceNotFound",
			"InvalidDBInstanceNotFound", "InvalidVolume.NotFound",
			"InvalidVolumeNotFound", "InvalidInstanceID.NotFound",
			"InvalidInstanceIDNotFound", "InvalidDHCPOptionsID.NotFound",
			"InvalidNetworkInterfaceID.NotFound":
			return ErrResourceMissing
		}
		if isTransientCode(code) {
			return &TransientError{Err: err, Code: code}
		}
	}
	if isTransientMessage(err.Error()) {
		return &TransientError{Err: err}
	}
	return err
}

func isTransientCode(code string) bool {
	switch code {
	case "ThrottlingException", "Throttling", "RequestLimitExceeded",
		"SlowDown", "InternalError", "InternalFailure", "ServiceUnavailable",
		"RequestTimeout", "RequestTimeoutException", "TooManyRequestsException",
		"EC2ThrottledException":
		return true
	}
	return false
}

func isTransientMessage(msg string) bool {
	msg = strings.ToLower(msg)
	for _, needle := range []string{
		"throttl", "too many requests", "rate exceeded",
		"timed out", "timeout", "connection reset", "connection refused",
		"tls handshake", "i/o timeout", "requesttimeout",
		"internal server error", "service unavailable", "try again",
		"temporary failure", "eof",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// TransientError marks an error the pipeline should retry with backoff.
type TransientError struct {
	Err  error
	Code string
}

func (t *TransientError) Error() string { return t.Err.Error() }
func (t *TransientError) Unwrap() error { return t.Err }

// IsTransient reports whether err (or anything it wraps) is retryable.
func IsTransient(err error) bool {
	var te *TransientError
	return errors.As(err, &te)
}
