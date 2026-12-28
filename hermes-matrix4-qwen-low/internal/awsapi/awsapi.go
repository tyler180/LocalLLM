// Package awsapi wraps the AWS SDK v2 calls the pipeline needs: reading
// current tags and writing missing ones for EC2 instances/volumes and RDS
// instances, including cross-account access via allowlisted roles.
//
// The Tagger interface keeps all AWS access behind a seam so unit tests run
// fully offline against fakes.
package awsapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	sdstypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

// ThrottleError marks a retryable throttling failure.
var ErrThrottled = errors.New("throttled")

// TagError classifies a tagging failure for batch-failure reporting.
type TagError struct {
	ResourceID string
	Retryable  bool
	Err        error
}

func (e *TagError) Error() string { return fmt.Sprintf("tag %s: %v", e.ResourceID, e.Err) }
func (e *TagError) Unwrap() error { return e.Err }

// Tagger is the seam between pipeline logic and AWS.
type Tagger interface {
	// CurrentTags returns the tags currently on the resource.
	CurrentTags(ctx context.Context, account, region, service, resourceID string) (map[string]string, error)
	// AddTags writes the given tags, preserving whatever already exists.
	AddTags(ctx context.Context, account, region, service, resourceID string, tags map[string]string) error
}

// AWSTagger is the production Tagger backed by SDK v2 clients.
type AWSTagger struct {
	ec2 EC2API
	rds RDSAPI
	sts STSAPI
	// assumeRoleName is the role assumed inside foreign accounts.
	assumeRoleName string
	// roleSessionName used for assumed-role sessions.
	roleSessionName string
}

// EC2API is the subset of the EC2 client used here.
type EC2API interface {
	DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error)
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
}

// RDSAPI is the subset of the RDS client used here.
type RDSAPI interface {
	ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error)
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
}

// STSAPI is the subset of the STS client used here.
type STSAPI interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// NewAWSTagger builds a Tagger using default AWS config for the region.
func NewAWSTagger(ctx context.Context, region, assumeRoleName, sessionName string) (*AWSTagger, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return &AWSTagger{
		ec2:             ec2.NewFromConfig(cfg),
		rds:             rds.NewFromConfig(cfg),
		sts:             sts.NewFromConfig(cfg),
		assumeRoleName:  assumeRoleName,
		roleSessionName: sessionName,
	}, nil
}

// NewAWSTaggerFromClients builds a Tagger from injected clients (tests).
func NewAWSTaggerFromClients(ec2c EC2API, rdsc RDSAPI, stsc STSAPI, assumeRoleName, sessionName string) *AWSTagger {
	return &AWSTagger{ec2: ec2c, rds: rdsc, sts: stsc, assumeRoleName: assumeRoleName, roleSessionName: sessionName}
}

// ec2ClientFor returns an EC2 client scoped to the target account, assuming
// a role in that account when it differs from the pipeline's own.
func (t *AWSTagger) ec2ClientFor(ctx context.Context, account, region string) (*ec2.Client, error) {
	cfg, err := t.clientConfig(ctx, account, region)
	if err != nil {
		return nil, err
	}
	return ec2.NewFromConfig(cfg), nil
}

func (t *AWSTagger) rdsClientFor(ctx context.Context, account, region string) (*rds.Client, error) {
	cfg, err := t.clientConfig(ctx, account, region)
	if err != nil {
		return nil, err
	}
	return rds.NewFromConfig(cfg), nil
}

func (t *AWSTagger) clientConfig(ctx context.Context, account, region string) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return aws.Config{}, err
	}
	if account == "" {
		return cfg, nil
	}
	roleARN := fmt.Sprintf("arn:aws:iam::%s:role/%s", account, t.assumeRoleName)
	out, err := t.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(t.roleSessionName),
	})
	if err != nil {
		return aws.Config{}, fmt.Errorf("assume role %s: %w", roleARN, err)
	}
	cred := out.Credentials
	cfg.Credentials = credentialsProviderFromStatic(cred)
	return cfg, nil
}

