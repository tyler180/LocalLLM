// Package taggertest provides an in-memory fake tagger/factory for offline
// tests. It simulates existing tags, not-found resources, injected errors
// (including throttling), and tracks concurrency and call counts.
package taggertest

import (
	"context"
	"sync"
	"time"

	smithy "github.com/aws/smithy-go"

	"github.com/example/tag-compliance-pipeline/internal/errs"
	"github.com/example/tag-compliance-pipeline/internal/events"
	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// GenericAPIError is a smithy.APIError stand-in for injected AWS faults.
type GenericAPIError struct {
	Code    string
	Message string
}

func (e *GenericAPIError) Error() string                 { return e.Code + ": " + e.Message }
func (e *GenericAPIError) ErrorCode() string             { return e.Code }
func (e *GenericAPIError) ErrorMessage() string          { return e.Message }
func (e *GenericAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

var _ smithy.APIError = (*GenericAPIError)(nil)

// FakeTagger is a concurrency-safe in-memory Tagger.
type FakeTagger struct {
	mu sync.Mutex

	// Tags[key] holds current tags; key is "kind:id".
	Tags map[string]map[string]string
	// NotFound IDs simulate deleted resources.
	NotFound map[string]bool
	// GetErr / AddErr, when set, are returned by GetTags / AddTags.
	GetErr error
	AddErr error
	// Delays simulate slow APIs (for concurrency/cancellation tests).
	GetDelay time.Duration
	AddDelay time.Duration

	// Observed maxima.
	GetCalls      int
	AddCalls      int
	MaxConcurrent int

	curConcurrent int

	// Added records every AddTags invocation for assertions.
	Added []AddedTags
}

// AddedTags captures one AddTags call.
type AddedTags struct {
	Kind events.ResourceKind
	ID   string
	Tags map[string]string
}

// NewFakeTagger builds an empty fake.
func NewFakeTagger() *FakeTagger {
	return &FakeTagger{
		Tags:     map[string]map[string]string{},
		NotFound: map[string]bool{},
	}
}

func key(kind events.ResourceKind, id string) string { return string(kind) + ":" + id }

func (f *FakeTagger) enter() {
	f.mu.Lock()
	f.curConcurrent++
	if f.curConcurrent > f.MaxConcurrent {
		f.MaxConcurrent = f.curConcurrent
	}
	f.mu.Unlock()
}

func (f *FakeTagger) exit() {
	f.mu.Lock()
	f.curConcurrent--
	f.mu.Unlock()
}

// GetTags implements tagger.Tagger.
func (f *FakeTagger) GetTags(_ context.Context, kind events.ResourceKind, id string) (map[string]string, error) {
	f.enter()
	defer f.exit()
	if f.GetDelay > 0 {
		time.Sleep(f.GetDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.GetCalls++
	if f.GetErr != nil {
		return nil, f.GetErr
	}
	if f.NotFound[key(kind, id)] {
		return nil, &errs.NotFoundError{ResourceID: id, Code: "Invalid" + string(kind) + ".NotFound"}
	}
	out := make(map[string]string, len(f.Tags[key(kind, id)]))
	for k, v := range f.Tags[key(kind, id)] {
		out[k] = v
	}
	return out, nil
}

// AddTags implements tagger.Tagger.
func (f *FakeTagger) AddTags(_ context.Context, kind events.ResourceKind, id string, tags map[string]string) error {
	f.enter()
	defer f.exit()
	if f.AddDelay > 0 {
		time.Sleep(f.AddDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.AddCalls++
	if f.AddErr != nil {
		return f.AddErr
	}
	if f.NotFound[key(kind, id)] {
		return &errs.NotFoundError{ResourceID: id, Code: "Invalid" + string(kind) + ".NotFound"}
	}
	if f.Tags[key(kind, id)] == nil {
		f.Tags[key(kind, id)] = map[string]string{}
	}
	for k, v := range tags {
		f.Tags[key(kind, id)][k] = v
	}
	cp := make(map[string]string, len(tags))
	for k, v := range tags {
		cp[k] = v
	}
	f.Added = append(f.Added, AddedTags{Kind: kind, ID: id, Tags: cp})
	return nil
}

// SnapshotTags returns a copy of stored tags for one resource.
func (f *FakeTagger) SnapshotTags(kind events.ResourceKind, id string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.Tags[key(kind, id)]))
	for k, v := range f.Tags[key(kind, id)] {
		out[k] = v
	}
	return out
}

// Counts returns (getCalls, addCalls) under the lock.
func (f *FakeTagger) Counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.GetCalls, f.AddCalls
}

// MaxConcurrencySeen returns the highest observed simultaneous operations.
func (f *FakeTagger) MaxConcurrencySeen() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.MaxConcurrent
}

// ThrottleError is an injectable retryable AWS throttle fault. It is a real
// smithy.APIError so errs.Classify exercises its genuine code-matching path.
func ThrottleError() error {
	return &GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded"}
}

// InternalError is an injectable non-throttle API fault (still retryable via
// errs.Classify's unknown-code path, but not a not-found).
func InternalError() error {
	return &GenericAPIError{Code: "InternalError", Message: "boom"}
}

// FakeFactory hands out a single shared FakeTagger (or per-account ones when
// PerAccount is set) and records which (account, region) pairs were requested.
type FakeFactory struct {
	mu         sync.Mutex
	Shared     *FakeTagger
	PerAccount map[string]*FakeTagger
	Requested  []RequestedPair
	FactoryErr error
}

// RequestedPair records one Tagger() lookup.
type RequestedPair struct {
	Account string
	Region  string
}

// NewFakeFactory builds a factory around one shared fake tagger.
func NewFakeFactory(t *FakeTagger) *FakeFactory {
	return &FakeFactory{Shared: t}
}

// Tagger implements tagger.Factory.
func (f *FakeFactory) Tagger(_ context.Context, account, region string) (tagger.Tagger, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requested = append(f.Requested, RequestedPair{Account: account, Region: region})
	if f.FactoryErr != nil {
		return nil, f.FactoryErr
	}
	if f.PerAccount != nil {
		if t, ok := f.PerAccount[account]; ok {
			return t, nil
		}
	}
	return f.Shared, nil
}

// Requests returns a copy of requested (account, region) pairs.
func (f *FakeFactory) Requests() []RequestedPair {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]RequestedPair, len(f.Requested))
	copy(out, f.Requested)
	return out
}
