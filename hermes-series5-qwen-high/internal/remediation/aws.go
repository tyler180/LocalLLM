package remediation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithy "github.com/aws/smithy-go"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/tags"
)

// EC2API is the subset of the EC2 API used by AWSTagger.
type EC2API interface {
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	DescribeVolumes(ctx context.Context, params *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error)
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
}

// RDSAPI is the subset of the RDS API used by AWSTagger.
type RDSAPI interface {
	ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error)
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
}

// AWSTagger implements Tagger against real EC2/RDS clients. One instance is
// bound to one credential scope (own account or an assumed role) and one
// region; ClientFactory hands out per-account/region instances.
type AWSTagger struct {
	ec2 EC2API
	rds RDSAPI
}

// NewAWSTagger builds a Tagger from pre-built API clients (tests inject
// fakes here).
func NewAWSTagger(ec2Client EC2API, rdsClient RDSAPI) *AWSTagger {
	return &AWSTagger{ec2: ec2Client, rds: rdsClient}
}

func (t *AWSTagger) GetTags(ctx context.Context, ref ResourceRef) ([]tags.Tag, error) {
	switch ref.Type {
	case events.ResourceInstance:
		out, err := t.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{ref.ID},
		})
		if err != nil {
			return nil, classify(err, ref)
		}
		var result []tags.Tag
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				for _, tg := range inst.Tags {
					result = append(result, tags.Tag{Key: aws.ToString(tg.Key), Value: aws.ToString(tg.Value)})
				}
			}
		}
		return result, nil
	case events.ResourceVolume:
		out, err := t.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{ref.ID},
		})
		if err != nil {
			return nil, classify(err, ref)
		}
		var result []tags.Tag
		for _, vol := range out.Volumes {
			for _, tg := range vol.Tags {
				result = append(result, tags.Tag{Key: aws.ToString(tg.Key), Value: aws.ToString(tg.Value)})
			}
		}
		return result, nil
	case events.ResourceDBInst:
		out, err := t.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(ref.ARN),
		})
		if err != nil {
			return nil, classify(err, ref)
		}
		var result []tags.Tag
		for _, tg := range out.TagList {
			result = append(result, tags.Tag{Key: aws.ToString(tg.Key), Value: aws.ToString(tg.Value)})
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported resource type %q", ref.Type)
	}
}

func (t *AWSTagger) ApplyTags(ctx context.Context, ref ResourceRef, add []tags.Tag) error {
	if len(add) == 0 {
		return nil
	}
	switch ref.Type {
	case events.ResourceInstance, events.ResourceVolume:
		sdkTags := make([]ec2types.Tag, 0, len(add))
		for _, tg := range add {
			sdkTags = append(sdkTags, ec2types.Tag{
				Key:   aws.String(tg.Key),
				Value: aws.String(tg.Value),
			})
		}
		_, err := t.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{ref.ID},
			Tags:      sdkTags,
		})
		return classify(err, ref)
	case events.ResourceDBInst:
		sdkTags := make([]rdstypes.Tag, 0, len(add))
		for _, tg := range add {
			sdkTags = append(sdkTags, rdstypes.Tag{
				Key:   aws.String(tg.Key),
				Value: aws.String(tg.Value),
			})
		}
		_, err := t.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(ref.ARN),
			Tags:         sdkTags,
		})
		return classify(err, ref)
	default:
		return fmt.Errorf("unsupported resource type %q", ref.Type)
	}
}

// classify maps SDK errors onto the pipeline error classes. Anything not
// explicitly recognized is treated as retryable by the caller (a generic
// error is not one of the sentinel types), which is the safe default: the
// message redrives and eventually lands on the DLQ rather than being lost.
func classify(err error, ref ResourceRef) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		lower := strings.ToLower(code)
		switch {
		case strings.Contains(lower, "throttl"), code == "RequestLimitExceeded",
			code == "TooManyRequestsException", code == "SlowDown",
			code == "EC2ThrottledException", code == "PriorRequestNotComplete":
			return fmt.Errorf("%w: %s on %s", ErrThrottled, code, ref.ID)
		case strings.Contains(lower, "notfound"), strings.Contains(lower, "doesnotexist"),
			code == "InvalidVolume.NotFound", code == "InvalidInstanceID.NotFound",
			code == "DBInstanceNotFoundFault", code == "DBInstanceNotFound":
			return fmt.Errorf("%w: %s on %s", ErrNotFound, code, ref.ID)
		case strings.Contains(lower, "accessdenied"), strings.Contains(lower, "unauthorized"),
			strings.Contains(lower, "forbidden"), code == "AccessDenied":
			return fmt.Errorf("%w: %s on %s", ErrAccessDenied, code, ref.ID)
		}
	}
	// Network/context-style failures are transient; wrap as-is so the
	// caller's default (retryable) applies.
	return err
}

