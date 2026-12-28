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
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

type Event struct {
	DetailType string          `json:"detail-type"`
	Detail     json.RawMessage `json:"detail"`
	Region     string          `json:"region"`
	Account    string          `json:"account"`
}

func main() {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("config load: %v", err)
	}
	sqsClient := sqs.NewFromConfig(cfg)
	queueURL := os.Getenv("EVENT_QUEUE_URL")
	if queueURL == "" {
		log.Fatal("EVENT_QUEUE_URL not set")
	}

	// Simple poll loop with concurrency limit 5
	sem := make(chan struct{}, 5)
	var wg sync.WaitGroup
	for {
		msgOut, err := sqsClient.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
			QueueUrl:            &queueURL,
			MaxNumberOfMessages: 10,
			WaitTimeSeconds:     5,
		})
		if err != nil {
			log.Printf("receive error: %v", err)
			time.Sleep(2 * time.Second)
			continue
		}
		if len(msgOut.Messages) == 0 {
			continue
		}
		for _, m := range msgOut.Messages {
			sem <- struct{}{}
			wg.Add(1)
			go func(msg types.Message) {
				defer wg.Done()
				processMessage(ctx, cfg, msg)
				<-sem
			}(m)
		}
	}
}

func processMessage(ctx context.Context, cfg aws.Config, msg types.Message) {
	var ev Event
	if err := json.Unmarshal([]byte(*msg.Body), &ev); err != nil {
		log.Printf("unmarshal error: %v", err)
		return
	}
	// Only handle EC2 RunInstances, EBS CreateVolume, RDS CreateDBInstance
	if ev.DetailType != "AWS API Call via CloudTrail" {
		log.Printf("ignored detail-type: %s", ev.DetailType)
		return
	}
	var detail struct {
		EventName    string `json:"eventName"`
		UserIdentity struct {
			Arn            string `json:"arn"`
			AccountId      string `json:"accountId"`
			SessionContext struct {
				AssumedRoleUser struct {
					Arn string `json:"arn"`
				}
			}
		} `json:"userIdentity"`
		Resources []struct {
			ARN string `json:"ARN"`
		} `json:"resources"`
		RequestParameters map[string]interface{} `json:"requestParameters"`
	}
	if err := json.Unmarshal(ev.Detail, &detail); err != nil {
		log.Printf("detail unmarshal: %v", err)
		return
	}
	createdBy := resolveCreatedBy(detail.UserIdentity)
	env := mapAccountToEnv(ev.Account, ev.Region)
	if env == "" {
		log.Printf("account %s region %s not mapped", ev.Account, ev.Region)
		return
	}
	log.Printf("Processing %s for %s in %s by %s", detail.EventName, ev.Account, env, createdBy)
	// Tag enforcement placeholder – in real code we'd call EC2/EBS/RDS APIs.
}

func resolveCreatedBy(ui struct {
	Arn            string `json:"arn"`
	AccountId      string `json:"accountId"`
	SessionContext struct {
		AssumedRoleUser struct {
			Arn string `json:"arn"`
		}
	}
}) string {
	if ui.SessionContext.AssumedRoleUser.Arn != "" {
		return ui.SessionContext.AssumedRoleUser.Arn
	}
	return ui.Arn
}

func mapAccountToEnv(account, region string) string {
	// Example static mapping – replace with config or env vars.
	envMap := map[string]map[string]string{
		"111111111111": {"us-east-1": "dev", "us-west-2": "dev"},
		"222222222222": {"us-east-1": "qa", "us-west-2": "qa"},
		"333333333333": {"us-east-1": "prod", "us-west-2": "prod"},
	}
	if r, ok := envMap[account]; ok {
		return r[region]
	}
	return ""
}
