package tagger

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/example/tag-compliance-pipeline/internal/config"
	"github.com/example/tag-compliance-pipeline/internal/model"
	"github.com/example/tag-compliance-pipeline/internal/retry"
)

const sessionName = "tag-compliance-pipeline"

// AWSFactory is the production tagger.Factory backed by AWS SDK v2 clients.
//
// It caches one assumed-role credential provider and one EC2/RDS client pair
// per account, and builds regional clients on demand.
type AWSFactory struct {
	cfg *config.Config

	mu       sync.Mutex
	base     *aws.Config
	accounts map[string]aws.Config
	clients  map[string]Client

	// loadBase is injectable for tests; nil means config.LoadDefaultConfig.
	loadBase func(ctx context.Context) (aws.Config, error)
}

// NewAWSFactory creates a factory bound to the pipeline configuration.
func NewAWSFactory(cfg *config.Config) *AWSFactory {
	return &AWSFactory{
		cfg:      cfg,
		accounts: map[string]aws.Config{},
		clients:  map[string]Client{},
	}
}

// Client returns a tag client for the given account and region, assuming the
// configured cross-account role when the account is not the pipeline's own.
func (f *AWSFactory) Client(ctx context.Context, account, region string) (Client, error) {
	if account == "" || region == "" {
		return nil, fmt.Errorf("tagger: account and region are required (got %q/%q)", account, region)
	}
	key := account + "/" + region
	f.mu.Lock()
	if c, ok := f.clients[key]; ok {
		f.mu.Unlock()
		return c, nil
	}
	f.mu.Unlock()

	acctCfg, err := f.accountConfig(ctx, account)
	if err != nil {
		return nil, err
	}
	acctCfg.Region = region

	c := &awsClient{
		cfg:       f.cfg,
		ec2:       ec2.NewFromConfig(acctCfg),
		rds:       rds.NewFromConfig(acctCfg),
		partition: f.cfg.Partition,
		region:    region,
		account:   account,
	}
	f.mu.Lock()
	f.clients[key] = c
	f.mu.Unlock()
	return c, nil
}

// accountConfig returns the AWS config for an account: the pipeline's own
// default configuration for its home account, or the default configuration
// with assumed-role credentials for member accounts. The role name is
// re-checked against the allowlist here even though config validation also
// enforces it, so a misconfigured Lambda can never assume an unlisted role.
func (f *AWSFactory) accountConfig(ctx context.Context, account string) (aws.Config, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if cfg, ok := f.accounts[account]; ok {
		return cfg, nil
	}
	if f.base == nil {
		load := f.loadBase
		if load == nil {
			load = func(ctx context.Context) (aws.Config, error) {
				return awsconfig.LoadDefaultConfig(ctx)
			}
		}
		base, err := load(ctx)
		if err != nil {
			return aws.Config{}, fmt.Errorf("tagger: loading base AWS config: %w", err)
		}
		f.base = &base
	}
	cfg := *f.base

	if account != f.cfg.OwnAccountID {
		if !f.cfg.RoleAllowed(f.cfg.RoleName) {
			return aws.Config{}, fmt.Errorf("tagger: role %q is not in the allowlist", f.cfg.RoleName)
		}
		roleARN := fmt.Sprintf("arn:%s:iam::%s:role/%s", f.cfg.Partition, account, f.cfg.RoleName)
		stsClient := sts.NewFromConfig(cfg)
		provider := stscreds.NewAssumeRoleProvider(stsClient, roleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = sessionName
			o.Duration = 15 * time.Minute
			if f.cfg.ExternalID != "" {
				o.ExternalID = aws.String(f.cfg.ExternalID)
			}
		})
		// AssumeRoleProvider implements aws.CredentialsProvider and refreshes
		// credentials automatically before expiry.
		cfg.Credentials = provider
	}

	f.accounts[account] = cfg
	return cfg, nil
}

// awsClient implements Client for EC2 instances/volumes and RDS DB instances
// in one account and region.
type awsClient struct {
	cfg       *config.Config
	ec2       *ec2.Client
	rds       *rds.Client
	partition string
	region    string
	account   string
}

func (c *awsClient) CurrentTags(ctx context.Context, res model.Resource) (map[string]string, error) {
	switch res.Type {
	case model.ResourceInstance:
		return c.currentInstanceTags(ctx, res.ID)
	case model.ResourceVolume:
		return c.currentVolumeTags(ctx, res.ID)
	case model.ResourceDBInstance:
		return c.currentDBTags(ctx, res)
	default:
		return nil, fmt.Errorf("tagger: unsupported resource type %q", res.Type)
	}
}

