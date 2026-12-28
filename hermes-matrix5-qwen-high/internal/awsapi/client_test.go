package awsapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

// fakeEC2 implements EC2API with in-memory state.
type fakeEC2 struct {
	volumes    map[string][]Tag
	instances  map[string][]Tag
	createErr  error
	describeFn func(id string) ([]Tag, error)
}

func newFakeEC2() *fakeEC2 {
	return &fakeEC2{
		volumes:   map[string][]Tag{},
		instances: map[string][]Tag{},
	}
}

func (f *fakeEC2) CreateTags(_ context.Context, in *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	id := ""
	if len(in.Resources) > 0 {
		id = in.Resources[0]
	}
	store := f.volumes
	if strings.HasPrefix(id, "i-") {
		store = f.instances
	}
	for _, t := range in.Tags {
		store[id] = append(store[id], Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return &ec2.CreateTagsOutput{}, nil
}

func (f *fakeEC2) DescribeTags(_ context.Context, in *ec2.DescribeTagsInput, _ ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error) {
	if f.describeFn != nil {
		tags, err := f.describeFn(in.Filters[0].Values[0])
		if err != nil {
			return nil, err
		}
		var out ec2.DescribeTagsOutput
		for _, t := range tags {
			out.Tags = append(out.Tags, ec2types.TagDescription{
				Key: aws.String(t.Key), Value: aws.String(t.Value),
			})
		}
		return &out, nil
	}
	id := in.Filters[0].Values[0]
	store := f.volumes
	if strings.HasPrefix(id, "i-") {
		store = f.instances
	}
	var out ec2.DescribeTagsOutput
	for _, t := range store[id] {
		out.Tags = append(out.Tags, ec2types.TagDescription{
			Key: aws.String(t.Key), Value: aws.String(t.Value),
		})
	}
	return &out, nil
}

func (f *fakeEC2) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	for _, id := range in.InstanceIds {
		if _, ok := f.instances[id]; !ok {
			// Simulate AWS: unknown ids return an empty list, not an error.
			return &ec2.DescribeInstancesOutput{}, nil
		}
	}
	return &ec2.DescribeInstancesOutput{}, nil
}

func (f *fakeEC2) DescribeVolumes(_ context.Context, in *ec2.DescribeVolumesInput, _ ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	return &ec2.DescribeVolumesOutput{}, nil
}

// fakeRDS implements RDSAPI.
type fakeRDS struct {
	instances map[string][]Tag
	addErr    error
}

func newFakeRDS() *fakeRDS {
	return &fakeRDS{instances: map[string][]Tag{}}
}

func (f *fakeRDS) AddTagsToResource(_ context.Context, in *rds.AddTagsToResourceInput, _ ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error) {
	if f.addErr != nil {
		return nil, f.addErr
	}
	id := aws.ToString(in.ResourceName)
	for _, t := range in.Tags {
		f.instances[id] = append(f.instances[id], Tag{Key: aws.ToString(t.Key), Value: aws.ToString(t.Value)})
	}
	return &rds.AddTagsToResourceOutput{}, nil
}

func (f *fakeRDS) DescribeDBInstances(_ context.Context, in *rds.DescribeDBInstancesInput, _ ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error) {
	id := aws.ToString(in.DBInstanceIdentifier)
	tags, ok := f.instances[id]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "DBInstanceNotFound", Message: "DBInstance " + id + " not found"}
	}
	var out rds.DescribeDBInstancesOutput
	for _, t := range tags {
		out.DBInstances = append(out.DBInstances, rdstypes.DBInstance{
			DBInstanceIdentifier: aws.String(id),
			TagList:              []rdstypes.Tag{{Key: aws.String(t.Key), Value: aws.String(t.Value)}},
		})
	}
	return &out, nil
}

// fakeSTS implements STSAPI.
type fakeSTS struct {
	assumeErr error
	calls     int
}

func (f *fakeSTS) AssumeRole(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	f.calls++
	if f.assumeErr != nil {
		return nil, f.assumeErr
	}
	exp := time.Now().Add(15 * time.Minute)
	return &sts.AssumeRoleOutput{
		Credentials: &ststypes.Credentials{
			AccessKeyId:     aws.String("ASIAFAKE"),
			SecretAccessKey: aws.String("fake"),
			SessionToken:    aws.String("token"),
			Expiration:      &exp,
		},
		AssumedRoleUser: &ststypes.AssumedRoleUser{
			Arn:           aws.String(aws.ToString(in.RoleArn)),
			AssumedRoleId: aws.String("AROAFAKE:session"),
		},
	}, nil
}

