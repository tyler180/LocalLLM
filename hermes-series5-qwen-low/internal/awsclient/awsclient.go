// Package awsclient defines the narrow AWS interfaces the pipeline depends on
// plus concrete AWS SDK v2 implementations. Interfaces keep the pipeline fully
// unit-testable offline; the AWS implementations are only wired in main.
package awsclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// ErrResourceNotFound is returned when a resource no longer exists (deleted
// between event delivery and tagging). Not retried: the resource is gone.
var ErrResourceNotFound = errors.New("resource not found")

// ErrThrottled marks retryable throttling/timeout errors from AWS APIs.
var ErrThrottled = errors.New("throttled")

// TagWriter applies tag changes to concrete resource kinds.
type TagWriter interface {
	// EnsureTags creates the given tags on the resource if missing, and is a
	// no-op when they already match. Conflicting keys are reported, not changed.
	EnsureTags(ctx context.Context, kind, region, id string, tags map[string]string) ([]string, error)
	// DescribeExistingTags returns the resource's current tags.
	DescribeExistingTags(ctx context.Context, kind, region, id string) (map[string]string, error)
	// IsASGManaged reports whether the resource is managed by Auto Scaling.
	IsASGManaged(ctx context.Context, kind, region, id string) (bool, error)
}

// RoleAssumer assumes cross-account roles. externalID may be empty.
type RoleAssumer interface {
	AssumeRole(ctx context.Context, roleARN, sessionName, externalID string) (*sts.AssumeRoleOutput, error)
}

// --- STS --------------------------------------------------------------

type STSAssumer struct{ Client *sts.Client }

func (s STSAssumer) AssumeRole(ctx context.Context, roleARN, sessionName, externalID string) (*sts.AssumeRoleOutput, error) {
	in := &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(sessionName),
	}
	if externalID != "" {
		in.ExternalId = aws.String(externalID)
	}
	return s.Client.AssumeRole(ctx, in)
}

// GetCallerIdentity resolves the account the Lambda itself runs in.
func GetCallerIdentity(ctx context.Context, client *sts.Client) (string, error) {
	out, err := client.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("get caller identity: %w", err)
	}
	return aws.ToString(out.Account), nil
}

// --- EC2 / RDS TagWriter ----------------------------------------------

// SDKTagWriter implements TagWriter with EC2 and RDS SDK v2 clients.
type SDKTagWriter struct {
	EC2 *ec2.Client
	RDS *rds.Client
}

const asgTagKey = "aws:autoscaling:groupName"

func (w SDKTagWriter) DescribeExistingTags(ctx context.Context, kind, region, id string) (map[string]string, error) {
	switch kind {
	case "ec2-instance":
		out, err := w.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{id},
		})
		if err != nil {
			return nil, classifyAWSError(err)
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				return ec2TagsToMap(inst.Tags), nil
			}
		}
		return nil, ErrResourceNotFound
	case "ebs-volume":
		out, err := w.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{id},
		})
		if err != nil {
			return nil, classifyAWSError(err)
		}
		if len(out.Volumes) == 0 {
			return nil, ErrResourceNotFound
		}
		return ec2TagsToMap(out.Volumes[0].Tags), nil
	case "rds-instance":
		out, err := w.RDS.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(id),
		})
		if err != nil {
			return nil, classifyAWSError(err)
		}
		if len(out.DBInstances) == 0 {
			return nil, ErrResourceNotFound
		}
		return rdsTagsToMap(out.DBInstances[0].TagList), nil
	default:
		return nil, fmt.Errorf("unknown resource kind %q", kind)
	}
}

func (w SDKTagWriter) EnsureTags(ctx context.Context, kind, region, id string, tags map[string]string) ([]string, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	switch kind {
	case "ec2-instance", "ebs-volume":
		// EC2 CreateTags is idempotent for identical key/value pairs.
		resources := []string{id}
		if kind == "ebs-volume" {
			resources = []string{id}
		}
		sdkTags := make([]ec2types.Tag, 0, len(tags))
		for k, v := range tags {
			sdkTags = append(sdkTags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := w.EC2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: resources,
			Tags:      sdkTags,
		})
		if err != nil {
			return nil, classifyAWSError(err)
		}
		return keysOf(tags), nil
	case "rds-instance":
		sdkTags := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			sdkTags = append(sdkTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := w.RDS.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(id),
			Tags:         sdkTags,
		})
		if err != nil {
			return nil, classifyAWSError(err)
		}
		return keysOf(tags), nil
	default:
		return nil, fmt.Errorf("unknown resource kind %q", kind)
	}
}

func (w SDKTagWriter) IsASGManaged(ctx context.Context, kind, region, id string) (bool, error) {
	if kind != "ec2-instance" {
		return false, nil
	}
	tags, err := w.DescribeExistingTags(ctx, kind, region, id)
	if err != nil {
		return false, err
	}
	_, ok := tags[asgTagKey]
	return ok, nil
}

func ec2TagsToMap(in []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(in))
	for _, t := range in {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

func rdsTagsToMap(in []rdstypes.Tag) map[string]string {
	m := make(map[string]string, len(in))
	for _, t := range in {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// classifyAWSError maps SDK errors onto pipeline sentinel errors.
func classifyAWSError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "throttl"),
		strings.Contains(lower, "ratelimit"),
		strings.Contains(lower, "requestlimitexceeded"),
		strings.Contains(lower, "toomanyrequests"),
		strings.Contains(lower, "slow down"),
		strings.Contains(lower, "timeout"):
		return fmt.Errorf("%w: %v", ErrThrottled, err)
	case strings.Contains(lower, "invalidinstanceid.notfound"),
		strings.Contains(lower, "invalidvolumenotfound"),
		strings.Contains(lower, "dbinstancenotfound"),
		strings.Contains(lower, "notfound"),
		strings.Contains(lower, "does not exist"):
		return fmt.Errorf("%w: %v", ErrResourceNotFound, err)
	default:
		return err
	}
}

// RetryBackoff returns a backoff duration for attempt n (1-based), capped at 20s.
func RetryBackoff(attempt int) time.Duration {
	d := time.Duration(1<<uint(attempt-1)) * 500 * time.Millisecond
	if d > 20*time.Second {
		d = 20 * time.Second
	}
	return d
}
