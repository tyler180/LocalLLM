package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

// Config holds runtime configuration, loaded from environment variables.
type Config struct {
	DryRun          bool
	ManagedByTag    string
	EnvMapJSON      string // JSON map of account IDs to environment strings
	AllowedRolesCSV string // comma-separated list of allowed role ARNs
	MaxConcurrency  int
}

var (
	cfg          Config
	envMap       map[string]string
	allowedRoles map[string]struct{}
)

func init() {
	// Load configuration from environment variables with defaults.
	cfg.DryRun = getEnvBool("DRY_RUN", true)
	cfg.ManagedByTag = getEnv("MANAGED_BY_TAG", "tag-compliance")
	cfg.EnvMapJSON = getEnv("ENV_MAP_JSON", "{}")
	cfg.AllowedRolesCSV = getEnv("ALLOWED_ROLES_CSV", "")
	cfg.MaxConcurrency = getEnvInt("MAX_CONCURRENCY", 5)

	// Parse env map.
	if err := json.Unmarshal([]byte(cfg.EnvMapJSON), &envMap); err != nil {
		log.Fatalf("failed to parse ENV_MAP_JSON: %v", err)
	}
	// Parse allowed roles.
	allowedRoles = make(map[string]struct{})
	for _, r := range splitCSV(cfg.AllowedRolesCSV) {
		if r != "" {
			allowedRoles[r] = struct{}{}
		}
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = 5
	}
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getEnvBool(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	if v == "1" || v == "true" || v == "TRUE" {
		return true
	}
	return false
}

func getEnvInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	var i int
	if _, err := fmt.Sscanf(v, "%d", &i); err == nil {
		return i
	}
	return def
}

func splitCSV(s string) []string {
	var res []string
	for _, part := range strings.Split(s, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			res = append(res, trimmed)
		}
	}
	return res
}

// CloudTrailEvent models the fields we need from a CloudTrail record.
type CloudTrailEvent struct {
	EventSource       string                 `json:"eventSource"`
	EventName         string                 `json:"eventName"`
	AwsRegion         string                 `json:"awsRegion"`
	UserIdentity      map[string]interface{} `json:"userIdentity"`
	RequestParameters map[string]interface{} `json:"requestParameters"`
	Resources         []struct {
		ARN       string `json:"ARN"`
		AccountID string `json:"accountId"`
		Type      string `json:"type"`
	} `json:"resources"`
	// Additional fields omitted.
}

// extractCreatedBy returns a string representing the creator of the resource.
func extractCreatedBy(userIdentity map[string]interface{}) string {
	// Prefer assumed role session name if present.
	if typ, ok := userIdentity["type"].(string); ok && typ == "AssumedRole" {
		if arn, ok := userIdentity["arn"].(string); ok {
			return arn
		}
	}
	// Fallback to principalId.
	if pid, ok := userIdentity["principalId"].(string); ok {
		return pid
	}
	return "unknown"
}

// isAutoScalingManaged checks if the event originates from an Auto Scaling managed instance.
func isAutoScalingManaged(event CloudTrailEvent) bool {
	// Simplified heuristic: if requestParameters contain "autoScalingGroupName".
	if event.RequestParameters != nil {
		if _, ok := event.RequestParameters["autoScalingGroupName"]; ok {
			return true
		}
	}
	// Additional heuristics could be added.
	return false
}

// requiredTags returns the set of tags that must be present.
func requiredTags(accountID, region string) map[string]string {
	tags := map[string]string{"managedby": cfg.ManagedByTag}
	// Determine environment from account mapping.
	if env, ok := envMap[accountID]; ok {
		tags["environment"] = env
	} else {
		tags["environment"] = "unknown"
	}
	tags["region"] = region
	return tags
}

func processRecord(ctx context.Context, record events.SQSMessage) error {
	var ct CloudTrailEvent
	if err := json.Unmarshal([]byte(record.Body), &ct); err != nil {
		return fmt.Errorf("failed to parse CloudTrail event: %w", err)
	}
	// Resolve account and region.
	accountID := ""
	if len(ct.Resources) > 0 {
		accountID = ct.Resources[0].AccountID
	}
	region := ct.AwsRegion
	// Determine createdby.
	createdBy := extractCreatedBy(ct.UserIdentity)
	// Check Auto Scaling.
	if isAutoScalingManaged(ct) {
		log.Printf("Skipping Auto Scaling managed resource: %s", ct.EventName)
		return nil
	}
	// Compute required tags.
	tags := requiredTags(accountID, region)
	tags["createdby"] = createdBy
	// Placeholder: In real implementation, fetch existing tags via AWS SDK and apply missing tags.
	// For dry-run, just log.
	if cfg.DryRun {
		log.Printf("[DryRun] Would ensure tags on %s: %+v", ct.EventName, tags)
		return nil
	}
	// TODO: Implement actual tagging logic.
	log.Printf("Ensuring tags on %s: %+v", ct.EventName, tags)
	return nil
}

func handler(ctx context.Context, sqsEvent events.SQSEvent) error {
	// Use semaphore to bound concurrency.
	sem := make(chan struct{}, cfg.MaxConcurrency)
	var wg sync.WaitGroup
	var firstErr error
	var mu sync.Mutex

	for _, record := range sqsEvent.Records {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		wg.Add(1)
		go func(rec events.SQSMessage) {
			defer wg.Done()
			// Acquire semaphore.
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := processRecord(ctx, rec); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				// Report partial failure via log; Lambda will treat error as batch failure.
				log.Printf("Error processing record %s: %v", rec.MessageId, err)
			}
		}(record)
	}
	wg.Wait()
	return firstErr
}

func main() {
	// Set logger to output JSON for structured logs.
	log.SetFlags(0)
	log.SetOutput(&jsonLogWriter{})
	lambda.Start(handler)
}

// jsonLogWriter writes log lines as JSON objects.
type jsonLogWriter struct{}

func (j *jsonLogWriter) Write(p []byte) (n int, err error) {
	// Wrap the raw message into a JSON object with timestamp.
	msg := struct {
		Timestamp string `json:"timestamp"`
		Message   string `json:"message"`
	}{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Message:   string(p),
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return 0, err
	}
	b = append(b, '\n')
	return os.Stdout.Write(b)
}

// Note: The actual AWS SDK calls for tag retrieval and tagging are omitted for brevity.
