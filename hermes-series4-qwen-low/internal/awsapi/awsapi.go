// Package awsapi defines the narrow AWS interfaces the pipeline depends on
// plus an SDK v2 implementation. Keeping the surface small makes the
// pipeline fully testable offline with fakes.
package awsapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// ErrRoleNotAllowed is returned when a cross-account role is not on the
// allowlist. This is a permanent configuration error: retrying will not help.
var ErrRoleNotAllowed = errors.New("cross-account role not allowlisted")

// Tag is a key/value tag pair.
type Tag struct {
	Key   string
	Value string
}

// TaggedResource is the minimal view of a resource the pipeline needs.
// ARN is populated for resources whose tag APIs require it (RDS).
type TaggedResource struct {
	ID   string
	ARN  string
	Tags []Tag
}

// EC2API is the subset of EC2 operations used by the pipeline.
type EC2API interface {
	DescribeInstances(ctx context.Context, ids []string) ([]TaggedResource, error)
	DescribeVolumes(ctx context.Context, ids []string) ([]TaggedResource, error)
	CreateTags(ctx context.Context, resourceIDs []string, tags []Tag) error
}

// RDSDAPI is the subset of RDS operations used by the pipeline.
type RDSDAPI interface {
	DescribeDBInstances(ctx context.Context, ids []string) ([]TaggedResource, error)
	AddTagsToResource(ctx context.Context, arn string, tags []Tag) error
}

// ClientFactory returns EC2/RDS clients scoped to an account and region.
// Implementations must handle cross-account role assumption internally.
type ClientFactory interface {
	EC2(ctx context.Context, accountID, region string) (EC2API, error)
	RDS(ctx context.Context, accountID, region string) (RDSDAPI, error)
}

// IsNotFound reports whether an error indicates the resource no longer
// exists (deleted between event emission and processing).
func IsNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidInstanceID.NotFound", "InvalidVolume.NotFound",
			"DBInstanceNotFound", "DBInstanceNotFoundFault":
			return true
		}
	}
	return false
}

// IsThrottling reports whether an error is a throttling error worth retrying.
func IsThrottling(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "Throttling", "ThrottlingException", "RequestLimitExceeded",
			"SlowDown", "TooManyRequestsException", "ThrottledException",
			"RequestThrottledException", "PriorRequestNotComplete",
			"TransactionInProgressException", "ProvisionedThroughputExceededException":
			return true
		}
	}
	return false
}

// toTagMap converts SDK tags to the pipeline Tag slice, skipping nils.
func toTagMap(tags []ec2types.Tag) []Tag {
	out := make([]Tag, 0, len(tags))
	for _, t := range tags {
		if t.Key == nil {
			continue
		}
		out = append(out, Tag{Key: *t.Key, Value: aws.ToString(t.Value)})
	}
	return out
}

func rdsTagsToTags(tags []rdstypes.Tag) []Tag {
	out := make([]Tag, 0, len(tags))
	for _, t := range tags {
		if t.Key == nil {
			continue
		}
		out = append(out, Tag{Key: *t.Key, Value: aws.ToString(t.Value)})
	}
	return out
}

// sdkEC2 implements EC2API with the real EC2 client.
type sdkEC2 struct{ client *ec2.Client }

func (e *sdkEC2) DescribeInstances(ctx context.Context, ids []string) ([]TaggedResource, error) {
	out, err := e.client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: ids,
	})
	if err != nil {
		return nil, err
	}
	var res []TaggedResource
	for _, rsv := range out.Reservations {
		for _, inst := range rsv.Instances {
			res = append(res, TaggedResource{ID: aws.ToString(inst.InstanceId), Tags: toTagMap(inst.Tags)})
		}
	}
	return res, nil
}

func (e *sdkEC2) DescribeVolumes(ctx context.Context, ids []string) ([]TaggedResource, error) {
	out, err := e.client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: ids})
	if err != nil {
		return nil, err
	}
	var res []TaggedResource
	for _, v := range out.Volumes {
		res = append(res, TaggedResource{ID: aws.ToString(v.VolumeId), Tags: toTagMap(v.Tags)})
	}
	return res, nil
}

func (e *sdkEC2) CreateTags(ctx context.Context, resourceIDs []string, tags []Tag) error {
	resources := make([]string, 0, len(resourceIDs))
	for _, id := range resourceIDs {
		resources = append(resources, id)
	}
	_, err := e.client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: resources,
		Tags:      ec2Tags(tags),
	})
	return err
}

func ec2Tags(tags []Tag) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(tags))
	for _, t := range tags {
		k, v := t.Key, t.Value
		out = append(out, ec2types.Tag{Key: &k, Value: &v})
	}
	return out
}

// sdkRDS implements RDSDAPI with the real RDS client.
type sdkRDS struct{ client *rds.Client }

func (r *sdkRDS) DescribeDBInstances(ctx context.Context, ids []string) ([]TaggedResource, error) {
	var res []TaggedResource
	for _, id := range ids {
		out, err := r.client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(id),
		})
		if err != nil {
			return nil, err
		}
		for _, db := range out.DBInstances {
			res = append(res, TaggedResource{
				ID:   aws.ToString(db.DBInstanceIdentifier),
				ARN:  aws.ToString(db.DBInstanceArn),
				Tags: rdsTagsToTags(db.TagList),
			})
		}
	}
	return res, nil
}

