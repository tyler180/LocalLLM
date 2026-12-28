package tagcompliance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// SDKClient implements TagClient against EC2/RDS in a source account.
// It assumes the allowlisted role for that account (cached per
// account:region) and never uses the Lambda role's credentials against
// foreign accounts. RDS identifiers are resolved to ARNs via
// DescribeDBInstances before tagging.
type SDKClient struct {
	sts     *sts.Client
	cfg     Config
	mu      sync.Mutex
	clients map[string]*accountClients
}

type accountClients struct {
	ec2 *ec2.Client
	rds *rds.Client
}

func NewSDKClient(base aws.Config, cfg Config) *SDKClient {
	return &SDKClient{sts: sts.NewFromConfig(base), cfg: cfg, clients: map[string]*accountClients{}}
}

func (c *SDKClient) accountClientsFor(ctx context.Context, account, region string) (*accountClients, error) {
	key := account + "|" + region
	c.mu.Lock()
	defer c.mu.Unlock()
	if ac, ok := c.clients[key]; ok {
		return ac, nil
	}
	role, ok := c.cfg.Roles[account]
	if !ok {
		return nil, fmt.Errorf("no allowlisted role for account %s", account)
	}
	out, err := c.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(role),
		RoleSessionName: aws.String("tag-compliance"),
		DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		return nil, fmt.Errorf("assume role %s: %w", role, err)
	}
	if out.Credentials == nil {
		return nil, fmt.Errorf("assume role %s returned no credentials", role)
	}
	creds := aws.Credentials{
		AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
		CanExpire:       true,
		Expires:         aws.ToTime(out.Credentials.Expiration),
	}
	acctCfg := aws.Config{Region: region, Credentials: aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return creds, nil
	})}
	ac := &accountClients{ec2: ec2.NewFromConfig(acctCfg), rds: rds.NewFromConfig(acctCfg)}
	c.clients[key] = ac
	return ac, nil
}

func isNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "invalidvolumeid.notfound") ||
		strings.Contains(msg, "invalidinstanceid.notfound") ||
		strings.Contains(msg, "invaliddbinstanceidnotfound") ||
		strings.Contains(msg, "not found")
}

func (c *SDKClient) GetTags(ctx context.Context, account, region, kind, resourceID string) (map[string]string, error) {
	ac, err := c.accountClientsFor(ctx, account, region)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "instance":
		out, err := ac.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{resourceID}})
		if err != nil {
			return nil, maybeNotFound(err)
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, ErrNotFound
		}
		return tagsFromEC2(out.Reservations[0].Instances[0].Tags), nil
	case "volume":
		out, err := ac.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{resourceID}})
		if err != nil {
			return nil, maybeNotFound(err)
		}
		if len(out.Volumes) == 0 {
			return nil, ErrNotFound
		}
		return tagsFromEC2(out.Volumes[0].Tags), nil
	case "dbinstance":
		arn, err := c.dbARN(ctx, ac, resourceID)
		if err != nil {
			return nil, err
		}
		out, err := ac.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(arn)})
		if err != nil {
			return nil, maybeNotFound(err)
		}
		m := map[string]string{}
		for _, t := range out.TagList {
			m[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		return m, nil
	}
	return nil, fmt.Errorf("unknown resource kind %q", kind)
}

func (c *SDKClient) PutTags(ctx context.Context, account, region, kind, resourceID string, tags map[string]string) error {
	ac, err := c.accountClientsFor(ctx, account, region)
	if err != nil {
		return err
	}
	switch kind {
	case "instance", "volume":
		ec2Tags := make([]ec2types.Tag, 0, len(tags))
		for k, v := range tags {
			ec2Tags = append(ec2Tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = ac.ec2.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{resourceID}, Tags: ec2Tags})
		return maybeNotFound(err)
	case "dbinstance":
		arn, err := c.dbARN(ctx, ac, resourceID)
		if err != nil {
			return err
		}
		rdsTags := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = ac.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{ResourceName: aws.String(arn), Tags: rdsTags})
		return maybeNotFound(err)
	}
	return fmt.Errorf("unknown resource kind %q", kind)
}

func (c *SDKClient) dbARN(ctx context.Context, ac *accountClients, id string) (string, error) {
	out, err := ac.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(id)})
	if err != nil {
		return "", maybeNotFound(err)
	}
	if len(out.DBInstances) == 0 {
		return "", ErrNotFound
	}
	return aws.ToString(out.DBInstances[0].DBInstanceArn), nil
}

func tagsFromEC2(ts []ec2types.Tag) map[string]string {
	m := map[string]string{}
	for _, t := range ts {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

func maybeNotFound(err error) error {
	if err != nil && isNotFound(err) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

var _ = errors.Is
