package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/tagging"
)

type ec2Client struct{ c *ec2.Client }

func (e *ec2Client) GetInstance(ctx context.Context, id string) (map[string]string, bool, error) {
	out, err := e.c.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if err != nil {
		return nil, false, err
	}
	if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
		return nil, false, fmt.Errorf("InvalidInstanceID.NotFound: %s", id)
	}
	inst := out.Reservations[0].Instances[0]
	tags := make(map[string]string, len(inst.Tags))
	as := false
	for _, t := range inst.Tags {
		if t.Key != nil {
			tags[*t.Key] = aws.ToString(t.Value)
			if *t.Key == "aws:autoscaling:groupName" {
				as = true
			}
		}
	}
	return tags, as, nil
}

func (e *ec2Client) CreateTags(ctx context.Context, id string, tags map[string]string) error {
	_, err := e.c.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{id}, Tags: toSDKTags(tags)})
	return err
}

func (e *ec2Client) CreateVolumeTags(ctx context.Context, id string) (map[string]string, error) {
	out, err := e.c.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{id}})
	if err != nil {
		return nil, err
	}
	if len(out.Volumes) == 0 {
		return nil, fmt.Errorf("InvalidVolume.NotFound: %s", id)
	}
	tags := make(map[string]string, len(out.Volumes[0].Tags))
	for _, t := range out.Volumes[0].Tags {
		if t.Key != nil {
			tags[*t.Key] = aws.ToString(t.Value)
		}
	}
	return tags, nil
}

func (e *ec2Client) ApplyVolumeTags(ctx context.Context, id string, tags map[string]string) error {
	_, err := e.c.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{id}, Tags: toSDKTags(tags)})
	return err
}

func toSDKTags(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		k, v := k, v
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

type rdsClient struct{ c *rds.Client }

func (r *rdsClient) GetDBInstanceTags(ctx context.Context, id string) (map[string]string, error) {
	out, err := r.c.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(id)})
	if err != nil {
		return nil, err
	}
	tags := make(map[string]string, len(out.TagList))
	for _, t := range out.TagList {
		if t.Key != nil {
			tags[*t.Key] = aws.ToString(t.Value)
		}
	}
	return tags, nil
}

func (r *rdsClient) AddTags(ctx context.Context, id string, tags map[string]string) error {
	lt := make([]rdstypes.Tag, 0, len(tags))
	for k, v := range tags {
		k, v := k, v
		lt = append(lt, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := r.c.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{ResourceName: aws.String(id), Tags: lt})
	return err
}

// clientFactory caches assumed-role clients per (account, region).
type clientFactory struct {
	mu      sync.Mutex
	sts     *sts.Client
	allowed map[string]string // account -> role ARN
	cache   map[string]*cachedClients
	// base credentials provider for the STS client is supplied by the
	// Lambda execution role (aws-sdk-go-v2 default chain via env).
	base aws.CredentialsProvider
}

type cachedClients struct {
	ec2 *ec2Client
	rds *rdsClient
}

func (f *clientFactory) forAccount(ctx context.Context, account, region string) (tagging.EC2Client, tagging.RDSClient, error) {
	roleARN, ok := f.allowed[account]
	if !ok || roleARN == "" {
		return nil, nil, fmt.Errorf("account %s not allowlisted for cross-account tagging", account)
	}
	key := account + "|" + region
	f.mu.Lock()
	if c, ok := f.cache[key]; ok {
		f.mu.Unlock()
		return c.ec2, c.rds, nil
	}
	f.mu.Unlock()

	// AssumeRole into the allowlisted role in the source account/region.
	// The SDK v2 sts client is built with the Lambda role's credentials
	// (default chain) and the target region; the returned temporary
	// credentials then back the EC2/RDS clients.
	out, err := f.sts.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance"),
		DurationSeconds: aws.Int32(900),
	})
	if err != nil {
		return nil, nil, err
	}
	creds := aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return aws.Credentials{
			AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
			SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
			SessionToken:    aws.ToString(out.Credentials.SessionToken),
			Source:          "AssumeRole:" + roleARN,
			CanExpire:       true,
			Expires:         aws.ToTime(out.Credentials.Expiration),
		}, nil
	}))
	cfg := aws.Config{Region: region, Credentials: creds}
	ec := &ec2Client{c: ec2.NewFromConfig(cfg)}
	rd := &rdsClient{c: rds.NewFromConfig(cfg)}

	f.mu.Lock()
	if f.cache == nil {
		f.cache = map[string]*cachedClients{}
	}
	f.cache[key] = &cachedClients{ec2: ec, rds: rd}
	f.mu.Unlock()
	return ec, rd, nil
}

func parseAccountMap(s string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, ":", 2)
		if len(kv) == 2 {
			out[kv[0]] = kv[1]
		}
	}
	return out
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg := tagging.Config{
		AccountEnvironments: parseAccountMap(os.Getenv("ACCOUNT_ENVIRONMENTS")),
		AllowedRoles:        parseAccountMap(os.Getenv("ALLOWED_ROLES")),
		ManagedBy:           os.Getenv("MANAGED_BY"),
		DryRun:              true,
		MaxRetries:          3,
	}
	if v := os.Getenv("DRY_RUN"); v != "" {
		cfg.DryRun, _ = strconv.ParseBool(v)
	}
	// Local-only safety: never act when config is incomplete.
	if len(cfg.AccountEnvironments) == 0 || cfg.ManagedBy == "" {
		log.Error("missing ACCOUNT_ENVIRONMENTS or MANAGED_BY; refusing to start")
		os.Exit(1)
	}
	// STS client using the execution role's default credential chain.
	stsClient := sts.NewFromConfig(aws.Config{Region: os.Getenv("AWS_REGION")})
	factory := &clientFactory{sts: stsClient, allowed: cfg.AllowedRoles, cache: map[string]*cachedClients{}}
	proc := tagging.NewProcessor(cfg, func(account, region string) (tagging.EC2Client, tagging.RDSClient, error) {
		return factory.forAccount(context.Background(), account, region)
	}, log)

	lambda.Start(func(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
		records := make([]tagging.Record, 0, len(sqsEvent.Records))
		for _, r := range sqsEvent.Records {
			records = append(records, tagging.Record{MessageID: r.MessageId, Body: r.Body})
		}
		res := proc.Handle(ctx, records)
		if len(res.BatchItemFailures) == 0 {
			return events.SQSEventResponse{}, nil
		}
		// Partial batch failure reporting: only failed IDs stay on the queue.
		var out events.SQSEventResponse
		for _, id := range res.BatchItemFailures {
			out.BatchItemFailures = append(out.BatchItemFailures, events.SQSBatchItemFailure{ItemIdentifier: id})
		}
		return out, nil
	})
	_ = json.Marshal
	_ = time.Second
}