func (c *awsClient) ApplyTags(ctx context.Context, res model.Resource, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	switch res.Type {
	case model.ResourceInstance, model.ResourceVolume:
		return c.do(ctx, func(ctx context.Context) error {
			_, err := c.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
				Resources: []string{res.ID},
				Tags:      sdkTags(tags),
			})
			if err != nil && isCode(err,
				"InvalidInstanceID.NotFound", "InvalidVolume.NotFound", "InvalidID.NotFound") {
				return ErrNotFound
			}
			return err
		})
	case model.ResourceDBInstance:
		arn, err := c.dbARN(res)
		if err != nil {
			return err
		}
		return c.do(ctx, func(ctx context.Context) error {
			_, err := c.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
				ResourceName: aws.String(arn),
				Tags:         rdsTags(tags),
			})
			if err != nil && isCode(err, "DBInstanceNotFound", "DBInstanceNotFoundFault") {
				return ErrNotFound
			}
			return err
		})
	default:
		return fmt.Errorf("tagger: unsupported resource type %q", res.Type)
	}
}

func (c *awsClient) currentInstanceTags(ctx context.Context, id string) (map[string]string, error) {
	var tags map[string]string
	err := c.do(ctx, func(ctx context.Context) error {
		out, err := c.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			Filters: []ec2types.Filter{{
				Name:   aws.String("instance-id"),
				Values: []string{id},
			}},
		})
		if err != nil {
			return err
		}
		for _, reservation := range out.Reservations {
			for _, inst := range reservation.Instances {
				tags = ec2Tags(inst.Tags)
				return nil
			}
		}
		return ErrNotFound
	})
	if err != nil {
		return nil, err
	}
	return tags, nil
}

func (c *awsClient) currentVolumeTags(ctx context.Context, id string) (map[string]string, error) {
	var tags map[string]string
	err := c.do(ctx, func(ctx context.Context) error {
		out, err := c.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			Filters: []ec2types.Filter{{
				Name:   aws.String("volume-id"),
				Values: []string{id},
			}},
		})
		if err != nil {
			return err
		}
		if len(out.Volumes) == 0 {
			return ErrNotFound
		}
		tags = ec2Tags(out.Volumes[0].Tags)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tags, nil
}

func (c *awsClient) currentDBTags(ctx context.Context, res model.Resource) (map[string]string, error) {
	arn, err := c.dbARN(res)
	if err != nil {
		return nil, err
	}
	var tags map[string]string
	err = c.do(ctx, func(ctx context.Context) error {
		out, err := c.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(arn),
		})
		if err != nil {
			if isCode(err, "DBInstanceNotFound", "DBInstanceNotFoundFault") {
				return ErrNotFound
			}
			return err
		}
		tags = rdsTagMap(out.TagList)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tags, nil
}

// dbARN returns the RDS ARN for a resource, constructing it from the client's
// account and region when the event did not carry one.
func (c *awsClient) dbARN(res model.Resource) (string, error) {
	if res.ARN != "" {
		return res.ARN, nil
	}
	if res.ID == "" {
		return "", fmt.Errorf("tagger: RDS resource has neither an ARN nor an identifier")
	}
	return fmt.Sprintf("arn:%s:rds:%s:%s:db:%s", c.partition, c.region, c.account, res.ID), nil
}

// do runs fn under the configured retry policy for transient AWS errors.
func (c *awsClient) do(ctx context.Context, fn func(context.Context) error) error {
	return retry.Do(ctx, c.cfg.MaxAttempts, c.cfg.RetryBaseDelay, c.cfg.RetryMaxDelay, fn)
}

func isCode(err error, codes ...string) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	for _, c := range codes {
		if apiErr.ErrorCode() == c {
			return true
		}
	}
	return false
}

func ec2Tags(tags []ec2types.Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		if t.Key == nil {
			continue
		}
		out[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return out
}

func rdsTagMap(tags []rdstypes.Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		if t.Key == nil {
			continue
		}
		out[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return out
}

func sdkTags(tags map[string]string) []ec2types.Tag { return toEC2Tags(tags) }
func rdsTags(tags map[string]string) []rdstypes.Tag { return toRDSTags(tags) }

func toEC2Tags(tags map[string]string) []ec2types.Tag {
	keys := sortedKeys(tags)
	out := make([]ec2types.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
	}
	return out
}

func toRDSTags(tags map[string]string) []rdstypes.Tag {
	keys := sortedKeys(tags)
	out := make([]rdstypes.Tag, 0, len(keys))
	for _, k := range keys {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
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
