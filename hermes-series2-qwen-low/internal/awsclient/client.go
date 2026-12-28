// Package awsclient defines the narrow AWS surfaces the tag pipeline needs,
// a real AWS SDK v2 implementation (EC2, RDS, STS), and error classification
// that maps AWS failures onto retry / missing-resource / permanent outcomes.
package awsclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/example/tag-compliance/internal/pipelineerr"
)

// EC2API is the EC2 surface used by the pipeline.
type EC2API interface {
	DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error)
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
}

// RDSAPI is the RDS surface used by the pipeline.
type RDSAPI interface {
	ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error)
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
}

// STSAPI is the STS surface used for cross-account role assumption and home
// account resolution. *sts.Client satisfies it.
type STSAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// ResourceKind names the resource family being tagged.
type ResourceKind string

const (
	KindInstance   ResourceKind = "instance"
	KindVolume     ResourceKind = "volume"
	KindDBInstance ResourceKind = "db-instance"
)

// TagWriter reads and writes tags on one resource kind in one account and
// region. Implementations must be safe for concurrent use.
type TagWriter interface {
	// GetTags returns the current tags for the resource. A missing resource
	// must produce an error classified as pipelineerr.ClassMissingResource.
	GetTags(ctx context.Context, kind ResourceKind, resourceID string) (map[string]string, error)
	// ApplyTags upserts the given tags on the resource.
	ApplyTags(ctx context.Context, kind ResourceKind, resourceID string, tags map[string]string) error
}

// AccountResolver maps an AWS account ID to a TagWriter. The home account
// uses ambient credentials; other accounts must be present in the role
// allowlist or resolution fails with a permanent error.
type AccountResolver interface {
	// ResolverFor returns a TagWriter bound to accountID/region.
	TagWriterFor(accountID, region string) (TagWriter, error)
	// HomeAccountID returns the account the pipeline runs in.
	HomeAccountID(ctx context.Context) (string, error)
}

// ---------------------------------------------------------------------------
// Error classification
// ---------------------------------------------------------------------------

// ClassifyAWSError maps a Smithy/AWS error onto the pipeline error
// taxonomy. Unknown errors are retryable so they land in the DLQ after
// maxReceiveCount rather than being silently dropped.
func ClassifyAWSError(op string, err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		switch {
		case isThrottleCode(code):
			return pipelineerr.Retryable(op, fmt.Errorf("aws throttled (%s): %w", code, err))
		case isNotFoundCode(code):
			return pipelineerr.MissingResource(op, fmt.Errorf("resource not found (%s): %w", code, err))
		case code == "AccessDenied" || code == "AccessDeniedException" ||
			code == "InvalidClientTokenId" || code == "UnrecognizedClientException":
			// Credential/permission problems do not fix themselves on retry;
			// surface loudly (DLQ + alarm) instead of hammering the API.
			return pipelineerr.Permanent(op, fmt.Errorf("aws access denied (%s): %w", code, err))
		case isServerCode(code):
			return pipelineerr.Retryable(op, fmt.Errorf("aws server error (%s): %w", code, err))
		default:
			return pipelineerr.Retryable(op, fmt.Errorf("aws error (%s): %w", code, err))
		}
	}
	// Non-Smithy errors (context cancellation, network reset, etc.).
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return pipelineerr.Retryable(op, err)
	}
	return pipelineerr.Retryable(op, err)
}

func isThrottleCode(code string) bool {
	switch code {
	case "Throttling", "ThrottlingException", "RequestLimitExceeded",
		"TooManyRequestsException", "RequestThrottled", "RequestThrottledException",
		"SlowDown", "TransactionInProgressException", "ThrottledException":
		return true
	}
	return false
}

func isNotFoundCode(code string) bool {
	switch code {
	case "InvalidVolume.NotFound", "InvalidVolumeID.NotFound",
		"InvalidInstanceID.NotFound", "InvalidDBInstanceID.NotFound",
		"DBInstanceNotFoundFault", "DBInstanceNotFound":
		return true
	}
	return false
}

