package clients

import (
	"context"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/handler"
)

// Factory assumes the allowlisted role in the target account, caches a
// per-account+region client, and enforces the allowlist before any AssumeRole.
type Factory struct {
	STS        *sts.Client
	BaseCfg    aws.Config // central account credentials
	Roles      map[string]string
	ExternalID string
	mu         sync.Mutex
	cache      map[string]*accountClient
}

func NewFactory(base aws.Config, stsClient *sts.Client, roles map[string]string, externalID string) *Factory {
	return &Factory{STS: stsClient, BaseCfg: base, Roles: roles, ExternalID: externalID, cache: map[string]*accountClient{}}
}

func (f *Factory) Get(ctx context.Context, accountID, region string) (handler.ResourceClient, error) {
	roleARN, ok := f.Roles[accountID]
	if !ok {
		return nil, fmt.Errorf("account %s not in cross-account role allowlist", accountID)
	}
	key := accountID + "|" + region
	f.mu.Lock()
	if c, ok := f.cache[key]; ok {
		f.mu.Unlock()
		return c, nil
	}
	f.mu.Unlock()
	out, err := f.STS.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance"),
		DurationSeconds: aws.Int32(900),
		ExternalId: func() *string {
			if f.ExternalID != "" {
				return &f.ExternalID
			}
			return nil
		}(),
	})
	if err != nil {
		return nil, fmt.Errorf("assume role for %s: %w", accountID, err)
	}
	if out.Credentials == nil {
		return nil, fmt.Errorf("assume role for %s returned no credentials", accountID)
	}
	cfg := f.BaseCfg.Copy()
	cfg.Region = region
	cfg.Credentials = credentials.NewStaticCredentialsProvider(
		aws.ToString(out.Credentials.AccessKeyId),
		aws.ToString(out.Credentials.SecretAccessKey),
		aws.ToString(out.Credentials.SessionToken),
	)
	c := &accountClient{ec2: ec2.NewFromConfig(cfg), rds: rds.NewFromConfig(cfg)}
	f.mu.Lock()
	f.cache[key] = c
	f.mu.Unlock()
	return c, nil
}

type accountClient struct {
	ec2 *ec2.Client
	rds *rds.Client
}

func (c *accountClient) GetTags(ctx context.Context, resourceType, id string) (map[string]string, error) {
	switch resourceType {
	case "ec2-instance", "ebs-volume":
		// DescribeTags works for instances and volumes.
		out, err := c.ec2.DescribeTags(ctx, &ec2.DescribeTagsInput{
			Filters: []ec2types.Filter{{Name: aws.String("resource-id"), Values: []string{id}}},
		})
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		for _, t := range out.Tags {
			if t.Key != nil && t.Value != nil {
				m[*t.Key] = *t.Value
			}
		}
		return m, nil
	case "rds-db-instance":
		out, err := c.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(id),
		})
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		for _, t := range out.TagList {
			if t.Key != nil && t.Value != nil {
				m[*t.Key] = *t.Value
			}
		}
		return m, nil
	default:
		return nil, fmt.Errorf("unsupported resource type %q", resourceType)
	}
}

func (c *accountClient) ApplyTags(ctx context.Context, resourceType, id string, tags map[string]string) error {
	switch resourceType {
	case "ec2-instance", "ebs-volume":
		var ec2Tags []ec2types.Tag
		for k, v := range tags {
			ec2Tags = append(ec2Tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := c.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{id},
			Tags:      ec2Tags,
		})
		return err
	case "rds-db-instance":
		var rdsTags []rdstypes.Tag
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := c.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(id),
			Tags:         rdsTags,
		})
		return err
	default:
		return fmt.Errorf("unsupported resource type %q", resourceType)
	}
}
