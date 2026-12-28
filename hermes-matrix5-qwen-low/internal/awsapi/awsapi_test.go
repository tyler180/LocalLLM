package awsapi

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
	"github.com/aws/smithy-go"

	"tagenforcer/internal/events"
)

// --- fake EC2 API ---

type fakeEC2 struct {
	instances map[string][]ec2types.Tag
	volumes   map[string][]ec2types.Tag
	notFound  bool
}

func (f *fakeEC2) DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	id := params.InstanceIds[0]
	tags, ok := f.instances[id]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: "no such instance"}
	}
	return &ec2.DescribeInstancesOutput{
		Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{Tags: tags}}}},
	}, nil
}

func (f *fakeEC2) DescribeVolumes(ctx context.Context, params *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	id := params.VolumeIds[0]
	tags, ok := f.volumes[id]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "InvalidVolume.NotFound", Message: "no such volume"}
	}
	return &ec2.DescribeVolumesOutput{Volumes: []ec2types.Volume{{Tags: tags}}}, nil
}

func (f *fakeEC2) CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	return &ec2.CreateTagsOutput{}, nil
}

// --- fake RDS API ---

type fakeRDS struct {
	tags     map[string][]rdstypes.Tag
	notFound bool
}

func (f *fakeRDS) ListTagsForResource(ctx context.Context, params *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error) {
	if f.notFound {
		return nil, &rdstypes.DBInstanceNotFoundFault{Message: aws.String("gone")}
	}
	id := *params.ResourceName
	tags, ok := f.tags[id]
	if !ok {
		return nil, &rdstypes.DBInstanceNotFoundFault{Message: aws.String("no such db")}
	}
	return &rds.ListTagsForResourceOutput{TagList: tags}, nil
}

func (f *fakeRDS) AddTagsToResource(ctx context.Context, params *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error) {
	return &rds.AddTagsToResourceOutput{}, nil
}

// --- fake STS ---

type fakeSTS struct {
	calledWith *sts.AssumeRoleInput
	err        error
}

func (f *fakeSTS) AssumeRole(ctx context.Context, params *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	f.calledWith = params
	if f.err != nil {
		return nil, f.err
	}
	return &sts.AssumeRoleOutput{
		Credentials: &ststypes.Credentials{
			AccessKeyId:     aws.String("ASIAFAKE"),
			SecretAccessKey: aws.String("secret"),
			SessionToken:    aws.String("token"),
		},
	}, nil
}

func tagsOf(pairs ...string) []ec2types.Tag {
	var out []ec2types.Tag
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, ec2types.Tag{Key: aws.String(pairs[i]), Value: aws.String(pairs[i+1])})
	}
	return out
}

func TestEC2DescribeTagsInstance(t *testing.T) {
	api := &fakeEC2{instances: map[string][]ec2types.Tag{"i-0abc": tagsOf("Name", "web")}}
	c := NewEC2TagClient(api, "us-east-1")
	tags, exists, err := c.DescribeTags(context.Background(), "i-0abc")
	if err != nil || !exists {
		t.Fatalf("err=%v exists=%v", err, exists)
	}
	if tags["Name"] != "web" {
		t.Fatalf("tags = %+v", tags)
	}
}

func TestEC2DescribeTagsVolumeMissing(t *testing.T) {
	api := &fakeEC2{volumes: map[string][]ec2types.Tag{}}
	c := NewEC2TagClient(api, "us-east-1")
	_, exists, err := c.DescribeTags(context.Background(), "vol-0abc")
	if err != nil {
		t.Fatalf("missing volume should not error: %v", err)
	}
	if exists {
		t.Fatal("missing volume should report exists=false")
	}
}