func (r *sdkRDS) AddTagsToResource(ctx context.Context, arn string, tags []Tag) error {
	_, err := r.client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(arn),
		Tags:         rdsTags(tags),
	})
	return err
}

func rdsTags(tags []Tag) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(tags))
	for _, t := range tags {
		k, v := t.Key, t.Value
		out = append(out, rdstypes.Tag{Key: &k, Value: &v})
	}
	return out
}

// DBInstanceARN fetches the ARN for an RDS instance by identifier; needed
// because AddTagsToResource requires an ARN.
func DBInstanceARN(ctx context.Context, client *rds.Client, id string) (string, error) {
	out, err := client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(id),
	})
	if err != nil {
		return "", err
	}
	if len(out.DBInstances) == 0 {
		return "", fmt.Errorf("no DB instance %q found", id)
	}
	return aws.ToString(out.DBInstances[0].DBInstanceArn), nil
}

// SDKFactory is the production ClientFactory. It signs directly with the
// Lambda execution role for events from the Lambda's own account and assumes
// an allowlisted role in member accounts. Assumed-role credentials are
// cached per account.
type SDKFactory struct {
	base      aws.Config
	ownAccoun string
	allowed   []string

	mu    sync.Mutex
	creds map[string]*cachedCreds
}

type cachedCreds struct {
	provider  credentials.StaticCredentialsProvider
	expiresAt time.Time
}

// NewSDKFactory builds a factory from a base AWS config. ownAccount is the
// account running the Lambda (AWS_ACCOUNT_ID); allowed is the cross-account
// role allowlist (exact ARNs, "*" wildcards per segment supported).
func NewSDKFactory(base aws.Config, ownAccount string, allowed []string) *SDKFactory {
	return &SDKFactory{
		base:      base,
		ownAccoun: ownAccount,
		allowed:   allowed,
		creds:     map[string]*cachedCreds{},
	}
}

// roleName is the role name assumed in member accounts. It is fixed by
// convention so the Terraform module can create exactly one role per account.
const roleName = "TagComplianceRole"

func (f *SDKFactory) roleARN(accountID string) string {
	return fmt.Sprintf("arn:aws:iam::%s:role/%s", accountID, roleName)
}

// arnAllowed reports whether roleARN matches the allowlist. Each ":"-separated
// segment of the configured pattern may be "*".
func (f *SDKFactory) arnAllowed(roleARN string) bool {
	segs := strings.Split(roleARN, ":")
	for _, pattern := range f.allowed {
		pseg := strings.Split(pattern, ":")
		if len(pseg) != len(segs) {
			continue
		}
		match := true
		for i := range segs {
			if pseg[i] != "*" && pseg[i] != segs[i] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// cfgFor returns an aws.Config scoped to account/region, assuming the
// allowlisted role when the account differs from the Lambda's own account.
func (f *SDKFactory) cfgFor(ctx context.Context, accountID, region string) (aws.Config, error) {
	cfg := f.base.Copy()
	if region != "" {
		cfg.Region = region
	}
	if accountID == "" || accountID == f.ownAccoun {
		return cfg, nil
	}

	arn := f.roleARN(accountID)
	if !f.arnAllowed(arn) {
		return aws.Config{}, fmt.Errorf("%w: %s", ErrRoleNotAllowed, arn)
	}

	f.mu.Lock()
	c, ok := f.creds[accountID]
	f.mu.Unlock()
	if ok && time.Until(c.expiresAt) > 5*time.Minute {
		cfg.Credentials = c.provider
		return cfg, nil
	}

	stsClient := sts.NewFromConfig(f.base, func(o *sts.Options) { o.Region = f.base.Region })
	out, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(arn),
		RoleSessionName: aws.String("tag-compliance-pipeline"),
		DurationSeconds: aws.Int32(3600),
	})
	if err != nil {
		return aws.Config{}, fmt.Errorf("assume role %s: %w", arn, err)
	}
	prov := credentials.NewStaticCredentialsProvider(
		aws.ToString(out.Credentials.AccessKeyId),
		aws.ToString(out.Credentials.SecretAccessKey),
		aws.ToString(out.Credentials.SessionToken),
	)
	exp := time.Now().Add(50 * time.Minute)
	if out.Credentials.Expiration != nil {
		exp = out.Credentials.Expiration.UTC()
	}
	f.mu.Lock()
	f.creds[accountID] = &cachedCreds{provider: prov, expiresAt: exp}
	f.mu.Unlock()

	cfg.Credentials = prov
	return cfg, nil
}

func (f *SDKFactory) EC2(ctx context.Context, accountID, region string) (EC2API, error) {
	cfg, err := f.cfgFor(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	return &sdkEC2{client: ec2.NewFromConfig(cfg)}, nil
}

func (f *SDKFactory) RDS(ctx context.Context, accountID, region string) (RDSDAPI, error) {
	cfg, err := f.cfgFor(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	return &sdkRDS{client: rds.NewFromConfig(cfg)}, nil
}
