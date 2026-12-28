// Package client defines the narrow resource-tagging interfaces the
// processor depends on, plus an AWS SDK v2 implementation. Tests use fakes
// implementing these interfaces; no AWS call is made by the unit tests.
package client

import (
	"context"
	"fmt"

	awsaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
)

// ResourceClient is the only AWS surface the processor needs.
type ResourceClient interface {
	// GetInstanceTags returns existing tags and whether the instance is
	// managed by Auto Scaling (aws:autoscaling:groupName tag present).
	GetInstanceTags(ctx context.Context, instanceID string) (map[string]string, bool, error)
	TagInstances(ctx context.Context, instanceIDs []string, tags map[string]string) error
	GetVolumeTags(ctx context.Context, volumeID string) (map[string]string, error)
	TagVolume(ctx context.Context, volumeID string, tags map[string]string) error
	// GetDBInstanceTags returns existing tags and the instance ARN
	// (required by AddTagsToResource).
	GetDBInstanceTags(ctx context.Context, identifier string) (map[string]string, string, error)
	TagDBInstance(ctx context.Context, identifier, arn string, tags map[string]string) error
}

// AWSClient implements ResourceClient with EC2 and RDS SDK v2 clients.
type AWSClient struct {
	EC2 *ec2.Client
	RDS *rds.Client
}

func NewAWSClient(cfg awsaws.Config) *AWSClient {
	return &AWSClient{EC2: ec2.NewFromConfig(cfg), RDS: rds.NewFromConfig(cfg)}
}

func ec2Tags(m map[string]string) []types.Tag {
	out := make([]types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, types.Tag{Key: awsaws.String(k), Value: awsaws.String(v)})
	}
	return out
}

func rdsTags(m map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: awsaws.String(k), Value: awsaws.String(v)})
	}
	return out
}

func tagDescriptionsToMap(in []types.Tag) map[string]string {
	out := map[string]string{}
	for _, t := range in {
		if t.Key != nil && t.Value != nil {
			out[*t.Key] = *t.Value
		}
	}
	return out
}

func (c *AWSClient) GetInstanceTags(ctx context.Context, instanceID string) (map[string]string, bool, error) {
	out, err := c.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		return nil, false, err
	}
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			if inst.InstanceId != nil && *inst.InstanceId == instanceID {
				m := tagDescriptionsToMap(inst.Tags)
				_, isASG := m["aws:autoscaling:groupName"]
				return m, isASG, nil
			}
		}
	}
	return nil, false, fmt.Errorf("instance %s not found", instanceID)
}

func (c *AWSClient) TagInstances(ctx context.Context, instanceIDs []string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	_, err := c.EC2.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: instanceIDs,
		Tags:      ec2Tags(tags),
	})
	return err
}

func (c *AWSClient) GetVolumeTags(ctx context.Context, volumeID string) (map[string]string, error) {
	out, err := c.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
		VolumeIds: []string{volumeID},
	})
	if err != nil {
		return nil, err
	}
	for _, v := range out.Volumes {
		if v.VolumeId != nil && *v.VolumeId == volumeID {
			return tagDescriptionsToMap(v.Tags), nil
		}
	}
	return nil, fmt.Errorf("volume %s not found", volumeID)
}

func (c *AWSClient) TagVolume(ctx context.Context, volumeID string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	_, err := c.EC2.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{volumeID},
		Tags:      ec2Tags(tags),
	})
	return err
}

func (c *AWSClient) GetDBInstanceTags(ctx context.Context, identifier string) (map[string]string, string, error) {
	out, err := c.RDS.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: awsaws.String(identifier),
	})
	if err != nil {
		return nil, "", err
	}
	if len(out.DBInstances) == 0 {
		return nil, "", fmt.Errorf("db instance %s not found", identifier)
	}
	db := out.DBInstances[0]
	m := map[string]string{}
	for _, t := range db.TagList {
		if t.Key != nil && t.Value != nil {
			m[*t.Key] = *t.Value
		}
	}
	arn := ""
	if db.DBInstanceArn != nil {
		arn = *db.DBInstanceArn
	}
	return m, arn, nil
}

func (c *AWSClient) TagDBInstance(ctx context.Context, identifier, arn string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	if arn == "" {
		return fmt.Errorf("db instance %s: missing ARN for tagging", identifier)
	}
	_, err := c.RDS.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: awsaws.String(arn),
		Tags:         rdsTags(tags),
	})
	return err
}
