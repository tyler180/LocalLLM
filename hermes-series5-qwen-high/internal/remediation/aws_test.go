package remediation

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	smithy "github.com/aws/smithy-go"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/tags"
)

func TestClassifyThrottling(t *testing.T) {
	for _, code := range []string{"ThrottlingException", "Throttling", "RequestLimitExceeded", "TooManyRequestsException", "SlowDown", "EC2ThrottledException"} {
		err := classify(&smithy.GenericAPIError{Code: code, Message: "rate limited"}, ResourceRef{ID: "i-1"})
		if !errors.Is(err, ErrThrottled) {
			t.Errorf("code %s: expected ErrThrottled, got %v", code, err)
		}
	}
}

func TestClassifyNotFound(t *testing.T) {
	for _, code := range []string{"InvalidVolume.NotFound", "InvalidDBClusterID.NotFound", "DBInstanceNotFoundFault"} {
		err := classify(&smithy.GenericAPIError{Code: code, Message: "gone"}, ResourceRef{ID: "vol-1"})
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("code %s: expected ErrNotFound, got %v", code, err)
		}
	}
}

func TestClassifyAccessDenied(t *testing.T) {
	err := classify(&smithy.GenericAPIError{Code: "AccessDenied", Message: "nope"}, ResourceRef{ID: "i-1"})
	if !errors.Is(err, ErrAccessDenied) {
		t.Errorf("expected ErrAccessDenied, got %v", err)
	}
}

func TestClassifyUnknownIsUnclassified(t *testing.T) {
	// Unknown errors stay unclassified so the pipeline defaults to retry.
	err := classify(&smithy.GenericAPIError{Code: "InternalError", Message: "boom"}, ResourceRef{ID: "i-1"})
	if errors.Is(err, ErrThrottled) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrAccessDenied) {
		t.Errorf("InternalError must stay unclassified, got %v", err)
	}
	if classify(nil, ResourceRef{}) != nil {
		t.Error("nil error must map to nil")
	}
}

// fakes for AWSTagger

type fakeEC2 struct {
	describeInstancesOut *ec2.DescribeInstancesOutput
	describeVolumesOut   *ec2.DescribeVolumesOutput
	describeErr          error
	createTagsErr        error
	createdTags          []ec2types.Tag
	createdResources     []string
}

func (f *fakeEC2) DescribeInstances(_ context.Context, _ *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	return f.describeInstancesOut, nil
}

func (f *fakeEC2) DescribeVolumes(_ context.Context, _ *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	return f.describeVolumesOut, nil
}

func (f *fakeEC2) CreateTags(_ context.Context, in *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	if f.createTagsErr != nil {
		return nil, f.createTagsErr
	}
	f.createdTags = append(f.createdTags, in.Tags...)
	f.createdResources = append(f.createdResources, in.Resources...)
	return &ec2.CreateTagsOutput{}, nil
}

type fakeRDS struct {
	listTagsOut *rds.ListTagsForResourceOutput
	listErr     error
	addErr      error
	addedTags   []rdstypes.Tag
}

func (f *fakeRDS) ListTagsForResource(_ context.Context, _ *rds.ListTagsForResourceInput, optFns ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.listTagsOut, nil
}

func (f *fakeRDS) AddTagsToResource(_ context.Context, in *rds.AddTagsToResourceInput, optFns ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error) {
	if f.addErr != nil {
		return nil, f.addErr
	}
	f.addedTags = append(f.addedTags, in.Tags...)
	return &rds.AddTagsToResourceOutput{}, nil
}

func TestAWSTaggerInstanceRoundTrip(t *testing.T) {
	fe := &fakeEC2{
		describeInstancesOut: &ec2.DescribeInstancesOutput{
			Reservations: []ec2types.Reservation{{
				Instances: []ec2types.Instance{{
					InstanceId: aws.String("i-1"),
					Tags: []ec2types.Tag{
						{Key: aws.String("Name"), Value: aws.String("web")},
						{Key: aws.String("aws:autoscaling:groupName"), Value: aws.String("asg-1")},
					},
				}},
			}},
		},
	}
	fr := &fakeRDS{}
	tg := NewAWSTagger(fe, fr)

	got, err := tg.GetTags(context.Background(), ResourceRef{Type: events.ResourceInstance, ID: "i-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 tags, got %v", got)
	}
	if !tags.IsASGManaged(got) {
		t.Error("ASG tag should be detected from DescribeInstances output")
	}

	err = tg.ApplyTags(context.Background(), ResourceRef{Type: events.ResourceInstance, ID: "i-1"},
		[]tags.Tag{{Key: "managedby", Value: "platform"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(fe.createdResources) != 1 || fe.createdResources[0] != "i-1" {
		t.Errorf("CreateTags resources = %v", fe.createdResources)
	}
	if len(fe.createdTags) != 1 || *fe.createdTags[0].Key != "managedby" {
		t.Errorf("CreateTags tags = %+v", fe.createdTags)
	}
}

func TestAWSTaggerPropagatesClassifiedErrors(t *testing.T) {
	fe := &fakeEC2{describeErr: &smithy.GenericAPIError{Code: "InvalidVolume.NotFound"}}
	tg := NewAWSTagger(fe, &fakeRDS{})
	_, err := tg.GetTags(context.Background(), ResourceRef{Type: events.ResourceVolume, ID: "vol-1"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestClientFactoryRejectsUnlistedAccount(t *testing.T) {
	f, err := NewClientFactory(ClientFactoryOptions{
		PipelineAccount: "444444444444",
		Roles: func(acct string) (string, bool) {
			if acct == "222222222222" {
				return "arn:aws:iam::222222222222:role/OrgAccess", true
			}
			return "", false
		},
		NewClients: func(_ aws.Config, _ string) (EC2API, RDSAPI) { return nil, nil },
		Assume: func(context.Context, string, string, string) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New("should not be called")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Tag(context.Background(), "999999999999", "us-east-1")
	if !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied for unlisted account, got %v", err)
	}
	if _, err := f.Tag(context.Background(), "", "us-east-1"); err == nil {
		t.Fatal("expected error for empty account")
	}
}

func TestNewClientFactoryValidatesOptions(t *testing.T) {
	if _, err := NewClientFactory(ClientFactoryOptions{}); err == nil {
		t.Fatal("expected error for missing options")
	}
}
