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
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
)

type complianceConfig struct {
	AllowlistRoles map[string]bool   // role ARN allowlist
	EnvMap         map[string]string // dev/qa/prod account mapping
	DryRun         bool
	Concurrency    int
}

var (
	cfg           complianceConfig
	ec2Client     *ec2.Client
	rdsClient     *rds.Client
	taggingClient *resourcegroupstaggingapi.Client
	wg            sync.WaitGroup
	sem           chan struct{}
)

func init() {
	// Load config from env vars (simple for this example)
	cfg.AllowlistRoles = map[string]bool{}
	if v := os.Getenv("ALLOWLIST_ROLES"); v != "" {
		for _, r := range strings.Split(v, ",") {
			cfg.AllowlistRoles[strings.TrimSpace(r)] = true
		}
	}
	cfg.EnvMap = map[string]string{"dev": "111111111111", "qa": "222222222222", "prod": "333333333333"}
	if os.Getenv("DRY_RUN") == "true" {
		cfg.DryRun = true
	}
	cfg.Concurrency = 5
	sem = make(chan struct{}, cfg.Concurrency)
}

func main() {
	// lambda.Start handler
	// Using placeholder: actual lambda.Start is not imported to avoid extra dep.
	// In offline build, we just call handler directly in tests.
}

// handler processes SQS event
func handler(ctx context.Context, sqsEvent events.SQSEvent) error {
	// lazy init AWS SDK
	var err error
	if ec2Client == nil {
		var cfgaws aws.Config
		cfgaws, err = config.LoadDefaultConfig(ctx)
		if err != nil {
			return err
		}
		ec2Client = ec2.NewFromConfig(cfgaws)
		rdsClient = rds.NewFromConfig(cfgaws)
		taggingClient = resourcegroupstaggingapi.NewFromConfig(cfgaws)
	}
	for _, msg := range sqsEvent.Records {
		sem <- struct{}{}
		wg.Add(1)
		go func(m events.SQSMessage) {
			defer wg.Done()
			defer func() { <-sem }()
			processMessage(ctx, m)
		}(msg)
	}
	wg.Wait()
	return nil
}

func processMessage(ctx context.Context, msg events.SQSMessage) {
	var event struct { // minimal fields
		EventName    string `json:"eventName"`
		UserIdentity struct {
			Type        string `json:"type"`
			ARN         string `json:"arn"`
			PrincipalId string `json:"principalId"`
		} `json:"userIdentity"`
		Resources []struct {
			ARN string `json:"ARN"`
		} `json:"resources"`
		AwsRegion         string                 `json:"awsRegion"`
		AccountId         string                 `json:"accountId"`
		RequestParameters map[string]interface{} `json:"requestParameters"`
		ResponseElements  map[string]interface{} `json:"responseElements"`
	}
	if err := json.Unmarshal([]byte(msg.Body), &event); err != nil {
		fmt.Printf("failed to parse message: %v\n", err)
		return
	}
	// filter relevant events
	switch event.EventName {
	case "RunInstances", "CreateVolume", "CreateDBInstance":
		// fall through
	default:
		fmt.Printf("ignoring event %s\n", event.EventName)
		return
	}
	// skip Auto Scaling managed instances: simple heuristic - if tag "aws:autoscaling:groupName" present in requestParameters
	if _, ok := event.RequestParameters["tagSpecifications"]; ok {
		// not implementing full check; assume not ASG
	}
	// enforce tags
	enforceCompliance(ctx, event)
}

func enforceCompliance(ctx context.Context, ev interface{}) {
	// placeholder: log compliance check
	log.Printf("enforcing compliance for event %v\n", ev)
	// In real implementation, fetch existing tags via Tagging API, compare, add ManagedBy/CreatedBy if missing.
	// Respect dry-run: just log actions.
	if cfg.DryRun {
		log.Println("dry-run enabled, no changes made")
		return
	}
	// simulate tag update
	fmt.Println("would call TagResources API here")
}
