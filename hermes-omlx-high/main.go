package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
)

// required tag keys
const (
	ManagedByTagKey = "managedby"
	CreatedByTagKey = "createdby"
)

// Config holds environment mappings and operational flags.
type Config struct {
	// EnvMap maps AWS account IDs to environment names (dev/qa/prod).
	EnvMap map[string]string `json:"env_map"`
	// ManagedBy value to set for ManagedByTag.
	ManagedBy string `json:"managed_by"`
	// DryRun mode; default true.
	DryRun bool `json:"dry_run"`
}

// loadConfig reads configuration from environment variables.
func loadConfig() (*Config, error) {
	// ENV_CONFIG expected to be JSON.
	cfgJSON := os.Getenv("TAG_COMPLIANCE_CONFIG")
	if cfgJSON == "" {
		// use defaults: empty env map, ManagedBy from env, dry run true.
		cfg := &Config{
			EnvMap:    map[string]string{},
			ManagedBy: os.Getenv("MANAGED_BY"),
			DryRun:    true,
		}
		return cfg, nil
	}
	var cfg Config
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse TAG_COMPLIANCE_CONFIG: %w", err)
	}
	// default dry run true if not set.
	if cfg.DryRun == false && os.Getenv("DRY_RUN") == "true" {
		cfg.DryRun = true
	}
	if cfg.ManagedBy == "" {
		cfg.ManagedBy = os.Getenv("MANAGED_BY")
	}
	return &cfg, nil
}

// ResourceTagger abstracts AWS SDK calls for tagging resources.
type ResourceTagger interface {
    // TagEC2Instance applies tags to an EC2 instance.
    TagEC2Instance(ctx context.Context, instanceID string, tags []ec2types.Tag) error
    // TagEBSVolume applies tags to an EBS volume.
    TagEBSVolume(ctx context.Context, volumeID string, tags []ec2types.Tag) error
    // TagRDSInstance applies tags to an RDS DB instance.
    TagRDSInstance(ctx context.Context, dbInstanceArn string, tags []rdstypes.Tag) error
    // ListTagsEC2Instance retrieves existing tags for EC2 resources (instances and volumes).
    ListTagsEC2Instance(ctx context.Context, resourceID string) ([]ec2types.Tag, error)
    // ListTagsEBSVolume retrieves existing tags (alias for ListTagsEC2Instance).
    ListTagsEBSVolume(ctx context.Context, volumeID string) ([]ec2types.Tag, error)
    // ListTagsRDSInstance retrieves existing tags.
    ListTagsRDSInstance(ctx context.Context, dbInstanceArn string) ([]rdstypes.Tag, error)
 }
// AwsTagger implements ResourceTagger using AWS SDK v2.
type AwsTagger struct {
	ec2Client *ec2.Client
	rdsClient *rds.Client
}

func NewAwsTagger(cfg aws.Config) *AwsTagger {
	return &AwsTagger{
		ec2Client: ec2.NewFromConfig(cfg),
		rdsClient: rds.NewFromConfig(cfg),
	}
}

func (t *AwsTagger) TagEC2Instance(ctx context.Context, instanceID string, tags []ec2types.Tag) error {
	if len(tags) == 0 {
		return nil
	}
	_, err := t.ec2Client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{instanceID},
		Tags:      tags,
	})
	return err
}

func (t *AwsTagger) TagEBSVolume(ctx context.Context, volumeID string, tags []ec2types.Tag) error {
	if len(tags) == 0 {
		return nil
	}
	_, err := t.ec2Client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{volumeID},
		Tags:      tags,
	})
	return err
}

func (t *AwsTagger) TagRDSInstance(ctx context.Context, dbInstanceArn string, tags []rdstypes.Tag) error {
	if len(tags) == 0 {
		return nil
	}
	_, err := t.rdsClient.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
		ResourceName: aws.String(dbInstanceArn),
		Tags:         tags,
	})
	return err
}

func (t *AwsTagger) ListTagsEC2Instance(ctx context.Context, resourceID string) ([]ec2types.Tag, error) {
    out, err := t.ec2Client.DescribeTags(ctx, &ec2.DescribeTagsInput{
        Filters: []ec2types.Filter{{Name: aws.String("resource-id"), Values: []string{resourceID}}},
    })
    if err != nil {
        return nil, err
    }
    var tags []ec2types.Tag
    for _, td := range out.Tags {
        // Convert TagDescription to Tag
        tags = append(tags, ec2types.Tag{Key: td.Key, Value: td.Value})
    }
    return tags, nil
}

func (t *AwsTagger) ListTagsEBSVolume(ctx context.Context, volumeID string) ([]ec2types.Tag, error) {
	// EBS tags are also EC2 tags.
	return t.ListTagsEC2Instance(ctx, volumeID)
}

