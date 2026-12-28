package event

import (
	"os"
	"path/filepath"
	"testing"
)

func load(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseRunInstancesMultiple(t *testing.T) {
	ev, err := Parse(load(t, "run-instances-two.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.EventName != "RunInstances" || ev.AccountID != "111111111111" || ev.Region != "us-east-1" {
		t.Fatalf("bad normalization: %+v", ev)
	}
	if ev.CallerType != "AssumedRole" || ev.CallerName != "assumed-role/Deployer" {
		t.Fatalf("assumed role not resolved: %+v", ev)
	}
	if len(ev.ResourceIDs) != 2 || ev.ResourceIDs[0] != "i-0aaa1111111111111" || ev.ResourceIDs[1] != "i-0bbb2222222222222" {
		t.Fatalf("expected two instance ids, got %v", ev.ResourceIDs)
	}
	if ev.ResourceType != "instance" {
		t.Fatalf("resource type %q", ev.ResourceType)
	}
	found := map[string]string{}
	for _, tg := range ev.RawTags {
		found[tg.Key] = tg.Value
	}
	if found["Name"] != "web" || found["team"] != "platform" {
		t.Fatalf("tags not extracted: %+v", ev.RawTags)
	}
}

func TestParseCreateVolume(t *testing.T) {
	ev, err := Parse(load(t, "create-volume.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ResourceType != "volume" || len(ev.ResourceIDs) != 1 || ev.ResourceIDs[0] != "vol-0abc1234567890def" {
		t.Fatalf("bad volume parse: %+v", ev)
	}
	if ev.CallerName != "user/tyler" {
		t.Fatalf("caller %q", ev.CallerName)
	}
}

func TestParseCreateDBInstance(t *testing.T) {
	ev, err := Parse(load(t, "create-dbinstance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ResourceType != "db" || len(ev.ResourceIDs) != 1 || ev.ResourceIDs[0] != "arn:aws:rds:us-west-2:222222222222:db:orders" {
		t.Fatalf("bad db parse: %+v", ev)
	}
	if ev.CallerName != "assumed-role/DataAdmin" {
		t.Fatalf("caller %q", ev.CallerName)
	}
}

func TestParseRawCloudTrailNoEnvelope(t *testing.T) {
	body := []byte(`{"eventID":"raw-1","eventName":"CreateVolume","eventSource":"ec2.amazonaws.com","awsRegion":"eu-west-1","userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::333333333333:user/bob","accountId":"333333333333"},"responseElements":{"volumeId":"vol-raw"}}`)
	ev, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EventID != "raw-1" || ev.CallerName != "user/bob" || len(ev.ResourceIDs) != 1 {
		t.Fatalf("bad raw parse: %+v", ev)
	}
}

func TestParseMalformed(t *testing.T) {
	for _, body := range [][]byte{
		[]byte(`{not json`),
		[]byte(`{"detail-type":"AWS API Call via CloudTrail","detail":{"eventName":""}}`),
	} {
		if _, err := Parse(body); err == nil {
			t.Fatalf("expected error for %q", body)
		}
	}
}

func TestDuplicateTagKeys(t *testing.T) {
	tags := []Tag{{Key: "a", Value: "1"}, {Key: "b", Value: "2"}, {Key: "a", Value: "3"}}
	dups := DuplicateTagKeys(tags)
	if len(dups) != 1 || dups[0] != "a" {
		t.Fatalf("dups=%v", dups)
	}
}