func isServerCode(code string) bool {
	switch code {
	case "InternalError", "InternalFailure", "ServiceUnavailable",
		"InternalServiceError", "RequestTimeout", "RequestTimeoutException":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Real implementation (AWS SDK v2)
// ---------------------------------------------------------------------------

// NewHomeTagWriter builds an EC2+RDS tag writer using the ambient credential
// chain for the home account.
func NewHomeTagWriter(ec2Client EC2API, rdsClient RDSAPI) TagWriter {
	return &sdkTagWriter{ec2: ec2Client, rds: rdsClient}
}

type sdkTagWriter struct {
	ec2 EC2API
	rds RDSAPI
}

func (w *sdkTagWriter) GetTags(ctx context.Context, kind ResourceKind, resourceID string) (map[string]string, error) {
	switch kind {
	case KindInstance, KindVolume:
		out, err := w.ec2.DescribeTags(ctx, &ec2.DescribeTagsInput{
			Filters: []ec2types.Filter{{
				Name:   aws.String("resource-id"),
				Values: []string{resourceID},
			}},
		})
		if err != nil {
			return nil, ClassifyAWSError("ec2:DescribeTags", err)
		}
		tags := map[string]string{}
		for _, t := range out.Tags {
			if t.Key != nil && t.Value != nil {
				tags[strings.ToLower(*t.Key)] = *t.Value
			}
		}
		return tags, nil
	case KindDBInstance:
		out, err := w.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
			ResourceName: aws.String(resourceID),
		})
		if err != nil {
			return nil, ClassifyAWSError("rds:ListTagsForResource", err)
		}
		tags := map[string]string{}
		for _, t := range out.TagList {
			if t.Key != nil && t.Value != nil {
				tags[strings.ToLower(*t.Key)] = *t.Value
			}
		}
		return tags, nil
	default:
		return nil, pipelineerr.Permanent("GetTags", fmt.Errorf("unknown resource kind %q", kind))
	}
}

func (w *sdkTagWriter) ApplyTags(ctx context.Context, kind ResourceKind, resourceID string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	switch kind {
	case KindInstance, KindVolume:
		ec2Tags := make([]ec2types.Tag, 0, len(tags))
		for k, v := range tags {
			ec2Tags = append(ec2Tags, ec2types.Tag{
				Key:   aws.String(k),
				Value: aws.String(v),
			})
		}
		_, err := w.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{resourceID},
			Tags:      ec2Tags,
		})
		return ClassifyAWSError("ec2:CreateTags", err)
	case KindDBInstance:
		rdsTags := make([]rdstypes.Tag, 0, len(tags))
		for k, v := range tags {
			rdsTags = append(rdsTags, rdstypes.Tag{
				Key:   aws.String(k),
				Value: aws.String(v),
			})
		}
		_, err := w.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(resourceID),
			Tags:         rdsTags,
		})
		return ClassifyAWSError("rds:AddTagsToResource", err)
	default:
		return pipelineerr.Permanent("ApplyTags", fmt.Errorf("unknown resource kind %q", kind))
	}
}

// CredentialAssumer is the STS operation needed to assume cross-account
// roles; *sts.Client satisfies it.
type CredentialAssumer interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// AssumeRoleCredentialProvider fetches credentials for a role ARN and caches
// them per role. Credentials are refetched when they expire (or within the
// refresh window), so long-lived Lambda containers do not hold stale creds.
type AssumeRoleCredentialProvider struct {
	stsClient CredentialAssumer
	roleARN   string

	mu    sync.Mutex
	creds aws.Credentials
}

// NewAssumeRoleCredentialProvider builds a cached provider for roleARN.
func NewAssumeRoleCredentialProvider(stsClient CredentialAssumer, roleARN string) *AssumeRoleCredentialProvider {
	return &AssumeRoleCredentialProvider{
		stsClient: stsClient,
		roleARN:   roleARN,
	}
}

// staleWindow is how early (before expiry) credentials are considered stale.
const staleWindow = 1 * time.Minute

func (p *AssumeRoleCredentialProvider) stale(now time.Time) bool {
	if !p.creds.CanExpire {
		return true
	}
	return now.After(p.creds.Expires.Add(-staleWindow))
}

// Retrieve implements aws.Provider.
func (p *AssumeRoleCredentialProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.stale(time.Now()) {
		return p.creds, nil
	}
	out, err := p.stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(p.roleARN),
		RoleSessionName: aws.String("tag-compliance-pipeline"),
	})
	if err != nil {
		return aws.Credentials{}, ClassifyAWSError("sts:AssumeRole", err)
	}
	cred := aws.Credentials{
		AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
		CanExpire:       true,
		Expires:         aws.ToTime(out.Credentials.Expiration),
	}
	p.creds = cred
	return cred, nil
}

