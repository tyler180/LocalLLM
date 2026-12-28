package tagger

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

// STSAssumer is the subset of STS used for cross-account role assumption.
// *sts.Client satisfies it; tests use a fake.
type STSAssumer interface {
	AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error)
}

// ClientFactory builds service clients, assuming an allowlisted role in the
// target account when it differs from the pipeline's own account.
type ClientFactory struct {
	stsClient   STSAssumer
	selfAccount string
	roleAllowed func(accountID, roleName string) bool
	rolesFor    func(accountID string) []string
	defaultRole string
	// sessionCache avoids repeated AssumeRole calls within one invocation.
	sessions map[string]*ststypes.Credentials
}

// NewClientFactory creates a factory. stsClient performs AssumeRole; when
// selfAccount equals the target account no assumption happens.
// rolesFor maps accountID -> allowed role names for that account.
func NewClientFactory(stsClient STSAssumer, selfAccount string, rolesFor func(accountID string) []string, defaultRole string) *ClientFactory {
	return &ClientFactory{
		stsClient:   stsClient,
		selfAccount: selfAccount,
		rolesFor:    rolesFor,
		defaultRole: defaultRole,
		sessions:    map[string]*ststypes.Credentials{},
	}
}

// RoleNameFor returns the role name the pipeline would assume in accountID:
// an account-specific allowlisted role if configured, else the default role
// when it is allowlisted for that account, else "".
func (f *ClientFactory) RoleNameFor(accountID string) string {
	if f.rolesFor != nil {
		for _, r := range f.rolesFor(accountID) {
			if r != "" {
				return r
			}
		}
	}
	if f.defaultRole != "" && f.roleAllowedFor(accountID, f.defaultRole) {
		return f.defaultRole
	}
	return ""
}

// roleAllowedFor consults the allow hook when present.
func (f *ClientFactory) roleAllowedFor(accountID, roleName string) bool {
	if f.roleAllowed == nil {
		return true
	}
	return f.roleAllowed(accountID, roleName)
}

// credentialsFor resolves credentials for accountID, assuming the default
// allowlisted role when the account is not the pipeline's own account.
func (f *ClientFactory) credentialsFor(ctx context.Context, accountID string) (aws.Credentials, error) {
	if accountID == "" || accountID == f.selfAccount {
		return aws.Credentials{}, nil // default credential chain
	}
	if cached, ok := f.sessions[accountID]; ok {
		return aws.Credentials{
			AccessKeyID:     aws.ToString(cached.AccessKeyId),
			SecretAccessKey: aws.ToString(cached.SecretAccessKey),
			SessionToken:    aws.ToString(cached.SessionToken),
		}, nil
	}
	if f.stsClient == nil {
		return aws.Credentials{}, fmt.Errorf("cannot assume role in account %s: no STS client configured", accountID)
	}
	roleName := f.RoleNameFor(accountID)
	if roleName == "" {
		return aws.Credentials{}, fmt.Errorf("no allowlisted role for account %s", accountID)
	}
	roleARN := fmt.Sprintf("arn:aws:iam::%s:role/%s", accountID, roleName)
	out, err := f.stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleARN),
		RoleSessionName: aws.String("tag-pipeline"),
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("assume role %s: %w", roleARN, err)
	}
	if out.Credentials == nil {
		return aws.Credentials{}, fmt.Errorf("assume role %s returned no credentials", roleARN)
	}
	f.sessions[accountID] = out.Credentials
	return aws.Credentials{
		AccessKeyID:     aws.ToString(out.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
	}, nil
}

// EC2Applier tags EC2 instances and EBS volumes via the EC2 API.
type EC2Applier struct {
	factory *ClientFactory
	api     EC2API
	dryRun  bool
}

// EC2API is the subset of ec2.Client used here.
type EC2API interface {
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error)
}

// NewEC2Applier wires a factory-backed applier. When dryRun is true no API
// calls are made; plans are reported only.
func NewEC2Applier(factory *ClientFactory, api EC2API, dryRun bool) *EC2Applier {
	return &EC2Applier{factory: factory, api: api, dryRun: dryRun}
}

func (a *EC2Applier) Apply(ctx context.Context, plan Plan, region, account string) (ApplyResult, error) {
	res := ApplyResult{
		ResourceID: plan.ResourceID,
		Conflicts:  plan.Conflicts,
		DryRun:     a.dryRun,
		MissingReq: plan.MissingRequired,
		Compliant:  len(plan.MissingRequired) == 0 && len(plan.Conflicts) == 0,
	}
	if a.dryRun {
		res.TagsAdded = plan.Desired
		res.Compliant = len(plan.MissingRequired) == 0
		return res, nil
	}
	if len(plan.Desired) == 0 {
		return res, nil
	}

	creds, err := a.factory.credentialsFor(ctx, account)
	if err != nil {
		return res, err
	}
	input := &ec2.CreateTagsInput{
		Resources: []string{plan.ResourceID},
		Tags:      toEC2Tags(plan.Desired),
	}
	if _, err := a.api.CreateTags(ctx, input, func(o *ec2.Options) {
		o.Region = region
		if creds.AccessKeyID != "" {
			o.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return creds, nil
			})
		}
	}); err != nil {
		if isNotFoundEC2(err) {
			return res, &ErrResourceNotFound{ResourceID: plan.ResourceID, Service: "ec2"}
		}
		return res, fmt.Errorf("ec2 CreateTags %s: %w", plan.ResourceID, err)
	}
	res.TagsAdded = plan.Desired
	return res, nil
}

