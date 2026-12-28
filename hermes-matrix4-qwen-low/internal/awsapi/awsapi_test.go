package awsapi

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Compile-time checks that the SDK clients satisfy the injection interfaces.
var (
	_ EC2API = (*ec2.Client)(nil)
	_ RDSAPI = (*rds.Client)(nil)
	_ STSAPI = (*sts.Client)(nil)
)

func TestResourceKind(t *testing.T) {
	if ResourceKind("db") != "rds" {
		t.Error("db should map to rds")
	}
	if ResourceKind("instance") != "ec2" || ResourceKind("volume") != "ec2" {
		t.Error("instance/volume should map to ec2")
	}
}

func TestBackoffDelay(t *testing.T) {
	d0 := BackoffDelay(0, 100_000_000) // 100ms
	if d0 != 100_000_000 {
		t.Errorf("attempt0 = %v", d0)
	}
	d3 := BackoffDelay(3, 100_000_000)
	if d3 != 800_000_000 {
		t.Errorf("attempt3 = %v, want 800ms", d3)
	}
	dBig := BackoffDelay(50, 100_000_000)
	if dBig > 30_000_000_000 {
		t.Errorf("cap broken: %v", dBig)
	}
}
