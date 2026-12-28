// Package awsapi defines the narrow interfaces the pipeline uses against AWS
// and concrete AWS SDK v2 implementations. Interfaces keep the pipeline
// testable offline: unit tests inject fakes and never touch the network.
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

	"tagenforcer/internal/events"
)

// ErrResourceNotFound is permanent: the resource was deleted before we could
// tag it. Retrying will never succeed, so the pipeline drops these messages.
var ErrResourceNotFound = errors.New("resource not found")

// TagClient applies tags to one resource kind in one account/region.
type TagClient interface {
	// DescribeTags returns current tags and whether the resource exists.
	DescribeTags(ctx context.Context, resourceID string) (tags map[string]string, exists bool, err error)
	// ApplyTags adds the given tags. Implementations must be idempotent.
	ApplyTags(ctx context.Context, resourceID string, tags map[string]string) error
}

// AccountTagClients resolves a TagClient for an account+region, assuming the
// configured cross-account role when the account is not the pipeline's own.
type AccountTagClients interface {
	For(accountID, region string) (TagClient, error)
}

// --- EC2 (instances + volumes share the EC2 API) ---

type ec2Client struct {
	api    ec2API
	region string
}

type ec2API interface {
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	DescribeVolumes(ctx context.Context, params *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error)
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
}

// NewEC2TagClient wraps a real EC2 client.
func NewEC2TagClient(api ec2API, region string) TagClient {
	return &ec2Client{api: api, region: region}
}

func (c *ec2Client) DescribeTags(ctx context.Context, resourceID string) (map[string]string, bool, error) {
	switch {
	case isInstanceID(resourceID):
		out, err := c.api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{resourceID},
		})
		if err != nil {
			if isNotFoundEC2(err) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("describe instance %s: %w", resourceID, err)
		}
		tags := map[string]string{}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				for _, t := range inst.Tags {
					tags[value(t.Key)] = value(t.Value)
				}
			}
		}
		return tags, true, nil
	case isVolumeID(resourceID):
		out, err := c.api.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{resourceID},
		})
		if err != nil {
			if isNotFoundEC2(err) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("describe volume %s: %w", resourceID, err)
		}
		tags := map[string]string{}
		for _, v := range out.Volumes {
			for _, t := range v.Tags {
				tags[value(t.Key)] = value(t.Value)
			}
		}
		return tags, true, nil
	default:
		return nil, false, fmt.Errorf("unknown EC2 resource id %q", resourceID)
	}
}

func (c *ec2Client) ApplyTags(ctx context.Context, resourceID string, tags map[string]string) error {
	ec2Tags := make([]ec2types.Tag, 0, len(tags))
	for k, v := range tags {
		k, v := k, v
		ec2Tags = append(ec2Tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := c.api.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{resourceID},
		Tags:      ec2Tags,
	})
	if err != nil {
		return fmt.Errorf("create tags on %s: %w", resourceID, err)
	}
	return nil
}

func isInstanceID(id string) bool { return len(id) > 2 && id[:2] == "i-" }
func isVolumeID(id string) bool   { return len(id) > 4 && id[:4] == "vol-" }

func isNotFoundEC2(err error) bool {
	if errors.Is(err, ErrResourceNotFound) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidInstanceID.NotFound", "InvalidVolume.NotFound", "InvalidVolumeID.NotFound":
			return true
		}
	}
	return false
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// --- RDS ---

type rdsClient struct {
	api rdsAPI
}

type rdsAPI interface {
	ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error)
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
}

// NewRDSClient wraps a real RDS client.
func NewRDSClient(api rdsAPI) TagClient { return &rdsClient{api: api} }

func (c *rdsClient) DescribeTags(ctx context.Context, resourceID string) (map[string]string, bool, error) {
	out, err := c.api.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
		ResourceName: aws.String(resourceID),
	})
	if err != nil {
		if isDBNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("list rds tags %s: %w", resourceID, err)
	}
	tags := map[string]string{}
	for _, t := range out.TagList {
		tags[value(t.Key)] = value(t.Value)
	}
	return tags, true, nil
}

func (c *rdsClient) ApplyTags(ctx context.Context, resourceID string, tags map[string]string) error {
	rdsTags := make([]rdstypes.Tag, 0, len(tags))
	for k, v := range tags {
		k, v := k, v
		rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := c.api.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(resourceID),
		Tags:         rdsTags,
	})
	if err != nil {
		if isDBNotFound(err) {
			return fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
		}
		return fmt.Errorf("add rds tags %s: %w", resourceID, err)
	}
	return nil
}

