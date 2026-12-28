// Package awsclient defines the narrow AWS interfaces the pipeline depends on
// and provides AWS SDK v2 implementations. Interfaces exist so unit tests can
// run fully offline with fakes; no live AWS API is ever contacted in tests.
package awsclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/smithy-go"
)

// TagInput describes tags to apply to a resource.
type TagInput struct {
	ResourceID string
	Tags       map[string]string
}

// EC2API is the subset of EC2 used by the pipeline.
type EC2API interface {
	DescribeInstances(ctx context.Context, instanceIDs []string) (map[string]map[string]string, error)
	DescribeVolumes(ctx context.Context, volumeIDs []string) (map[string]map[string]string, error)
	CreateTags(ctx context.Context, resourceID string, tags map[string]string) error
}

// RDSAPI is the subset of RDS used by the pipeline.
type RDSAPI interface {
	DescribeDBInstances(ctx context.Context, dbIdentifiers []string) (map[string]map[string]string, error)
	AddTags(ctx context.Context, dbIdentifier string, tags map[string]string) error
}

// ClientBundle groups the per-account API clients.
type ClientBundle struct {
	EC2 EC2API
	RDS RDSAPI
}

// --- SDK v2 implementations -------------------------------------------------

// SDKEC2 implements EC2API over the AWS SDK v2 EC2 client.
type SDKEC2 struct {
	Client *ec2.Client
}

func (s SDKEC2) DescribeInstances(ctx context.Context, instanceIDs []string) (map[string]map[string]string, error) {
	out, err := s.Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: instanceIDs,
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("describe instances: %w", err)
	}
	tags := map[string]map[string]string{}
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			tags[aws.ToString(inst.InstanceId)] = ec2TagMap(inst.Tags)
		}
	}
	return tags, nil
}

func (s SDKEC2) DescribeVolumes(ctx context.Context, volumeIDs []string) (map[string]map[string]string, error) {
	out, err := s.Client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
		VolumeIds: volumeIDs,
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("describe volumes: %w", err)
	}
	tags := map[string]map[string]string{}
	for _, vol := range out.Volumes {
		tags[aws.ToString(vol.VolumeId)] = ec2TagMap(vol.Tags)
	}
	return tags, nil
}

func (s SDKEC2) CreateTags(ctx context.Context, resourceID string, tags map[string]string) error {
	_, err := s.Client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{resourceID},
		Tags:      toSDKTags(tags),
	})
	if err != nil {
		return fmt.Errorf("create tags on %s: %w", resourceID, err)
	}
	return nil
}

// SDKRDS implements RDSAPI over the AWS SDK v2 RDS client.
type SDKRDS struct {
	Client *rds.Client
}

func (s SDKRDS) DescribeDBInstances(ctx context.Context, dbIdentifiers []string) (map[string]map[string]string, error) {
	tags := map[string]map[string]string{}
	for _, id := range dbIdentifiers {
		out, err := s.Client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(id),
		})
		if err != nil {
			if isDBNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("describe db instance %s: %w", id, err)
		}
		for _, db := range out.DBInstances {
			arn := aws.ToString(db.DBInstanceArn)
			listOut, err := s.Client.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
				ResourceName: aws.String(arn),
			})
			if err != nil {
				return nil, fmt.Errorf("list tags for %s: %w", id, err)
			}
			tags[id] = rdsTagMap(listOut.TagList)
		}
	}
	return tags, nil
}

func (s SDKRDS) AddTags(ctx context.Context, dbIdentifier string, tags map[string]string) error {
	out, err := s.Client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(dbIdentifier),
	})
	if err != nil {
		return fmt.Errorf("describe db instance %s for tagging: %w", dbIdentifier, err)
	}
	if len(out.DBInstances) == 0 {
		return fmt.Errorf("db instance %s not found", dbIdentifier)
	}
	arn := aws.ToString(out.DBInstances[0].DBInstanceArn)
	_, err = s.Client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(arn),
		Tags:         toRDSsdkTags(tags),
	})
	if err != nil {
		return fmt.Errorf("add tags to %s: %w", dbIdentifier, err)
	}
	return nil
}

// --- helpers ----------------------------------------------------------------

// tagMap converts a slice of EC2-style tags into a map.
func ec2TagMap(in []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(in))
	for _, t := range in {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

// rdsTagMap converts a slice of RDS-style tags into a map.
func rdsTagMap(in []rdstypes.Tag) map[string]string {
	m := make(map[string]string, len(in))
	for _, t := range in {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

func toSDKTags(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func toRDSsdkTags(m map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

// isNotFound reports whether an SDK error is a resource-not-found style error.
func isNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		switch code {
		case "InvalidInstanceID.NotFound", "InvalidVolume.NotFound",
			"InvalidDBInstanceID.NotFound", "DBInstanceNotFound":
			return true
		}
	}
	return false
}

func isDBNotFound(err error) bool { return isNotFound(err) }

// IsThrottle reports whether an error is an AWS throttle error suitable for
// retry with backoff.
func IsThrottle(err error) bool {
	if err == nil {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "Throttling", "ThrottlingException", "ThrottledException",
			"RequestLimitExceeded", "SlowDown", "TooManyRequestsException",
			"RequestThrottled", "RequestThrottledException", "TransactionInProgressException":
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "Throttling") || strings.Contains(msg, "throttl")
}
