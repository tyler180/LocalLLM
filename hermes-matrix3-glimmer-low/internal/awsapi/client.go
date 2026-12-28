package awsapi

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tagcompliance/internal/handler"
	"github.com/example/tagcompliance/internal/tagging"
)

// Client implements handler.Taggable using AWS SDK v2. Cross-account calls
// assume the allowlisted role (configured via RoleARN template) in the
// source account, then tag in the source region.
type Client struct {
	RoleARNTemplate string // e.g. "arn:aws:iam::%s:role/TagComplianceRole"
	Base            aws.Config
}

func (c Client) credsFor(ctx context.Context, accountID string) (aws.CredentialsProvider, error) {
	if c.RoleARNTemplate == "" {
		return c.Base.Credentials, nil
	}
	arn := fmt.Sprintf(c.RoleARNTemplate, accountID)
	stsClient := sts.NewFromConfig(c.Base)
	return stscreds.NewAssumeRoleProvider(stsClient, arn, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = "tag-compliance"
	}), nil
}

func (c Client) FetchExisting(ctx context.Context, accountID, region string, resources []handler.Resource) (map[string]map[string]string, error) {
	// Group by kind; only EC2-family resources are looked up here.
	// RDS lookup is best-effort: missing entries signal "not found" to caller.
	out := map[string]map[string]string{}
	creds, err := c.credsFor(ctx, accountID)
	if err != nil {
		return nil, err
	}
	cfg := c.Base.Copy()
	cfg.Region = region
	cfg.Credentials = creds
	ec2c := ec2.NewFromConfig(cfg)
	rdsC := rds.NewFromConfig(cfg)
	var instIDs, volIDs []string
	for _, r := range resources {
		switch r.Kind {
		case "instance":
			instIDs = append(instIDs, r.ID)
		case "volume":
			volIDs = append(volIDs, r.ID)
		}
	}
	if len(instIDs) > 0 {
		resp, err := ec2c.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: instIDs})
		if err != nil {
			return nil, err
		}
		for _, res := range resp.Reservations {
			for _, inst := range res.Instances {
				m := map[string]string{}
				for _, t := range inst.Tags {
					m[aws.ToString(t.Key)] = aws.ToString(t.Value)
				}
				out[aws.ToString(inst.InstanceId)] = m
			}
		}
	}
	if len(volIDs) > 0 {
		resp, err := ec2c.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: volIDs})
		if err != nil {
			return nil, err
		}
		for _, v := range resp.Volumes {
			m := map[string]string{}
			for _, t := range v.Tags {
				m[aws.ToString(t.Key)] = aws.ToString(t.Value)
			}
			out[aws.ToString(v.VolumeId)] = m
		}
	}
	// RDS: list tags per identifier (ARN built by caller in handler).
	for _, r := range resources {
		if r.Kind != "rds" {
			continue
		}
		resp, err := rdsC.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(r.ARN)})
		if err != nil {
			if strings.Contains(err.Error(), "NotFound") {
				continue
			}
			return nil, err
		}
		m := map[string]string{}
		for _, t := range resp.TagList {
			m[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		out[r.ID] = m
	}
	return out, nil
}

func (c Client) Tag(ctx context.Context, accountID, region string, resources []handler.Resource, tags []tagging.Tag) error {
	creds, err := c.credsFor(ctx, accountID)
	if err != nil {
		return err
	}
	cfg := c.Base.Copy()
	cfg.Region = region
	cfg.Credentials = creds
	ec2c := ec2.NewFromConfig(cfg)
	rdsC := rds.NewFromConfig(cfg)
	for _, r := range resources {
		switch r.Kind {
		case "instance":
			var ts []types.Tag
			for _, t := range tags {
				ts = append(ts, types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
			}
			_, err := ec2c.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{r.ID}, Tags: ts})
			if err != nil {
				return err
			}
		case "volume":
			var ts []types.Tag
			for _, t := range tags {
				ts = append(ts, types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
			}
			_, err := ec2c.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{r.ID}, Tags: ts})
			if err != nil {
				return err
			}
		case "rds":
			var ts []rdstypes.Tag
			for _, t := range tags {
				ts = append(ts, rdstypes.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
			}
			_, err := rdsC.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{ResourceName: aws.String(r.ARN), Tags: ts})
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown resource kind %s", r.Kind)
		}
	}
	return nil
}

// LoadBase loads default AWS config (never reads credentials in tests; tests
// use fakes and never call this).
func LoadBase(ctx context.Context) (aws.Config, error) {
	return config.LoadDefaultConfig(ctx)
}