func credentialsProviderFromStatic(cred *sdstypes.Credentials) aws.CredentialsProviderFunc {
	return func(ctx context.Context) (aws.Credentials, error) {
		if cred == nil {
			return aws.Credentials{}, errors.New("no credentials in AssumeRole response")
		}
		c := aws.Credentials{
			AccessKeyID:     aws.ToString(cred.AccessKeyId),
			SecretAccessKey: aws.ToString(cred.SecretAccessKey),
			SessionToken:    aws.ToString(cred.SessionToken),
		}
		if !cred.Expiration.IsZero() {
			c.Expires = *cred.Expiration
		}
		return c, nil
	}
}

// CurrentTags implements Tagger.
func (t *AWSTagger) CurrentTags(ctx context.Context, account, region, service, resourceID string) (map[string]string, error) {
	switch service {
	case "ec2":
		c, err := t.ec2ClientFor(ctx, account, region)
		if err != nil {
			return nil, err
		}
		out, err := c.DescribeTags(ctx, &ec2.DescribeTagsInput{
			Filters: []ec2types.Filter{{
				Name:   aws.String("resource-id"),
				Values: []string{resourceID},
			}},
		})
		if err != nil {
			return nil, classifyErr(resourceID, err)
		}
		tags := map[string]string{}
		for _, td := range out.Tags {
			if td.Key != nil {
				tags[aws.ToString(td.Key)] = aws.ToString(td.Value)
			}
		}
		return tags, nil
	case "rds":
		c, err := t.rdsClientFor(ctx, account, region)
		if err != nil {
			return nil, err
		}
		arn := fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, resourceID)
		out, err := c.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(arn),
		})
		if err != nil {
			return nil, classifyErr(resourceID, err)
		}
		tags := map[string]string{}
		for _, tg := range out.TagList {
			if tg.Key != nil {
				tags[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
			}
		}
		return tags, nil
	default:
		return nil, fmt.Errorf("unsupported service %q", service)
	}
}

// AddTags implements Tagger. It never removes or overwrites unrelated tags;
// AWS tag APIs are additive/upsert per key.
func (t *AWSTagger) AddTags(ctx context.Context, account, region, service, resourceID string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	switch service {
	case "ec2":
		c, err := t.ec2ClientFor(ctx, account, region)
		if err != nil {
			return err
		}
		tagList := make([]ec2types.Tag, 0, len(tags))
		for k, v := range tags {
			tagList = append(tagList, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = c.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{resourceID},
			Tags:      tagList,
		})
		if err != nil {
			return classifyErr(resourceID, err)
		}
		return nil
	case "rds":
		c, err := t.rdsClientFor(ctx, account, region)
		if err != nil {
			return err
		}
		arn := fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, resourceID)
		tagList := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			tagList = append(tagList, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = c.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(arn),
			Tags:         tagList,
		})
		if err != nil {
			return classifyErr(resourceID, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported service %q", service)
	}
}

// classifyErr marks throttling / transient errors as retryable.
func classifyErr(resourceID string, err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		switch code {
		case "ThrottlingException", "RequestLimitExceeded", "Throttling",
			"TooManyRequestsException", "InternalFailure", "InternalError",
			"ServiceUnavailable", "RequestTimeout":
			return &TagError{ResourceID: resourceID, Retryable: true, Err: fmt.Errorf("%w (%s)", ErrThrottled, code)}
		}
	}
	// Network-ish errors are worth retrying too.
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &TagError{ResourceID: resourceID, Retryable: true, Err: err}
	}
	return &TagError{ResourceID: resourceID, Retryable: false, Err: err}
}

// IsRetryable reports whether a tagger error should be retried.
func IsRetryable(err error) bool {
	var te *TagError
	if errors.As(err, &te) {
		return te.Retryable
	}
	return false
}

// IsThrottle reports whether the error is specifically throttling.
func IsThrottle(err error) bool {
	return errors.Is(err, ErrThrottled)
}

// Exponential backoff with jitter-free deterministic sleeps, capped.
func BackoffDelay(attempt int, base time.Duration) time.Duration {
	const cap = 30 * time.Second
	d := base
	for i := 0; i < attempt && d < cap; i++ {
		d *= 2
	}
	if d > cap {
		d = cap
	}
	return d
}

// ResourceKind maps a resource type to the tagging service.
func ResourceKind(resourceType string) string {
	if strings.EqualFold(resourceType, "db") {
		return "rds"
	}
	return "ec2"
}