func (t *AwsTagger) ListTagsRDSInstance(ctx context.Context, dbInstanceArn string) ([]rdstypes.Tag, error) {
	out, err := t.rdsClient.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(dbInstanceArn)})
	if err != nil {
		return nil, err
	}
	return out.TagList, nil
}

// CloudTrailEvent is a subset of the CloudTrail event JSON we need.
type CloudTrailEvent struct {
	EventName         string          `json:"eventName"`
	AwsRegion         string          `json:"awsRegion"`
	EventSource       string          `json:"eventSource"`
	UserIdentity      json.RawMessage `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	// For simplicity we keep the raw JSON for requestParameters.
}

// ProcessRecord processes a single SQS record body.
func ProcessRecord(ctx context.Context, cfg *Config, tagger ResourceTagger, body string) error {
    var event CloudTrailEvent
    if err := json.Unmarshal([]byte(body), &event); err != nil {
        return fmt.Errorf("failed to unmarshal CloudTrail event: %w", err)
    }
    // Extract createdBy from userIdentity ARN.
    createdBy := "unknown"
    var ui struct {
        ARN string `json:"arn"`
    }
    if err := json.Unmarshal(event.UserIdentity, &ui); err == nil && ui.ARN != "" {
        createdBy = ui.ARN
    }
    // Determine source account ID from createdBy ARN (ARN format: arn:aws:sts::ACCOUNT:... or arn:aws:iam::ACCOUNT:...)
    accountID := ""
    if parts := strings.Split(createdBy, ":"); len(parts) >= 5 {
        accountID = parts[4]
    }
    env, ok := cfg.EnvMap[accountID]
    if !ok {
        return fmt.Errorf("account ID %s not mapped to environment", accountID)
    }
    // Build required tags.
    requiredTags := []struct {
        Key   string
        Value string
    }{{Key: ManagedByTagKey, Value: cfg.ManagedBy}, {Key: CreatedByTagKey, Value: createdBy}, {Key: "environment", Value: env}}
    // Determine resource type and IDs.
    switch event.EventName {
    case "RunInstances":
        // Extract instance IDs from requestParameters.
        var params map[string]any
        if err := json.Unmarshal(event.RequestParameters, &params); err != nil {
            return fmt.Errorf("failed to parse requestParameters: %w", err)
        }
        var instanceIDs []string
        // Direct field.
        if v, ok := params["instanceId"]; ok {
            if id, ok := v.(string); ok {
                instanceIDs = append(instanceIDs, id)
            }
        }
        // Check for instancesSet items.
        if v, ok := params["instancesSet"]; ok {
            if set, ok := v.(map[string]any); ok {
                if items, ok := set["items"].([]any); ok {
                    for _, itm := range items {
                        if m, ok := itm.(map[string]any); ok {
                            if id, ok := m["instanceId"].(string); ok {
                                instanceIDs = append(instanceIDs, id)
                            }
                        }
                    }
                }
            }
        }
        for _, id := range instanceIDs {
            // Get existing tags.
            existing, err := tagger.ListTagsEC2Instance(ctx, id)
            if err != nil {
                return fmt.Errorf("list tags for instance %s: %w", id, err)
            }
            // Check autoscaling tag.
            skip := false
            for _, t := range existing {
                if t.Key != nil && strings.HasPrefix(*t.Key, "aws:autoscaling:") {
                    skip = true
                    break
                }
            }
            if skip {
                log.Printf("instance %s managed by autoscaling, skipping", id)
                continue
            }
            // Determine which tags to add.
            var tagsToAdd []ec2types.Tag
            // Preserve existing valid tags.
            existingMap := map[string]string{}
            for _, t := range existing {
                if t.Key != nil && t.Value != nil {
                    existingMap[*t.Key] = *t.Value
                }
            }
            for _, rt := range requiredTags {
                if val, ok := existingMap[rt.Key]; ok {
                    if val != rt.Value {
                        // Conflict.
                        log.Printf("conflict on %s for instance %s: existing=%s required=%s", rt.Key, id, val, rt.Value)
                    }
                    // Already present, skip.
                    continue
                }
                tagsToAdd = append(tagsToAdd, ec2types.Tag{Key: aws.String(rt.Key), Value: aws.String(rt.Value)})
            }
            if len(tagsToAdd) == 0 {
                continue
            }
            if cfg.DryRun {
                log.Printf("dry-run: would tag instance %s with %v", id, tagsToAdd)
                continue
            }
            if err := tagger.TagEC2Instance(ctx, id, tagsToAdd); err != nil {
                return fmt.Errorf("tag instance %s: %w", id, err)
            }
        }
    case "CreateVolume":
        // Extract volume IDs.
        var params map[string]any
        if err := json.Unmarshal(event.RequestParameters, &params); err != nil {
            return fmt.Errorf("failed to parse requestParameters: %w", err)
        }
        var volumeIDs []string
        if v, ok := params["volumeId"]; ok {
            if id, ok := v.(string); ok {
                volumeIDs = append(volumeIDs, id)
            }
        }
        // Also handle volumeId in top-level request.
        for _, id := range volumeIDs {
            // Get existing tags.
            existing, err := tagger.ListTagsEBSVolume(ctx, id)
            if err != nil {
                return fmt.Errorf("list tags for volume %s: %w", id, err)
            }
            // Build tags.
            existingMap := map[string]string{}
            for _, t := range existing {
                if t.Key != nil && t.Value != nil {
                    existingMap[*t.Key] = *t.Value
                }
            }
            var tagsToAdd []ec2types.Tag
            for _, rt := range requiredTags {
                if val, ok := existingMap[rt.Key]; ok {
                    if val != rt.Value {
                        log.Printf("conflict on %s for volume %s: existing=%s required=%s", rt.Key, id, val, rt.Value)
                    }
                    continue
                }
                tagsToAdd = append(tagsToAdd, ec2types.Tag{Key: aws.String(rt.Key), Value: aws.String(rt.Value)})
            }
            if len(tagsToAdd) == 0 {
                continue
            }
            if cfg.DryRun {
                log.Printf("dry-run: would tag volume %s with %v", id, tagsToAdd)
                continue
            }
            if err := tagger.TagEBSVolume(ctx, id, tagsToAdd); err != nil {
                return fmt.Errorf("tag volume %s: %w", id, err)
            }
        }
    case "CreateDBInstance":
        // Extract DB instance ARN.
        var params map[string]any
        if err := json.Unmarshal(event.RequestParameters, &params); err != nil {
            return fmt.Errorf("failed to parse requestParameters: %w", err)
        }
        var dbArns []string
        if v, ok := params["dBInstanceArn"]; ok {
            if arn, ok := v.(string); ok {
                dbArns = append(dbArns, arn)
            }
        }
        // If ARN not provided, construct using region and identifier.
        if len(dbArns) == 0 {
            if v, ok := params["dBInstanceIdentifier"]; ok {
                if ident, ok := v.(string); ok {
                    // Construct ARN: arn:aws:rds:region:account:db:ident
                    dbArns = append(dbArns, fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", event.AwsRegion, accountID, ident))
                }
            }
        }
        for _, arn := range dbArns {
            // Get existing tags.
            existing, err := tagger.ListTagsRDSInstance(ctx, arn)
            if err != nil {
                return fmt.Errorf("list tags for rds %s: %w", arn, err)
            }
            existingMap := map[string]string{}
            for _, t := range existing {
                if t.Key != nil && t.Value != nil {
                    existingMap[*t.Key] = *t.Value
                }
            }
            var tagsToAdd []rdstypes.Tag
            for _, rt := range requiredTags {
                if val, ok := existingMap[rt.Key]; ok {
                    if val != rt.Value {
                        log.Printf("conflict on %s for rds %s: existing=%s required=%s", rt.Key, arn, val, rt.Value)
                    }
                    continue
                }
                tagsToAdd = append(tagsToAdd, rdstypes.Tag{Key: aws.String(rt.Key), Value: aws.String(rt.Value)})
            }
            if len(tagsToAdd) == 0 {
                continue
            }
            if cfg.DryRun {
                log.Printf("dry-run: would tag rds %s with %v", arn, tagsToAdd)
                continue
            }
            if err := tagger.TagRDSInstance(ctx, arn, tagsToAdd); err != nil {
                return fmt.Errorf("tag rds %s: %w", arn, err)
            }
        }
    default:
        // Unhandled event.
        return fmt.Errorf("unsupported event %s", event.EventName)
    }
    return nil
}

func handler(ctx context.Context, sqsEvent events.SQSEvent) error {
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("config load error: %w", err)
	}
	// init AWS SDK config
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("aws config load error: %w", err)
	}
	tagger := NewAwsTagger(awsCfg)
	// concurrency limit 5
	sem := make(chan struct{}, 5)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, record := range sqsEvent.Records {
		wg.Add(1)
		go func(rec events.SQSMessage) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := ProcessRecord(ctx, cfg, tagger, rec.Body); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				log.Printf("record processing error: %v", err)
			}
		}(record)
	}
	wg.Wait()
	if firstErr != nil {
		// return error to trigger SQS retry for the batch.
		return fmt.Errorf("one or more records failed: %w", firstErr)
	}
	return nil
}

func main() {
    // Start the Lambda handler.
    lambda.Start(handler)
}