// STSAPI is the subset of STS used by ClientFactory.
type STSAPI interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// RoleProvider returns the allowlisted role ARN for a target account. It is
// backed by config.Config.RoleARNFor, which enforces the allowlist.
type RoleProvider func(account string) (roleARN string, ok bool)

// ClientFactory builds per-account/region Tagger instances. Requests for the
// pipeline's own account use its own credentials; every other account must
// have an allowlisted role, and the factory refuses to assume anything else
// even if the execution role's IAM policy would permit it.
type ClientFactory struct {
	pipelineAccount string
	roles           RoleProvider
	newClients      func(cfg aws.Config, region string) (EC2API, RDSAPI)
	assume          func(ctx context.Context, region string, roleARN, sessionName string) (aws.Credentials, error)

	// loaded caches clients; guarded by mu. Keyed by account|region.
	mu     sync.Mutex
	loaded map[string]*AWSTagger
}

// ClientFactoryOptions wires a ClientFactory. newClients builds real SDK
// clients in production; tests inject fakes. assume performs the STS call
// (defaults to a real sts.AssumeRole via the provided STS client).
type ClientFactoryOptions struct {
	PipelineAccount string
	Roles           RoleProvider
	NewClients      func(cfg aws.Config, region string) (EC2API, RDSAPI)
	Assume          func(ctx context.Context, region string, roleARN, sessionName string) (aws.Credentials, error)
}

// NewClientFactory validates options and returns a ready factory.
func NewClientFactory(opts ClientFactoryOptions) (*ClientFactory, error) {
	if opts.Roles == nil {
		return nil, errors.New("roles provider is required")
	}
	if opts.NewClients == nil {
		return nil, errors.New("client constructor is required")
	}
	assume := opts.Assume
	if assume == nil {
		return nil, errors.New("assume-role function is required")
	}
	return &ClientFactory{
		pipelineAccount: opts.PipelineAccount,
		roles:           opts.Roles,
		newClients:      opts.NewClients,
		assume:          assume,
		loaded:          map[string]*AWSTagger{},
	}, nil
}

// Tag returns a Tagger scoped to the account and region that owns the
// resource. For accounts other than the pipeline account, an allowlisted
// cross-account role is assumed first; accounts without an allowlisted role
// yield ErrAccessDenied without any AWS call being made.
func (f *ClientFactory) Tag(ctx context.Context, account, region string) (*AWSTagger, error) {
	if account == "" {
		return nil, errors.New("account is required")
	}
	key := account + "|" + region
	f.mu.Lock()
	if t, ok := f.loaded[key]; ok {
		f.mu.Unlock()
		return t, nil
	}
	f.mu.Unlock()

	roleARN, allowed := f.roles(account)
	if account != f.pipelineAccount && !allowed {
		return nil, fmt.Errorf("%w: no allowlisted cross-account role for account %s", ErrAccessDenied, account)
	}

	var cfg aws.Config
	var err error
	if account == f.pipelineAccount || roleARN == "" {
		cfg, err = awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	} else {
		creds, aerr := f.assume(ctx, region, roleARN, "tag-compliance-pipeline")
		if aerr != nil {
			return nil, fmt.Errorf("assume role %s for account %s: %w", roleARN, account, aerr)
		}
		cfg, err = awsconfig.LoadDefaultConfig(ctx,
			awsconfig.WithRegion(region),
			awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
				creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)))
	}
	if err != nil {
		return nil, fmt.Errorf("load aws config for %s/%s: %w", account, region, err)
	}

	ec2Client, rdsClient := f.newClients(cfg, region)
	t := NewAWSTagger(ec2Client, rdsClient)
	f.mu.Lock()
	f.loaded[key] = t
	f.mu.Unlock()
	return t, nil
}
