// Package awsclients adapts AWS SDK v2 clients to a small, testable
// ResourceTagger interface. Real implementations assume an allowlisted
// cross-account role, then use that role's credentials to read and tag
// resources in the source account and region.
package awsclients

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/config"
	"tagcompliance/internal/events"
)

// ErrNotFound marks errors for resources that no longer exist. Such
// messages are consumed, not retried.
var ErrNotFound = errors.New("resource not found")

// Tagger reads existing tags and applies additional tags for a resource.
// Implementations must not remove or overwrite existing tags: ApplyTags
// is only ever called with tags the caller has decided are missing.
type Tagger interface {
	GetTags(ctx context.Context, account, region string, target events.Target) (map[string]string, error)
	ApplyTags(ctx context.Context, account, region string, target events.Target, tags map[string]string) error
}

// AssumeRoleFunc assumes a role and returns credentials. Injectable so
// tests never touch STS.
type AssumeRoleFunc func(ctx context.Context, roleARN string) (aws.Credentials, error)

// Assumer caches assumed credentials per role ARN.
type Assumer struct {
	assume AssumeRoleFunc
	mu     sync.Mutex
	cache  map[string]cachedCreds
	now    func() time.Time
}

type cachedCreds struct {
	creds aws.Credentials
}

func NewAssumer(assume AssumeRoleFunc) *Assumer {
	return &Assumer{assume: assume, cache: map[string]cachedCreds{}, now: time.Now}
}

// Credentials returns cached credentials when still valid (with a 60s
// safety margin), otherwise assumes the role again.
func (a *Assumer) Credentials(ctx context.Context, roleARN string) (aws.Credentials, error) {
	a.mu.Lock()
	if c, ok := a.cache[roleARN]; ok && c.creds.Expires.Sub(a.now()) > 60*time.Second {
		cred := c.creds
		a.mu.Unlock()
		return cred, nil
	}
	a.mu.Unlock()

	cred, err := a.assume(ctx, roleARN)
	if err != nil {
		return aws.Credentials{}, err
	}
	a.mu.Lock()
	a.cache[roleARN] = cachedCreds{creds: cred}
	a.mu.Unlock()
	return cred, nil
}

// ClientFactory builds SDK clients for a region using supplied creds.
type ClientFactory interface {
	EC2(region string, creds aws.Credentials) *ec2.Client
	RDS(region string, creds aws.Credentials) *rds.Client
}

// SDKClientFactory is the production factory.
type SDKClientFactory struct{}

func (SDKClientFactory) EC2(region string, creds aws.Credentials) *ec2.Client {
	return ec2.NewFromConfig(aws.Config{Region: region, Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil })})
}
func (SDKClientFactory) RDS(region string, creds aws.Credentials) *rds.Client {
	return rds.NewFromConfig(aws.Config{Region: region, Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil })})
}

// AWSTagger is the production Tagger. It never uses the Lambda's own
// credentials against source accounts: it always assumes the allowlisted
// role for the event's account first.
type AWSTagger struct {
	cfg     config.Config
	assumer *Assumer
	factory ClientFactory
	base    aws.Config
}

// NewAWSTagger builds a production tagger. base is the Lambda's own
// config (used only to talk to STS in the central account).
func NewAWSTagger(cfg config.Config, base aws.Config, assume AssumeRoleFunc) *AWSTagger {
	return &AWSTagger{cfg: cfg, assumer: NewAssumer(assume), factory: SDKClientFactory{}, base: base}
}

func (t *AWSTagger) credsFor(ctx context.Context, account string) (aws.Credentials, error) {
	roleARN := t.cfg.RoleARNFor(account)
	if roleARN == "" {
		return aws.Credentials{}, fmt.Errorf("no allowlisted role for account %s", account)
	}
	return t.assumer.Credentials(ctx, roleARN)
}

