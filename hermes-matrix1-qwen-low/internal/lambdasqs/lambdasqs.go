// Package lambdasqs contains the minimal SQS event-source types this
// project needs. The aws-lambda-go library does not ship a typed SQS
// partial-batch-failure response, so the Lambda runtime contract is
// encoded here: the handler returns a slice whose JSON serialization is
//
//	{"batchItemFailures": [{"itemIdentifier": "<messageId>"}, ...]}
//
// which the SQS event source mapping (with FunctionResponseTypes configured
// as ReportBatchItemFailures) interprets as per-record retry instructions.
package lambdasqs

// SQSEvent is the Lambda event payload for an SQS event source mapping.
type SQSEvent struct {
	Records []SQSMessage `json:"Records"`
}

// SQSMessage is one record delivered to the function.
type SQSMessage struct {
	MessageID      string            `json:"messageId"`
	ReceiptHandle  string            `json:"receiptHandle"`
	Body           string            `json:"body"`
	Attributes     map[string]string `json:"attributes"`
	EventSourceARN string            `json:"eventSourceARN"`
	AWSRegion      string            `json:"awsRegion"`
}

// ReceiveCount returns the approximate receive count for the message, or 0
// when the attribute is absent.
func (m SQSMessage) ReceiveCount() int {
	v := m.Attributes["ApproximateReceiveCount"]
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// BatchItemFailure identifies one message that should be retried.
type BatchItemFailure struct {
	ItemIdentifier string `json:"itemIdentifier"`
}

// BatchResponse is the JSON shape returned by the handler for partial
// batch failure reporting.
type BatchResponse struct {
	BatchItemFailures []BatchItemFailure `json:"batchItemFailures"`
}
