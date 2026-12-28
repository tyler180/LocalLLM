// Package tagclient is the AWS SDK v2 boundary for reading and writing
// tags. It resolves credentials per source account: same-account
// resources use the Lambda's own credentials, other accounts require
// an allowlisted role (see config.AllowedRoles) assumed via STS, and
// the resulting clients are cached per (account, region) until the
// assumed credentials expire.
//
// This package performs exactly one SDK attempt per call; retry and
// error classification live in internal/retry and internal/processor,
// so the policy is unit-testable without AWS.
package tagclient

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/eventparse"
)

// ErrRoleNotAllowlisted is returned when a cross-account resource is
// found but no role is allowlisted for its account. The processor
// treats this as a permanent, non-retryable skip.
var ErrRoleNotAllowlisted = errors.New("no allowlisted role for source account")

// EC2API is the subset of *ec2.Client used here.
type EC2API interface {
	DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error)
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
}

// RDSAPI is the subset of *rds.Client used here.
type RDSAPI interface {
	DescribeDBInstances(ctx context.Context, params *rds.DescribeDBInstancesInput, optFns ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error)
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
}

// STSAPI is the subset of *sts.Client used here.
type STSAPI interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// EC2Factory builds an EC2 client from an aws.Config in a region.
type EC2Factory func(cfg aws.Config, region string) EC2API

// RDSFactory builds an RDS client from an aws.Config in a region.
type RDSFactory func(cfg aws.Config, region string) RDSAPI

// Client reads and writes tags on EC2 instances, EBS volumes, and RDS
// instances, assuming allowlisted roles for other accounts.
type Client struct {
	cfg     *config.Config
	base    aws.Config // credentials for the central account
	sts     STSAPI
	makeEC2 EC2Factory
	makeRDS RDSFactory
	mu      sync.Mutex
	cache   map[string]*cachedClients
	now     func() time.Time // injectable clock for tests
}

type cachedClients struct {
	ec2      EC2API
	rds      RDSAPI
	expires  time.Time
	sameAcct bool
}

// NewClient builds a Client. base is the SDK config for the Lambda's
// own account (from aws/config LoadDefaultConfig); stsClient performs
// AssumeRole calls with those credentials. Factories default to the
// real SDK constructors when nil.
func NewClient(cfg *config.Config, base aws.Config, stsClient STSAPI, makeEC2 EC2Factory, makeRDS RDSFactory) *Client {
	if makeEC2 == nil {
		makeEC2 = func(c aws.Config, region string) EC2API {
			c.Region = region
			return ec2.NewFromConfig(c)
		}
	}
	if makeRDS == nil {
		makeRDS = func(c aws.Config, region string) RDSAPI {
			c.Region = region
			return rds.NewFromConfig(c)
		}
	}
	return &Client{
		cfg:     cfg,
		base:    base,
		sts:     stsClient,
		makeEC2: makeEC2,
		makeRDS: makeRDS,
		cache:   map[string]*cachedClients{},
		now:     time.Now,
	}
}

// clientsFor returns (and caches) EC2/RDS clients for an account and
// region, assuming the allowlisted role for other accounts.
func (c *Client) clientsFor(ctx context.Context, account, region string) (*cachedClients, error) {
	key := account + "|" + region
	c.mu.Lock()
	if hit, ok := c.cache[key]; ok && (hit.sameAcct || c.now().Before(hit.expires)) {
		c.mu.Unlock()
		return hit, nil
	}
	c.mu.Unlock()

	if c.cfg.CentralAccountID != "" && account == c.cfg.CentralAccountID {
		cc := &cachedClients{
			ec2:      c.makeEC2(c.base, region),
			rds:      c.makeRDS(c.base, region),
			sameAcct: true,
		}
		c.mu.Lock()
		c.cache[key] = cc
		c.mu.Unlock()
		return cc, nil
	}

	roleARN, ok := c.cfg.RoleFor(account)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrRoleNotAllowlisted, account)
	}
	sessionName := c.cfg.SessionPrefix + "-" + account
	out, err := c.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(sessionName),
		DurationSeconds: aws.Int32(3600),
	})
	if err != nil {
		return nil, fmt.Errorf("assume role %s for account %s: %w", roleARN, account, err)
	}
	if out == nil || out.Credentials == nil || out.Credentials.AccessKeyId == nil {
		return nil, fmt.Errorf("assume role %s for account %s: empty credentials", roleARN, account)
	}
	creds := aws.Credentials{
		AccessKeyID:     *out.Credentials.AccessKeyId,
		SecretAccessKey: *out.Credentials.SecretAccessKey,
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
		CanExpire:       true,
	}
	if out.Credentials.Expiration != nil {
		creds.Expires = *out.Credentials.Expiration
	}
	provider := credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)
	assumed := c.base
	assumed.Credentials = provider
	assumed.Region = region

	cc := &cachedClients{
		ec2:     c.makeEC2(assumed, region),
		rds:     c.makeRDS(assumed, region),
		expires: creds.Expires,
	}
	// If expiry was not supplied, fall back to one hour from now so
	// the cache cannot hold stale credentials forever.
	if cc.expires.IsZero() {
		cc.expires = c.now().Add(time.Hour)
	}
	c.mu.Lock()
	c.cache[key] = cc
	c.mu.Unlock()
	return cc, nil
}

