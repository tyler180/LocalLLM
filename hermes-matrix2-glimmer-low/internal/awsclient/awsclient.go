package awsclient

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"tagcompliance/internal/core"
)

// Clients implement core.TagClient using AWS SDK v2.
// They are constructed per (account, region) after assuming the allowlisted role;
// construction is the caller's responsibility (see cmd/lambda).

type EC2Client struct{ Client *ec2.Client }

func (c EC2Client) Existing(ctx context.Context, t core.Target) (map[string]string, bool, error) {
	if t.Kind == core.KindEC2 {
		out, err := c.Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{t.ID}})
		if err != nil {
			return nil, false, err
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, false, nil
		}
		return tagListToMap(out.Reservations[0].Instances[0].Tags), true, nil
	}
	// EBS volumes share the EC2 API.
	out, err := c.Client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{t.ID}})
	if err != nil {
		return nil, false, err
	}
	if len(out.Volumes) == 0 {
		return nil, false, nil
	}
	return tagListToMap(out.Volumes[0].Tags), true, nil
}

func (c EC2Client) Apply(ctx context.Context, t core.Target, tags map[string]string) error {
	var specs []types.TagSpecification
	spec := types.TagSpecification{ResourceType: resourceType(t.Kind), Tags: toSDKTags(tags)}
	specs = append(specs, spec)
	_, err := c.Client.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{t.ID}, Tags: toSDKTags(tags)})
	if err != nil {
		return err
	}
	_ = specs
	return nil
}

func resourceType(k core.ResourceKind) types.ResourceType {
	switch k {
	case core.KindVolume:
		return types.ResourceTypeVolume
	default:
		return types.ResourceTypeInstance
	}
}

func tagListToMap(in []types.Tag) map[string]string {
	m := map[string]string{}
	for _, t := range in {
		if t.Key != nil {
			v := ""
			if t.Value != nil {
				v = *t.Value
			}
			m[*t.Key] = v
		}
	}
	return m
}
func toSDKTags(m map[string]string) []types.Tag {
	out := make([]types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

type RDSClient struct{ Client *rds.Client }

func (c RDSClient) Existing(ctx context.Context, t core.Target) (map[string]string, bool, error) {
	out, err := c.Client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(t.ID)})
	if err != nil {
		return nil, false, err
	}
	if len(out.DBInstances) == 0 {
		return nil, false, nil
	}
	// DBInstance tag set is not returned by DescribeDBInstances in all cases;
	// fall back to ListTagsForResource.
	lt, err := c.Client.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", t.Region, "", t.ID))})
	if err != nil {
		return nil, false, err
	}
	m := map[string]string{}
	for _, tg := range lt.TagList {
		if tg.Key != nil {
			v := ""
			if tg.Value != nil {
				v = *tg.Value
			}
			m[*tg.Key] = v
		}
	}
	return m, true, nil
}

func (c RDSClient) Apply(ctx context.Context, t core.Target, tags map[string]string) error {
	arn := fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", t.Region, t.Account, t.ID)
	var list []rdstypes.Tag
	for k, v := range tags {
		list = append(list, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := c.Client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{ResourceName: aws.String(arn), Tags: list})
	return err
}
