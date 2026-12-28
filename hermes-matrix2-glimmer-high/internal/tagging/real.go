package tagging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tag-compliance/internal/compliance"
)

// RealTagger tags EC2 instances/volumes and RDS instances with AWS SDK v2.
// Cross-account tagging assumes the allowlisted role (per account) with a
// short-lived session; assumed credentials are cached per account+region
// for the lifetime of the process. Same-account tagging uses the Lambda's
// own credentials.
type RealTagger struct {
	baseCfg aws.Config
	mu      sync.Mutex
	clients map[string]*accountClients // key: account|region
}

type accountClients struct {
	ec2 *ec2.Client
	rds *rds.Client
}

func NewRealTagger(ctx context.Context) (*RealTagger, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	return &RealTagger{baseCfg: cfg, clients: map[string]*accountClients{}}, nil
}

func (t *RealTagger) clientsFor(ctx context.Context, accountID, region, roleARN string) (*accountClients, error) {
	key := accountID + "|" + region
	t.mu.Lock()
	defer t.mu.Unlock()
	if c, ok := t.clients[key]; ok {
		return c, nil
	}
	// Region is part of the cache key, but EC2/RDS clients are built for
	// the event's region; assume-role uses the base (central) region.
	cfg := t.baseCfg
	if roleARN != "" {
		stsClient := sts.NewFromConfig(cfg)
		cfg = cfg.Copy()
		cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(stsClient, roleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "tag-compliance"
			o.Duration = time.Hour
		}))
	}
	cfg.Region = region
	clients := &accountClients{
		ec2: ec2.NewFromConfig(cfg),
		rds: rds.NewFromConfig(cfg),
	}
	t.clients[key] = clients
	return clients, nil
}

// TagResources implements Tagger.
func (t *RealTagger) TagResources(ctx context.Context, req Request) error {
	if len(req.Tags) == 0 {
		return nil
	}
	clients, err := t.clientsFor(ctx, req.AccountID, req.Region, req.RoleARN)
	if err != nil {
		return err
	}
	switch req.Kind {
	case compliance.KindEC2Instance, compliance.KindEBSVolume:
		tags := make([]ec2types.Tag, 0, len(req.Tags))
		for k, v := range req.Tags {
			kk, vv := k, v
			tags = append(tags, ec2types.Tag{Key: aws.String(kk), Value: aws.String(vv)})
		}
		_, err := clients.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{req.ResourceID},
			Tags:      tags,
		})
		if err != nil {
			return fmt.Errorf("ec2 CreateTags %s: %w", req.ResourceID, err)
		}
		return nil
	case compliance.KindRDSInstance:
		tags := make([]rdstypes.Tag, 0, len(req.Tags))
		for k, v := range req.Tags {
			kk, vv := k, v
			tags = append(tags, rdstypes.Tag{Key: aws.String(kk), Value: aws.String(vv)})
		}
		resourceName := req.ResourceID
		if !strings.HasPrefix(resourceName, "arn:") {
			// AddTagsToResource requires an ARN, not a bare identifier.
			resourceName = fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", req.Region, req.AccountID, req.ResourceID)
		}
		_, err := clients.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(resourceName),
			Tags:         tags,
		})
		if err != nil {
			return fmt.Errorf("rds AddTagsToResource %s: %w", req.ResourceID, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported resource kind %q", req.Kind)
	}
}

var _ Tagger = (*RealTagger)(nil)

var errNoClients = errors.New("no clients")