// ResolvingAccountResolver implements AccountResolver against real AWS
// clients. Cross-account accounts must appear in allowlist; anything else
// fails permanently.
type ResolvingAccountResolver struct {
	// HomeEC2/HomeRDS serve the home account with ambient credentials.
	HomeEC2 EC2API
	HomeRDS RDSAPI
	// EC2Factory and RDSFactory build service clients for assumed-role
	// credentials. They are called at most once per account/region.
	EC2Factory func(cfg aws.Config) EC2API
	RDSFactory func(cfg aws.Config) RDSAPI
	// STSClient performs GetCallerIdentity and AssumeRole.
	STSClient STSAPI
	// Allowlist maps target account IDs to assumable role ARNs.
	Allowlist map[string]string
	// StaticHomeAccount, when non-empty, skips GetCallerIdentity.
	StaticHomeAccount string

	mu       sync.Mutex
	homeID   string
	writers  map[string]TagWriter // key: account|region
	credProv map[string]*AssumeRoleCredentialProvider
}

// NewResolvingAccountResolver constructs the resolver.
func NewResolvingAccountResolver(homeEC2 EC2API, homeRDS RDSAPI, stsClient STSAPI,
	ec2Factory func(aws.Config) EC2API, rdsFactory func(aws.Config) RDSAPI,
	allowlist map[string]string, staticHome string) *ResolvingAccountResolver {
	return &ResolvingAccountResolver{
		HomeEC2:           homeEC2,
		HomeRDS:           homeRDS,
		EC2Factory:        ec2Factory,
		RDSFactory:        rdsFactory,
		STSClient:         stsClient,
		Allowlist:         allowlist,
		StaticHomeAccount: staticHome,
		writers:           map[string]TagWriter{},
		credProv:          map[string]*AssumeRoleCredentialProvider{},
	}
}

// HomeAccountID resolves (and caches) the home account ID.
func (r *ResolvingAccountResolver) HomeAccountID(ctx context.Context) (string, error) {
	if r.StaticHomeAccount != "" {
		return r.StaticHomeAccount, nil
	}
	r.mu.Lock()
	cached := r.homeID
	r.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	out, err := r.STSClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", ClassifyAWSError("sts:GetCallerIdentity", err)
	}
	id := aws.ToString(out.Account)
	r.mu.Lock()
	r.homeID = id
	r.mu.Unlock()
	return id, nil
}

// TagWriterFor returns a writer for the given account/region, assuming an
// allowlisted role when the account is not the home account.
func (r *ResolvingAccountResolver) TagWriterFor(accountID, region string) (TagWriter, error) {
	if accountID == "" {
		return nil, pipelineerr.Permanent("TagWriterFor", errors.New("empty account ID"))
	}
	key := accountID + "|" + region
	r.mu.Lock()
	if w, ok := r.writers[key]; ok {
		r.mu.Unlock()
		return w, nil
	}
	r.mu.Unlock()

	homeID, err := r.HomeAccountID(context.Background())
	if err != nil {
		return nil, err
	}

	var writer TagWriter
	if accountID == homeID {
		writer = NewHomeTagWriter(r.HomeEC2, r.HomeRDS)
	} else {
		roleARN, ok := r.Allowlist[accountID]
		if !ok {
			return nil, pipelineerr.Permanent("TagWriterFor",
				fmt.Errorf("account %s is not in the cross-account role allowlist", accountID))
		}
		credKey := accountID + "|" + roleARN
		r.mu.Lock()
		prov, ok := r.credProv[credKey]
		if !ok {
			prov = NewAssumeRoleCredentialProvider(r.STSClient, roleARN)
			r.credProv[credKey] = prov
		}
		r.mu.Unlock()

		cfg := aws.Config{
			Region:      region,
			Credentials: aws.NewCredentialsCache(prov),
		}
		writer = NewHomeTagWriter(r.EC2Factory(cfg), r.RDSFactory(cfg))
	}

	r.mu.Lock()
	r.writers[key] = writer
	r.mu.Unlock()
	return writer, nil
}
