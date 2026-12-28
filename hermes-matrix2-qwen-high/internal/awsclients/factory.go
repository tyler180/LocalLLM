// Package awsclients provides production AWS SDK v2 implementations of the
// pipeline's tagging interfaces, including cross-account role assumption via
// an allowlist. It is only compiled into the Lambda binary; unit tests use
// fakes and never call AWS.
package awsclients

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"tag-compliance/internal/pipeline"
)

// Factory resolves and caches tagging clients per account and region.
type Factory struct {
	cfg   pipeline.Config
	log   *slog.Logger
	mu    sync.Mutex
	cache map[string]*clientSet

	selfMu   sync.Mutex
	selfAcct string
}

type clientSet struct {
	ec2 pipeline.EC2Tagger
	rds pipeline.RDSTagger
}

// New builds a Factory. cfg supplies the cross-account allowlist and role
// ARN template; log receives structured warnings.
func New(cfg pipeline.Config, log *slog.Logger) *Factory {
	if log == nil {
		log = slog.Default()
	}
	return &Factory{cfg: cfg, log: log, cache: make(map[string]*clientSet)}
}

// EC2 returns an EC2 tagger for the target account and region.
func (f *Factory) EC2(ctx context.Context, accountID, region string) (pipeline.EC2Tagger, error) {
	s, err := f.set(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	return s.ec2, nil
}

// RDS returns an RDS tagger for the target account and region.
func (f *Factory) RDS(ctx context.Context, accountID, region string) (pipeline.RDSTagger, error) {
	s, err := f.set(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	return s.rds, nil
}

// set returns the cached client set for account/region, creating it on first
// use. The mutex is held across creation; client creation is rare (one per
// account/region per invocation) so this is acceptable.
func (f *Factory) set(ctx context.Context, accountID, region string) (*clientSet, error) {
	if accountID == "" || region == "" {
		return nil, fmt.Errorf("account and region are required (got %q/%q)", accountID, region)
	}
	key := accountID + "|" + region

	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.cache[key]; ok {
		return s, nil
	}

	creds, err := f.credentials(ctx, accountID)
	if err != nil {
		return nil, err
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(creds),
	)
	if err != nil {
		return nil, fmt.Errorf("load aws config for %s/%s: %w", accountID, region, err)
	}

	s := &clientSet{
		ec2: &ec2Tagger{c: ec2.NewFromConfig(awsCfg)},
		rds: &rdsTagger{c: rds.NewFromConfig(awsCfg)},
	}
	f.cache[key] = s
	return s, nil
}

// credentials returns the credential provider for the target account: the
// default chain for the Lambda's own account, or an assumed role from the
// allowlist for foreign accounts. A nil provider means "use the default
// chain".
func (f *Factory) credentials(ctx context.Context, accountID string) (aws.CredentialsProvider, error) {
	self, err := f.selfAccount(ctx)
	if err != nil {
		f.log.Warn("self_account_unresolved", "error", err,
			"detail", "treating target account as foreign")
	}
	if self != "" && accountID == self {
		return nil, nil
	}
	if len(f.cfg.AllowedRoleNames) == 0 {
		return nil, fmt.Errorf("no cross-account roles allowlisted (ALLOWED_ROLE_NAMES); cannot reach account %s", accountID)
	}

	stsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load sts config: %w", err)
	}
	stsClient := sts.NewFromConfig(stsCfg)

	var lastErr error
	for _, role := range f.cfg.AllowedRoleNames {
		arn := RoleARN(f.cfg.RoleArnTemplate, accountID, role)
		provider := stscreds.NewAssumeRoleProvider(stsClient, arn)
		if _, err := provider.Retrieve(ctx); err != nil {
			lastErr = err
			f.log.Warn("assume_role_failed", "role_arn", arn, "account", accountID, "error", err)
			continue
		}
		f.log.Info("assumed_cross_account_role", "role_arn", arn, "account", accountID)
		return aws.NewCredentialsCache(provider), nil
	}
	return nil, fmt.Errorf("could not assume any allowlisted role in account %s: %w", accountID, lastErr)
}

// selfAccount resolves (and caches) the account the Lambda runs in.
func (f *Factory) selfAccount(ctx context.Context) (string, error) {
	if f.cfg.SelfAccountID != "" {
		return f.cfg.SelfAccountID, nil
	}
	f.selfMu.Lock()
	defer f.selfMu.Unlock()
	if f.selfAcct != "" {
		return f.selfAcct, nil
	}
	stsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return "", err
	}
	out, err := sts.NewFromConfig(stsCfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("get caller identity: %w", err)
	}
	f.selfAcct = aws.ToString(out.Account)
	return f.selfAcct, nil
}

// RoleARN renders a role ARN from the template, account and role name.
func RoleARN(template, accountID, role string) string {
	arn := strings.ReplaceAll(template, "{account}", accountID)
	return strings.ReplaceAll(arn, "{role}", role)
}

// ---------------------------------------------------------------------------
// EC2 adapter
// ---------------------------------------------------------------------------

type ec2Tagger struct {
	c *ec2.Client
}

var ec2NotFoundCodes = map[string]bool{
	"InvalidInstanceID.NotFound": true,
	"InvalidVolume.NotFound":     true,
}

