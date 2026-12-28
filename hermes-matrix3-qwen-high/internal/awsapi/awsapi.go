// Package awsapi defines the narrow AWS interfaces the tag compliance
// pipeline depends on, plus AWS SDK for Go v2 implementations.
//
// Interfaces keep the pipeline fully testable offline: unit tests inject
// fakes, while the Lambda entrypoint wires real SDK clients.
package awsapi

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
	"github.com/aws/smithy-go"
)

// Tag is a normalized key/value pair used across the pipeline.
type Tag struct {
	Key   string
	Value string
}

// Sentinel errors the pipeline classifies on.
var (
	// ErrThrottling marks retryable rate-limit failures.
	ErrThrottling = errors.New("aws api throttled")
	// ErrResourceNotFound marks resources that no longer exist. The
	// pipeline treats these as permanent per-item failures (they go to the
	// DLQ), not retries.
	ErrResourceNotFound = errors.New("resource not found")
)

// EC2API is the subset of EC2 the pipeline uses.
type EC2API interface {
	// DescribeTags returns the tags currently on the given resource IDs
	// (instance IDs or volume IDs).
	DescribeTags(ctx context.Context, resourceIDs []string) ([]Tag, map[string][]Tag, error)
	// CreateTags applies tags to resources, overwriting existing values
	// for the same keys. The pipeline only calls this for keys it has
	// decided to create (never for conflicts).
	CreateTags(ctx context.Context, resourceIDs []string, tags []Tag) error
}

// RDSAPI is the subset of RDS the pipeline uses.
type RDSAPI interface {
	// ListTags returns the tags on one RDS resource (identified by ARN).
	ListTags(ctx context.Context, resourceARN string) ([]Tag, error)
	// AddTags adds tags to one RDS resource.
	AddTags(ctx context.Context, resourceARN string, tags []Tag) error
}

// STSAPI is the subset of STS the pipeline uses for cross-account access.
type STSAPI interface {
	// AssumeRole returns credentials for the given role.
	AssumeRole(ctx context.Context, roleARN, sessionName string) (aws.Credentials, error)
}

// ---------------------------------------------------------------------------
// SDK v2 implementations
// ---------------------------------------------------------------------------

// EC2Client implements EC2API against ec2.Client.
type EC2Client struct {
	Client *ec2.Client
}

// DescribeTags implements EC2API. It returns a flat list of all tags found
// plus a per-resource-ID map so callers can diff per resource.
func (c *EC2Client) DescribeTags(ctx context.Context, resourceIDs []string) ([]Tag, map[string][]Tag, error) {
	if len(resourceIDs) == 0 {
		return nil, nil, nil
	}
	filters := make([]ec2types.Filter, 0, len(resourceIDs))
	for _, id := range resourceIDs {
		filters = append(filters, ec2types.Filter{
			Name:   aws.String("resource-id"),
			Values: []string{id},
		})
	}
	out, err := c.Client.DescribeTags(ctx, &ec2.DescribeTagsInput{Filters: filters})
	if err != nil {
		return nil, nil, classifyAWSQueryError(err)
	}
	var flat []Tag
	perResource := make(map[string][]Tag, len(out.Tags))
	for _, t := range out.Tags {
		tag := Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)}
		flat = append(flat, tag)
		perResource[aws.ToString(t.ResourceId)] = append(perResource[aws.ToString(t.ResourceId)], tag)
	}
	return flat, perResource, nil
}

// CreateTags implements EC2API.
func (c *EC2Client) CreateTags(ctx context.Context, resourceIDs []string, tags []Tag) error {
	if len(resourceIDs) == 0 || len(tags) == 0 {
		return nil
	}
	sdkTags := make([]ec2types.Tag, 0, len(tags))
	for _, t := range tags {
		sdkTags = append(sdkTags, ec2types.Tag{
			Key:   aws.String(t.Key),
			Value: aws.String(t.Value),
		})
	}
	ids := make([]string, len(resourceIDs))
	copy(ids, resourceIDs)
	resources := make([]string, len(ids))
	for i, id := range ids {
		resources[i] = id
	}
	_, err := c.Client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: resources,
		Tags:      sdkTags,
	})
	return classifyAWSQueryError(err)
}

// RDSClient implements RDSAPI against rds.Client.
type RDSClient struct {
	Client *rds.Client
}

// ListTags implements RDSAPI.
func (c *RDSClient) ListTags(ctx context.Context, resourceARN string) ([]Tag, error) {
	out, err := c.Client.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
		ResourceName: aws.String(resourceARN),
	})
	if err != nil {
		return nil, classifyAWSQueryError(err)
	}
	tags := make([]Tag, 0, len(out.TagList))
	for _, t := range out.TagList {
		tags = append(tags, Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return tags, nil
}

// AddTags implements RDSAPI.
func (c *RDSClient) AddTags(ctx context.Context, resourceARN string, tags []Tag) error {
	if len(tags) == 0 {
		return nil
	}
	sdkTags := make([]rdstypes.Tag, 0, len(tags))
	for _, t := range tags {
		sdkTags = append(sdkTags, rdstypes.Tag{
			Key:   aws.String(t.Key),
			Value: aws.String(t.Value),
		})
	}
	_, err := c.Client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(resourceARN),
		Tags:         sdkTags,
	})
	return classifyAWSQueryError(err)
}

// STSClient implements STSAPI against sts.Client.
type STSClient struct {
	Client *sts.Client
}

// AssumeRole implements STSAPI.
func (c *STSClient) AssumeRole(ctx context.Context, roleARN, sessionName string) (aws.Credentials, error) {
	out, err := c.Client.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(sessionName),
	})
	if err != nil {
		return aws.Credentials{}, classifyAWSQueryError(err)
	}
	creds := out.Credentials
	return aws.Credentials{
		AccessKeyID:     aws.ToString(creds.AccessKeyId),
		SecretAccessKey: aws.ToString(creds.SecretAccessKey),
		SessionToken:    aws.ToString(creds.SessionToken),
		Expires:         *creds.Expiration,
	}, nil
}

// classifyAWSQueryError maps SDK errors onto pipeline sentinels by
// inspecting the smithy API error code.
func classifyAWSQueryError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "ThrottlingException", "Throttling", "RequestLimitExceeded",
			"SlowDown", "TooManyRequestsException", "TransactionInProgressException":
			return fmt.Errorf("%w: %s", ErrThrottling, err)
		case "InvalidDBInstanceState.NotFound", "DBInstanceNotFound",
			"DBInstanceNotFoundFault", "InvalidInstanceID.NotFound",
			"InvalidVolume.NotFound", "InvalidVolumeID.NotFound":
			return fmt.Errorf("%w: %s", ErrResourceNotFound, err)
		}
	}
	return err
}
