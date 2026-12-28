package awsclient

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagpipeline/internal/handler"
)

// Client implements handler.Tagger against EC2/RDS in a single account.
// Cross-account use: caller assumes the allowlisted role first and builds
// a Client with the assumed credentials for that account/region.
type Client struct {
	ec2 *ec2.Client
	rds *rds.Client
}

func New(creds aws.CredentialsProvider, region string) *Client {
	cfg := aws.Config{Region: region, Credentials: creds}
	return &Client{ec2: ec2.NewFromConfig(cfg), rds: rds.NewFromConfig(cfg)}
}

func AssumeRole(ctx context.Context, base aws.CredentialsProvider, region, roleARN, session string) (aws.CredentialsProvider, error) {
	cfg := aws.Config{Region: region, Credentials: base}
	out, err := sts.NewFromConfig(cfg).AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: aws.String(roleARN), RoleSessionName: aws.String(session)})
	if err != nil || out.Credentials == nil {
		return nil, err
	}
	return aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return aws.Credentials{
			AccessKeyID: *out.Credentials.AccessKeyId, SessionToken: deref(out.Credentials.SessionToken),
			Source: "sts-assume-role", CanExpire: true, Expires: *out.Credentials.Expiration,
		}, nil
	})), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (c *Client) GetTags(ctx context.Context, _, _ string, r handler.Resource) (map[string]string, error) {
	switch r.Kind {
	case handler.KindEC2, handler.KindEBS:
		out, err := c.ec2.DescribeTags(ctx, &ec2.DescribeTagsInput{Filters: []ec2types.Filter{{Name: aws.String("resource-id"), Values: []string{r.ID}}}})
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		for _, t := range out.Tags {
			m[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		return m, nil
	case handler.KindRDS:
		// ListTagsForResource requires an ARN; resolve via DescribeDBInstances.
		arn, err := c.resolveRDSArn(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		out, err := c.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(arn)})
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		for _, t := range out.TagList {
			m[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		return m, nil
	}
	return nil, fmt.Errorf("unknown kind %s", r.Kind)
}

func (c *Client) ApplyTags(ctx context.Context, _, _ string, r handler.Resource, tags map[string]string) error {
	var specs []ec2types.TagSpecification
	_ = specs
	switch r.Kind {
	case handler.KindEC2, handler.KindEBS:
		var ts []ec2types.Tag
		for k, v := range tags {
			ts = append(ts, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := c.ec2.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{r.ID}, Tags: ts})
		return err
	case handler.KindRDS:
		arn, err := c.resolveRDSArn(ctx, r.ID)
		if err != nil {
			return err
		}
		var tl []rdstypes.Tag
		for k, v := range tags {
			tl = append(tl, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = c.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{ResourceName: aws.String(arn), Tags: tl})
		return err
	}
	return fmt.Errorf("unknown kind %s", r.Kind)
}

func (c *Client) resolveRDSArn(ctx context.Context, id string) (string, error) {
	out, err := c.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(id)})
	if err != nil {
		return "", err
	}
	if len(out.DBInstances) == 0 {
		return "", fmt.Errorf("rds instance not found: %s", id)
	}
	return aws.ToString(out.DBInstances[0].DBInstanceArn), nil
}
