// Package awsclient wraps AWS SDK v2 clients for EC2 and RDS with optional
// cross-account role assumption via STS. Credentials come from the SDK default
// chain only; this package never reads credential files directly.
package awsclient

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// CredentialCache caches assumed-role credentials per role ARN.
type CredentialCache struct {
	mu     sync.Mutex
	base   aws.Config
	byRole map[string]aws.Config
}

// NewCredentialCache loads the base SDK config once.
func NewCredentialCache(ctx context.Context, base aws.Config) *CredentialCache {
	return &CredentialCache{base: base, byRole: map[string]aws.Config{}}
}

// ConfigFor returns an aws.Config bound to roleARN (empty = default account /
// current Lambda role). Assumed-role credentials are managed and refreshed by
// the SDK's stscreds provider.
func (c *CredentialCache) ConfigFor(ctx context.Context, roleARN string) (aws.Config, error) {
	if roleARN == "" {
		return c.base, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cfg, ok := c.byRole[roleARN]; ok {
		return cfg, nil
	}
	stsClient := sts.NewFromConfig(c.base)
	provider := stscreds.NewAssumeRoleProvider(stsClient, roleARN, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = "tag-pipeline"
	})
	cfg := c.base.Copy()
	cfg.Credentials = aws.NewCredentialsCache(provider)
	c.byRole[roleARN] = cfg
	return cfg, nil
}

// Clients implements tagger.ResourceClient against EC2 and RDS.
type Clients struct {
	cache *CredentialCache
}

// NewClients builds a Clients from an already-loaded base config.
func NewClients(cache *CredentialCache) *Clients { return &Clients{cache: cache} }

var _ tagger.ResourceClient = (*Clients)(nil)

// Describe returns the current tags of a resource, or tagger.ErrResourceNotFound.
func (c *Clients) Describe(ctx context.Context, account, roleARN, region string, kind tagger.ResourceKind, id string) (*tagger.TaggedResource, error) {
	cfg, err := c.cache.ConfigFor(ctx, roleARN)
	if err != nil {
		return nil, err
	}
	cfg.Region = region
	switch kind {
	case tagger.KindEC2Instance:
		cl := ec2.NewFromConfig(cfg)
		out, err := cl.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
		if err != nil {
			return nil, wrapNotFound(err, id, "InvalidInstanceID.NotFound")
		}
		for _, r := range out.Reservations {
			for _, i := range r.Instances {
				return &tagger.TaggedResource{ID: id, Tags: ec2TagsToTags(i.Tags)}, nil
			}
		}
		return nil, tagger.ErrResourceNotFound
	case tagger.KindEC2Volume:
		cl := ec2.NewFromConfig(cfg)
		out, err := cl.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{id}})
		if err != nil {
			return nil, wrapNotFound(err, id, "InvalidVolume.NotFound")
		}
		if len(out.Volumes) == 1 {
			return &tagger.TaggedResource{ID: id, Tags: ec2TagsToTags(out.Volumes[0].Tags)}, nil
		}
		return nil, tagger.ErrResourceNotFound
	case tagger.KindRDSDB:
		cl := rds.NewFromConfig(cfg)
		out, err := cl.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(id)})
		if err != nil {
			return nil, wrapNotFound(err, id, "DBInstanceNotFound")
		}
		if len(out.DBInstances) != 1 || out.DBInstances[0].DBInstanceArn == nil {
			return nil, tagger.ErrResourceNotFound
		}
		arn := *out.DBInstances[0].DBInstanceArn
		tagOut, err := cl.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: &arn})
		if err != nil {
			return nil, fmt.Errorf("list tags for %s: %w", id, err)
		}
		return &tagger.TaggedResource{ID: id, Tags: rdsTagsToTags(tagOut.TagList)}, nil
	default:
		return nil, fmt.Errorf("unsupported resource kind %q", kind)
	}
}

// CreateTags applies tags. Conflicts are not handled here; the caller decides.
func (c *Clients) CreateTags(ctx context.Context, account, roleARN, region string, kind tagger.ResourceKind, id string, tags []tagger.Tag) error {
	if len(tags) == 0 {
		return nil
	}
	cfg, err := c.cache.ConfigFor(ctx, roleARN)
	if err != nil {
		return err
	}
	cfg.Region = region
	switch kind {
	case tagger.KindEC2Instance, tagger.KindEC2Volume:
		cl := ec2.NewFromConfig(cfg)
		_, err := cl.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{id},
			Tags:      tagsToEc2(tags),
		})
		if err != nil {
			return fmt.Errorf("ec2 CreateTags %s: %w", id, err)
		}
		return nil
	case tagger.KindRDSDB:
		cl := rds.NewFromConfig(cfg)
		out, err := cl.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(id)})
		if err != nil {
			return wrapNotFound(err, id, "DBInstanceNotFound")
		}
		if len(out.DBInstances) != 1 || out.DBInstances[0].DBInstanceArn == nil {
			return tagger.ErrResourceNotFound
		}
		arn := *out.DBInstances[0].DBInstanceArn
		_, err = cl.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: &arn,
			Tags:         tagsToRDS(tags),
		})
		if err != nil {
			return fmt.Errorf("rds AddTagsToResource %s: %w", id, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported resource kind %q", kind)
	}
}

func wrapNotFound(err error, id, notFoundCode string) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), notFoundCode) {
		return fmt.Errorf("%w: %s", tagger.ErrResourceNotFound, id)
	}
	return err
}

func ec2TagsToTags(src []ec2types.Tag) []tagger.Tag {
	out := make([]tagger.Tag, 0, len(src))
	for _, t := range src {
		out = append(out, tagger.Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return out
}

func rdsTagsToTags(src []rdstypes.Tag) []tagger.Tag {
	out := make([]tagger.Tag, 0, len(src))
	for _, t := range src {
		out = append(out, tagger.Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return out
}

func tagsToEc2(tags []tagger.Tag) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, ec2types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return out
}

func tagsToRDS(tags []tagger.Tag) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, rdstypes.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return out
}
