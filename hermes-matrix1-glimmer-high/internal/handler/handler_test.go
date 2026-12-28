package handler

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"example.com/tagcompliance/internal/config"
	"example.com/tagcompliance/internal/processor"
)

type fakeTagger struct{}

func (fakeTagger) GetTags(ctx context.Context, id string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (fakeTagger) ApplyTags(ctx context.Context, id string, tags map[string]string) error {
	return nil
}

type fakeProvider struct{}

func (fakeProvider) ClientsFor(ctx context.Context, accountID, region string) (processor.Clients, error) {
	return processor.Clients{EC2: fakeTagger{}, EBS: fakeTagger{}, RDS: fakeTagger{}}, nil
}

func TestHandlerMixedBatchPartialFailureResponse(t *testing.T) {
	cfg := config.Config{
		DryRun: true, ManagedBy: "tag-compliance",
		AccountEnvironments: map[string]string{"111111111111": "dev"},
		TrustedRoles:        map[string]string{"111111111111": "arn:aws:iam::111111111111:role/TagCompliance"},
		MaxConcurrency:      5, MaxAttempts: 2, BaseBackoffMS: 0,
	}
	proc, err := processor.New(cfg, fakeProvider{}, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	if err != nil {
		t.Fatal(err)
	}
	h := New(proc, nil)
	// A valid event built inline (RunInstances, assumed-role caller).
	valid := `{"id":"evt-h1","account":"111111111111","region":"us-east-1","detail":{
		"eventName":"RunInstances","eventSource":"ec2.amazonaws.com","awsRegion":"us-east-1",
		"recipientAccountId":"111111111111",
		"userIdentity":{"type":"AssumedRole","accountId":"111111111111","sessionContext":{"sessionIssuer":{"type":"Role","accountId":"111111111111","arn":"arn:aws:iam::111111111111:role/deploy"}}},
		"requestParameters":{"instancesSet":{"items":[{"instanceId":"i-1"}]}},
		"responseElements":{"instancesSet":{"items":[{"instanceId":"i-1"}]}}
	}}`
	resp, err := h.Handle(context.Background(), SQSEvent{Records: []SQSRecord{
		{MessageID: "good", Body: valid},
		{MessageID: "bad", Body: "{oops"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 1 || resp.BatchItemFailures[0].ItemIdentifier != "bad" {
		t.Fatalf("batchItemFailures = %+v, want only [bad]", resp.BatchItemFailures)
	}
}

func TestHandlerEmptyBatch(t *testing.T) {
	cfg := config.Config{
		DryRun: true, ManagedBy: "tag-compliance",
		AccountEnvironments: map[string]string{"111111111111": "dev"},
		TrustedRoles:        map[string]string{"111111111111": "arn:aws:iam::111111111111:role/TagCompliance"},
		MaxConcurrency:      5, MaxAttempts: 2, BaseBackoffMS: 0,
	}
	proc, err := processor.New(cfg, fakeProvider{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := New(proc, nil).Handle(context.Background(), SQSEvent{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("empty batch failures = %+v", resp.BatchItemFailures)
	}
}
