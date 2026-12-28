package eventparse

import (
	"os"
	"path/filepath"
	"testing"
)

func read(t *testing.T, n string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "fixtures", n))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseFixtures(t *testing.T) {
	ev, err := Parse(read(t, "run_instances.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.ResourceIDs) != 2 || ev.AccountID != "111111111111" || ev.Caller != "DeployRole" || ev.AWSRegion != "us-east-1" {
		t.Fatalf("run_instances parsed wrong: %+v", ev)
	}
	ev, err = Parse(read(t, "create_volume.json"))
	if err != nil || ev.Caller != "alice" || ev.ResourceIDs[0] != "vol-0bbb111" {
		t.Fatalf("volume: %+v %v", ev, err)
	}
	ev, err = Parse(read(t, "create_db_instance.json"))
	if err != nil || ev.ResourceIDs[0] != "mydb" || ev.Caller != "DBAdmin" {
		t.Fatalf("rds: %+v %v", ev, err)
	}
	if _, err := Parse([]byte(`not json`)); err == nil {
		t.Fatal("malformed should error")
	}
}
