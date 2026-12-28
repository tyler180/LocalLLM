package tagger

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
)

// fakeSTS records AssumeRole calls.
type fakeSTS struct {
	calls   []string
	failFor map[string]error
}

func (f *fakeSTS) AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	arn := aws.ToString(params.RoleArn)
	f.calls = append(f.calls, arn)
	if err, ok := f.failFor[arn]; ok {
		return nil, err
	}
	return &sts.AssumeRoleOutput{
		Credentials: &ststypes.Credentials{
			AccessKeyId:     aws.String("ASIAFAKE" + arn[len(arn)-4:]),
			SecretAccessKey: aws.String("secret"),
			SessionToken:    aws.String("token"),
		},
	}, nil
}

// fakeEC2API records CreateTags calls.
type fakeEC2API struct {
	created []ec2types.Tag
	failErr error
}

func (f *fakeEC2API) CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	f.created = append(f.created, params.Tags...)
	return &ec2.CreateTagsOutput{}, nil
}

func (f *fakeEC2API) DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error) {
	return &ec2.DescribeTagsOutput{}, nil
}

// fakeRDSAPI records AddTagsToResource calls.
type fakeRDSAPI struct {
	added []rdstypes.Tag
}

func (f *fakeRDSAPI) AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error) {
	f.added = append(f.added, params.Tags...)
	return &rds.AddTagsToResourceOutput{}, nil
}

func (f *fakeRDSAPI) ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error) {
	return &rds.ListTagsForResourceOutput{}, nil
}

func TestDryRunApplierNeverCallsAPI(t *testing.T) {
	api := &fakeEC2API{}
	factory := NewClientFactory(nil, "111111111111", nil, "")
	applier := NewEC2Applier(factory, api, true)

	plan := Plan{
		ResourceID: "i-dry",
		Desired:    []Tag{{Key: "environment", Value: "dev"}},
	}
	res, err := applier.Apply(context.Background(), plan, "us-east-1", "222222222222")
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun {
		t.Error("result should be marked dry-run")
	}
	if len(api.created) != 0 {
		t.Errorf("dry-run called the API: %+v", api.created)
	}
}

func TestCrossAccountAssumeRoleAllowlist(t *testing.T) {
	stsClient := &fakeSTS{failFor: map[string]error{}}
	allowed := map[string][]string{"222222222222": {"tag-pipeline-role"}}
	factory := NewClientFactory(stsClient, "111111111111",
		func(accountID string) []string { return allowed[accountID] }, "")

	// Same account: no assumption.
	creds, err := factory.credentialsFor(context.Background(), "111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessKeyID != "" {
		t.Error("same-account should use default chain")
	}

	// Allowed account: assumes the allowlisted role once, caches after.
	creds, err = factory.credentialsFor(context.Background(), "222222222222")
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessKeyID == "" {
		t.Error("expected assumed-role credentials")
	}
	_, err = factory.credentialsFor(context.Background(), "222222222222")
	if err != nil {
		t.Fatal(err)
	}
	if len(stsClient.calls) != 1 {
		t.Errorf("AssumeRole called %d times, want 1 (cached)", len(stsClient.calls))
	}
	if stsClient.calls[0] != "arn:aws:iam::222222222222:role/tag-pipeline-role" {
		t.Errorf("assumed %q", stsClient.calls[0])
	}

	// Unlisted account: refused.
	_, err = factory.credentialsFor(context.Background(), "999999999999")
	if err == nil {
		t.Error("expected refusal for non-allowlisted account")
	}
}

func TestEC2ApplierTagsWithAssumedRole(t *testing.T) {
	stsClient := &fakeSTS{failFor: map[string]error{}}
	allowed := map[string][]string{"222222222222": {"tag-role"}}
	factory := NewClientFactory(stsClient, "111111111111",
		func(accountID string) []string { return allowed[accountID] }, "")
	api := &fakeEC2API{}
	applier := NewEC2Applier(factory, api, false)

	plan := Plan{
		ResourceID: "vol-1",
		Desired:    []Tag{{Key: "environment", Value: "qa"}, {Key: "createdby", Value: "user-x"}},
	}
	if _, err := applier.Apply(context.Background(), plan, "eu-west-1", "222222222222"); err != nil {
		t.Fatal(err)
	}
	if len(api.created) != 2 {
		t.Errorf("tags created = %+v", api.created)
	}
	if len(stsClient.calls) != 1 {
		t.Errorf("AssumeRole calls = %d", len(stsClient.calls))
	}
}

func TestRDSApplierHappyPath(t *testing.T) {
	factory := NewClientFactory(nil, "333333333333", nil, "")
	api := &fakeRDSAPI{}
	applier := NewRDSApplier(factory, api, false)

	plan := Plan{
		ResourceID: "orders-db",
		Desired:    []Tag{{Key: "environment", Value: "prod"}},
	}
	res, err := applier.Apply(context.Background(), plan, "us-west-2", "333333333333")
	if err != nil {
		t.Fatal(err)
	}
	if len(api.added) != 1 || aws.ToString(api.added[0].Key) != "environment" {
		t.Errorf("added = %+v", api.added)
	}
	if !res.Compliant {
		t.Error("expected compliant result")
	}
}

func TestAssumeRoleFailurePropagates(t *testing.T) {
	stsClient := &fakeSTS{failFor: map[string]error{
		"arn:aws:iam::222222222222:role/tag-role": errors.New("AccessDenied: not authorized"),
	}}
	allowed := map[string][]string{"222222222222": {"tag-role"}}
	factory := NewClientFactory(stsClient, "111111111111",
		func(accountID string) []string { return allowed[accountID] }, "")
	api := &fakeEC2API{}
	applier := NewEC2Applier(factory, api, false)

	plan := Plan{ResourceID: "i-x", Desired: []Tag{{Key: "managedby", Value: "tf"}}}
	_, err := applier.Apply(context.Background(), plan, "us-east-1", "222222222222")
	if err == nil {
		t.Fatal("expected error from failed AssumeRole")
	}
	if len(api.created) != 0 {
		t.Error("no tags should be written when assumption fails")
	}
}
