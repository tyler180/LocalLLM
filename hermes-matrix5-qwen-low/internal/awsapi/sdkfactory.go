package awsapi

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
)

// SDKClientFactory builds real EC2/RDS TagClients from an aws.Config.
// EC2 and RDS clients are created per account+region; RDS tags are
// region-scoped, EC2 clients are regional too.
func SDKClientFactory(cfg aws.Config, region string) (TagClient, error) {
	// The pipeline deals with both EC2 instances/volumes and RDS instances.
	// We return a composite client that routes by resource id prefix.
	ec2Client := ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.Region = region })
	rdsClient := rds.NewFromConfig(cfg, func(o *rds.Options) { o.Region = region })
	return &compositeClient{
		ec2: NewEC2TagClient(ec2Client, region),
		rds: NewRDSClient(rdsClient),
	}, nil
}

// compositeClient routes DescribeTags/ApplyTags to EC2 or RDS based on the
// resource id (i-*/vol-* -> EC2, otherwise RDS db identifier).
type compositeClient struct {
	ec2 TagClient
	rds TagClient
}

func (c *compositeClient) DescribeTags(ctx context.Context, resourceID string) (map[string]string, bool, error) {
	if isInstanceID(resourceID) || isVolumeID(resourceID) {
		return c.ec2.DescribeTags(ctx, resourceID)
	}
	return c.rds.DescribeTags(ctx, resourceID)
}

func (c *compositeClient) ApplyTags(ctx context.Context, resourceID string, tags map[string]string) error {
	if isInstanceID(resourceID) || isVolumeID(resourceID) {
		return c.ec2.ApplyTags(ctx, resourceID, tags)
	}
	return c.rds.ApplyTags(ctx, resourceID, tags)
}
