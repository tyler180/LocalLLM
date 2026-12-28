package main

import (
    "context"
    "encoding/json"
    "log"
    "os"
    "sync"
    "time"

    "github.com/aws/aws-sdk-go-v2/aws"
    "github.com/aws/aws-sdk-go-v2/config"
    "github.com/aws/aws-sdk-go-v2/service/cloudtrail"
    "github.com/aws/aws-sdk-go-v2/service/cloudtrail/types"
    "github.com/aws/aws-sdk-go-v2/service/sqs"
    "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

type EventBridgeMessage struct {
    Detail       json.RawMessage `json:"detail"`
    DetailType   string          `json:"detail-type"`
    Source       string          `json:"source"`
    AccountId    string          `json:"account"`
    Region       string          `json:"region"`
    Time         string          `json:"time"`
    Resources    []string        `json:"resources"`
}

// Tag compliance check result
type TagCheckResult struct {
    ResourceArn string            `json:"resourceArn"`
    MissingTags []string          `json:"missingTags"`
    Error       string            `json:"error,omitempty"`
}

var (
    sqsClient *sqs.Client
    cfg       aws.Config
    wg        sync.WaitGroup
    sem       = make(chan struct{}, 5) // concurrency limit
)

func init() {
    var err error
    cfg, err = config.LoadDefaultConfig(context.Background())
    if err != nil {
        log.Fatalf("unable to load SDK config, %v", err)
    }
    sqsClient = sqs.NewFromConfig(cfg)
}

func handler(ctx context.Context, event EventBridgeMessage) ([]TagCheckResult, error) {
    // parse CloudTrail event detail
    var ctEvent types.Event
    if err := json.Unmarshal(event.Detail, &ctEvent); err != nil {
        return nil, err
    }
    // Determine resource ARN and required tags based on event type
    // Simplified: only handle RunInstances, CreateVolume, CreateDBInstance
    results := []TagCheckResult{}
    // placeholder logic - real implementation would call Describe* APIs
    // For dry-run, just log and return empty result
    _ = ctEvent
    return results, nil
}

func main() {
    // Lambda entry point is provided via environment variable AWS_LAMBDA_RUNTIME_API
    // This stub is for local testing only.
    if os.Getenv("LOCAL_TEST") == "1" {
        // simulate processing a sample event
        sample := EventBridgeMessage{}
        res, err := handler(context.Background(), sample)
        if err != nil {
            log.Fatalf("handler error: %v", err)
        }
        log.Printf("result: %+v", res)
        return
    }
    // In real Lambda, the runtime would invoke handler automatically.
    log.Println("no Lambda runtime in this environment")
}
