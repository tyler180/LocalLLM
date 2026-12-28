// Package awsclients contains the production AWS SDK v2 adapters. This
// package is the only place that imports the SDK service clients, so the
// tagging/processor logic stays testable offline.
//
// Cross-account access: for a source account other than the handler's, the
// factory assumes the allowlisted role (config.RoleARNByAccount) with a
// fixed session name, then builds service clients from the assumed
// credentials for the event's region. No role is ever assumed that is not
// in the allowlist; the processor enforces that before calling the factory
// and the factory re-checks it.
package awsclients

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdkconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/config"
	"tagcompliance/internal/tagging"
)

// Factory implements tagging.Factory against real AWS APIs.
type Factory struct {
	cfg       config.Config
	base      aws.Config // credentials/region of the handler account
	stsClient *sts.Client
}

// NewFactory loads the default AWS config (environment / instance /
// container credentials, whichever the Lambda runtime provides) and
// returns a Factory. It makes no API calls itself.
func NewFactory(ctx context.Context, cfg config.Config) (*Factory, error) {
	awsCfg, err := sdkconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load default AWS config: %w", err)
	}
	return &Factory{
		cfg:       cfg,
		base:      awsCfg,
		stsClient: sts.NewFromConfig(awsCfg),
	}, nil
}

// EC2For returns an EC2 client for account/region, assuming the
// allowlisted role when the account is not the handler's.
func (f *Factory) EC2For(ctx context.Context, accountID, region string) (tagging.EC2Client, error) {
	cfg, err := f.configFor(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	return &ec2Client{api: ec2.NewFromConfig(cfg)}, nil
}

// RDSFor returns an RDS client for account/region, as above.
func (f *Factory) RDSFor(ctx context.Context, accountID, region string) (tagging.RDSClient, error) {
	cfg, err := f.configFor(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	return &rdsClient{api: rds.NewFromConfig(cfg)}, nil
}

func (f *Factory) configFor(ctx context.Context, accountID, region string) (aws.Config, error) {
	if accountID == f.cfg.HandlerAccountID {
		cfg := f.base
		cfg.Region = region
		return cfg, nil
	}
	roleARN, ok := f.cfg.RoleFor(accountID)
	if !ok {
		return aws.Config{}, fmt.Errorf("refusing cross-account access: no allowlisted role for account %s", accountID)
	}
	// AssumeRole is called with the handler's credentials. The STS call
	// itself is in the handler region only if a region is configured; the
	// SDK resolves one from the base config.
	out, err := f.stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance-pipeline"),
		DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		return aws.Config{}, wrapAWS(err, "")
	}
	if out.Credentials == nil || out.Credentials.AccessKeyId == nil {
		return aws.Config{}, errors.New("AssumeRole returned no credentials")
	}
	creds := aws.Credentials{
		AccessKeyID:     *out.Credentials.AccessKeyId,
		SecretAccessKey: *out.Credentials.SecretAccessKey,
		SessionToken:    valueOrEmpty(out.Credentials.SessionToken),
		Source:          fmt.Sprintf("AssumeRole %s", roleARN),
	}
	if out.Credentials.Expiration != nil {
		creds.CanExpire = true
		creds.Expires = *out.Credentials.Expiration
	}
	cfg := f.base
	cfg.Region = region
	cfg.Credentials = credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)
	return cfg, nil
}

func valueOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// wrapAWS converts SDK errors into tagging.NotFoundError /
// tagging.ThrottleError where the error code identifies them, leaving other
// errors untouched. Throttling detection also lives in tagging.IsThrottling
// as a string fallback for errors not wrapped here.
func wrapAWS(err error, resourceID string) error {
	var apiErr interface{ ErrorCode() string }
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "Throttling", "ThrottlingException", "RequestLimitExceeded",
			"TooManyRequestsException", "ServiceUnavailable", "RequestThrottled":
			return &tagging.ThrottleError{Err: err}
		case "InvalidInstanceID.NotFound", "InvalidVolumeID.NotFound",
			"InvalidDBInstanceIdentifierNotFound", "DBInstanceNotFoundFault",
			"InvalidGroup.NotFound":
			return &tagging.NotFoundError{ResourceID: resourceID, Err: err}
		}
	}
	if strings.Contains(err.Error(), "Throttling") || strings.Contains(err.Error(), "RequestLimitExceeded") {
		return &tagging.ThrottleError{Err: err}
	}
	return err
}

