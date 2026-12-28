package pipeline

import "fmt"

// ResourceKind identifies the type of resource an event created.
type ResourceKind string

const (
	// KindEC2Instance covers EC2 RunInstances (one or more instances).
	KindEC2Instance ResourceKind = "ec2-instance"
	// KindEBSVolume covers EBS CreateVolume.
	KindEBSVolume ResourceKind = "ebs-volume"
	// KindRDSInstance covers RDS CreateDBInstance.
	KindRDSInstance ResourceKind = "rds-db-instance"
)

// Classification is the result of mapping a CloudTrail event onto resources
// the pipeline knows how to tag.
type Classification struct {
	Kind   ResourceKind
	IDs    []string
	Skip   bool
	Reason string
}

// Classify maps a CloudTrail event to the resources it created. Events for
// unsupported APIs or failed API calls are reported as skips (not errors):
// there is nothing to tag and redelivery would not help.
func Classify(ev *CloudTrailEvent) (Classification, error) {
	if ev.ErrorCode != "" {
		return Classification{Skip: true, Reason: "api-error:" + ev.ErrorCode}, nil
	}

	switch ev.EventName {
	case "RunInstances":
		if ev.ResponseElements.InstancesSet == nil {
			return Classification{}, fmt.Errorf("RunInstances event %s has no instancesSet in responseElements", ev.EventID)
		}
		var ids []string
		for _, item := range ev.ResponseElements.InstancesSet.Items {
			if item.InstanceID != "" {
				ids = append(ids, item.InstanceID)
			}
		}
		if len(ids) == 0 {
			return Classification{}, fmt.Errorf("RunInstances event %s listed no instance IDs", ev.EventID)
		}
		return Classification{Kind: KindEC2Instance, IDs: ids}, nil

	case "CreateVolume":
		if ev.ResponseElements.VolumeID == "" {
			return Classification{}, fmt.Errorf("CreateVolume event %s has no volumeId in responseElements", ev.EventID)
		}
		return Classification{Kind: KindEBSVolume, IDs: []string{ev.ResponseElements.VolumeID}}, nil

	case "CreateDBInstance":
		id := ev.ResponseElements.DBInstanceID()
		if id == "" {
			return Classification{}, fmt.Errorf("CreateDBInstance event %q has no dBInstanceIdentifier in responseElements", ev.EventID)
		}
		return Classification{Kind: KindRDSInstance, IDs: []string{id}}, nil

	default:
		return Classification{Skip: true, Reason: "unsupported-event:" + ev.EventName}, nil
	}
}
