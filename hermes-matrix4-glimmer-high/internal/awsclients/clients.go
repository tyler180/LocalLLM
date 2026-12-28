// Package awsclients is the production TaggingClient backed by AWS SDK
// v2. It is never exercised in tests (no live AWS access); tests use a
// fake implementing handler.TaggingClient. The one responsibility that
// matters here is credential selection: events from the execution
// account use the Lambda task role; events from any other account
// assume that account's allowlisted role, cached per invocation.
package awsclients

import (
	"context"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"example.com/tag-compliance/internal/config"
	"example.com/tag-compliance/internal/eventparse"
	"example.com/tag-compliance/internal/retry"
)

// Client implements handler.TaggingClient with real SDK calls.
type Client struct {
	cfg     config.Config
	base    aws.Config
	sts     *sts.Client
	mu      sync.Mutex
	ec2By   map[string]*ec2.Client
	rdsBy   map[string]*rds.Client
	credsBy map[string]aws.Credentials // assumed-role creds, by account
}

// New builds a Client from the default AWS config (task role) plus the
// application config carrying the role allowlist.
func New(ctx context.Context, appCfg config.Config) (*Client, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load default AWS config: %w", err)
	}
	return &Client{
		cfg:     appCfg,
		base:    awsCfg,
		sts:     sts.NewFromConfig(awsCfg),
		ec2By:   map[string]*ec2.Client{},
		rdsBy:   map[string]*rds.Client{},
		credsBy: map[string]aws.Credentials{},
	}, nil
}

func (c *Client) credentialsFor(ctx context.Context, accountID string) (aws.Credentials, error) {
	if !c.cfg.NeedsAssumeRole(accountID) {
		return c.base.Credentials.Retrieve(ctx)
	}
	roleARN, ok := c.cfg.RoleFor(accountID)
	if !ok {
		return aws.Credentials{}, fmt.Errorf("account %s is not allowlisted for cross-account tagging", accountID)
	}
	c.mu.Lock()
	if creds, ok := c.credsBy[accountID]; ok {
		c.mu.Unlock()
		return creds, nil
	}
	c.mu.Unlock()

	var creds aws.Credentials
	err := retry.Do(ctx, retry.DefaultOptions(), func(ctx context.Context) error {
		out, err := c.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         aws.String(roleARN),
			RoleSessionName: aws.String("tag-compliance"),
		})
		if err != nil {
			return err
		}
		if out.Credentials == nil {
			return fmt.Errorf("AssumeRole returned no credentials for %s", accountID)
		}
		creds = aws.Credentials{
			AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
			SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
			SessionToken:    aws.ToString(out.Credentials.SessionToken),
			Source:          fmt.Sprintf("AssumeRole %s", roleARN),
		}
		return nil
	})
	if err != nil {
		return aws.Credentials{}, err
	}
	c.mu.Lock()
	c.credsBy[accountID] = creds
	c.mu.Unlock()
	return creds, nil
}

func (c *Client) ec2For(ctx context.Context, accountID, region string) (*ec2.Client, error) {
	// The per-region cache only ever holds execution-account clients;
	// cross-account calls always build a fresh client with assumed
	// credentials, so a cached client can never leak across accounts.
	if !c.cfg.NeedsAssumeRole(accountID) {
		c.mu.Lock()
		cached, ok := c.ec2By[region]
		c.mu.Unlock()
		if ok {
			return cached, nil
		}
	}
	creds, err := c.credentialsFor(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if c.cfg.NeedsAssumeRole(accountID) {
		return ec2.NewFromConfig(c.base, func(o *ec2.Options) {
			o.Region = region
			o.Credentials = credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)
		}), nil
	}
	client := ec2.NewFromConfig(c.base, func(o *ec2.Options) { o.Region = region })
	c.mu.Lock()
	c.ec2By[region] = client
	c.mu.Unlock()
	return client, nil
}

func (c *Client) rdsFor(ctx context.Context, accountID, region string) (*rds.Client, error) {
	if !c.cfg.NeedsAssumeRole(accountID) {
		c.mu.Lock()
		cached, ok := c.rdsBy[region]
		c.mu.Unlock()
		if ok {
			return cached, nil
		}
	}
	creds, err := c.credentialsFor(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if c.cfg.NeedsAssumeRole(accountID) {
		return rds.NewFromConfig(c.base, func(o *rds.Options) {
			o.Region = region
			o.Credentials = credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)
		}), nil
	}
	client := rds.NewFromConfig(c.base, func(o *rds.Options) { o.Region = region })
	c.mu.Lock()
	c.rdsBy[region] = client
	c.mu.Unlock()
	return client, nil
}

// ExistingTags implements handler.TaggingClient.
func (c *Client) ExistingTags(ctx context.Context, accountID, region string, rt eventparse.ResourceType, resourceID string) (map[string]string, string, bool, error) {
	switch rt {
	case eventparse.ResourceInstance:
		client, err := c.ec2For(ctx, accountID, region)
		if err != nil {
			return nil, "", false, err
		}
		out, err := client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{resourceID},
		})
		if err != nil {
			return nil, "", false, err
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, "", false, nil
		}
		return tagsFromEC2(out.Reservations[0].Instances[0].Tags), "", true, nil
	case eventparse.ResourceVolume:
		client, err := c.ec2For(ctx, accountID, region)
		if err != nil {
			return nil, "", false, err
		}
		out, err := client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{resourceID},
		})
		if err != nil {
			return nil, "", false, err
		}
		if len(out.Volumes) == 0 {
			return nil, "", false, nil
		}
		return tagsFromEC2(out.Volumes[0].Tags), "", true, nil
	case eventparse.ResourceDBInstance:
		client, err := c.rdsFor(ctx, accountID, region)
		if err != nil {
			return nil, "", false, err
		}
		out, err := client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(resourceID),
		})
		if err != nil {
			return nil, "", false, err
		}
		if len(out.DBInstances) == 0 {
			return nil, "", false, nil
		}
		db := out.DBInstances[0]
		tags := map[string]string{}
		for _, t := range db.TagList {
			tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		return tags, aws.ToString(db.DBInstanceArn), true, nil
	default:
		return nil, "", false, fmt.Errorf("unsupported resource type %q", rt)
	}
}

// ApplyTags implements handler.TaggingClient.
func (c *Client) ApplyTags(ctx context.Context, accountID, region string, rt eventparse.ResourceType, resourceID, arn string, tags map[string]string) error {
	switch rt {
	case eventparse.ResourceInstance:
		client, err := c.ec2For(ctx, accountID, region)
		if err != nil {
			return err
		}
		_, err = client.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{resourceID},
			Tags:      toEC2Tags(tags),
		})
		return err
	case eventparse.ResourceVolume:
		client, err := c.ec2For(ctx, accountID, region)
		if err != nil {
			return err
		}
		_, err = client.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{resourceID},
			Tags:      toEC2Tags(tags),
		})
		return err
	case eventparse.ResourceDBInstance:
		if arn == "" {
			return fmt.Errorf("rds: missing DBInstanceArn for %s", resourceID)
		}
		client, err := c.rdsFor(ctx, accountID, region)
		if err != nil {
			return err
		}
		var rdsTags []rdstypes.Tag
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(arn),
			Tags:         rdsTags,
		})
		return err
	default:
		return fmt.Errorf("unsupported resource type %q", rt)
	}
}

func tagsFromEC2(in []ec2types.Tag) map[string]string {
	out := make(map[string]string, len(in))
	for _, t := range in {
		out[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return out
}

func toEC2Tags(in map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(in))
	for k, v := range in {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}