// GetTags returns the current tags for a resource, or an empty map
// when the resource has no tags. Not-found errors from the SDK are
// propagated so the caller can classify them.
func (c *Client) GetTags(ctx context.Context, account, region string, ref eventparse.Resource) (map[string]string, error) {
	cc, err := c.clientsFor(ctx, account, region)
	if err != nil {
		return nil, err
	}
	switch ref.Type {
	case eventparse.ResourceEC2Instance, eventparse.ResourceEBSVolume:
		out, err := cc.ec2.DescribeTags(ctx, &ec2.DescribeTagsInput{
			Filters: []ec2types.Filter{{
				Name:   aws.String("resource-id"),
				Values: []string{ref.ID},
			}},
		})
		if err != nil {
			return nil, fmt.Errorf("describe tags for %s %s: %w", ref.Type, ref.ID, err)
		}
		result := map[string]string{}
		// DescribeTags returns one flat TagDescription per key.
		for _, desc := range out.Tags {
			if aws.ToString(desc.ResourceId) != ref.ID {
				continue
			}
			if desc.Key != nil && desc.Value != nil {
				result[*desc.Key] = *desc.Value
			}
		}
		return result, nil
	case eventparse.ResourceRDSInstance:
		out, err := cc.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(ref.ID),
		})
		if err != nil {
			return nil, fmt.Errorf("describe DB instance %s: %w", ref.ID, err)
		}
		result := map[string]string{}
		for _, db := range out.DBInstances {
			for _, t := range db.TagList {
				if t.Key != nil && t.Value != nil {
					result[*t.Key] = *t.Value
				}
			}
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported resource type %q", ref.Type)
	}
}

// ApplyTags writes exactly the given tags (already filtered to the
// changes by the processor). It never deletes tags.
func (c *Client) ApplyTags(ctx context.Context, account, region string, ref eventparse.Resource, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	cc, err := c.clientsFor(ctx, account, region)
	if err != nil {
		return err
	}
	switch ref.Type {
	case eventparse.ResourceEC2Instance, eventparse.ResourceEBSVolume:
		_, err := cc.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{ref.ID},
			Tags:      toEC2Tags(tags),
		})
		if err != nil {
			return fmt.Errorf("create tags for %s %s: %w", ref.Type, ref.ID, err)
		}
		return nil
	case eventparse.ResourceRDSInstance:
		// RDS tagging requires the DB instance ARN, not the identifier.
		out, err := cc.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(ref.ID),
		})
		if err != nil {
			return fmt.Errorf("describe DB instance %s before tagging: %w", ref.ID, err)
		}
		if len(out.DBInstances) == 0 || out.DBInstances[0].DBInstanceArn == nil {
			return fmt.Errorf("describe DB instance %s: no ARN returned", ref.ID)
		}
		_, err = cc.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: out.DBInstances[0].DBInstanceArn,
			Tags:         toRDSTags(tags),
		})
		if err != nil {
			return fmt.Errorf("add tags to DB instance %s: %w", ref.ID, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported resource type %q", ref.Type)
	}
}

func toEC2Tags(m map[string]string) []ec2types.Tag {
	keys := sortedKeys(m)
	out := make([]ec2types.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(m[k])})
	}
	return out
}

func toRDSTags(m map[string]string) []rdstypes.Tag {
	keys := sortedKeys(m)
	out := make([]rdstypes.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(m[k])})
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
