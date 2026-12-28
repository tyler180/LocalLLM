// Package tagger applies policy tags to AWS resources using the AWS SDK for
// Go v2, with a dry-run mode that reports the intended actions without
// making any mutating API calls.
package tagger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance/internal/events"
	"github.com/example/tag-compliance/internal/policy"
)

// ErrDryRun signals a successful dry-run evaluation: the tags that would be
// applied are returned in the error-free result, and no API mutation occurs.
var ErrDryRun = errors.New("dry run")

// EC2API is the subset of the EC2 client used by the tagger.
type EC2API interface {
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error)
}

// RDSAPI is the subset of the RDS client used by the tagger.
type RDSAPI interface {
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
	ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error)
}

// STSAPI is the subset of the STS client used for cross-account role assumption.
type STSAPI interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// Tagger applies tags to resources.
type Tagger struct {
	EC2       EC2API
	RDS       RDSAPI
	STS       STSAPI
	DryRun    bool
	Logger    *slog.Logger
	RoleName  string // session name used when assuming cross-account roles
	AssumeFn  func(ctx context.Context, stsClient STSAPI, roleARN, sessionName string) (aws.Config, error)
	CfgFn     func(region string) (aws.Config, error)
}

// Result describes what happened to one resource.
type Result struct {
	Resource  events.Resource
	Applied   map[string]string
	Conflicts []policy.Conflict
	Skipped   bool
	Reason    string
}

// Apply evaluates policy for res and applies the resulting tags. In dry-run
// mode nothing is mutated; the intended tags are returned in Result.Applied.
func (t *Tagger) Apply(ctx context.Context, cfg *policy.Config, res events.Resource) (Result, error) {
	log := t.Logger
	if log == nil {
		log = slog.Default()
	}

	existing, err := t.existingTags(ctx, cfg, res)
	if err != nil {
		return Result{}, fmt.Errorf("read existing tags for %s: %w", res.ID, err)
	}

	decision, err := cfg.Evaluate(res, existing, res.CreatedBy)
	if err != nil {
		return Result{}, err
	}

	result := Result{Resource: res, Applied: decision.Tags, Conflicts: decision.Conflicts}

	if len(decision.Conflicts) > 0 {
		for _, c := range decision.Conflicts {
			log.Warn("tag conflict detected; existing tag preserved unless overwrite is enabled",
				"resource", res.ID, "key", c.Key, "existing", c.Existing, "desired", c.Desired,
				"overwrote", cfg.OverwriteConflicts)
		}
	}

	if t.DryRun {
		log.Info("dry-run: would apply tags", "resource", res.ID, "account", res.AccountID,
			"region", res.Region, "tags", decision.Tags)
		return result, nil
	}

	if len(decision.Tags) == 0 {
		log.Info("resource already compliant", "resource", res.ID)
		return result, nil
	}

	if err := t.applyTags(ctx, cfg, res, decision.Tags); err != nil {
		return result, fmt.Errorf("apply tags to %s: %w", res.ID, err)
	}
	log.Info("tags applied", "resource", res.ID, "account", res.AccountID, "region", res.Region, "tags", decision.Tags)
	return result, nil
}

func (t *Tagger) existingTags(ctx context.Context, cfg *policy.Config, res events.Resource) (map[string]string, error) {
	out := map[string]string{}
	switch res.Service {
	case events.ServiceEC2:
		client, err := t.ec2Client(ctx, cfg, res)
		if err != nil {
			return nil, err
		}
		resp, err := client.DescribeTags(ctx, &ec2.DescribeTagsInput{
			Filters: []ec2types.Filter{{Name: aws.String("resource-id"), Values: []string{res.ID}}},
		})
		if err != nil {
			return nil, err
		}
		for _, tag := range resp.Tags {
			out[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
	case events.ServiceRDS:
		client, err := t.rdsClient(ctx, cfg, res)
		if err != nil {
			return nil, err
		}
		resp, err := client.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(res.ID),
		})
		if err != nil {
			return nil, err
		}
		for _, tag := range resp.TagList {
			out[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
	default:
		return nil, fmt.Errorf("unknown service %q", res.Service)
	}
	return out, nil
}

func (t *Tagger) applyTags(ctx context.Context, cfg *policy.Config, res events.Resource, tags map[string]string) error {
	switch res.Service {
	case events.ServiceEC2:
		client, err := t.ec2Client(ctx, cfg, res)
		if err != nil {
			return err
		}
		list := make([]ec2types.Tag, 0, len(tags))
		for k, v := range tags {
			list = append(list, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = client.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{res.ID},
			Tags:      list,
		})
		return err
	case events.ServiceRDS:
		client, err := t.rdsClient(ctx, cfg, res)
		if err != nil {
			return err
		}
		list := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			list = append(list, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(res.ID),
			Tags:         list,
		})
		return err
	default:
		return fmt.Errorf("unknown service %q", res.Service)
	}
}

// ec2Client returns an EC2 client for the resource's region, assuming the
// allowlisted cross-account role when the resource lives in another account.
func (t *Tagger) ec2Client(ctx context.Context, cfg *policy.Config, res events.Resource) (EC2API, error) {
	awsCfg, err := t.configFor(ctx, cfg, res)
	if err != nil {
		return nil, err
	}
	awsCfg.Region = res.Region
	return ec2.NewFromConfig(awsCfg), nil
}

func (t *Tagger) rdsClient(ctx context.Context, cfg *policy.Config, res events.Resource) (RDSAPI, error) {
	awsCfg, err := t.configFor(ctx, cfg, res)
	if err != nil {
		return nil, err
	}
	awsCfg.Region = res.Region
	return rds.NewFromConfig(awsCfg), nil
}

func (t *Tagger) configFor(ctx context.Context, cfg *policy.Config, res events.Resource) (aws.Config, error) {
	if res.AccountID == cfg.HomeAccount || res.AccountID == "" {
		if t.CfgFn != nil {
			return t.CfgFn(res.Region)
		}
		return aws.Config{}, errors.New("no AWS config function configured")
	}
	roleARN := cfg.AllowedRoles[res.AccountID]
	if roleARN == "" {
		return aws.Config{}, fmt.Errorf("no allowlisted cross-account role for account %s", res.AccountID)
	}
	if t.AssumeFn != nil {
		return t.AssumeFn(ctx, t.STS, roleARN, t.RoleName)
	}
	return aws.Config{}, errors.New("no assume-role function configured")
}

// DefaultAssumeRole performs sts:AssumeRole and returns credentials scoped to
// the assumed role session.
func DefaultAssumeRole(ctx context.Context, client STSAPI, roleARN, sessionName string) (aws.Config, error) {
	resp, err := client.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(sessionName),
	})
	if err != nil {
		return aws.Config{}, fmt.Errorf("assume role %s: %w", roleARN, err)
	}
	creds := resp.Credentials
	if creds == nil {
		return aws.Config{}, errors.New("assume role returned no credentials")
	}
	return aws.Config{
		Credentials: aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			return aws.Credentials{
				AccessKeyID:     aws.ToString(creds.AccessKeyId),
				SecretAccessKey: aws.ToString(creds.SecretAccessKey),
				SessionToken:    aws.ToString(creds.SessionToken),
			}, nil
		}),
	}, nil
}

// sessionNameFor builds a unique-ish STS session name from the event id.
func sessionNameFor(eventID string) string {
	id := strings.ReplaceAll(eventID, "-", "")
	if len(id) > 32 {
		id = id[:32]
	}
	if id == "" {
		id = "tagpipeline"
	}
	return "tag-" + id
}