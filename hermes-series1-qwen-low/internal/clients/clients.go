// Package clients defines the SDK-facing interfaces the pipeline uses and
// provides AWS SDK v2 implementations (EC2, RDS, STS). Interfaces live here
// so the pipeline package can be tested with fakes, offline.
package clients

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance/internal/policy"
)

// Target identifies where resources live.
type Target struct {
	AccountID string
	Region    string
	// ResourceType is "instance", "volume" or "db".
	ResourceType string
	ResourceIDs  []string
}

// TagReader reads current tags for resources.
type TagReader interface {
	ReadTags(ctx context.Context, tgt Target) (map[string]map[string]string, error)
}

// TagWriter applies tags.
type TagWriter interface {
	AddTags(ctx context.Context, tgt Target, tags map[string]string) error
}

// AccountClient bundles read/write for one account+region.
type AccountClient interface {
	TagReader
	TagWriter
}

// Factory returns an account-scoped client, assuming an allowlisted
// cross-account role when the account is not the pipeline's home account.
type Factory interface {
	For(ctx context.Context, accountID, region, resourceType string) (AccountClient, error)
}

// ---- EC2 / RDS implementations -------------------------------------------

type ec2Client struct{ api *ec2.Client }

func (c *ec2Client) ReadTags(ctx context.Context, tgt Target) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	switch tgt.ResourceType {
	case "instance":
		in, err := c.api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: tgt.ResourceIDs,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range in.Reservations {
			for _, inst := range r.Instances {
				out[aws.ToString(inst.InstanceId)] = tagsToMap(inst.Tags)
			}
		}
	case "volume":
		in, err := c.api.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: tgt.ResourceIDs,
		})
		if err != nil {
			return nil, err
		}
		for _, v := range in.Volumes {
			out[aws.ToString(v.VolumeId)] = tagsToMap(v.Tags)
		}
	default:
		return nil, fmt.Errorf("unsupported resource type %q for EC2", tgt.ResourceType)
	}
	return out, nil
}

func (c *ec2Client) AddTags(ctx context.Context, tgt Target, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	_, err := c.api.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: tgt.ResourceIDs,
		Tags:      mapToTags(tags),
	})
	return err
}

type rdsClient struct{ api *rds.Client }

func (c *rdsClient) ReadTags(ctx context.Context, tgt Target) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	for _, id := range tgt.ResourceIDs {
		in, err := c.api.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(id)})
		if err != nil {
			return nil, err
		}
		tm := map[string]string{}
		for _, t := range in.TagList {
			tm[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		out[id] = tm
	}
	return out, nil
}

func (c *rdsClient) AddTags(ctx context.Context, tgt Target, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	for _, id := range tgt.ResourceIDs {
		_, err := c.api.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(id),
			Tags:         mapToRDSTags(tags),
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func tagsToMap(tags []ec2types.Tag) map[string]string {
	m := map[string]string{}
	for _, t := range tags {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

func mapToTags(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func mapToRDSTags(m map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

// ---- STS assumption --------------------------------------------------------

// Assumer abstracts STS AssumeRolev2 (testable).
type Assumer interface {
	AssumeRoleV2(ctx context.Context, roleARN, sessionName string) (aws.Credentials, error)
}

type stsAssumer struct{ api *sts.Client }

func newSTSAssumer(ctx context.Context, region string) (Assumer, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, err
	}
	return &stsAssumer{api: sts.NewFromConfig(cfg)}, nil
}

func (a *stsAssumer) AssumeRoleV2(ctx context.Context, roleARN, sessionName string) (aws.Credentials, error) {
	out, err := a.api.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(sessionName),
	})
	if err != nil {
		return aws.Credentials{}, err
	}
	c := out.Credentials
	return aws.Credentials{
		AccessKeyID:     aws.ToString(c.AccessKeyId),
		SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken:    aws.ToString(c.SessionToken),
		Expires:         aws.ToTime(c.Expiration),
	}, nil
}

// ---- Factory ----------------------------------------------------------------

type awsFactory struct {
	mu      sync.Mutex
	clients map[string]AccountClient // key: account|region|type
	assumer Assumer
	cfg     *policy.Config
}

// NewAWSFactory builds the production factory. The home account uses the
// Lambda execution role directly; member accounts use the allowlisted
// TagComplianceRole via STS.
func NewAWSFactory(ctx context.Context, cfg *policy.Config) (Factory, error) {
	var assumer Assumer
	if cfg.HomeAccount != "" {
		// Region is irrelevant for the pipeline account's own STS endpoint.
		a, err := newSTSAssumer(ctx, "us-east-1")
		if err != nil {
			return nil, err
		}
		assumer = a
	}
	return &awsFactory{clients: map[string]AccountClient{}, assumer: assumer, cfg: cfg}, nil
}

func (f *awsFactory) For(ctx context.Context, accountID, region, resourceType string) (AccountClient, error) {
	key := accountID + "|" + region + "|" + resourceType
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.clients[key]; ok {
		return c, nil
	}
	credsProvider, err := f.providerFor(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	var (
		c    AccountClient
		ctor func(context.Context) (AccountClient, error)
	)
	if resourceType == "db" {
		ctor = func(ctx context.Context) (AccountClient, error) {
			return newRDSClient(ctx, credsProvider)
		}
	} else {
		ctor = func(ctx context.Context) (AccountClient, error) {
			return newEC2Client(ctx, credsProvider)
		}
	}
	c, err = ctor(ctx)
	if err != nil {
		return nil, err
	}
	f.clients[key] = c
	return c, nil
}

// credsProvider returns an aws.Config-compatible credential source for the
// target account, assuming the allowlisted role when needed.
type credsProvider func(ctx context.Context) (aws.Config, error)

func (f *awsFactory) providerFor(ctx context.Context, accountID, region string) (credsProvider, error) {
	if accountID == f.cfg.HomeAccount {
		return func(ctx context.Context) (aws.Config, error) {
			return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
		}, nil
	}
	roleARN, err := f.cfg.CrossAccountRoleARN(accountID)
	if err != nil {
		return nil, err
	}
	if f.assumer == nil {
		return nil, errors.New("no STS assumer configured for cross-account access")
	}
	assumer := f.assumer
	return func(ctx context.Context) (aws.Config, error) {
		creds, err := assumer.AssumeRoleV2(ctx, roleARN, "tag-compliance-"+accountID)
		if err != nil {
			return aws.Config{}, fmt.Errorf("assume role %s: %w", roleARN, err)
		}
		return awsconfig.LoadDefaultConfig(ctx,
			awsconfig.WithRegion(region),
			awsconfig.WithCredentialsProvider(
				credentialsProviderStatic(creds),
			),
		)
	}, nil
}

func credentialsProviderStatic(creds aws.Credentials) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		if creds.Expires.IsZero() || creds.Expires.Before(time.Now().Add(time.Minute)) {
			return aws.Credentials{}, errors.New("stale credentials")
		}
		return creds, nil
	})
}

func newEC2Client(ctx context.Context, p credsProvider) (AccountClient, error) {
	c, err := p(ctx)
	if err != nil {
		return nil, err
	}
	return &ec2Client{api: ec2.NewFromConfig(c)}, nil
}

func newRDSClient(ctx context.Context, p credsProvider) (AccountClient, error) {
	c, err := p(ctx)
	if err != nil {
		return nil, err
	}
	return &rdsClient{api: rds.NewFromConfig(c)}, nil
}