// --- EC2 adapter ---

type ec2Client struct{ api *ec2.Client }

func (c *ec2Client) DescribeInstances(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	out, err := c.api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: ids})
	if err != nil {
		return nil, wrapAWS(err, strings.Join(ids, ","))
	}
	result := make(map[string]map[string]string, len(ids))
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			if inst.InstanceId == nil {
				continue
			}
			result[*inst.InstanceId] = tagsToMap(inst.Tags)
		}
	}
	// IDs not returned are reported as missing so the processor can skip
	// them without failing the whole batch.
	for _, id := range ids {
		if _, ok := result[id]; !ok {
			return result, nil // processor checks per-ID presence
		}
	}
	return result, nil
}

func (c *ec2Client) CreateInstanceTags(ctx context.Context, ids []string, tags []tagging.Tag) error {
	_, err := c.api.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: ids,
		Tags:      toEC2Tags(tags),
	})
	if err != nil {
		return wrapAWS(err, strings.Join(ids, ","))
	}
	return nil
}

func (c *ec2Client) DescribeVolumes(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	out, err := c.api.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: ids})
	if err != nil {
		return nil, wrapAWS(err, strings.Join(ids, ","))
	}
	result := make(map[string]map[string]string, len(ids))
	for _, v := range out.Volumes {
		if v.VolumeId == nil {
			continue
		}
		result[*v.VolumeId] = tagsToMap(v.Tags)
	}
	return result, nil
}

func (c *ec2Client) CreateVolumeTags(ctx context.Context, ids []string, tags []tagging.Tag) error {
	_, err := c.api.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: ids,
		Tags:      toEC2Tags(tags),
	})
	if err != nil {
		return wrapAWS(err, strings.Join(ids, ","))
	}
	return nil
}

// --- RDS adapter ---

type rdsClient struct{ api *rds.Client }

func (c *rdsClient) DescribeDBInstances(ctx context.Context, identifiers []string) (map[string]tagging.RDSResource, error) {
	result := make(map[string]tagging.RDSResource, len(identifiers))
	for _, id := range identifiers {
		out, err := c.api.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(id)})
		if err != nil {
			return nil, wrapAWS(err, id)
		}
		for _, db := range out.DBInstances {
			if db.DBInstanceIdentifier == nil {
				continue
			}
			result[*db.DBInstanceIdentifier] = tagging.RDSResource{
				ARN:  valueOrEmpty(db.DBInstanceArn),
				Tags: rdsTagsToMap(db.TagList),
			}
		}
	}
	return result, nil
}

func (c *rdsClient) AddTagsToResource(ctx context.Context, resourceARN string, tags []tagging.Tag) error {
	_, err := c.api.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(resourceARN),
		Tags:         toRDSTags(tags),
	})
	if err != nil {
		return wrapAWS(err, resourceARN)
	}
	return nil
}

func toEC2Tags(in []tagging.Tag) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(in))
	for _, t := range in {
		out = append(out, ec2types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return out
}

func toRDSTags(in []tagging.Tag) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(in))
	for _, t := range in {
		out = append(out, rdstypes.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return out
}

func tagsToMap(in []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(in))
	for _, t := range in {
		if t.Key != nil {
			m[*t.Key] = valueOrEmpty(t.Value)
		}
	}
	return m
}

func rdsTagsToMap(in []rdstypes.Tag) map[string]string {
	m := make(map[string]string, len(in))
	for _, t := range in {
		if t.Key != nil {
			m[*t.Key] = valueOrEmpty(t.Value)
		}
	}
	return m
}