func (t *AWSTagger) GetTags(ctx context.Context, account, region string, target events.Target) (map[string]string, error) {
	creds, err := t.credsFor(ctx, account)
	if err != nil {
		return nil, err
	}
	switch target.Type {
	case events.ResourceEC2Instance:
		out, err := t.factory.EC2(region, creds).DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{target.ID},
		})
		if err != nil {
			return nil, classifyEC2Error(err)
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, target.ID)
		}
		return tagSliceToMap(out.Reservations[0].Instances[0].Tags), nil
	case events.ResourceEBSVolume:
		out, err := t.factory.EC2(region, creds).DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{target.ID},
		})
		if err != nil {
			return nil, classifyEC2Error(err)
		}
		if len(out.Volumes) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, target.ID)
		}
		return tagSliceToMap(out.Volumes[0].Tags), nil
	case events.ResourceRDSInstance:
		out, err := t.factory.RDS(region, creds).DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(target.ID),
		})
		if err != nil {
			return nil, classifyRDSError(err)
		}
		if out.DBInstances == nil || len(out.DBInstances) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, target.ID)
		}
		return rdsTagSliceToMap(out.DBInstances[0].TagList), nil
	default:
		return nil, fmt.Errorf("unsupported resource type %q", target.Type)
	}
}

func (t *AWSTagger) ApplyTags(ctx context.Context, account, region string, target events.Target, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	creds, err := t.credsFor(ctx, account)
	if err != nil {
		return err
	}
	switch target.Type {
	case events.ResourceEC2Instance, events.ResourceEBSVolume:
		// EC2 CreateTags is idempotent and only adds/updates the keys
		// supplied; callers supply only missing keys.
		_, err := t.factory.EC2(region, creds).CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{target.ID},
			Tags:      toEC2Tags(tags),
		})
		return classifyEC2Error(err)
	case events.ResourceRDSInstance:
		_, err := t.factory.RDS(region, creds).AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(target.ID),
			Tags:         toRDSTags(tags),
		})
		return classifyRDSError(err)
	default:
		return fmt.Errorf("unsupported resource type %q", target.Type)
	}
}

func tagSliceToMap(in []types.Tag) map[string]string {
	out := map[string]string{}
	for _, t := range in {
		if t.Key != nil && t.Value != nil {
			out[*t.Key] = *t.Value
		}
	}
	return out
}

func toEC2Tags(m map[string]string) []types.Tag {
	out := make([]types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func rdsTagSliceToMap(in []rdstypes.Tag) map[string]string {
	out := map[string]string{}
	for _, t := range in {
		if t.Key != nil && t.Value != nil {
			out[*t.Key] = *t.Value
		}
	}
	return out
}

func toRDSTags(m map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

// STSDerivedConfig is a helper for tests and documentation: the Lambda
// loads its own config with awsconfig.LoadDefaultConfig, then wraps
// AssumeRole with it.
func LoadBaseConfig(ctx context.Context, region string) (aws.Config, error) {
	return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
}

// AssumeRoleWith builds an AssumeRoleFunc from a base config.
func AssumeRoleWith(base aws.Config) AssumeRoleFunc {
	return func(ctx context.Context, roleARN string) (aws.Credentials, error) {
		out, err := sts.NewFromConfig(base).AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         aws.String(roleARN),
			RoleSessionName: aws.String("tag-compliance"),
			DurationSeconds: aws.Int32(900),
		})
		if err != nil {
			return aws.Credentials{}, err
		}
		if out.Credentials == nil {
			return aws.Credentials{}, fmt.Errorf("AssumeRole returned no credentials for %s", roleARN)
		}
		return aws.Credentials{
			AccessKeyID:     *out.Credentials.AccessKeyId,
			SecretAccessKey: *out.Credentials.SecretAccessKey,
			SessionToken:    deref(out.Credentials.SessionToken),
			Source:          fmt.Sprintf("sts-assume-role:%s", roleARN),
			CanExpire:       true,
			Expires:         *out.Credentials.Expiration,
		}, nil
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func classifyEC2Error(err error) error {
	if err == nil {
		return nil
	}
	if IsNotFound(err) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

func classifyRDSError(err error) error {
	if err == nil {
		return nil
	}
	if IsNotFound(err) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

var _ = strings.Contains
var _ = credentials.NewStaticCredentialsProvider
