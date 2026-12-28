package client

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdtypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/tagging"
)

// Factory builds a tagging.ResourceClient for an account by assuming its
// allowlisted role. The base config is loaded once by the caller.
type Factory struct {
	base  aws.Config
	roles map[string]string // account -> role ARN
	cache sync.Map          // account/region -> tagging.ResourceClient
}

// NewFactory validates the allowlist and returns a factory.
func NewFactory(base aws.Config, roles map[string]string) (*Factory, error) {
	for acct, arn := range roles {
		if !strings.HasPrefix(arn, "arn:aws:iam::"+acct+":role/") {
			return nil, fmt.Errorf("role ARN %q does not belong to account %s", arn, acct)
		}
	}
	return &Factory{base: base, roles: roles}, nil
}

func (f *Factory) Make(ctx context.Context, account, region string) (tagging.ResourceClient, error) {
	roleARN, ok := f.roles[account]
	if !ok {
		return nil, fmt.Errorf("no allowlisted role for account %s", account)
	}
	key := account + "/" + region
	if v, ok := f.cache.Load(key); ok {
		return v.(tagging.ResourceClient), nil
	}
	// AssumeRole with the hub credentials, then build per-region clients.
	stsClient := sts.NewFromConfig(f.base)
	out, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance"),
		DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		return nil, fmt.Errorf("assume role for %s: %w", account, err)
	}
	if out.Credentials == nil {
		return nil, fmt.Errorf("assume role for %s returned no credentials", account)
	}
	acctCfg := f.base.Copy()
	acctCfg.Region = region
	acctCfg.Credentials = credentials.NewStaticCredentialsProvider(
		aws.ToString(out.Credentials.AccessKeyId),
		aws.ToString(out.Credentials.SecretAccessKey),
		aws.ToString(out.Credentials.SessionToken),
	)
	rc := &resourceClient{
		ec2: ec2.NewFromConfig(acctCfg),
		rds: rds.NewFromConfig(acctCfg),
	}
	actual, loaded := f.cache.LoadOrStore(key, rc)
	if loaded {
		return actual.(tagging.ResourceClient), nil
	}
	return rc, nil
}

type resourceClient struct {
	ec2 *ec2.Client
	rds *rds.Client
}

func (c *resourceClient) GetTags(ctx context.Context, kind, id string) (map[string]string, bool, error) {
	switch kind {
	case "instance":
		out, err := c.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
		if err != nil {
			return nil, false, err
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, true, nil
		}
		return tagSliceToMap(out.Reservations[0].Instances[0].Tags), false, nil
	case "volume":
		out, err := c.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{id}})
		if err != nil {
			return nil, false, err
		}
		if len(out.Volumes) == 0 {
			return nil, true, nil
		}
		return tagSliceToMap(out.Volumes[0].Tags), false, nil
	case "dbinstance":
		out, err := c.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(id)})
		if err != nil {
			return nil, false, err
		}
		if len(out.DBInstances) == 0 {
			return nil, true, nil
		}
		m := map[string]string{}
		for _, t := range out.DBInstances[0].TagList {
			m[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		return m, false, nil
	}
	return nil, false, fmt.Errorf("unknown resource kind %q", kind)
}

func (c *resourceClient) ApplyTags(ctx context.Context, kind, id string, tags map[string]string) error {
	switch kind {
	case "instance":
		_, err := c.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{id},
			Tags:      toEC2Tags(tags),
		})
		return err
	case "volume":
		_, err := c.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{id},
			Tags:      toEC2Tags(tags),
		})
		return err
	case "dbinstance":
		_, err := c.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(id),
			Tags:         toRDSTags(tags),
		})
		return err
	}
	return fmt.Errorf("unknown resource kind %q", kind)
}

func toEC2Tags(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func toRDSTags(m map[string]string) []rdtypes.Tag {
	out := make([]rdtypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdtypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func tagSliceToMap(in []ec2types.Tag) map[string]string {
	m := map[string]string{}
	for _, t := range in {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}
