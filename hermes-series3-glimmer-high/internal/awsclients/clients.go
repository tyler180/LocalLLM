// Package awsclients implements processor.ClientFactory with AWS SDK v2.
// The central Lambda assumes the allowlisted cross-account role, then
// builds EC2/RDS clients in the source region with the assumed
// credentials. Assumed credentials and built clients are cached per
// account+region for the life of the Lambda container (credentials are
// refreshed 5 minutes before expiry).
package awsclients

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdtypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/processor"
)

type Factory struct {
	cfg          config.Config
	centralCfg   aws.Config
	sts          *sts.Client
	mu           sync.Mutex
	credsCache   map[string]cachedCreds // key accountID
	clientsCache map[string]processor.AccountClients
}

type cachedCreds struct {
	creds   aws.Credentials
	expires time.Time
}

type accountClients struct {
	ec2 *ec2Client
	rds *rdsClient
}

func (a *accountClients) EC2() processor.EC2Client { return a.ec2 }
func (a *accountClients) RDS() processor.RDSClient { return a.rds }

// New builds a Factory from the Lambda execution role's default credential
// chain (never from a static credential file). It is only called by the
// Lambda entrypoint, never by tests.
func New(ctx context.Context, cfg config.Config) (*Factory, error) {
	central, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load central account AWS config: %w", err)
	}
	return &Factory{
		cfg:          cfg,
		centralCfg:   central,
		sts:          sts.NewFromConfig(central),
		credsCache:   map[string]cachedCreds{},
		clientsCache: map[string]processor.AccountClients{},
	}, nil
}

func (f *Factory) ClientsFor(ctx context.Context, accountID, region string) (processor.AccountClients, error) {
	roleARN, err := f.cfg.RoleARNFor(accountID)
	if err != nil {
		return nil, err
	}
	creds, err := f.assume(ctx, accountID, roleARN)
	if err != nil {
		return nil, err
	}
	key := accountID + "|" + region
	f.mu.Lock()
	defer f.mu.Unlock()
	if cached, ok := f.clientsCache[key]; ok {
		return cached, nil
	}
	acctCfg := f.centralCfg.Copy()
	acctCfg.Region = region
	acctCfg.Credentials = credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)
	cl := &accountClients{
		ec2: &ec2Client{api: ec2.NewFromConfig(acctCfg)},
		rds: &rdsClient{api: rds.NewFromConfig(acctCfg)},
	}
	f.clientsCache[key] = cl
	return cl, nil
}

func (f *Factory) assume(ctx context.Context, accountID, roleARN string) (aws.Credentials, error) {
	f.mu.Lock()
	if cached, ok := f.credsCache[accountID]; ok && time.Now().Add(5*time.Minute).Before(cached.expires) {
		f.mu.Unlock()
		return cached.creds, nil
	}
	f.mu.Unlock()

	out, err := f.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance"),
		DurationSeconds: aws.Int32(int32(f.cfg.AssumeRoleDurationSeconds)),
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("assume role %s in account %s: %w", roleARN, accountID, err)
	}
	if out.Credentials == nil {
		return aws.Credentials{}, fmt.Errorf("assume role %s returned no credentials", roleARN)
	}
	creds := aws.Credentials{
		AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
		Source:          "sts-assume-role:" + roleARN,
	}
	if out.Credentials.Expiration != nil {
		creds.Expires = *out.Credentials.Expiration
	}
	f.mu.Lock()
	f.credsCache[accountID] = cachedCreds{creds: creds, expires: creds.Expires}
	f.mu.Unlock()
	return creds, nil
}

type ec2Client struct{ api *ec2.Client }

func (c *ec2Client) GetTags(ctx context.Context, resourceType, id string) (map[string]string, error) {
	switch resourceType {
	case "instance":
		out, err := c.api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{id},
		})
		if err != nil {
			return nil, err
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, fmt.Errorf("instance %s not found", id)
		}
		return tagListToMap(out.Reservations[0].Instances[0].Tags), nil
	case "volume":
		out, err := c.api.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
			VolumeIds: []string{id},
		})
		if err != nil {
			return nil, err
		}
		if len(out.Volumes) == 0 {
			return nil, fmt.Errorf("volume %s not found", id)
		}
		return tagListToMap(out.Volumes[0].Tags), nil
	default:
		return nil, fmt.Errorf("unsupported EC2 resource type %q", resourceType)
	}
}

func (c *ec2Client) CreateTags(ctx context.Context, resourceType string, ids []string, diff map[string]string) error {
	tags := make([]ec2types.Tag, 0, len(diff))
	for k, v := range diff {
		tags = append(tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := c.api.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: ids,
		Tags:      tags,
	})
	return err
}

type rdsClient struct{ api *rds.Client }

func (c *rdsClient) Describe(ctx context.Context, identifier string) (string, map[string]string, error) {
	out, err := c.api.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
		DBInstanceIdentifier: aws.String(identifier),
	})
	if err != nil {
		return "", nil, err
	}
	if len(out.DBInstances) == 0 {
		return "", nil, fmt.Errorf("db instance %s not found", identifier)
	}
	db := out.DBInstances[0]
	arn := aws.ToString(db.DBInstanceArn)
	tags := make(map[string]string, len(db.TagList))
	for _, t := range db.TagList {
		tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return arn, tags, nil
}

func (c *rdsClient) TagResource(ctx context.Context, arn string, diff map[string]string) error {
	tagList := make([]rdtypes.Tag, 0, len(diff))
	for k, v := range diff {
		tagList = append(tagList, rdtypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := c.api.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(arn),
		Tags:         tagList,
	})
	return err
}

func tagListToMap(list []ec2types.Tag) map[string]string {
	out := make(map[string]string, len(list))
	for _, t := range list {
		if t.Key != nil {
			out[*t.Key] = aws.ToString(t.Value)
		}
	}
	return out
}
