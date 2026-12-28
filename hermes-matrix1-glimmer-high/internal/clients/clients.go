// Package clients implements the processor's Tagger and ClientProvider
// interfaces with AWS SDK for Go v2. This package is only exercised
// against real AWS by the deployed Lambda; unit tests use fakes, so no
// test in this repository ever makes an AWS call or reads credentials.
package clients

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"example.com/tagcompliance/internal/config"
	"example.com/tagcompliance/internal/processor"
)

// SDKProvider resolves tagging clients for a source account by assuming
// the allowlisted role for that account. Clients are cached per
// (account, region) for the lifetime of a warm Lambda container.
type SDKProvider struct {
	cfg    config.Config
	base   aws.Config // credentials of the Lambda's own (central) role
	mu     sync.Mutex
	cache  map[string]processor.Clients
	assume func(ctx context.Context, roleARN, sessionName string) (*ststypes.Credentials, error)
}

// NewSDKProvider loads the default AWS config (the Lambda execution role)
// and builds a provider. It must only be called by the Lambda entrypoint.
func NewSDKProvider(ctx context.Context, cfg config.Config) (*SDKProvider, error) {
	base, err := loadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	return NewSDKProviderWithBase(cfg, base), nil
}

func NewSDKProviderWithBase(cfg config.Config, base aws.Config) *SDKProvider {
	p := &SDKProvider{cfg: cfg, base: base, cache: map[string]processor.Clients{}}
	p.assume = func(ctx context.Context, roleARN, sessionName string) (*ststypes.Credentials, error) {
		out, err := sts.NewFromConfig(base).AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         aws.String(roleARN),
			RoleSessionName: aws.String(sessionName),
			DurationSeconds: aws.Int32(3600),
		})
		if err != nil {
			return nil, err
		}
		if out.Credentials == nil {
			return nil, errors.New("sts AssumeRole returned no credentials")
		}
		return out.Credentials, nil
	}
	return p
}

func (p *SDKProvider) ClientsFor(ctx context.Context, accountID, region string) (processor.Clients, error) {
	roleARN, ok := p.cfg.RoleFor(accountID)
	if !ok {
		return processor.Clients{}, fmt.Errorf("no allowlisted role for account %s", accountID)
	}
	key := accountID + "|" + region
	p.mu.Lock()
	if c, ok := p.cache[key]; ok {
		p.mu.Unlock()
		return c, nil
	}
	p.mu.Unlock()

	creds, err := p.assume(ctx, roleARN, "tag-compliance-"+accountID)
	if err != nil {
		return processor.Clients{}, fmt.Errorf("assume role %s for account %s: %w", roleARN, accountID, err)
	}
	assumed := p.base.Copy()
	assumed.Region = region
	assumed.Credentials = credentials.NewStaticCredentialsProvider(
		aws.ToString(creds.AccessKeyId),
		aws.ToString(creds.SecretAccessKey),
		aws.ToString(creds.SessionToken),
	)
	ec2Client := ec2.NewFromConfig(assumed)
	rdsClient := rds.NewFromConfig(assumed)
	clients := processor.Clients{
		EC2: &ec2InstanceTagger{client: ec2Client},
		EBS: &ec2VolumeTagger{client: ec2Client},
		RDS: &rdsTagger{client: rdsClient},
	}
	p.mu.Lock()
	p.cache[key] = clients
	p.mu.Unlock()
	return clients, nil
}

// --- EC2 instances -------------------------------------------------------

type ec2InstanceTagger struct{ client *ec2.Client }

func (t *ec2InstanceTagger) GetTags(ctx context.Context, id string) (map[string]string, error) {
	out, err := t.client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{id},
	})
	if err != nil {
		return nil, err
	}
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			if aws.ToString(inst.InstanceId) == id {
				return tagsFromEC2(inst.Tags), nil
			}
		}
	}
	return nil, fmt.Errorf("instance %s not found", id)
}

func (t *ec2InstanceTagger) ApplyTags(ctx context.Context, id string, tags map[string]string) error {
	_, err := t.client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{id},
		Tags:      toEC2Tags(tags),
	})
	return err
}

// --- EBS volumes ---------------------------------------------------------

type ec2VolumeTagger struct{ client *ec2.Client }

func (t *ec2VolumeTagger) GetTags(ctx context.Context, id string) (map[string]string, error) {
	out, err := t.client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
		VolumeIds: []string{id},
	})
	if err != nil {
		return nil, err
	}
	for _, v := range out.Volumes {
		if aws.ToString(v.VolumeId) == id {
			return tagsFromEC2(v.Tags), nil
		}
	}
	return nil, fmt.Errorf("volume %s not found", id)
}

func (t *ec2VolumeTagger) ApplyTags(ctx context.Context, id string, tags map[string]string) error {
	_, err := t.client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{id},
		Tags:      toEC2Tags(tags),
	})
	return err
}

func tagsFromEC2(ts []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(ts))
	for _, t := range ts {
		if t.Key != nil {
			m[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
	}
	return m
}

func toEC2Tags(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

// --- RDS -----------------------------------------------------------------

type rdsTagger struct{ client *rds.Client }

func (t *rdsTagger) dbInstanceARN(ctx context.Context, identifier string) (string, error) {
	var marker *string
	for {
		out, err := t.client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(identifier),
			Marker:               marker,
		})
		if err != nil {
			return "", err
		}
		for _, db := range out.DBInstances {
			if aws.ToString(db.DBInstanceIdentifier) == identifier && db.DBInstanceArn != nil {
				return aws.ToString(db.DBInstanceArn), nil
			}
		}
		if out.Marker == nil {
			return "", fmt.Errorf("db instance %s not found", identifier)
		}
		marker = out.Marker
	}
}

func (t *rdsTagger) GetTags(ctx context.Context, identifier string) (map[string]string, error) {
	arn, err := t.dbInstanceARN(ctx, identifier)
	if err != nil {
		return nil, err
	}
	out, err := t.client.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
		ResourceName: aws.String(arn),
	})
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(out.TagList))
	for _, e := range out.TagList {
		if e.Key != nil {
			m[aws.ToString(e.Key)] = aws.ToString(e.Value)
		}
	}
	return m, nil
}

func (t *rdsTagger) ApplyTags(ctx context.Context, identifier string, tags map[string]string) error {
	arn, err := t.dbInstanceARN(ctx, identifier)
	if err != nil {
		return err
	}
	entries := make([]rdstypes.Tag, 0, len(tags))
	for k, v := range tags {
		entries = append(entries, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err = t.client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(arn),
		Tags:         entries,
	})
	return err
}
