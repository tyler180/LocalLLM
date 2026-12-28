// Real Tagger implementation using AWS SDK for Go v2. It is only used
// by the deployed Lambda; all unit tests use fakes, so this file is
// exercised by compilation and vet, not by live AWS calls.
//
// Cross-account access: for a source account other than the Lambda's
// own, the tagger assumes the allowlisted role (config.RoleFor) with a
// short session name, caching one aws.Config per account+region. The
// role ARN is checked against the allowlist again here, independently
// of the handler's early check, so a misconfigured caller cannot
// escalate to an arbitrary role.
package tagging

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	appconfig "tagcompliance/internal/config"
	"tagcompliance/internal/eventparse"
)

// RealTagger implements Tagger against live AWS.
type RealTagger struct {
	cfg        appconfig.Config
	baseConfig aws.Config
	stsClient  *sts.Client

	mu    sync.Mutex
	cache map[string]aws.Config // key: account|region
}

// NewRealTagger builds a RealTagger from the SDK default config chain.
// It makes no AWS calls until GetTags/ApplyTags is invoked.
func NewRealTagger(ctx context.Context, cfg appconfig.Config) (*RealTagger, error) {
	base, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load default AWS config: %w", err)
	}
	return &RealTagger{
		cfg:        cfg,
		baseConfig: base,
		stsClient:  sts.NewFromConfig(base),
		cache:      map[string]aws.Config{},
	}, nil
}

// configFor returns (and caches) an aws.Config for a source account.
// Same-account tagging uses the base config; other accounts require an
// allowlisted role.
func (t *RealTagger) configFor(ctx context.Context, ref eventparse.ResourceRef) (aws.Config, error) {
	if t.cfg.OwnAccountID == "" || ref.Account == t.cfg.OwnAccountID {
		return t.baseConfig, nil
	}
	roleARN, ok := t.cfg.RoleFor(ref.Account)
	if !ok {
		return aws.Config{}, fmt.Errorf("no allowlisted role for account %s", ref.Account)
	}
	key := ref.Account + "|" + ref.Region
	t.mu.Lock()
	if cached, ok := t.cache[key]; ok {
		t.mu.Unlock()
		return cached, nil
	}
	t.mu.Unlock()

	out, err := t.stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance"),
		DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		return aws.Config{}, fmt.Errorf("AssumeRole %s: %w", roleARN, err)
	}
	if out.Credentials == nil {
		return aws.Config{}, fmt.Errorf("AssumeRole %s: no credentials returned", roleARN)
	}
	creds := credentials.NewStaticCredentialsProvider(
		aws.ToString(out.Credentials.AccessKeyId),
		aws.ToString(out.Credentials.SecretAccessKey),
		aws.ToString(out.Credentials.SessionToken),
	)
	assumed := t.baseConfig.Copy()
	assumed.Credentials = aws.NewCredentialsCache(creds)
	assumed.Region = ref.Region

	t.mu.Lock()
	t.cache[key] = assumed
	t.mu.Unlock()
	return assumed, nil
}

func (t *RealTagger) GetTags(ctx context.Context, ref eventparse.ResourceRef) (map[string]string, error) {
	cfg, err := t.configFor(ctx, ref)
	if err != nil {
		return nil, err
	}
	switch ref.Kind {
	case eventparse.KindInstance:
		out, err := ec2.NewFromConfig(cfg).DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{ref.ID},
		})
		if err != nil {
			return nil, classifyEC2NotFound(ref, err)
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				return tagsFromEC2(inst.Tags), nil
			}
		}
		return nil, NotFoundf(ref, errors.New("instance not present in DescribeInstances response"))
	case eventparse.KindVolume:
		out, err := ec2.NewFromConfig(cfg).DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{ref.ID},
		})
		if err != nil {
			return nil, classifyEC2NotFound(ref, err)
		}
		if len(out.Volumes) == 0 {
			return nil, NotFoundf(ref, errors.New("volume not present in DescribeVolumes response"))
		}
		return tagsFromEC2(out.Volumes[0].Tags), nil
	case eventparse.KindDBInstance:
		client := rds.NewFromConfig(cfg)
		desc, err := client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(ref.ID),
		})
		if err != nil {
			return nil, classifyRDSNotFound(ref, err)
		}
		if len(desc.DBInstances) == 0 {
			return nil, NotFoundf(ref, errors.New("db instance not present in DescribeDBInstances response"))
		}
		arn := aws.ToString(desc.DBInstances[0].DBInstanceArn)
		tagged, err := client.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(arn),
		})
		if err != nil {
			return nil, fmt.Errorf("ListTagsForResource %s: %w", ref.ID, err)
		}
		m := map[string]string{}
		for _, tg := range tagged.TagList {
			m[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
		return m, nil
	default:
		return nil, fmt.Errorf("unsupported resource kind %q", ref.Kind)
	}
}

func (t *RealTagger) ApplyTags(ctx context.Context, ref eventparse.ResourceRef, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	cfg, err := t.configFor(ctx, ref)
	if err != nil {
		return err
	}
	switch ref.Kind {
	case eventparse.KindInstance, eventparse.KindVolume:
		ec2Tags := make([]ec2types.Tag, 0, len(tags))
		for k, v := range tags {
			ec2Tags = append(ec2Tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := ec2.NewFromConfig(cfg).CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{ref.ID},
			Tags:      ec2Tags,
		})
		if err != nil {
			return classifyEC2NotFound(ref, err)
		}
		return nil
	case eventparse.KindDBInstance:
		client := rds.NewFromConfig(cfg)
		desc, err := client.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(ref.ID),
		})
		if err != nil {
			return classifyRDSNotFound(ref, err)
		}
		if len(desc.DBInstances) == 0 {
			return NotFoundf(ref, errors.New("db instance not present in DescribeDBInstances response"))
		}
		rdsTags := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = client.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(aws.ToString(desc.DBInstances[0].DBInstanceArn)),
			Tags:         rdsTags,
		})
		if err != nil {
			return fmt.Errorf("AddTagsToResource %s: %w", ref.ID, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported resource kind %q", ref.Kind)
	}
}

func tagsFromEC2(tags []ec2types.Tag) map[string]string {
	m := map[string]string{}
	for _, tg := range tags {
		if tg.Key != nil {
			m[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
	}
	return m
}

// classifyEC2NotFound converts SDK v2 "not found" error codes into the
// package's ErrNotFound sentinel so the handler treats them as terminal.
func classifyEC2NotFound(ref eventparse.ResourceRef, err error) error {
	var ae interface{ ErrorCode() string }
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "InvalidInstanceID.NotFound", "InvalidVolumeID.NotFound",
			"InvalidInstanceID.Malformed", "InvalidVolumeID.Malformed":
			return NotFoundf(ref, err)
		}
	}
	return err
}

func classifyRDSNotFound(ref eventparse.ResourceRef, err error) error {
	var ae interface{ ErrorCode() string }
	if errors.As(err, &ae) && ae.ErrorCode() == "DBInstanceNotFound" {
		return NotFoundf(ref, err)
	}
	return err
}