func TestEC2StoreDescribeAndAdd(t *testing.T) {
	fe := newFakeEC2()
	fe.instances["i-123"] = []Tag{{Key: "Name", Value: "web"}}
	store := NewEC2Store(fe)

	tags, err := store.DescribeTags(context.Background(), KindEC2, "i-123")
	if err != nil {
		t.Fatalf("DescribeTags: %v", err)
	}
	if len(tags) != 1 || tags[0].Key != "Name" {
		t.Errorf("tags = %v", tags)
	}

	err = store.AddTags(context.Background(), KindEC2, "i-123", []Tag{{Key: "environment", Value: "dev"}})
	if err != nil {
		t.Fatalf("AddTags: %v", err)
	}
	tags, _ = store.DescribeTags(context.Background(), KindEC2, "i-123")
	if len(tags) != 2 {
		t.Errorf("after add, tags = %v", tags)
	}
}

func TestRDSStoreMissingResource(t *testing.T) {
	fr := newFakeRDS()
	store := NewRDSStore(fr)
	_, err := store.DescribeTags(context.Background(), KindRDS, "nope")
	if !errors.Is(err, ErrResourceMissing) {
		t.Errorf("err = %v, want ErrResourceMissing", err)
	}
}

func TestSDKFactoryAllowlist(t *testing.T) {
	fst := &fakeSTS{}
	factory := NewSDKFactory("111111111111",
		map[string]string{"222222222222": "arn:aws:iam::222222222222:role/tag-writer"},
		aws.Config{Region: "us-east-1"}, fst, nil, nil)

	ctx := context.Background()

	// Hub account resolves without assuming a role.
	if _, err := factory.StoreFor(ctx, "111111111111", "us-east-1"); err != nil {
		t.Errorf("hub store: %v", err)
	}
	if fst.calls != 0 {
		t.Errorf("hub account should not assume a role, got %d calls", fst.calls)
	}

	// Allowlisted member account assumes its role.
	if _, err := factory.StoreFor(ctx, "222222222222", "us-west-2"); err != nil {
		t.Errorf("member store: %v", err)
	}
	if fst.calls != 1 {
		t.Errorf("expected 1 assume call, got %d", fst.calls)
	}

	// Second call for same account+region hits the cache.
	if _, err := factory.StoreFor(ctx, "222222222222", "us-west-2"); err != nil {
		t.Errorf("cached member store: %v", err)
	}
	if fst.calls != 1 {
		t.Errorf("expected cached store, got %d assume calls", fst.calls)
	}

	// Different region rebuilds.
	if _, err := factory.StoreFor(ctx, "222222222222", "eu-west-1"); err != nil {
		t.Errorf("member store other region: %v", err)
	}
	if fst.calls != 2 {
		t.Errorf("expected assume per region, got %d calls", fst.calls)
	}

	// Non-allowlisted account is rejected.
	if _, err := factory.StoreFor(ctx, "999999999999", "us-east-1"); !errors.Is(err, ErrUnsupportedAccount) {
		t.Errorf("err = %v, want ErrUnsupportedAccount", err)
	}
}

// apiErrorStub implements smithy.APIError for classification tests.
type apiErrorStub struct {
	code string
}

func (a *apiErrorStub) Error() string                 { return "stub: " + a.code }
func (a *apiErrorStub) ErrorCode() string             { return a.code }
func (a *apiErrorStub) ErrorMessage() string          { return a.code }
func (a *apiErrorStub) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestClassifyError(t *testing.T) {
	if !IsTransient(classifyError(&apiErrorStub{code: "ThrottlingException"})) {
		t.Error("ThrottlingException should be transient")
	}
	if !IsTransient(classifyError(&apiErrorStub{code: "RequestLimitExceeded"})) {
		t.Error("RequestLimitExceeded should be transient")
	}
	if errors.Is(classifyError(&apiErrorStub{code: "DBInstanceNotFound"}), ErrResourceMissing) == false {
		t.Error("DBInstanceNotFound should map to ErrResourceMissing")
	}
	if errors.Is(classifyError(&apiErrorStub{code: "InvalidVolume.NotFound"}), ErrResourceMissing) == false {
		t.Error("InvalidVolume.NotFound should map to ErrResourceMissing")
	}
	permanent := classifyError(&apiErrorStub{code: "AccessDenied"})
	if IsTransient(permanent) {
		t.Error("AccessDenied must not be transient")
	}
	if IsTransient(classifyError(errors.New("connection reset by peer"))) == false {
		t.Error("network-ish errors should be transient")
	}
	if classifyError(nil) != nil {
		t.Error("nil should classify to nil")
	}
}
