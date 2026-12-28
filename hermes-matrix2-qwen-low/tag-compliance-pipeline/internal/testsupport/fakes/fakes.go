// Package fakes provides in-memory test doubles for tagger.ResourceClient.
package fakes

import (
	"context"
	"sync"

	"github.com/example/tag-compliance-pipeline/internal/tagger"
)

// ResourceClient is an in-memory tagger.ResourceClient.
type ResourceClient struct {
	mu sync.Mutex
	// Resources maps "account/region/kind/id" -> current tags.
	Resources map[string]*tagger.TaggedResource
	// DescribeCalls records every Describe invocation.
	DescribeCalls []DescribeCall
	// CreateTagsCalls records every CreateTags invocation.
	CreateTagsCalls []CreateTagsCall
	// DescribeErr, when set, is returned by Describe for matching resources.
	DescribeErr error
	// CreateTagsErr, when set, is returned by CreateTags on the first N calls.
	CreateTagsErr error
	// ErrFor maps a resource ID to a permanent error for CreateTags on that
	// resource only (used to fail one item of a mixed batch).
	ErrFor map[string]error
	// FailFirstN makes the first N CreateTags calls fail with CreateTagsErr.
	FailFirstN int
	calls      int
}

// DescribeCall records one Describe invocation.
type DescribeCall struct {
	Account string
	RoleARN string
	Region  string
	Kind    tagger.ResourceKind
	ID      string
}

// CreateTagsCall records one CreateTags invocation.
type CreateTagsCall struct {
	Account string
	RoleARN string
	Region  string
	Kind    tagger.ResourceKind
	ID      string
	Tags    []tagger.Tag
}

// New returns an empty client.
func New() *ResourceClient {
	return &ResourceClient{Resources: map[string]*tagger.TaggedResource{}}
}

func key(account, region string, kind tagger.ResourceKind, id string) string {
	return account + "/" + region + "/" + string(kind) + "/" + id
}

// Put seeds a resource with existing tags.
func (f *ResourceClient) Put(account, region string, kind tagger.ResourceKind, id string, tags ...tagger.Tag) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Resources[key(account, region, kind, id)] = &tagger.TaggedResource{ID: id, Tags: tags}
}

// AppliedTags returns the tags currently stored for a resource (post-create).
func (f *ResourceClient) AppliedTags(account, region string, kind tagger.ResourceKind, id string) []tagger.Tag {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.Resources[key(account, region, kind, id)]; ok {
		return r.Tags
	}
	return nil
}

// Describe implements tagger.ResourceClient.
func (f *ResourceClient) Describe(ctx context.Context, account, roleARN, region string, kind tagger.ResourceKind, id string) (*tagger.TaggedResource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DescribeCalls = append(f.DescribeCalls, DescribeCall{Account: account, RoleARN: roleARN, Region: region, Kind: kind, ID: id})
	if f.DescribeErr != nil {
		return nil, f.DescribeErr
	}
	r, ok := f.Resources[key(account, region, kind, id)]
	if !ok {
		return nil, tagger.ErrResourceNotFound
	}
	// Return a copy to simulate the API boundary.
	out := &tagger.TaggedResource{ID: r.ID, Tags: append([]tagger.Tag(nil), r.Tags...)}
	return out, nil
}

// CreateTags implements tagger.ResourceClient.
func (f *ResourceClient) CreateTags(ctx context.Context, account, roleARN, region string, kind tagger.ResourceKind, id string, tags []tagger.Tag) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.CreateTagsCalls = append(f.CreateTagsCalls, CreateTagsCall{
		Account: account, RoleARN: roleARN, Region: region, Kind: kind, ID: id,
		Tags: append([]tagger.Tag(nil), tags...),
	})
	if err, ok := f.ErrFor[id]; ok {
		return err
	}
	if f.calls <= f.FailFirstN && f.CreateTagsErr != nil {
		return f.CreateTagsErr
	}
	k := key(account, region, kind, id)
	r, ok := f.Resources[k]
	if !ok {
		r = &tagger.TaggedResource{ID: id}
		f.Resources[k] = r
	}
	// Merge like AWS: add new keys, update existing ones.
	for _, t := range tags {
		replaced := false
		for i := range r.Tags {
			if r.Tags[i].Key == t.Key {
				r.Tags[i].Value = t.Value
				replaced = true
				break
			}
		}
		if !replaced {
			r.Tags = append(r.Tags, t)
		}
	}
	return nil
}
