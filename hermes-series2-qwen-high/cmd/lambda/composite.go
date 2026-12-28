package main

import (
	"context"

	"github.com/example/tag-compliance-pipeline/internal/aws"
	"github.com/example/tag-compliance-pipeline/internal/events"
)

// compositeLister routes discovery to the EC2 or RDS lister based on the
// event name. The processor calls it once per event with the parsed
// responseElements.
type compositeLister struct {
	ec2 *aws.EC2Lister
	rds *aws.RDSLister
}

// ListCreatedResources dispatches by event name: CreateDBInstance goes to
// RDS, RunInstances and CreateVolume go to EC2.
func (c *compositeLister) ListCreatedResources(ctx context.Context, account, region, eventName string, responseElements map[string]any) ([]aws.ResourceRef, error) {
	if eventName == events.EventCreateDBInstance {
		return c.rds.ListCreatedResources(ctx, account, region, eventName, responseElements)
	}
	return c.ec2.ListCreatedResources(ctx, account, region, eventName, responseElements)
}

// compositeTagger routes tag application by service.
type compositeTagger struct {
	ec2 *aws.EC2Tagger
	rds *aws.RDSAddTagger
}

// ApplyTags dispatches to the EC2 or RDS tagger by service name.
func (c *compositeTagger) ApplyTags(ctx context.Context, account, region, service string, resourceIDs []string, tags []aws.Tag) error {
	switch service {
	case "rds":
		return c.rds.ApplyTags(ctx, account, region, service, resourceIDs, tags)
	default:
		return c.ec2.ApplyTags(ctx, account, region, service, resourceIDs, tags)
	}
}
