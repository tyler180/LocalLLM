package awsclient

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"tagpipeline/internal/config"
	"tagpipeline/internal/event"
	"tagpipeline/internal/processor"
)

// Client assumes a per-account allowlisted role in the source account/region,
// then reads and tags resources. Constructed only in production Lambda;
// unit tests use a fake implementing processor.TagClient.
type Client struct {
	base aws.CredentialsProvider
	cfg  config.Config
	// caches of assumed clients keyed account|region
	clients map[string]any
}

func New(base aws.CredentialsProvider, cfg config.Config) *Client {
	return &Client{base: base, cfg: cfg, clients: map[string]any{}}
}

func (c *Client) GetTags(ctx context.Context, account, region string, ref event.ResourceRef) (map[string]string, error) {
	switch ref.Service {
	case "ec2-instance", "ec2-volume":
		cli, err := c.ec2For(ctx, account, region)
		if err != nil {
			return nil, err
		}
		if ref.Service == "ec2-instance" {
			out, err := cli.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{ref.ID}})
			if err != nil {
				return nil, mapAWSError(err)
			}
			for _, r := range out.Reservations {
				for _, in := range r.Instances {
					return tagListToMap(in.Tags), nil
				}
			}
			return nil, processor.ErrNotFound
		}
		out, err := cli.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{ref.ID}})
		if err != nil {
			return nil, mapAWSError(err)
		}
		if len(out.Volumes) == 0 {
			return nil, processor.ErrNotFound
		}
		return tagListToMap(out.Volumes[0].Tags), nil
	case "rds":
		cli, err := c.rdsFor(ctx, account, region)
		if err != nil {
			return nil, err
		}
		out, err := cli.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(ref.ID)})
		if err != nil {
			return nil, mapAWSError(err)
		}
		if len(out.DBInstances) == 0 {
			return nil, processor.ErrNotFound
		}
		return rdsTagListToMap(out.DBInstances[0].TagList), nil
	}
	return nil, fmt.Errorf("unsupported service %s", ref.Service)
}

func (c *Client) ApplyTags(ctx context.Context, account, region string, ref event.ResourceRef, tags map[string]string) error {
	switch ref.Service {
	case "ec2-instance":
		cli, err := c.ec2For(ctx, account, region)
		if err != nil {
			return err
		}
		_, err = cli.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{ref.ID}, Tags: toEC2Tags(tags)})
		return mapAWSError(err)
	case "ec2-volume":
		cli, err := c.ec2For(ctx, account, region)
		if err != nil {
			return err
		}
		_, err = cli.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{ref.ID}, Tags: toEC2Tags(tags)})
		return mapAWSError(err)
	case "rds":
		cli, err := c.rdsFor(ctx, account, region)
		if err != nil {
			return err
		}
		arn := ref.ARN
		if arn == "" {
			// Resolve ARN via DescribeDBInstances.
			out, err := cli.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(ref.ID)})
			if err != nil {
				return mapAWSError(err)
			}
			if len(out.DBInstances) == 0 {
				return processor.ErrNotFound
			}
			arn = aws.ToString(out.DBInstances[0].DBInstanceArn)
		}
		_, err = cli.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{ResourceName: aws.String(arn), Tags: toRDSTags(tags)})
		return mapAWSError(err)
	}
	return fmt.Errorf("unsupported service %s", ref.Service)
}

func (c *Client) ec2For(ctx context.Context, account, region string) (*ec2.Client, error) {
	creds, err := c.assume(ctx, account, region)
	if err != nil {
		return nil, err
	}
	return ec2.NewFromConfig(aws.Config{Region: region, Credentials: aws.NewCredentialsCache(creds)}), nil
}
func (c *Client) rdsFor(ctx context.Context, account, region string) (*rds.Client, error) {
	creds, err := c.assume(ctx, account, region)
	if err != nil {
		return nil, err
	}
	return rds.NewFromConfig(aws.Config{Region: region, Credentials: aws.NewCredentialsCache(creds)}), nil
}

func (c *Client) assume(ctx context.Context, account, region string) (aws.CredentialsProvider, error) {
	role, ok := c.cfg.RoleFor(account)
	if !ok {
		return nil, fmt.Errorf("no allowlisted role for account %s", account)
	}
	roleArn := role
	if !contains(roleArn, ":") {
		roleArn = fmt.Sprintf("arn:aws:iam::%s:role/%s", account, role)
	}
	// Production: use STS AssumeRole with base credentials.
	// Kept intentionally thin; tests never call this.
	stsCli := sts.NewFromConfig(aws.Config{Region: region, Credentials: aws.NewCredentialsCache(c.base)})
	out, err := stsCli.AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: aws.String(roleArn), RoleSessionName: aws.String("tag-pipeline"), DurationSeconds: aws.Int32(900)})
	if err != nil {
		return nil, mapAWSError(err)
	}
	if out.Credentials == nil {
		return nil, errors.New("assume role returned no credentials")
	}
	return aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: aws.ToString(out.Credentials.AccessKeyId), SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey), SessionToken: aws.ToString(out.Credentials.SessionToken)}, nil
	})), nil
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

func mapAWSError(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	switch {
	case contains(s, "InvalidInstanceID.NotFound"), contains(s, "InvalidVolume.NotFound"), contains(s, "DBInstanceNotFoundFault"):
		return processor.ErrNotFound
	case contains(s, "Throttling"), contains(s, "RequestLimitExceeded"), contains(s, "TooManyRequests"):
		return fmt.Errorf("%w: %v", processor.ErrThrottled, err)
	default:
		return err
	}
}

func tagListToMap(tags []ec2types.Tag) map[string]string {
	m := map[string]string{}
	for _, t := range tags {
		if t.Key != nil && t.Value != nil {
			m[*t.Key] = *t.Value
		}
	}
	return m
}
func rdsTagListToMap(tags []rdstypes.Tag) map[string]string {
	m := map[string]string{}
	for _, t := range tags {
		if t.Key != nil && t.Value != nil {
			m[*t.Key] = *t.Value
		}
	}
	return m
}
func toEC2Tags(m map[string]string) []ec2types.Tag {
	out := []ec2types.Tag{}
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}
func toRDSTags(m map[string]string) []rdstypes.Tag {
	out := []rdstypes.Tag{}
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

var _ = rdstypes.Tag{}
