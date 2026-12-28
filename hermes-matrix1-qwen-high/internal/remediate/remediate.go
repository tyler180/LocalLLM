// Package remediate applies tag mutations to AWS resources via AWS SDK v2.
// It is written against narrow interfaces so unit tests can run fully offline
// with fakes; the production wiring lives in cmd/tag-pipeline-lambda.
package remediate

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

// ErrResourceNotFound is returned when the resource no longer exists.
var ErrResourceNotFound = errors.New("resource not found")

// EC2API is the subset of the EC2 client used by the remediator.
type EC2API interface {
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	DescribeVolumes(ctx context.Context, params *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error)
}

// RDSAPI is the subset of the RDS client used by the remediator.
type RDSAPI interface {
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
	DescribeDBInstances(ctx context.Context, params *rds.DescribeDBInstancesInput, optFns ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error)
}

// ApplyResult summarises one remediation attempt.
type ApplyResult struct {
	ResourceID  string
	TagsWritten map[string]string
	DryRun      bool
}

// Remediator writes tags to real or fake AWS clients.
type Remediator struct {
	EC2    EC2API
	RDS    RDSAPI
	DryRun bool
}

// Apply writes mutations to the target resource, unless DryRun is set.
// It returns ErrResourceNotFound when the resource cannot be located.
func (r *Remediator) Apply(ctx context.Context, target events.Target, mutations map[string]string) (ApplyResult, error) {
	res := ApplyResult{ResourceID: target.ID, TagsWritten: map[string]string{}, DryRun: r.DryRun}
	if len(mutations) == 0 {
		return res, nil
	}
	if r.DryRun {
		res.TagsWritten = copyTags(mutations)
		return res, nil
	}

	exists, err := r.exists(ctx, target)
	if err != nil {
		return res, err
	}
	if !exists {
		return res, fmt.Errorf("%w: %s %s", ErrResourceNotFound, target.Type, target.ID)
	}

	tags := toTagSlice(mutations)
	switch target.Type {
	case events.ResourceEC2Instance, events.ResourceEBSVolume:
		_, err := r.EC2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{target.ID},
			Tags:      tags,
		})
		if err != nil {
			return res, fmt.Errorf("ec2 CreateTags for %s: %w", target.ID, err)
		}
	case events.ResourceRDSInstance:
		arn, aerr := r.rdsARN(ctx, target)
		if aerr != nil {
			return res, aerr
		}
		_, err := r.RDS.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: arn,
			Tags:         toRDSTags(mutations),
		})
		if err != nil {
			return res, fmt.Errorf("rds AddTagsToResource for %s: %w", target.ID, err)
		}
	default:
		return res, fmt.Errorf("unsupported resource type %q", target.Type)
	}

	res.TagsWritten = copyTags(mutations)
	return res, nil
}

func (r *Remediator) exists(ctx context.Context, t events.Target) (bool, error) {
	switch t.Type {
	case events.ResourceEC2Instance:
		out, err := r.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{t.ID},
		})
		if err != nil {
			return false, fmt.Errorf("describe instance %s: %w", t.ID, err)
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				if inst.State != nil && inst.State.Name == "terminated" {
					return false, nil
				}
				return true, nil
			}
		}
		return false, nil
	case events.ResourceEBSVolume:
		out, err := r.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{t.ID},
		})
		if err != nil {
			return false, fmt.Errorf("describe volume %s: %w", t.ID, err)
		}
		return len(out.Volumes) > 0, nil
	case events.ResourceRDSInstance:
		out, err := r.RDS.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(t.ID),
		})
		if err != nil {
			return false, fmt.Errorf("describe db %s: %w", t.ID, err)
		}
		return len(out.DBInstances) > 0, nil
	default:
		return false, fmt.Errorf("unsupported resource type %q", t.Type)
	}
}

// rdsARN resolves the DB instance ARN needed by AddTagsToResource.
func (r *Remediator) rdsARN(ctx context.Context, t events.Target) (*string, error) {
	out, err := r.RDS.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(t.ID),
	})
	if err != nil {
		return nil, fmt.Errorf("describe db %s for ARN: %w", t.ID, err)
	}
	if len(out.DBInstances) == 0 || out.DBInstances[0].DBInstanceArn == nil {
		return nil, fmt.Errorf("%w: rds %s", ErrResourceNotFound, t.ID)
	}
	return out.DBInstances[0].DBInstanceArn, nil
}

func toTagSlice(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func toRDSTags(m map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func copyTags(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
