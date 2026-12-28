package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/example/tag-compliance/internal/client"
	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/processor"
)

// factory builds a ResourceClient for an event's account/region. Local
// account events use the Lambda's own credentials. Cross-account events are
// only honoured when the account is on the allowlist, and then the
// allowlisted role is assumed via STS.
func makeFactory(cfg *config.Config, base aws.Config) processor.Factory {
	var mu sync.Mutex
	assumed := map[string]aws.Credentials{} // account -> assumed credentials

	return func(ctx context.Context, accountID, region string) (client.ResourceClient, error) {
		if accountID == cfg.LocalAccount {
			c := base
			c.Region = region
			return client.NewAWSClient(c), nil
		}
		if !cfg.IsAllowed(accountID) {
			return nil, fmt.Errorf("account %s is not on the cross-account allowlist", accountID)
		}
		mu.Lock()
		creds, cached := assumed[accountID]
		mu.Unlock()
		if cached && !creds.Expires.IsZero() && time.Now().Before(creds.Expires) {
			c := base
			c.Region = region
			c.Credentials = aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(
				creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken))
			return client.NewAWSClient(c), nil
		}
		stsClient := sts.NewFromConfig(base)
		out, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         aws.String(cfg.RoleARNFor(accountID)),
			RoleSessionName: aws.String("tag-compliance"),
			DurationSeconds: aws.Int32(900),
		})
		if err != nil {
			return nil, fmt.Errorf("assume role for %s: %w", accountID, err)
		}
		if out.Credentials == nil {
			return nil, fmt.Errorf("assume role for %s: no credentials returned", accountID)
		}
		creds = aws.Credentials{
			AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
			SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
			SessionToken:    aws.ToString(out.Credentials.SessionToken),
			Source:          fmt.Sprintf("AssumeRole %s", accountID),
		}
		if out.Credentials.Expiration != nil {
			creds.Expires = *out.Credentials.Expiration
		}
		mu.Lock()
		assumed[accountID] = creds
		mu.Unlock()
		c := base
		c.Region = region
		c.Credentials = aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(
			creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken))
		return client.NewAWSClient(c), nil
	}
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Error("invalid configuration", "error", err.Error())
		os.Exit(1)
	}
	base, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Error("load AWS config failed", "error", err.Error())
		os.Exit(1)
	}
	// Keep the base config's credential chain for local-account work.
	proc := processor.New(cfg, makeFactory(cfg, base), log)
	lambda.Start(func(ctx context.Context, batch events.SQSEvent) (events.SQSEventResponse, error) {
		return proc.Process(ctx, batch)
	})
}