func (t *ec2Tagger) DescribeInstances(ctx context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, chunk := range chunkIDs(ids, 50) {
		paginator := ec2.NewDescribeInstancesPaginator(t.c, &ec2.DescribeInstancesInput{
			InstanceIds: chunk,
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				if isNotFound(err) && len(chunk) > 1 {
					// Mixed valid/invalid IDs fail the whole call; fall
					// back to per-ID lookups to identify the missing ones.
					subInfos, subMissing, subErr := t.describeInstancesPerID(ctx, chunk)
					infos = append(infos, subInfos...)
					missing = append(missing, subMissing...)
					if subErr != nil {
						return nil, nil, subErr
					}
					continue
				}
				return nil, nil, err
			}
			for _, res := range page.Reservations {
				for _, inst := range res.Instances {
					infos = append(infos, pipeline.ResourceInfo{
						ID:   aws.ToString(inst.InstanceId),
						Tags: toPipelineTags(inst.Tags),
					})
				}
			}
		}
	}
	return infos, missing, nil
}

func (t *ec2Tagger) describeInstancesPerID(ctx context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, id := range ids {
		out, err := t.c.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{id},
		})
		if err != nil {
			if isNotFoundCode(err, "InvalidInstanceID.NotFound") {
				missing = append(missing, id)
				continue
			}
			return nil, nil, err
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				infos = append(infos, pipeline.ResourceInfo{
					ID:   aws.ToString(inst.InstanceId),
					Tags: toPipelineTags(inst.Tags),
				})
			}
		}
	}
	return infos, missing, nil
}

func (t *ec2Tagger) DescribeVolumes(ctx context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, chunk := range chunkIDs(ids, 50) {
		paginator := ec2.NewDescribeVolumesPaginator(t.c, &ec2.DescribeVolumesInput{
			VolumeIds: chunk,
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				if isNotFound(err) && len(chunk) > 1 {
					subInfos, subMissing, subErr := t.describeVolumesPerID(ctx, chunk)
					infos = append(infos, subInfos...)
					missing = append(missing, subMissing...)
					if subErr != nil {
						return nil, nil, subErr
					}
					continue
				}
				return nil, nil, err
			}
			for _, vol := range page.Volumes {
				infos = append(infos, pipeline.ResourceInfo{
					ID:   aws.ToString(vol.VolumeId),
					Tags: toPipelineTags(vol.Tags),
				})
			}
		}
	}
	return infos, missing, nil
}

func (t *ec2Tagger) describeVolumesPerID(ctx context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, id := range ids {
		out, err := t.c.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{id},
		})
		if err != nil {
			if isNotFoundCode(err, "InvalidVolume.NotFound") {
				missing = append(missing, id)
				continue
			}
			return nil, nil, err
		}
		for _, vol := range out.Volumes {
			infos = append(infos, pipeline.ResourceInfo{
				ID:   aws.ToString(vol.VolumeId),
				Tags: toPipelineTags(vol.Tags),
			})
		}
	}
	return infos, missing, nil
}

func (t *ec2Tagger) AddEC2Tags(ctx context.Context, resourceID string, tags []pipeline.Tag) error {
	_, err := t.c.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{resourceID},
		Tags:      toSDKTags(tags),
	})
	return err
}

// ---------------------------------------------------------------------------
// RDS adapter
// ---------------------------------------------------------------------------

type rdsTagger struct {
	c *rds.Client
}

func (t *rdsTagger) DescribeDBInstances(ctx context.Context, ids []string) ([]pipeline.ResourceInfo, []string, error) {
	// The RDS DescribeDBInstances API accepts a single DBInstanceIdentifier,
	// so identifiers are looked up one at a time.
	var infos []pipeline.ResourceInfo
	var missing []string
	for _, id := range ids {
		out, err := t.c.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(id),
		})
		if err != nil {
			if isNotFoundCode(err, "DBInstanceNotFound") {
				missing = append(missing, id)
				continue
			}
			return nil, nil, err
		}
		for _, db := range out.DBInstances {
			infos = append(infos, pipeline.ResourceInfo{
				ID:   aws.ToString(db.DBInstanceIdentifier),
				Tags: toPipelineRDSTags(db.TagList),
			})
		}
	}
	return infos, missing, nil
}

func (t *rdsTagger) AddRDSTags(ctx context.Context, instanceID string, tags []pipeline.Tag) error {
	sdkTags := make([]rdstypes.Tag, 0, len(tags))
	for _, tag := range tags {
		sdkTags = append(sdkTags, rdstypes.Tag{Key: aws.String(tag.Key), Value: aws.String(tag.Value)})
	}
	_, err := t.c.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(instanceID),
		Tags:         sdkTags,
	})
	return err
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func chunkIDs(ids []string, n int) [][]string {
	var out [][]string
	for i := 0; i < len(ids); i += n {
		end := i + n
		if end > len(ids) {
			end = len(ids)
		}
		out = append(out, ids[i:end])
	}
	return out
}

func isNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return ec2NotFoundCodes[apiErr.ErrorCode()] || apiErr.ErrorCode() == "DBInstanceNotFound"
	}
	return false
}

func isNotFoundCode(err error, code string) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == code
	}
	return false
}

func toPipelineTags(in []ec2types.Tag) []pipeline.Tag {
	out := make([]pipeline.Tag, 0, len(in))
	for _, t := range in {
		out = append(out, pipeline.Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return out
}

func toPipelineRDSTags(in []rdstypes.Tag) []pipeline.Tag {
	out := make([]pipeline.Tag, 0, len(in))
	for _, t := range in {
		out = append(out, pipeline.Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return out
}

func toSDKTags(in []pipeline.Tag) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(in))
	for _, t := range in {
		out = append(out, ec2types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return out
}