// DescribeEC2Tags fetches current tags for an instance or volume, used to
// preserve existing tags and detect conflicts. Returns ErrResourceNotFound
// when the resource is gone.
func DescribeEC2Tags(ctx context.Context, api EC2API, region, account string, factory *ClientFactory, resourceID string) ([]Tag, bool, error) {
	creds, err := factory.credentialsFor(ctx, account)
	if err != nil {
		return nil, false, err
	}
	input := &ec2.DescribeTagsInput{
		Filters: []ec2types.Filter{{
			Name:   aws.String("resource-id"),
			Values: []string{resourceID},
		}},
	}
	out, err := api.DescribeTags(ctx, input, func(o *ec2.Options) {
		o.Region = region
		if creds.AccessKeyID != "" {
			o.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return creds, nil
			})
		}
	})
	if err != nil {
		if isNotFoundEC2(err) {
			return nil, false, &ErrResourceNotFound{ResourceID: resourceID, Service: "ec2"}
		}
		return nil, false, err
	}
	tags := make([]Tag, 0, len(out.Tags))
	for _, t := range out.Tags {
		if t.Key == nil || *t.Key == "" {
			continue // AWS internal tags (e.g. aws:cloudinit:*) are not ours
		}
		tags = append(tags, Tag{Key: *t.Key, Value: aws.ToString(t.Value)})
	}
	return tags, true, nil
}

func toEC2Tags(tags []Tag) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, ec2types.Tag{
			Key:   aws.String(t.Key),
			Value: aws.String(t.Value),
		})
	}
	return out
}

func isNotFoundEC2(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidVolume.NotFound", "InvalidInstanceID.NotFound", "InvalidGroup.NotFound", "InvalidPermission.NotFound":
			return true
		}
	}
	return strings.Contains(err.Error(), "InvalidVolume.NotFound") ||
		strings.Contains(err.Error(), "InvalidInstanceID.NotFound")
}

// RDSTagAPI is the subset of rds.Client used here.
type RDSTagAPI interface {
	AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error)
	ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error)
}

// RDSApplier tags RDS instances.
type RDSApplier struct {
	factory *ClientFactory
	api     RDSTagAPI
	dryRun  bool
}

// NewRDSApplier wires a factory-backed applier.
func NewRDSApplier(factory *ClientFactory, api RDSTagAPI, dryRun bool) *RDSApplier {
	return &RDSApplier{factory: factory, api: api, dryRun: dryRun}
}

func (a *RDSApplier) Apply(ctx context.Context, plan Plan, region, account string) (ApplyResult, error) {
	res := ApplyResult{
		ResourceID: plan.ResourceID,
		Conflicts:  plan.Conflicts,
		DryRun:     a.dryRun,
		MissingReq: plan.MissingRequired,
		Compliant:  len(plan.MissingRequired) == 0 && len(plan.Conflicts) == 0,
	}
	if a.dryRun {
		res.TagsAdded = plan.Desired
		res.Compliant = len(plan.MissingRequired) == 0
		return res, nil
	}
	if len(plan.Desired) == 0 {
		return res, nil
	}

	creds, err := a.factory.credentialsFor(ctx, account)
	if err != nil {
		return res, err
	}
	arn := fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, plan.ResourceID)
	input := &rds.AddTagsToResourceInput{
		ResourceName: aws.String(arn),
		Tags:         toRDSListTags(plan.Desired),
	}
	if _, err := a.api.AddTagsToResource(ctx, input, func(o *rds.Options) {
		o.Region = region
		if creds.AccessKeyID != "" {
			o.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return creds, nil
			})
		}
	}); err != nil {
		if isNotFoundRDS(err) {
			return res, &ErrResourceNotFound{ResourceID: plan.ResourceID, Service: "rds"}
		}
		return res, fmt.Errorf("rds AddTagsToResource %s: %w", plan.ResourceID, err)
	}
	res.TagsAdded = plan.Desired
	return res, nil
}

// DescribeRDSTags lists current tags for a DB instance.
func DescribeRDSTags(ctx context.Context, api RDSTagAPI, region, account string, factory *ClientFactory, resourceID string) ([]Tag, bool, error) {
	creds, err := factory.credentialsFor(ctx, account)
	if err != nil {
		return nil, false, err
	}
	arn := fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", region, account, resourceID)
	out, err := api.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{
		ResourceName: aws.String(arn),
	}, func(o *rds.Options) {
		o.Region = region
		if creds.AccessKeyID != "" {
			o.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return creds, nil
			})
		}
	})
	if err != nil {
		if isNotFoundRDS(err) {
			return nil, false, &ErrResourceNotFound{ResourceID: resourceID, Service: "rds"}
		}
		return nil, false, err
	}
	tags := make([]Tag, 0, len(out.TagList))
	for _, t := range out.TagList {
		tags = append(tags, Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return tags, true, nil
}

func toRDSListTags(tags []Tag) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, rdstypes.Tag{
			Key:   aws.String(t.Key),
			Value: aws.String(t.Value),
		})
	}
	return out
}

func isNotFoundRDS(err error) bool {
	var dnf *rdstypes.DBInstanceNotFoundFault
	if errors.As(err, &dnf) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "DBInstanceNotFound" {
		return true
	}
	return strings.Contains(err.Error(), "DBInstanceNotFound")
}
