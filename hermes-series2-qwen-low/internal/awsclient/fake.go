package awsclient

import (
	"context"
	"sync"

	"github.com/example/tag-compliance/internal/pipelineerr"
)

// FakeTagWriter is an in-memory TagWriter for offline tests. It records all
// reads and writes and can be programmed to fail specific operations.
type FakeTagWriter struct {
	mu sync.Mutex
	// Tags[resourceID] holds the current tag state.
	Tags map[string]map[string]string
	// MissingResources lists resource IDs that behave as deleted.
	MissingResources map[string]bool
	// FailWrite, when set, is returned by ApplyTags (wrapped as-is).
	FailWrite error
	// FailGet, when set, is returned by GetTags (wrapped as-is).
	FailGet error
	// Writes records every ApplyTags call, in order.
	Writes []FakeWrite
	// Reads counts GetTags calls per resource.
	Reads map[string]int
}

// FakeWrite is one recorded ApplyTags invocation.
type FakeWrite struct {
	Kind       ResourceKind
	ResourceID string
	Tags       map[string]string
}

// NewFakeTagWriter builds an empty fake.
func NewFakeTagWriter() *FakeTagWriter {
	return &FakeTagWriter{
		Tags:             map[string]map[string]string{},
		MissingResources: map[string]bool{},
		Reads:            map[string]int{},
	}
}

// Seed installs initial tags for a resource.
func (f *FakeTagWriter) Seed(resourceID string, tags map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := map[string]string{}
	for k, v := range tags {
		cp[k] = v
	}
	f.Tags[resourceID] = cp
}

// GetTags implements TagWriter.
func (f *FakeTagWriter) GetTags(_ context.Context, _ ResourceKind, resourceID string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Reads[resourceID]++
	if f.FailGet != nil {
		return nil, f.FailGet
	}
	if f.MissingResources[resourceID] {
		return nil, pipelineerr.MissingResource("fake:GetTags", errFakeNotFound(resourceID))
	}
	tags := f.Tags[resourceID]
	out := make(map[string]string, len(tags))
	for k, v := range tags {
		out[k] = v
	}
	return out, nil
}

// ApplyTags implements TagWriter.
func (f *FakeTagWriter) ApplyTags(_ context.Context, kind ResourceKind, resourceID string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailWrite != nil {
		return f.FailWrite
	}
	if f.MissingResources[resourceID] {
		return pipelineerr.MissingResource("fake:ApplyTags", errFakeNotFound(resourceID))
	}
	cp := make(map[string]string, len(tags))
	for k, v := range tags {
		cp[k] = v
	}
	f.Writes = append(f.Writes, FakeWrite{Kind: kind, ResourceID: resourceID, Tags: cp})
	if f.Tags[resourceID] == nil {
		f.Tags[resourceID] = map[string]string{}
	}
	for k, v := range tags {
		f.Tags[resourceID][k] = v
	}
	return nil
}

// WriteCount returns the number of recorded writes for a resource.
func (f *FakeTagWriter) WriteCount(resourceID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, w := range f.Writes {
		if w.ResourceID == resourceID {
			n++
		}
	}
	return n
}

func errFakeNotFound(id string) error {
	return &fakeNotFoundErr{id: id}
}

type fakeNotFoundErr struct{ id string }

func (e *fakeNotFoundErr) Error() string { return "fake: resource " + e.id + " not found" }

// FakeAccountResolver routes account/region to fakes registered per account.
type FakeAccountResolver struct {
	mu       sync.Mutex
	Home     string
	Writers  map[string]*FakeTagWriter // key: account|region
	Fallback *FakeTagWriter
	Calls    []FakeResolveCall
}

// FakeResolveCall records one TagWriterFor invocation.
type FakeResolveCall struct {
	Account string
	Region  string
}

// NewFakeAccountResolver builds a resolver whose home account is homeID.
func NewFakeAccountResolver(homeID string) *FakeAccountResolver {
	return &FakeAccountResolver{
		Home:    homeID,
		Writers: map[string]*FakeTagWriter{},
	}
}

// Register installs a fake writer for an account/region.
func (f *FakeAccountResolver) Register(account, region string, w *FakeTagWriter) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Writers[account+"|"+region] = w
}

// HomeAccountID implements AccountResolver.
func (f *FakeAccountResolver) HomeAccountID(context.Context) (string, error) { return f.Home, nil }

// TagWriterFor implements AccountResolver. Accounts outside the registered
// set and not equal to home are rejected, mirroring the allowlist behavior.
func (f *FakeAccountResolver) TagWriterFor(accountID, region string) (TagWriter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, FakeResolveCall{Account: accountID, Region: region})
	if w, ok := f.Writers[accountID+"|"+region]; ok {
		return w, nil
	}
	if accountID == f.Home {
		if f.Fallback == nil {
			f.Fallback = NewFakeTagWriter()
		}
		return f.Fallback, nil
	}
	return nil, pipelineerr.Permanent("TagWriterFor", errFakeNotAllowlisted(accountID))
}

func errFakeNotAllowlisted(account string) error {
	return &fakeNotAllowlistedErr{account: account}
}

type fakeNotAllowlistedErr struct{ account string }

func (e *fakeNotAllowlistedErr) Error() string {
	return "account " + e.account + " not allowlisted"
}
