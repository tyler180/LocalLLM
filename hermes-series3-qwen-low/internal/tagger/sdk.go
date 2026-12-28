package tagger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithy "github.com/aws/smithy-go"

	"github.com/example/tag-compliance-pipeline/internal/errs"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/policy"
)

// sessionTTL is how long an assumed-role credential is reused before refresh.
// STS tokens are valid for an hour by default; refreshing at 50 minutes keeps
// a comfortable margin.
const sessionTTL = 50 * time.Minute

// awsTagger is the SDK v2 implementation of Tagger bound to one account.
type awsTagger struct {
	ec2     *ec2.Client
	rds     *rds.Client
	region  string
	account string
}

// GetTags implements Tagger.
func (t *awsTagger) GetTags(ctx context.Context, kind events.ResourceKind, id string) (map[string]string, error) {
	switch kind {
	case events.KindInstance:
		return t.ec2InstanceTags(ctx, id)
	case events.KindVolume:
		return t.ec2VolumeTags(ctx, id)
	case events.KindDBInstance:
		return t.rdsTags(ctx, id)
	default:
		return nil, &errs.MalformedError{Reason: "unknown resource kind " + string(kind)}
	}
}

// AddTags implements Tagger using merge-semantics AWS APIs
// (ec2:CreateTags and rds:AddTagsToResource never remove existing tags).
func (t *awsTagger) AddTags(ctx context.Context, kind events.ResourceKind, id string, tags map[string]string) error {
	switch kind {
	case events.KindInstance, events.KindVolume:
		_, err := t.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{id},
			Tags:      ec2TagList(tags),
		})
		return classify(err, id)
	case events.KindDBInstance:
		arn := resourceARN(kind, t.account, t.region, id)
		_, err := t.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: &arn,
			Tags:         rdsTagList(tags),
		})
		return classify(err, id)
	default:
		return &errs.MalformedError{Reason: "unknown resource kind " + string(kind)}
	}
}

func (t *awsTagger) ec2InstanceTags(ctx context.Context, id string) (map[string]string, error) {
	out, err := t.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{id},
	})
	if err != nil {
		return nil, classify(err, id)
	}
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			return ec2TagMap(inst.Tags), nil
		}
	}
	return nil, &errs.NotFoundError{ResourceID: id, Code: "InvalidInstanceID.NotFound"}
}

func (t *awsTagger) ec2VolumeTags(ctx context.Context, id string) (map[string]string, error) {
	out, err := t.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
		VolumeIds: []string{id},
	})
	if err != nil {
		return nil, classify(err, id)
	}
	for _, vol := range out.Volumes {
		return ec2TagMap(vol.Tags), nil
	}
	return nil, &errs.NotFoundError{ResourceID: id, Code: "InvalidVolume.NotFound"}
}

func (t *awsTagger) rdsTags(ctx context.Context, id string) (map[string]string, error) {
	arn := resourceARN(events.KindDBInstance, t.account, t.region, id)
	out, err := t.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
		ResourceName: &arn,
	})
	if err != nil {
		return nil, classify(err, id)
	}
	tags := make(map[string]string, len(out.TagList))
	for _, tg := range out.TagList {
		tags[deref(tg.Key)] = deref(tg.Value)
	}
	return tags, nil
}

// sdkFactory builds SDK-backed taggers, caching sessions per (account,
// region) so bursts of events do not hammer STS.
type sdkFactory struct {
	mu       sync.Mutex
	cache    map[string]*cacheEntry
	cfg      *policy.Config
	homeAcct string
	base     aws.Config
}

type cacheEntry struct {
	tagger  *awsTagger
	expires time.Time
}

// NewSDKFactory builds a factory from the given policy config. The base AWS
// config is loaded from the standard chain (the Lambda execution role).
func NewSDKFactory(ctx context.Context, cfg *policy.Config, homeAccount string) (Factory, error) {
	base, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading base AWS config: %w", err)
	}
	return &sdkFactory{
		cache:    make(map[string]*cacheEntry),
		cfg:      cfg,
		homeAcct: homeAccount,
		base:     base,
	}, nil
}

// Tagger implements Factory. For the home account it uses the Lambda's own
// credentials; for foreign accounts it assumes the allowlisted role with the
// configured external ID.
func (f *sdkFactory) Tagger(ctx context.Context, account, region string) (Tagger, error) {
	if account == "" {
		return nil, &errs.MalformedError{Reason: "empty account for tagger"}
	}
	key := account + "/" + region

	f.mu.Lock()
	defer f.mu.Unlock()
	if ent, ok := f.cache[key]; ok && time.Now().Before(ent.expires) {
		return ent.tagger, nil
	}

	creds := aws.NewCredentialsCache(f.base.Credentials)
	if account != f.homeAcct {
		roleARN, err := f.cfg.RoleARNForAccount(f.homeAcct, account)
		if err != nil {
			return nil, err // policy violation: permanent
		}
		stsClient := sts.NewFromConfig(f.base, func(o *sts.Options) {
			o.Region = region
		})
		provider := stscreds.NewAssumeRoleProvider(stsClient, roleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "tag-compliance"
			if f.cfg.ExternalID != "" {
				o.ExternalID = &f.cfg.ExternalID
			}
		})
		creds = aws.NewCredentialsCache(provider)
	}

	ec2Client := ec2.NewFromConfig(f.base, func(o *ec2.Options) {
		o.Region = region
		o.Credentials = creds
	})
	rdsClient := rds.NewFromConfig(f.base, func(o *rds.Options) {
		o.Region = region
		o.Credentials = creds
	})
	t := &awsTagger{ec2: ec2Client, rds: rdsClient, region: region, account: account}
	f.cache[key] = &cacheEntry{tagger: t, expires: time.Now().Add(sessionTTL)}
	return t, nil
}

// classify maps AWS API errors onto the pipeline error taxonomy. Not-found
// codes become permanent NotFoundError; everything else is wrapped as
// RetryableError carrying the AWS code so errs.Classify can inspect it.
func classify(err error, resourceID string) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		lower := strings.ToLower(code)
		if strings.Contains(lower, "notfound") || strings.Contains(lower, "doesnotexist") {
			return &errs.NotFoundError{ResourceID: resourceID, Code: code}
		}
		return &errs.RetryableError{Code: code, Err: err}
	}
	return err
}

func ec2TagList(tags map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(tags))
	for _, k := range policy.SortedKeys(tags) {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
	}
	return out
}

func rdsTagList(tags map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(tags))
	for _, k := range policy.SortedKeys(tags) {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(tags[k])})
	}
	return out
}

func ec2TagMap(tags []ec2types.Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		out[deref(t.Key)] = deref(t.Value)
	}
	return out
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
