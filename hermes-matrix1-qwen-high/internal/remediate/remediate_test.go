package remediate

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
)

// --- fakes ---

type fakeEC2 struct {
	instances   map[string]bool // id -> exists
	volumes     map[string]bool
	createCalls []ec2.CreateTagsInput
	err         error
}

func (f *fakeEC2) CreateTags(_ context.Context, p *ec2.CreateTagsInput, _ ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.createCalls = append(f.createCalls, *p)
	return &ec2.CreateTagsOutput{}, nil
}

func (f *fakeEC2) DescribeInstances(_ context.Context, p *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := &ec2.DescribeInstancesOutput{}
	for _, id := range p.InstanceIds {
		if f.instances[id] {
			out.Reservations = append(out.Reservations, ec2types.Reservation{
				Instances: []ec2types.Instance{{
					InstanceId: aws.String(id),
					State:      &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
				}},
			})
		}
	}
	return out, nil
}

func (f *fakeEC2) DescribeVolumes(_ context.Context, p *ec2.DescribeVolumesInput, _ ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := &ec2.DescribeVolumesOutput{}
	for _, id := range p.VolumeIds {
		if f.volumes[id] {
			out.Volumes = append(out.Volumes, ec2types.Volume{VolumeId: aws.String(id)})
		}
	}
	return out, nil
}

type fakeRDS struct {
	dbs     map[string]string // id -> arn
	addTags []rds.AddTagsToResourceInput
	err     error
}

func (f *fakeRDS) AddTagsToResource(_ context.Context, p *rds.AddTagsToResourceInput, _ ...func(*rds.Options)) (*rds.AddTagsToResourceOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.addTags = append(f.addTags, *p)
	return &rds.AddTagsToResourceOutput{}, nil
}

func (f *fakeRDS) DescribeDBInstances(_ context.Context, p *rds.DescribeDBInstancesInput, _ ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := &rds.DescribeDBInstancesOutput{}
	if arn, ok := f.dbs[*p.DBInstanceIdentifier]; ok {
		out.DBInstances = append(out.DBInstances, rdstypes.DBInstance{
			DBInstanceIdentifier: p.DBInstanceIdentifier,
			DBInstanceArn:        aws.String(arn),
		})
	}
	return out, nil
}

// --- tests ---

func TestApply_DryRunMakesNoCalls(t *testing.T) {
	fe := &fakeEC2{instances: map[string]bool{"i-1": true}}
	fr := &fakeRDS{dbs: map[string]string{}}
	r := &Remediator{EC2: fe, RDS: fr, DryRun: true}

	target := events.Target{Type: events.ResourceEC2Instance, ID: "i-1"}
	res, err := r.Apply(context.Background(), target, map[string]string{"environment": "dev"})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.DryRun || res.TagsWritten["environment"] != "dev" {
		t.Errorf("unexpected dry-run result: %+v", res)
	}
	if len(fe.createCalls) != 0 {
		t.Error("dry run must not call CreateTags")
	}
}

func TestApply_EC2Instance(t *testing.T) {
	fe := &fakeEC2{instances: map[string]bool{"i-1": true}}
	fr := &fakeRDS{dbs: map[string]string{}}
	r := &Remediator{EC2: fe, RDS: fr}

	target := events.Target{Type: events.ResourceEC2Instance, ID: "i-1"}
	_, err := r.Apply(context.Background(), target, map[string]string{"environment": "dev"})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(fe.createCalls) != 1 {
		t.Fatalf("expected 1 CreateTags call, got %d", len(fe.createCalls))
	}
	call := fe.createCalls[0]
	if len(call.Resources) != 1 || call.Resources[0] != "i-1" {
		t.Errorf("wrong resources: %v", call.Resources)
	}
}

func TestApply_EBSVolume(t *testing.T) {
	fe := &fakeEC2{volumes: map[string]bool{"vol-1": true}}
	r := &Remediator{EC2: fe, RDS: &fakeRDS{}}
	target := events.Target{Type: events.ResourceEBSVolume, ID: "vol-1"}
	if _, err := r.Apply(context.Background(), target, map[string]string{"environment": "qa"}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(fe.createCalls) != 1 {
		t.Errorf("expected CreateTags for volume, got %d calls", len(fe.createCalls))
	}
}

func TestApply_RDSInstance(t *testing.T) {
	fr := &fakeRDS{dbs: map[string]string{
		"mydb": "arn:aws:rds:us-east-1:111111111111:db:mydb",
	}}
	r := &Remediator{EC2: &fakeEC2{}, RDS: fr}
	target := events.Target{Type: events.ResourceRDSInstance, ID: "mydb"}
	if _, err := r.Apply(context.Background(), target, map[string]string{"environment": "prod"}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(fr.addTags) != 1 {
		t.Fatalf("expected 1 AddTagsToResource call, got %d", len(fr.addTags))
	}
	if *fr.addTags[0].ResourceName != "arn:aws:rds:us-east-1:111111111111:db:mydb" {
		t.Errorf("wrong ARN: %s", *fr.addTags[0].ResourceName)
	}
}

func TestApply_MissingResource(t *testing.T) {
	fe := &fakeEC2{instances: map[string]bool{}}
	r := &Remediator{EC2: fe, RDS: &fakeRDS{}}
	target := events.Target{Type: events.ResourceEC2Instance, ID: "i-gone"}
	_, err := r.Apply(context.Background(), target, map[string]string{"environment": "dev"})
	if !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("expected ErrResourceNotFound, got %v", err)
	}
	if len(fe.createCalls) != 0 {
		t.Error("must not tag a missing resource")
	}
}

func TestApply_ThrottlingPropagates(t *testing.T) {
	throttle := &smithy.GenericAPIError{
		Code:    "RequestLimitExceeded",
		Message: "Request limit exceeded",
	}
	fe := &fakeEC2{instances: map[string]bool{"i-1": true}, err: throttle}
	r := &Remediator{EC2: fe, RDS: &fakeRDS{}}
	target := events.Target{Type: events.ResourceEC2Instance, ID: "i-1"}
	_, err := r.Apply(context.Background(), target, map[string]string{"environment": "dev"})
	if err == nil {
		t.Fatal("expected throttling error")
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "RequestLimitExceeded" {
		t.Errorf("throttling error not preserved: %v", err)
	}
}

func TestApply_NoMutationsNoCalls(t *testing.T) {
	fe := &fakeEC2{}
	r := &Remediator{EC2: fe, RDS: &fakeRDS{}}
	target := events.Target{Type: events.ResourceEC2Instance, ID: "i-1"}
	if _, err := r.Apply(context.Background(), target, nil); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(fe.createCalls) != 0 {
		t.Error("no mutations should mean no API calls")
	}
}
