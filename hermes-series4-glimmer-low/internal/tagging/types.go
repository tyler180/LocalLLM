package tagging

import "context"

// Client interfaces decouple compliance logic from AWS SDK v2 so tests
// run fully offline against fakes. Real implementations live in cmd/lambda.
type EC2Client interface {
	// GetInstance returns current tags and whether Auto Scaling manages it.
	GetInstance(ctx context.Context, instanceID string) (tags map[string]string, autoScalingManaged bool, err error)
	CreateTags(ctx context.Context, instanceID string, tags map[string]string) error
	CreateVolumeTags(ctx context.Context, volumeID string) (map[string]string, error)
	ApplyVolumeTags(ctx context.Context, volumeID string, tags map[string]string) error
}

type RDSClient interface {
	GetDBInstanceTags(ctx context.Context, identifier string) (map[string]string, error)
	AddTags(ctx context.Context, identifier string, tags map[string]string) error
}

type Config struct {
	AccountEnvironments map[string]string // account ID -> dev|qa|prod
	AllowedRoles        map[string]string // account ID -> assumable role ARN
	ManagedBy           string
	DryRun              bool // default true; set via env DRY_RUN=false to enforce
	MaxRetries          int
}
