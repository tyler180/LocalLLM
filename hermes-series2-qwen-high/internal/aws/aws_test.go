package aws

import (
	"errors"
	"testing"
)

func TestExtractInstanceIDs(t *testing.T) {
	cases := []struct {
		name   string
		input  map[string]any
		want   []string
		absent bool
	}{
		{
			name: "standard instancesSet items shape",
			input: map[string]any{"instancesSet": map[string]any{"items": []any{
				map[string]any{"instanceId": "i-1"},
				map[string]any{"instanceId": "i-2"},
			}}},
			want: []string{"i-1", "i-2"},
		},
		{
			name:  "empty items",
			input: map[string]any{"instancesSet": map[string]any{"items": []any{}}},
			// Error events carry no instancesSet at all.
		},
		{
			name:   "no instancesSet (failed API call)",
			input:  map[string]any{"somethingElse": "x"},
			absent: true,
		},
		{
			name: "items with missing ids skipped",
			input: map[string]any{"instancesSet": map[string]any{"items": []any{
				map[string]any{"noId": true},
				map[string]any{"instanceId": "i-3"},
			}}},
			want: []string{"i-3"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractInstanceIDs(tc.input)
			if tc.absent {
				if len(got) != 0 {
					t.Errorf("got %v, want none", got)
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestExtractVolumeIDs(t *testing.T) {
	got := extractVolumeIDs(map[string]any{"volumeId": "vol-1", "volume": map[string]any{"volumeId": "vol-1"}})
	if len(got) != 1 || got[0] != "vol-1" {
		t.Errorf("got %v, want [vol-1] (deduped)", got)
	}
	got = extractVolumeIDs(map[string]any{"volume": map[string]any{"volumeId": "vol-2"}})
	if len(got) != 1 || got[0] != "vol-2" {
		t.Errorf("got %v, want [vol-2]", got)
	}
	if got := extractVolumeIDs(map[string]any{}); len(got) != 0 {
		t.Errorf("got %v, want none", got)
	}
}

func TestExtractString(t *testing.T) {
	m := map[string]any{"k": "v", "n": 42}
	if got := extractString(m, "k"); got != "v" {
		t.Errorf("got %q", got)
	}
	if got := extractString(m, "n"); got != "" {
		t.Errorf("non-string should yield empty, got %q", got)
	}
	if got := extractString(m, "missing"); got != "" {
		t.Errorf("missing key should yield empty, got %q", got)
	}
}

type codedErr struct {
	code string
	msg  string
}

func (e codedErr) Error() string   { return e.msg }
func (e codedErr) Code() string    { return e.code }
func (e codedErr) Temporary() bool { return false }

func TestIsThrottle(t *testing.T) {
	throttles := []error{
		codedErr{"ThrottlingException", "x"},
		codedErr{"RequestLimitExceeded", "x"},
		codedErr{"SlowDown", "x"},
		codedErr{"TooManyRequestsException", "x"},
		errors.New("ThrottlingException: rate exceeded"),
		errors.New("Rate exceeded"),
	}
	for _, err := range throttles {
		if !IsThrottle(err) {
			t.Errorf("IsThrottle(%v) = false, want true", err)
		}
	}
	nonThrottles := []error{
		nil,
		codedErr{"AccessDenied", "x"},
		errors.New("InvalidVolume.NotFound"),
	}
	for _, err := range nonThrottles {
		if IsThrottle(err) {
			t.Errorf("IsThrottle(%v) = true, want false", err)
		}
	}
}

func TestIsNotFound(t *testing.T) {
	notFounds := []error{
		codedErr{"InvalidVolume.NotFound", "x"},
		codedErr{"InvalidDBInstanceID.NotFound", "x"},
		codedErr{"InvalidInstanceID.NotFound", "x"},
		errors.New("InvalidVolume.NotFound: volume gone"),
	}
	for _, err := range notFounds {
		if !IsNotFound(err) {
			t.Errorf("IsNotFound(%v) = false, want true", err)
		}
	}
	if IsNotFound(nil) || IsNotFound(errors.New("AccessDenied")) {
		t.Error("unexpected not-found detection")
	}
}

func TestSimpleGlob(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
	}{
		{"arn:aws:iam::*:role/Tagger", "arn:aws:iam::123456789012:role/Tagger", true},
		{"arn:aws:iam::*:role/Tagger", "arn:aws:iam::123456789012:role/Other", false},
		{"arn:aws:iam::*:role/Org*", "arn:aws:iam::123456789012:role/OrgTagger", true},
		{"*", "anything/at/all", true},
		{"arn:aws:*::*:role/x", "arn:aws:iam::1:role/x", true},
		{"arn:aws:iam::111111111111:role/x", "arn:aws:iam::222222222222:role/x", false},
		{"prefix*", "prefix", true},
		{"*suffix", "suffix", true},
		{"mid*dle", "middlexdle", true},
		{"mid*dle", "mid", false},
		{"", "", true},
		{"", "x", false},
	}
	for _, tc := range cases {
		if got := simpleGlob(tc.pattern, tc.s); got != tc.want {
			t.Errorf("simpleGlob(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

func TestIdentifierFromARN(t *testing.T) {
	// Returns the resource portion of the ARN, used in log messages.
	if got := identifierFromARN("arn:aws:rds:us-east-1:111111111111:db:mydb"); got != "db:mydb" {
		t.Errorf("got %q", got)
	}
	if got := identifierFromARN("garbage"); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestJoinTags(t *testing.T) {
	got := JoinTags([]Tag{{Key: "a", Value: "1"}, {Key: "b", Value: "2"}})
	if got != "a=1,b=2" {
		t.Errorf("got %q", got)
	}
	if got := JoinTags(nil); got != "" {
		t.Errorf("got %q", got)
	}
}