func isDBNotFound(err error) bool {
	var nf *rdstypes.DBInstanceNotFoundFault
	if errors.As(err, &nf) {
		return true
	}
	return errors.Is(err, ErrResourceNotFound)
}

// --- Account-scoped client resolution with cross-account roles ---

// STSAssumeRole is the subset of STS the resolver needs.
type STSAssumeRole interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// ClientFactory builds service clients from credentials. Injected for
// tests; the production implementation builds real EC2/RDS clients.
type ClientFactory func(cfg aws.Config, region string) (TagClient, error)

// RoleResolver assumes allowlisted cross-account roles and returns scoped
// clients per account+region.
type RoleResolver struct {
	baseCfg       aws.Config
	ownAccount    string
	roleName      string
	sessionName   string
	allowlist     map[string]bool
	assumeAPI     STSAssumeRole
	newFactory    ClientFactory
	regionClients map[string]map[string]TagClient // account -> region -> client
	region        string
}

// NewRoleResolver wires the resolver. assumeAPI and newFactory are injected
// so tests run offline.
func NewRoleResolver(baseCfg aws.Config, ownAccount, roleName, sessionName string, allowed []string, region string, assumeAPI STSAssumeRole, newFactory ClientFactory) *RoleResolver {
	allow := map[string]bool{}
	for _, r := range allowed {
		allow[r] = true
	}
	return &RoleResolver{
		baseCfg:       baseCfg,
		ownAccount:    ownAccount,
		roleName:      roleName,
		sessionName:   sessionName,
		allowlist:     allow,
		assumeAPI:     assumeAPI,
		newFactory:    newFactory,
		regionClients: map[string]map[string]TagClient{},
		region:        region,
	}
}

// For returns a TagClient for the account+region, assuming the configured
// role for accounts other than the pipeline's own. Role names not on the
// allowlist are rejected before any API call.
func (r *RoleResolver) For(accountID, region string) (TagClient, error) {
	if region == "" {
		region = r.region
	}
	if byRegion, ok := r.regionClients[accountID]; ok {
		if c, ok := byRegion[region]; ok {
			return c, nil
		}
	}

	if accountID == r.ownAccount {
		// Same-account path: use the pipeline's base credentials.
		cfg := r.baseCfg
		if cfg.Region == "" {
			cfg.Region = region
		}
		c, err := r.newFactory(cfg, region)
		if err != nil {
			return nil, err
		}
		r.cache(accountID, region, c)
		return c, nil
	}

	if !r.allowlist[r.roleName] {
		return nil, fmt.Errorf("role %q is not allowlisted for cross-account tagging", r.roleName)
	}
	roleARN := fmt.Sprintf("arn:aws:iam::%s:role/%s", accountID, r.roleName)
	out, err := r.assumeAPI.AssumeRole(context.Background(), &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(r.sessionName),
	})
	if err != nil {
		return nil, fmt.Errorf("assume role %s: %w", roleARN, err)
	}
	creds := out.Credentials
	staticCfg := r.baseCfg
	staticCfg.Region = region
	staticCfg.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return aws.Credentials{
			AccessKeyID:     value(creds.AccessKeyId),
			SecretAccessKey: value(creds.SecretAccessKey),
			SessionToken:    value(creds.SessionToken),
		}, nil
	})
	c, err := r.newFactory(staticCfg, region)
	if err != nil {
		return nil, err
	}
	r.cache(accountID, region, c)
	return c, nil
}

func (r *RoleResolver) cache(accountID, region string, c TagClient) {
	if _, ok := r.regionClients[accountID]; !ok {
		r.regionClients[accountID] = map[string]TagClient{}
	}
	r.regionClients[accountID][region] = c
}

// ClientForKind returns the right TagClient for a resource kind.
func ClientForKind(kind events.ResourceKind, accountClients AccountTagClients, accountID, region string) (TagClient, error) {
	base, err := accountClients.For(accountID, region)
	if err != nil {
		return nil, err
	}
	switch kind {
	case events.KindEC2Instance, events.KindEBSVolume:
		return base, nil // EC2 client handles both via id prefix
	case events.KindRDSDB:
		return base, nil
	default:
		return nil, fmt.Errorf("unsupported resource kind %q", kind)
	}
}
