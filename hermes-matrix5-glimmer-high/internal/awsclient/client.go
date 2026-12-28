// Package awsclient is the production handler.TagClient: it talks to
// EC2 (instances and volumes) and RDS using AWS SDK v2, assuming the
// allowlisted role for cross-account targets. It is never exercised by
// the offline unit tests.
package awsclient

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/handler"
)

// Factory builds a handler.ClientFactory from config. For the execution
// account the factory uses the Lambda's own credentials; for any other
// account it assumes the allowlisted role and builds region-scoped
// clients with the resulting credentials.
func Factory(cfg config.Config, base aws.Config) handler.ClientFactory {
	return func(ctx context.Context, accountID, region string) (handler.TagClient, error) {
		if cfg.IsSameAccount(accountID) {
			return newClient(ctx, base, region, accountID)
		}
		roleARN, ok := cfg.RoleFor(accountID)
		if !ok || roleARN == "" {
			return nil, fmt.Errorf("no allowlisted role for account %s", accountID)
		}
		stsClient := sts.NewFromConfig(base)
		input := &sts.AssumeRoleInput{
			RoleArn:         aws.String(roleARN),
			RoleSessionName: aws.String("tag-compliance"),
		}
		if cfg.AssumeRoleExternalID != "" {
			input.ExternalId = aws.String(cfg.AssumeRoleExternalID)
		}
		out, err := stsClient.AssumeRole(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("assume role %s in %s: %w", roleARN, accountID, err)
		}
		if out.Credentials == nil {
			return nil, fmt.Errorf("assume role %s in %s: no credentials returned", roleARN, accountID)
		}
		provider := aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			return aws.Credentials{
				AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
				SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
				SessionToken:    aws.ToString(out.Credentials.SessionToken),
			}, nil
		})
		cfgCopy := base
		cfgCopy.Region = region
		cfgCopy.Credentials = provider
		return newClient(ctx, cfgCopy, region, accountID)
	}
}

func newClient(_ context.Context, cfg aws.Config, region, accountID string) (handler.TagClient, error) {
	cfg.Region = region
	return &client{
		ec2:     ec2.NewFromConfig(cfg),
		rds:     rds.NewFromConfig(cfg),
		region:  region,
		account: accountID,
	}, nil
}

type client struct {
	ec2     *ec2.Client
	rds     *rds.Client
	region  string
	account string
}

var _ handler.TagClient = (*client)(nil)

func tagsToMap(in []types.Tag) map[string]string {
	m := make(map[string]string, len(in))
	for _, t := range in {
		if t.Key != nil && t.Value != nil {
			m[*t.Key] = *t.Value
		}
	}
	return m
}

func (c *client) Describe(ctx context.Context, ref handler.ResourceRef) (handler.ResourceState, error) {
	switch ref.Service {
	case "ec2":
		out, err := c.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{ref.ResourceID},
		})
		if err != nil {
			return handler.ResourceState{}, err
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return handler.ResourceState{}, nil
		}
		inst := out.Reservations[0].Instances[0]
		tags := tagsToMap(inst.Tags)
		return handler.ResourceState{
			Exists:             true,
			Tags:               tags,
			AutoScalingManaged: tags["aws:autoscaling:groupName"] != "",
		}, nil
	case "ebs":
		out, err := c.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{ref.ResourceID},
		})
		if err != nil {
			return handler.ResourceState{}, err
		}
		if len(out.Volumes) == 0 {
			return handler.ResourceState{}, nil
		}
		return handler.ResourceState{
			Exists: true,
			Tags:   tagsToMap(out.Volumes[0].Tags),
		}, nil
	case "rds":
		out, err := c.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(ref.ResourceID),
		})
		if err != nil {
			return handler.ResourceState{}, err
		}
		if len(out.DBInstances) == 0 {
			return handler.ResourceState{}, nil
		}
		db := out.DBInstances[0]
		tags := map[string]string{}
		for _, t := range db.TagList {
			if t.Key != nil && t.Value != nil {
				tags[*t.Key] = *t.Value
			}
		}
		return handler.ResourceState{
			Exists: true,
			Tags:   tags,
			ARN:    aws.ToString(db.DBInstanceArn),
		}, nil
	default:
		return handler.ResourceState{}, fmt.Errorf("unsupported service %q", ref.Service)
	}
}

func (c *client) Apply(ctx context.Context, ref handler.ResourceRef, tags map[string]string) error {
	switch ref.Service {
	case "ec2", "ebs":
		ec2Tags := make([]types.Tag, 0, len(tags))
		for _, k := range sortedKeys(tags) {
			ec2Tags = append(ec2Tags, types.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
		}
		_, err := c.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{ref.ResourceID},
			Tags:      ec2Tags,
		})
		return err
	case "rds":
		// AddTagsToResource needs the resource ARN; resolve it here so
		// the handler does not need to carry it.
		desc, err := c.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(ref.ResourceID),
		})
		if err != nil {
			return err
		}
		if len(desc.DBInstances) == 0 || desc.DBInstances[0].DBInstanceArn == nil {
			return errors.New("rds: DB instance not found")
		}
		rdsTags := make([]rdstypes.Tag, 0, len(tags))
		for _, k := range sortedKeys(tags) {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
		}
		_, err = c.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: desc.DBInstances[0].DBInstanceArn,
			Tags:         rdsTags,
		})
		return err
	default:
		return fmt.Errorf("unsupported service %q", ref.Service)
	}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
