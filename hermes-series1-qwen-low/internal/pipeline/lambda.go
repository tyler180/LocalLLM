package pipeline

import (
	"context"

	"github.com/aws/aws-lambda-go/events"
)

// BatchItemFailure identifies one failed message in an SQS partial batch
// response (FunctionResponseType = ReportBatchItemFailures).
type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

// SQSEventResponse is the partial batch failure response expected by the
// SQS event source mapping.
type SQSEventResponse struct {
	BatchItemFailures []BatchItemFailure `json:"batchItemFailures"`
}

// HandleLambda is the aws-lambda-go entrypoint: it maps events.SQSEvent to
// the SDK-free Message type, runs the batch, and returns partial batch
// failures. Messages that were acked (success, intentional skip, missing
// resource) are omitted so only genuinely failed items are redelivered.
func (p *Processor) HandleLambda(ctx context.Context, sqsEvent events.SQSEvent) (SQSEventResponse, error) {
	msgs := make([]Message, 0, len(sqsEvent.Records))
	for _, r := range sqsEvent.Records {
		msgs = append(msgs, Message{
			MessageID:     r.MessageId,
			ReceiptHandle: r.ReceiptHandle,
			Body:          r.Body,
		})
	}
	failures := p.ProcessBatch(ctx, msgs)
	resp := SQSEventResponse{}
	for _, f := range failures {
		resp.BatchItemFailures = append(resp.BatchItemFailures, BatchItemFailure{
			ItemIdentifier: f.MessageID,
		})
	}
	return resp, nil
}