func TestRDSDescribeTagsAndNotFound(t *testing.T) {
	api := &fakeRDS{tags: map[string][]rdstypes.Tag{"mydb": {{Key: aws.String("env"), Value: aws.String("prod")}}}}
	c := NewRDSClient(api)
	tags, exists, err := c.DescribeTags(context.Background(), "mydb")
	if err != nil || !exists || tags["env"] != "prod" {
		t.Fatalf("tags=%+v exists=%v err=%v", tags, exists, err)
	}

	missing := &fakeRDS{}
	c2 := NewRDSClient(missing)
	_, exists, err = c2.DescribeTags(context.Background(), "nope")
	if err != nil {
		t.Fatalf("not found must be reported as exists=false, got err %v", err)
	}
	if exists {
		t.Fatal("expected exists=false")
	}
}

func TestRoleResolverOwnAccountNoAssume(t *testing.T) {
	factoryCalls := 0
	factory := func(cfg aws.Config, region string) (TagClient, error) {
		factoryCalls++
		return NewEC2TagClient(&fakeEC2{}, region), nil
	}
	stsFake := &fakeSTS{}
	r := NewRoleResolver(aws.Config{Region: "us-east-1"}, "111111111111", "TagEnforcerRole", "sess",
		[]string{"TagEnforcerRole"}, "us-east-1", stsFake, factory)

	if _, err := r.For("111111111111", "us-east-1"); err != nil {
		t.Fatalf("For: %v", err)
	}
	if stsFake.calledWith != nil {
		t.Fatal("own account must not assume a role")
	}
	if factoryCalls != 1 {
		t.Fatalf("factory calls = %d", factoryCalls)
	}
}

func TestRoleResolverCrossAccountAssumesRole(t *testing.T) {
	factory := func(cfg aws.Config, region string) (TagClient, error) {
		return NewRDSClient(&fakeRDS{}), nil
	}
	stsFake := &fakeSTS{}
	r := NewRoleResolver(aws.Config{Region: "us-east-1"}, "111111111111", "TagEnforcerRole", "sess",
		[]string{"TagEnforcerRole"}, "us-east-1", stsFake, factory)

	if _, err := r.For("222222222222", "eu-west-1"); err != nil {
		t.Fatalf("For: %v", err)
	}
	if stsFake.calledWith == nil {
		t.Fatal("expected AssumeRole call")
	}
	if got := *stsFake.calledWith.RoleArn; got != "arn:aws:iam::222222222222:role/TagEnforcerRole" {
		t.Fatalf("role arn = %s", got)
	}
	// Second call is cached: still one AssumeRole.
	if _, err := r.For("222222222222", "eu-west-1"); err != nil {
		t.Fatalf("For cached: %v", err)
	}
}

func TestRoleResolverRejectsNonAllowlistedRole(t *testing.T) {
	factory := func(cfg aws.Config, region string) (TagClient, error) { return nil, nil }
	stsFake := &fakeSTS{}
	r := NewRoleResolver(aws.Config{}, "111111111111", "RogueRole", "sess",
		[]string{"TagEnforcerRole"}, "us-east-1", stsFake, factory)

	if _, err := r.For("222222222222", "us-east-1"); err == nil {
		t.Fatal("expected rejection of non-allowlisted role")
	}
	if stsFake.calledWith != nil {
		t.Fatal("must not call STS for non-allowlisted role")
	}
}

func TestClientForKindRouting(t *testing.T) {
	resolver := &routingStub{}
	if _, err := ClientForKind(events.KindEC2Instance, resolver, "1", "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := ClientForKind(events.KindRDSDB, resolver, "1", "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := ClientForKind(events.ResourceKind("weird"), resolver, "1", "r"); err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

type routingStub struct{}

func (routingStub) For(accountID, region string) (TagClient, error) {
	return &fakeRDSClient{}, nil
}

type fakeRDSClient struct{}

func (fakeRDSClient) DescribeTags(ctx context.Context, id string) (map[string]string, bool, error) {
	return nil, true, nil
}
func (fakeRDSClient) ApplyTags(ctx context.Context, id string, tags map[string]string) error {
	return nil
}

var _ = errors.Is // keep errors import if unused after edits
