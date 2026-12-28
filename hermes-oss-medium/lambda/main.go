package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

type Config struct {
	DryRun         bool
	EnvAccountMap  map[string]string
	MaxConcurrency int
}

func loadConfig() (*Config, error) {
	dryRun := os.Getenv("DRY_RUN") == "true"
	envMapJSON := os.Getenv("ENV_ACCOUNT_MAP")
	var envMap map[string]string
	if err := json.Unmarshal([]byte(envMapJSON), &envMap); err != nil {
		return nil, fmt.Errorf("failed to parse ENV_ACCOUNT_MAP: %w", err)
	}
	maxConc := 5
	if v := os.Getenv("MAX_CONCURRENCY"); v != "" {
		if i, err := strconv.Atoi(v); err == nil && i > 0 {
			maxConc = i
		}
	}
	return &Config{DryRun: dryRun, EnvAccountMap: envMap, MaxConcurrency: maxConc}, nil
}

type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type ResourceInfo struct {
	ResourceID   string `json:"resourceId"`
	ResourceType string `json:"resourceType"`
	Tags         []Tag  `json:"tags"`
	// Additional fields omitted for brevity
}

// processMessage validates tags for a single CloudTrail event.
func processMessage(ctx context.Context, cfg *Config, msg events.SQSMessage) error {
	var event map[string]interface{}
	if err := json.Unmarshal([]byte(msg.Body), &event); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	// Extract minimal fields.
	detail, _ := event["detail"].(map[string]interface{})
	eventName, _ := detail["eventName"].(string)
	userIdentity, _ := detail["userIdentity"].(map[string]interface{})
	// Resolve source account and region.
	sourceAccount, _ := detail["awsRegion"].(string) // placeholder; real field is "awsRegion"
	// Determine createdby (principal ARN or assumed role).
	createdBy := "unknown"
	if arn, ok := userIdentity["arn"].(string); ok {
		createdBy = arn
	}
	// Determine environment from account map.
	env := "unknown"
	for e, acct := range cfg.EnvAccountMap {
		if acct == sourceAccount {
			env = e
			break
		}
	}
	// Simulate tag extraction – in real events tags are in requestParameters.tagSpecifications.
	// Here we just log the validation steps.
	required := []string{"managedby", "createdby"}
	missing := []string{}
	// Dummy: assume tags missing.
	for _, key := range required {
		// In a real implementation you would search the tag list.
		missing = append(missing, key)
	}
	if len(missing) > 0 {
		log.Printf("%s %s missing tags %v (env=%s, createdBy=%s, dry=%v)", eventName, sourceAccount, missing, env, createdBy, cfg.DryRun)
		// In dry‑run we only log; otherwise you would call AWS APIs to tag.
	}
	// Simulate conflict detection – omitted.
	return nil
}

func handler(ctx context.Context, sqsEvent events.SQSEvent) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	sem := make(chan struct{}, cfg.MaxConcurrency)
	var wg sync.WaitGroup
	var firstErr error
	var mu sync.Mutex
	for _, msg := range sqsEvent.Records {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(m events.SQSMessage) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := processMessage(ctx, cfg, m); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				log.Printf("error processing message %s: %v", m.MessageId, err)
			}
		}(msg)
	}
	wg.Wait()
	return firstErr
}

func main() {
	lambda.Start(handler)
}
