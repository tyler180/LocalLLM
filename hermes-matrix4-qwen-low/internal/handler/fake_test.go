package handler

import (
	"context"
	"sync"
)

// fakeTagger implements awsapi.Tagger in-memory for handler tests.
type fakeTagger struct {
	mu        sync.Mutex
	tags      map[string]map[string]string // key: account|region|service|id
	calls     []string
	currentFn func(account, region, service, id string) (map[string]string, error)
	addFn     func(account, region, service, id string, tags map[string]string) error
}

func newFakeTagger() *fakeTagger {
	return &fakeTagger{tags: map[string]map[string]string{}}
}

func tagKey(account, region, service, id string) string {
	return account + "|" + region + "|" + service + "|" + id
}

func (f *fakeTagger) CurrentTags(_ context.Context, account, region, service, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "current:"+tagKey(account, region, service, id))
	if f.currentFn != nil {
		return f.currentFn(account, region, service, id)
	}
	out := map[string]string{}
	for k, v := range f.tags[tagKey(account, region, service, id)] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeTagger) AddTags(_ context.Context, account, region, service, id string, tags map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "add:"+tagKey(account, region, service, id))
	if f.addFn != nil {
		return f.addFn(account, region, service, id, tags)
	}
	k := tagKey(account, region, service, id)
	if f.tags[k] == nil {
		f.tags[k] = map[string]string{}
	}
	for tk, tv := range tags {
		f.tags[k][tk] = tv
	}
	return nil
}

func (f *fakeTagger) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeTagger) appliedTags(account, region, service, id string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.tags[tagKey(account, region, service, id)] {
		out[k] = v
	}
	return out
}
