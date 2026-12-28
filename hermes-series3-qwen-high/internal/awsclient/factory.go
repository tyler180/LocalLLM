package awsclient

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"tagcompliance/internal/config"
)

// AccountClientFactory resolves EC2/RDS clients per account. For the
// pipeline's own account it uses the base credentials; for member accounts it
// assumes the allowlisted cross-account role from config and caches the
// resulting credentials until shortly before expiry.
type AccountClientFactory struct {
	cfg    config.Config
	log    *slog.Logger
	base   aws.Config
	stsCl  *sts.Client
	mu     sync.Mutex
	cached map[string]*cachedClient
}

type cachedClient struct {
	bundle  ClientBundle
	region  string
	expires time.Time
	roleARN string
	isOwn   bool
}

// NewAccountClientFactory builds the factory from the default AWS config
// chain. Region is taken from the environment (AWS_REGION / Lambda injection).
func NewAccountClientFactory(ctx context.Context, cfg config.Config, log *slog.Logger) (*AccountClientFactory, error) {
	base, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return &AccountClientFactory{
		cfg:    cfg,
		log:    log,
		base:   base,
		stsCl:  sts.NewFromConfig(base),
		cached: map[string]*cachedClient{},
	}, nil
}

// ClientsForAccount returns EC2/RDS clients scoped to the event's region,
// assuming the allowlisted role when the account is not the pipeline's own.
func (f *AccountClientFactory) ClientsForAccount(ctx context.Context, accountID, region string) (ClientBundle, error) {
	if region == "" {
		region = f.base.Region
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	isOwn := accountID == f.cfg.OwnAccountID || f.cfg.OwnAccountID == ""
	roleARN := ""
	if !isOwn {
		arn, ok := f.cfg.RoleARNFor(accountID)
		if !ok {
			return ClientBundle{}, fmt.Errorf("no allowlisted cross-account role for account %s", accountID)
		}
		roleARN = arn
	}

	key := accountID + "|" + region
	if c, ok := f.cached[key]; ok && !c.isOwn && time.Until(c.expires) > 5*time.Minute {
		return c.bundle, nil
	}
	if c, ok := f.cached[key]; ok && c.isOwn && c.region == region {
		return c.bundle, nil
	}

	clientCfg := f.base
	clientCfg.Region = region

	var expires time.Time
	if !isOwn {
		creds, err := f.assumeRole(ctx, roleARN)
		if err != nil {
			return ClientBundle{}, err
		}
		clientCfg.Credentials = credentials.NewStaticCredentialsProvider(
			creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)
		expires = creds.Expiration
		f.log.Info("assumed cross-account role",
			"account_id", accountID, "role_arn", roleARN, "region", region)
	}

	bundle := ClientBundle{
		EC2: SDKEC2{Client: ec2.NewFromConfig(clientCfg)},
		RDS: SDKRDS{Client: rds.NewFromConfig(clientCfg)},
	}
	f.cached[key] = &cachedClient{
		bundle:  bundle,
		region:  region,
		expires: expires,
		roleARN: roleARN,
		isOwn:   isOwn,
	}
	return bundle, nil
}

func (f *AccountClientFactory) assumeRole(ctx context.Context, roleARN string) (credentialsOut, error) {
	out, err := f.stsCl.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-compliance-pipeline"),
	})
	if err != nil {
		return credentialsOut{}, fmt.Errorf("assume role %s: %w", roleARN, err)
	}
	creds := credentialsOut{}
	if out.Credentials != nil {
		creds.AccessKeyID = aws.ToString(out.Credentials.AccessKeyId)
		creds.SecretAccessKey = aws.ToString(out.Credentials.SecretAccessKey)
		creds.SessionToken = aws.ToString(out.Credentials.SessionToken)
		if out.Credentials.Expiration != nil {
			creds.Expiration = *out.Credentials.Expiration
		}
	}
	return creds, nil
}

type credentialsOut struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expiration      time.Time
}
