package clients

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
)

// loadDefaultConfig loads the standard AWS SDK configuration (the Lambda
// execution role credentials from the runtime environment). It is only
// called from the Lambda entrypoint.
func loadDefaultConfig(ctx context.Context) (aws.Config, error) {
	return awsconfig.LoadDefaultConfig(ctx)
}
