package awsclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	localconfig "tagpipeline/internal/config"
	"tagpipeline/internal/event"
	"tagpipeline/internal/tagging"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Client implements tagging.Client using AWS SDK v2. Cross-account calls
// assume the configured role (allowlisted by role name) via STS and cache
// the resulting credentials per account. Same-account calls use the
// Lambda's own credentials.
type Client struct {
	cfg     localconfig.Config
	ownAcct string
	mu      sync.Mutex
	clients map[string]*accountClients // key: accountID
}

type accountClients struct {
	ec2 *ec2.Client
	rds *rds.Client
}

// New creates a Client. ownAcct is the Lambda's account ID.
func New(cfg localconfig.Config, ownAcct string) *Client {
	return &Client{cfg: cfg, ownAcct: ownAcct, clients: map[string]*accountClients{}}
}

func (c *Client) clientsFor(ctx context.Context, accountID, region string) (*accountClients, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ac, ok := c.clients[accountID]; ok {
		return ac, nil
	}
	var opts []func(*config.LoadOptions) error
	opts = append(opts, config.WithRegion(region))
	if accountID != c.ownAcct {
		if !c.cfg.RoleAllowed(c.cfg.RoleName) {
			return nil, fmt.Errorf("role %q is not in the allowlist", c.cfg.RoleName)
		}
		// Assume the allowlisted role in the source account.
		baseCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
		if err != nil {
			return nil, err
		}
		stsClient := sts.NewFromConfig(baseCfg)
		assumed, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         aws.String(fmt.Sprintf("arn:aws:iam::%s:role/%s", accountID, c.cfg.RoleName)),
			RoleSessionName: aws.String("tag-pipeline"),
			DurationSeconds: aws.Int32(900),
			ExternalId:      aws.String(c.ownAcct),
		})
		if err != nil {
			return nil, fmt.Errorf("assume role in %s: %w", accountID, err)
		}
		if assumed.Credentials == nil {
			return nil, fmt.Errorf("assume role in %s returned no credentials", accountID)
		}
		cred := aws.Credentials{
			AccessKeyID:     aws.ToString(assumed.Credentials.AccessKeyId),
			SecretAccessKey: aws.ToString(assumed.Credentials.SecretAccessKey),
			SessionToken:    aws.ToString(assumed.Credentials.SessionToken),
			Expires:         aws.ToTime(assumed.Credentials.Expiration),
			Source:          "sts.AssumeRole",
		}
		opts = append(opts, config.WithCredentialsProvider(aws.CredentialsProviderFunc(
			func(ctx context.Context) (aws.Credentials, error) { return cred, nil })))
		_ = credentials.NewStaticCredentialsProvider
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	ac := &accountClients{
		ec2: ec2.NewFromConfig(awsCfg),
		rds: rds.NewFromConfig(awsCfg),
	}
	c.clients[accountID] = ac
	return ac, nil
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "InvalidInstanceID.NotFound") ||
		strings.Contains(msg, "InvalidVolumeID.NotFound") ||
		strings.Contains(msg, "DBInstanceNotFoundFault") ||
		strings.Contains(msg, "InvalidDBInstanceID.NotFound")
}

// ExistingTags reads current tags for the target.
func (c *Client) ExistingTags(ctx context.Context, accountID, region string, t event.Target) (map[string]string, error) {
	ac, err := c.clientsFor(ctx, accountID, region)
	if err != nil {
		return nil, err
	}
	switch t.Type {
	case event.ResourceEBSVolume:
		volOut, err := ac.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{t.ID}})
		if err != nil {
			return nil, classify(err, t.Type)
		}
		if len(volOut.Volumes) == 0 {
			return nil, tagging.ErrNotFound
		}
		return tagsFromEC2(volOut.Volumes[0].Tags), nil
	case event.ResourceEC2Instance:
		out, err := ac.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{t.ID},
		})
		if err != nil {
			return nil, classify(err, t.Type)
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return nil, tagging.ErrNotFound
		}
		return tagsFromEC2(out.Reservations[0].Instances[0].Tags), nil
	case event.ResourceRDSInstance:
		out, err := ac.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{
			DBInstanceIdentifier: aws.String(t.ID),
		})
		if err != nil {
			return nil, classify(err, t.Type)
		}
		if len(out.DBInstances) == 0 {
			return nil, tagging.ErrNotFound
		}
		m := map[string]string{}
		for _, tg := range out.DBInstances[0].TagList {
			m[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
		return m, nil
	}
	return nil, fmt.Errorf("unknown resource type %q", t.Type)
}

// IsAutoscalingManaged reports whether an EC2 instance carries the
// aws:autoscaling:groupName tag.
func (c *Client) IsAutoscalingManaged(ctx context.Context, accountID, region, instanceID string) (bool, error) {
	ac, err := c.clientsFor(ctx, accountID, region)
	if err != nil {
		return false, err
	}
	out, err := ac.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		return false, classify(err, event.ResourceEC2Instance)
	}
	if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
		return false, tagging.ErrNotFound
	}
	for _, tg := range out.Reservations[0].Instances[0].Tags {
		if aws.ToString(tg.Key) == "aws:autoscaling:groupName" {
			return true, nil
		}
	}
	return false, nil
}

// ApplyTags writes tags on the target.
func (c *Client) ApplyTags(ctx context.Context, accountID, region string, t event.Target, tags map[string]string) error {
	ac, err := c.clientsFor(ctx, accountID, region)
	if err != nil {
		return err
	}
	switch t.Type {
	case event.ResourceEC2Instance, event.ResourceEBSVolume:
		var ec2Tags []ec2types.Tag
		for k, v := range tags {
			ec2Tags = append(ec2Tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = ac.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{t.ID},
			Tags:      ec2Tags,
		})
		return classifyErr(err)
	case event.ResourceRDSInstance:
		var rdsTags []rdstypes.Tag
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		_, err = ac.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(t.ID),
			Tags:         rdsTags,
		})
		return classifyErr(err)
	}
	return fmt.Errorf("unknown resource type %q", t.Type)
}

func classify(err error, _ event.ResourceType) error {
	if isNotFound(err) {
		return fmt.Errorf("%w: %s", tagging.ErrNotFound, err)
	}
	if isThrottling(err) {
		return fmt.Errorf("%w: %s", tagging.ErrThrottled, err)
	}
	return err
}

func classifyErr(err error) error {
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return fmt.Errorf("%w: %s", tagging.ErrNotFound, err)
	}
	if isThrottling(err) {
		return fmt.Errorf("%w: %s", tagging.ErrThrottled, err)
	}
	return err
}

func isThrottling(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Throttling") ||
		strings.Contains(msg, "RequestLimitExceeded") ||
		strings.Contains(msg, "TooManyRequestsException") ||
		strings.Contains(msg, "429")
}

func tagsFromEC2(ts []ec2types.Tag) map[string]string {
	m := map[string]string{}
	for _, tg := range ts {
		m[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	return m
}

var _ = time.Now
var _ = errors.New
