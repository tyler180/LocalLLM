// Package awsapi contains the AWS SDK v2 implementations of the tagger's
// ResourceTagger interface, including cross-account role assumption and
// throttle detection. Nothing in this package is exercised in tests; tests
// use fakes from internal/tagger.
package awsapi

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"tagpipeline/internal/tagger"
)

// throttleCodes are the AWS error codes that mean "retry later".
var throttleCodes = map[string]bool{
	"RequestLimitExceeded":           true,
	"Throttling":                     true,
	"ThrottlingException":            true,
	"ThrottledException":             true,
	"SlowDown":                       true,
	"TooManyRequestsException":       true,
	"TransactionInProgressException": true,
}

func classify(err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		switch code {
		case "InvalidInstanceID.NotFound", "InvalidVolume.NotFound",
			"InvalidDBInstanceID.NotFound", "DBInstanceNotFound",
			"DBInstanceNotFoundFault", "InvalidVolumeID.NotFound":
			return fmt.Errorf("%w: %s", tagger.ErrMissingResource, code)
		case "DryRunOperation":
			// EC2 returns this "error" when DryRun succeeds: permissions
			// verified, no mutation performed.
			return nil
		}
		if throttleCodes[code] {
			return &tagger.ThrottleError{Service: code}
		}
	}
	return err
}

// CredentialProvider produces AWS configs per account, caching assumed-role
// credentials. Accounts equal to the pipeline account use the default chain.
type CredentialProvider struct {
	PipelineAccount string
	RoleArnFor      func(account string) (string, bool)
	SessionName     string
	mu              sync.Mutex
	cache           map[string]aws.Config
}

// NewCredentialProvider builds a provider; roleArnFor maps account -> role.
func NewCredentialProvider(pipelineAccount string, roleArnFor func(string) (string, bool)) *CredentialProvider {
	return &CredentialProvider{
		PipelineAccount: pipelineAccount,
		RoleArnFor:      roleArnFor,
		SessionName:     "tag-pipeline",
		cache:           map[string]aws.Config{},
	}
}

// ConfigFor returns an AWS config for the account.
func (p *CredentialProvider) ConfigFor(ctx context.Context, account string) (aws.Config, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.cache[account]; ok {
		return c, nil
	}
	base, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	if err != nil {
		return aws.Config{}, fmt.Errorf("load default config: %w", err)
	}
	if account == "" || account == p.PipelineAccount {
		p.cache[account] = base
		return base, nil
	}
	roleArn, ok := p.RoleArnFor(account)
	if !ok || roleArn == "" {
		return aws.Config{}, fmt.Errorf("no allowlisted role for account %s", account)
	}
	stsClient := sts.NewFromConfig(base)
	creds := aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(stsClient, roleArn, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = p.SessionName
	}))
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion(base.Region),
		config.WithCredentialsProvider(creds),
		config.WithRetryMaxAttempts(4),
	)
	if err != nil {
		return aws.Config{}, fmt.Errorf("load assumed-role config: %w", err)
	}
	p.cache[account] = cfg
	return cfg, nil
}

// EC2Tagger implements tagger.ResourceTagger for EC2 instances and volumes.
type EC2Tagger struct {
	Provider *CredentialProvider
	mu       sync.Mutex
	clients  map[string]*ec2.Client // keyed by account
}

// NewEC2Tagger builds an EC2 tagger for a given resource kind.
func NewEC2Tagger(provider *CredentialProvider) *EC2Tagger {
	return &EC2Tagger{Provider: provider, clients: map[string]*ec2.Client{}}
}

func (t *EC2Tagger) Kind() string { return "ec2" }

func (t *EC2Tagger) client(ctx context.Context, account string) (*ec2.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c, ok := t.clients[account]; ok {
		return c, nil
	}
	cfg, err := t.Provider.ConfigFor(ctx, account)
	if err != nil {
		return nil, err
	}
	c := ec2.NewFromConfig(cfg)
	t.clients[account] = c
	return c, nil
}

// EnsureTags implements tagger.ResourceTagger.
func (t *EC2Tagger) EnsureTags(ctx context.Context, account, region, resourceID string, tags map[string]string, dryRun bool) error {
	// region-specific client
	cfg, err := t.Provider.ConfigFor(ctx, account)
	if err != nil {
		return err
	}
	cfg.Region = region
	client := ec2.NewFromConfig(cfg)

	existing, err := client.DescribeTags(ctx, &ec2.DescribeTagsInput{
		Filters: []ec2types.Filter{{Name: aws.String("resource-id"), Values: []string{resourceID}}},
	})
	if err != nil {
		return classify(err)
	}
	var add []ec2types.Tag
	for _, et := range existing.Tags {
		if k := aws.ToString(et.Key); tags[k] == aws.ToString(et.Value) {
			delete(tags, k) // already correct, nothing to do
		}
	}
	if len(tags) == 0 {
		return nil
	}
	for k, v := range tags {
		add = append(add, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err = client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{resourceID},
		Tags:      add,
		DryRun:    aws.Bool(dryRun),
	})
	return classify(err)
}

// RDSTagger implements tagger.ResourceTagger for RDS instances.
type RDSTagger struct{ Provider *CredentialProvider }

// NewRDSTagger builds an RDS tagger.
func NewRDSTagger(provider *CredentialProvider) *RDSTagger { return &RDSTagger{Provider: provider} }

// Kind implements tagger.ResourceTagger.
func (t *RDSTagger) Kind() string { return "rds" }

// EnsureTags implements tagger.ResourceTagger. RDS has no DryRun for
// AddTagsResource, so dry-run plans are logged upstream and skipped here.
func (t *RDSTagger) EnsureTags(ctx context.Context, account, region, resourceID string, tags map[string]string, dryRun bool) error {
	if dryRun {
		return nil
	}
	cfg, err := t.Provider.ConfigFor(ctx, account)
	if err != nil {
		return err
	}
	cfg.Region = region
	client := rds.NewFromConfig(cfg)
	arn := fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, resourceID)

	existing, err := client.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
		ResourceName: aws.String(arn),
	})
	if err != nil {
		return classify(err)
	}
	var add []rdstypes.Tag
	for _, et := range existing.TagList {
		if k := aws.ToString(et.Key); tags[k] == aws.ToString(et.Value) {
			delete(tags, k)
		}
	}
	if len(tags) == 0 {
		return nil
	}
	for k, v := range tags {
		add = append(add, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err = client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(arn),
		Tags:         add,
	})
	return classify(err)
}
