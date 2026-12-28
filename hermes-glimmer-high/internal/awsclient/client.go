package awsclient

import (
	"context"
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

	appconfig "example.com/tagcompliance/internal/config"
	"example.com/tagcompliance/internal/event"
	"example.com/tagcompliance/internal/handler"
	"example.com/tagcompliance/internal/retry"
)

// Assumer is the production implementation of handler.Assumer. It
// assumes only allowlisted roles (first entry for the account) in the
// source account and caches the resulting EC2/RDS clients per
// account+region for the lifetime of the Lambda container.
type Assumer struct {
	cfg        appconfig.Config
	base       aws.Config
	mu         sync.Mutex
	clients    map[string]*accountClients
	stsClients map[string]*sts.Client
}

type accountClients struct {
	ec2 *ec2.Client
	rds *rds.Client
}

// NewAssumer builds an Assumer from the handler config. It loads the
// default AWS config (credentials/region from the Lambda runtime
// environment) but never reads credentials directly.
func NewAssumer(ctx context.Context, cfg appconfig.Config) (*Assumer, error) {
	base, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load default AWS config: %w", err)
	}
	return &Assumer{
		cfg:        cfg,
		base:       base,
		clients:    map[string]*accountClients{},
		stsClients: map[string]*sts.Client{},
	}, nil
}

// TaggerFor returns a Tagger bound to account/region.
func (a *Assumer) TaggerFor(ctx context.Context, account, region string) (handler.Tagger, error) {
	roles, ok := a.cfg.RolesFor(account)
	if !ok || len(roles) == 0 {
		return nil, fmt.Errorf("no allowlisted role for account %s", account)
	}
	ac, err := a.accountClients(ctx, account, region, roles[0])
	if err != nil {
		return nil, err
	}
	return &Tagger{ec2: ac.ec2, rds: ac.rds, account: account, region: region}, nil
}

func (a *Assumer) accountClients(ctx context.Context, account, region, roleARN string) (*accountClients, error) {
	key := account + "|" + region
	a.mu.Lock()
	if ac, ok := a.clients[key]; ok {
		a.mu.Unlock()
		return ac, nil
	}
	a.mu.Unlock()

	stsClient := a.stsFor(region)
	creds, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String(a.cfg.RoleSessionName),
		DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		return nil, fmt.Errorf("assume role %s in %s/%s: %w", roleARN, account, region, err)
	}
	if creds.Credentials == nil {
		return nil, fmt.Errorf("assume role %s returned no credentials", roleARN)
	}
	assumed := aws.Credentials{
		AccessKeyID:     aws.ToString(creds.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(creds.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(creds.Credentials.SessionToken),
		Source:          "AssumeRole:" + roleARN,
		CanExpire:       true,
		Expires:         aws.ToTime(creds.Credentials.Expiration),
	}
	assumedCfg := a.base.Copy()
	assumedCfg.Region = region
	assumedCfg.Credentials = credentials.NewStaticCredentialsProvider(
		assumed.AccessKeyID, assumed.SecretAccessKey, assumed.SessionToken)
	ac := &accountClients{
		ec2: ec2.NewFromConfig(assumedCfg),
		rds: rds.NewFromConfig(assumedCfg),
	}
	a.mu.Lock()
	// Another goroutine may have populated the cache while we assumed.
	if existing, ok := a.clients[key]; ok {
		a.mu.Unlock()
		return existing, nil
	}
	a.clients[key] = ac
	a.mu.Unlock()
	return ac, nil
}

func (a *Assumer) stsFor(region string) *sts.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.stsClients[region]; ok {
		return c
	}
	cfg := a.base.Copy()
	cfg.Region = region
	c := sts.NewFromConfig(cfg)
	a.stsClients[region] = c
	return c
}

// Tagger implements handler.Tagger against real EC2/RDS clients.
type Tagger struct {
	ec2     *ec2.Client
	rds     *rds.Client
	account string
	region  string
}

func (t *Tagger) Inspect(ctx context.Context, ref event.ResourceRef) (map[string]string, bool, error) {
	switch ref.Kind {
	case event.KindEC2Instance:
		out, err := t.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{ref.ID},
		})
		if err != nil {
			return nil, false, fmt.Errorf("DescribeInstances %s: %w", ref.ID, err)
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				tags := tagSliceToMap(inst.Tags)
				_, autoscaling := tags["aws:autoscaling:groupName"]
				return tags, autoscaling, nil
			}
		}
		return nil, false, fmt.Errorf("DescribeInstances %s: %w", ref.ID, retry.ErrNotFound)
	case event.KindEBSVolume:
		out, err := t.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{ref.ID},
		})
		if err != nil {
			return nil, false, fmt.Errorf("DescribeVolumes %s: %w", ref.ID, err)
		}
		if len(out.Volumes) == 0 {
			return nil, false, fmt.Errorf("DescribeVolumes %s: %w", ref.ID, retry.ErrNotFound)
		}
		return tagSliceToMap(out.Volumes[0].Tags), false, nil
	case event.KindRDSInstance:
		out, err := t.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(ref.ID),
		})
		if err != nil {
			return nil, false, fmt.Errorf("ListTagsForResource %s: %w", ref.ID, err)
		}
		m := map[string]string{}
		for _, tg := range out.TagList {
			m[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
		return m, false, nil
	default:
		return nil, false, fmt.Errorf("unsupported resource kind %q", ref.Kind)
	}
}

func (t *Tagger) Apply(ctx context.Context, ref event.ResourceRef, tags map[string]string) error {
	switch ref.Kind {
	case event.KindEC2Instance, event.KindEBSVolume:
		ec2Tags := make([]ec2types.Tag, 0, len(tags))
		for k, v := range tags {
			ec2Tags = append(ec2Tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := t.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{ref.ID},
			Tags:      ec2Tags,
		})
		if err != nil {
			return fmt.Errorf("CreateTags %s: %w", ref.ID, err)
		}
		return nil
	case event.KindRDSInstance:
		rdsTags := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err := t.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(ref.ID),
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

func tagSliceToMap(tags []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(tags))
	for _, tg := range tags {
		m[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	return m
}
