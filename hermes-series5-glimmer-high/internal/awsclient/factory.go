package awsclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdkconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	appconfig "tagcompliance/internal/config"
	"tagcompliance/internal/events"
	"tagcompliance/internal/tagging"
)

// Factory builds ResourceTaggers that assume the allowlisted role in the
// source account. It refuses (tagging.ErrNotAllowlisted) for any account
// not present in config.CrossAccountRoles, so a misconfigured deployment
// cannot tag accounts it was never authorized for.
type Factory struct {
	cfg appconfig.Config
	log *slog.Logger
	// baseConfig is the central-account config used to obtain STS
	// credentials for AssumeRole. Injected in tests; nil in production
	// (LoadDefaultConfig is used).
	baseConfig *aws.Config
	mu         sync.Mutex
	cache      map[string]*accountTagger
}

func NewFactory(cfg appconfig.Config, log *slog.Logger) *Factory {
	if log == nil {
		log = slog.Default()
	}
	return &Factory{cfg: cfg, log: log, cache: map[string]*accountTagger{}}
}

// TaggerFor implements tagging.TaggerFactory.
func (f *Factory) TaggerFor(ctx context.Context, account, region string) (tagging.ResourceTagger, error) {
	roleARN, ok := f.cfg.RoleFor(account)
	if !ok {
		return nil, fmt.Errorf("%w: %s", tagging.ErrNotAllowlisted, account)
	}
	key := account + "|" + region
	f.mu.Lock()
	if t, ok := f.cache[key]; ok {
		f.mu.Unlock()
		return t, nil
	}
	f.mu.Unlock()

	base, err := f.loadBaseConfig(ctx)
	if err != nil {
		return nil, err
	}
	// Assume the allowlisted role in the source account, then build EC2/RDS
	// clients bound to that region and the assumed-role credentials.
	assume := sts.NewFromConfig(*base)
	creds := stscreds.NewAssumeRoleProvider(assume, roleARN)
	acctCfg := aws.Config{
		Region:      region,
		Credentials: creds,
	}
	t := &accountTagger{
		ec2:     ec2.NewFromConfig(acctCfg),
		rds:     rds.NewFromConfig(acctCfg),
		account: account,
		region:  region,
	}
	f.mu.Lock()
	f.cache[key] = t
	f.mu.Unlock()
	return t, nil
}

func (f *Factory) loadBaseConfig(ctx context.Context) (*aws.Config, error) {
	if f.baseConfig != nil {
		return f.baseConfig, nil
	}
	cfg, err := sdkconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load default AWS config: %w", err)
	}
	f.baseConfig = &cfg
	return &cfg, nil
}

type accountTagger struct {
	ec2     *ec2.Client
	rds     *rds.Client
	account string
	region  string
}

var _ tagging.ResourceTagger = (*accountTagger)(nil)

func (t *accountTagger) GetExistingTags(ctx context.Context, ref events.ResourceRef) (map[string]string, error) {
	switch ref.Kind {
	case events.KindEC2Instance:
		out, err := t.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{ref.ID},
		})
		if err != nil {
			return nil, err
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, fmt.Errorf("instance %s not found", ref.ID)
		}
		return tagListToMap(out.Reservations[0].Instances[0].Tags), nil
	case events.KindEBSVolume:
		out, err := t.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{ref.ID},
		})
		if err != nil {
			return nil, err
		}
		if len(out.Volumes) == 0 {
			return nil, fmt.Errorf("volume %s not found", ref.ID)
		}
		return tagListToMap(out.Volumes[0].Tags), nil
	case events.KindRDSInstance:
		out, err := t.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(rdsARN(t.region, t.account, ref.ID)),
		})
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		for _, tg := range out.TagList {
			if tg.Key != nil && tg.Value != nil {
				m[*tg.Key] = *tg.Value
			}
		}
		return m, nil
	default:
		return nil, fmt.Errorf("unsupported resource kind %q", ref.Kind)
	}
}

func (t *accountTagger) ApplyTags(ctx context.Context, ref events.ResourceRef, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	switch ref.Kind {
	case events.KindEC2Instance, events.KindEBSVolume:
		awsTags := make([]types.Tag, 0, len(tags))
		for k, v := range tags {
			awsTags = append(awsTags, types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := t.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{ref.ID},
			Tags:      awsTags,
		})
		return err
	case events.KindRDSInstance:
		rdsTags := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := t.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(rdsARN(t.region, t.account, ref.ID)),
			Tags:         rdsTags,
		})
		return err
	default:
		return fmt.Errorf("unsupported resource kind %q", ref.Kind)
	}
}

func (t *accountTagger) IsAutoScalingManaged(ctx context.Context, ref events.ResourceRef) (bool, error) {
	if ref.Kind != events.KindEC2Instance {
		return false, nil
	}
	out, err := t.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{ref.ID},
	})
	if err != nil {
		return false, err
	}
	if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
		return false, fmt.Errorf("instance %s not found", ref.ID)
	}
	for _, tg := range out.Reservations[0].Instances[0].Tags {
		if aws.ToString(tg.Key) == "aws:autoscaling:groupName" {
			return true, nil
		}
	}
	return false, nil
}

func rdsARN(region, account, identifier string) string {
	return fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, identifier)
}

func tagListToMap(list []types.Tag) map[string]string {
	m := make(map[string]string, len(list))
	for _, tg := range list {
		if tg.Key != nil {
			m[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
	}
	return m
}

var _ = errors.New
