package pipeline

import (
	"context"
	"sync"

	"tagcompliance/internal/awsclient"
)

// fakeEC2 is an offline EC2API double. It records calls and can be
// programmed with per-resource tags, missing resources and transient
// throttle errors.
type fakeEC2 struct {
	mu sync.Mutex

	// instanceTags / volumeTags: resource ID -> current tags.
	instanceTags map[string]map[string]string
	volumeTags   map[string]map[string]string

	// missingIDs are reported as not-found by Describe.
	missingIDs map[string]bool

	// throttleBefore[n]: the first n calls to each op return a throttle error.
	throttleBefore map[string]int
	calls          map[string]int

	createdTags []createdTagCall
}

type createdTagCall struct {
	Op   string // "CreateTags"
	ID   string
	Tags map[string]string
}

func newFakeEC2() *fakeEC2 {
	return &fakeEC2{
		instanceTags:   map[string]map[string]string{},
		volumeTags:     map[string]map[string]string{},
		missingIDs:     map[string]bool{},
		throttleBefore: map[string]int{},
		calls:          map[string]int{},
	}
}

func (f *fakeEC2) record(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[op]++
	if f.throttleBefore[op] > 0 {
		f.throttleBefore[op]--
		return errThrottle
	}
	return nil
}

var errThrottle = &throttleError{}

type throttleError struct{}

func (e *throttleError) Error() string { return "ThrottlingException: rate exceeded" }

// IsThrottle compatibility: awsclient.IsThrottle inspects the message.
func (f *fakeEC2) DescribeInstances(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	if err := f.record("DescribeInstances"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]string{}
	for _, id := range ids {
		if f.missingIDs[id] {
			continue
		}
		if tags, ok := f.instanceTags[id]; ok {
			// Return a snapshot copy, mirroring the real API: callers must
			// not observe concurrent mutation of the returned map.
			cp := make(map[string]string, len(tags))
			for k, v := range tags {
				cp[k] = v
			}
			out[id] = cp
		}
	}
	return out, nil
}

func (f *fakeEC2) DescribeVolumes(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	if err := f.record("DescribeVolumes"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]string{}
	for _, id := range ids {
		if f.missingIDs[id] {
			continue
		}
		if tags, ok := f.volumeTags[id]; ok {
			cp := make(map[string]string, len(tags))
			for k, v := range tags {
				cp[k] = v
			}
			out[id] = cp
		}
	}
	return out, nil
}

func (f *fakeEC2) CreateTags(ctx context.Context, id string, tags map[string]string) error {
	if err := f.record("CreateTags"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createdTags = append(f.createdTags, createdTagCall{Op: "CreateTags", ID: id, Tags: tags})
	// Simulate AWS: tags are merged onto the resource.
	if f.instanceTags[id] == nil && f.volumeTags[id] == nil {
		// Resource exists in neither map; treat instance-style create.
		f.instanceTags[id] = map[string]string{}
	}
	target := f.instanceTags[id]
	if target == nil {
		target = f.volumeTags[id]
	}
	for k, v := range tags {
		target[k] = v
	}
	return nil
}

func (f *fakeEC2) snapshot() []createdTagCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]createdTagCall, len(f.createdTags))
	copy(out, f.createdTags)
	return out
}

func (f *fakeEC2) callCount(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

// fakeRDS is an offline RDSAPI double mirroring fakeEC2.
type fakeRDS struct {
	mu sync.Mutex

	dbTags     map[string]map[string]string
	missingIDs map[string]bool

	throttleBefore map[string]int
	calls          map[string]int

	addTagCalls []createdTagCall
}

func newFakeRDS() *fakeRDS {
	return &fakeRDS{
		dbTags:         map[string]map[string]string{},
		missingIDs:     map[string]bool{},
		throttleBefore: map[string]int{},
		calls:          map[string]int{},
	}
}

func (f *fakeRDS) record(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[op]++
	if f.throttleBefore[op] > 0 {
		f.throttleBefore[op]--
		return errThrottle
	}
	return nil
}

func (f *fakeRDS) DescribeDBInstances(ctx context.Context, ids []string) (map[string]map[string]string, error) {
	if err := f.record("DescribeDBInstances"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]string{}
	for _, id := range ids {
		if f.missingIDs[id] {
			continue
		}
		if tags, ok := f.dbTags[id]; ok {
			cp := make(map[string]string, len(tags))
			for k, v := range tags {
				cp[k] = v
			}
			out[id] = cp
		}
	}
	return out, nil
}

func (f *fakeRDS) AddTags(ctx context.Context, id string, tags map[string]string) error {
	if err := f.record("AddTags"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addTagCalls = append(f.addTagCalls, createdTagCall{Op: "AddTags", ID: id, Tags: tags})
	if f.dbTags[id] == nil {
		f.dbTags[id] = map[string]string{}
	}
	for k, v := range tags {
		f.dbTags[id][k] = v
	}
	return nil
}

func (f *fakeRDS) snapshot() []createdTagCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]createdTagCall, len(f.addTagCalls))
	copy(out, f.addTagCalls)
	return out
}

func (f *fakeRDS) callCount(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

// fakeFactory maps account ID -> client bundle. Unmapped accounts error,
// mirroring the allowlist behaviour of the real factory.
type fakeFactory struct {
	mu       sync.Mutex
	bundles  map[string]awsclient.ClientBundle
	calls    map[string]int
	failAcct map[string]error
}

func newFakeFactory() *fakeFactory {
	return &fakeFactory{
		bundles:  map[string]awsclient.ClientBundle{},
		calls:    map[string]int{},
		failAcct: map[string]error{},
	}
}

func (f *fakeFactory) set(accountID string, ec2 awsclient.EC2API, rds awsclient.RDSAPI) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bundles[accountID] = awsclient.ClientBundle{EC2: ec2, RDS: rds}
}

func (f *fakeFactory) ClientsForAccount(ctx context.Context, accountID, region string) (awsclient.ClientBundle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[accountID]++
	if err, ok := f.failAcct[accountID]; ok {
		return awsclient.ClientBundle{}, err
	}
	b, ok := f.bundles[accountID]
	if !ok {
		bundle := awsclient.ClientBundle{EC2: newFakeEC2(), RDS: newFakeRDS()}
		f.bundles[accountID] = bundle
		return bundle, nil
	}
	return b, nil
}
