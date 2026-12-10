package join

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func setUpDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, _, err := certificate(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestKeysNeedTheServiceSetUp(t *testing.T) {
	dir := t.TempDir()
	if SetUp(dir) {
		t.Fatal("an empty directory is set up")
	}
	if _, err := ListKeys(dir); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("ListKeys: %v", err)
	}
	if _, _, err := CreateKey(dir, KeyOptions{URL: "https://203.0.113.10:8443", Uses: 1, TTL: time.Hour}); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("CreateKey: %v", err)
	}
	if err := RevokeKey(dir, "x"); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("RevokeKey: %v", err)
	}
	if SetUp(dir) {
		t.Fatal("the calls set up the directory")
	}
}

func TestCreateListRevokeKey(t *testing.T) {
	dir := setUpDir(t)
	_, pin, _ := certificate(dir)

	before := time.Now()
	joinString, k, err := CreateKey(dir, KeyOptions{URL: "https://203.0.113.10:8443/", Name: "node-1", Uses: 1, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(joinString, "https://203.0.113.10:8443#"+pin+".") {
		t.Fatalf("join string %q", joinString)
	}
	if _, _, _, err := parseJoin(joinString); err != nil {
		t.Fatalf("parse join string: %v", err)
	}
	if k.Name != "node-1" || k.Uses != 1 || k.Expires.Before(before.Add(time.Hour-time.Second)) || len(k.Machines) != 0 {
		t.Fatalf("key %+v", k)
	}

	keys, err := ListKeys(dir)
	if err != nil || len(keys) != 1 || keys[0].ID != k.ID {
		t.Fatalf("ListKeys = %+v, %v", keys, err)
	}
	// The secret is only stored hashed.
	secret := joinString[strings.LastIndex(joinString, ".")+1:]
	err = withKeys(dir, func(s *keyStore, _ func() error) error {
		if s.find(secret) == nil {
			t.Error("the join string's secret doesn't find the key")
		}
		if s.Keys[0].Hash == secret {
			t.Error("the secret is stored in the clear")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := RevokeKey(dir, k.ID); err != nil {
		t.Fatal(err)
	}
	if err := RevokeKey(dir, k.ID); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("revoking twice: %v", err)
	}
	if keys, _ := ListKeys(dir); len(keys) != 0 {
		t.Fatalf("keys after revoking: %+v", keys)
	}
}

func TestListKeysShowsJoinedMachines(t *testing.T) {
	dir := setUpDir(t)
	_, k, err := CreateKey(dir, KeyOptions{URL: "https://203.0.113.10:8443", Uses: 3, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	err = withKeys(dir, func(s *keyStore, save func() error) error {
		s.Keys[0].Nodes["wg-b"] = "machine-b"
		s.Keys[0].Nodes["wg-a"] = "machine-a"
		return save()
	})
	if err != nil {
		t.Fatal(err)
	}
	keys, err := ListKeys(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(keys[0].Machines, ","); keys[0].ID != k.ID || got != "machine-a,machine-b" {
		t.Fatalf("machines %q", got)
	}
}

func TestCreateKeyRejectsBadOptions(t *testing.T) {
	dir := setUpDir(t)
	for _, o := range []KeyOptions{
		{URL: "https://203.0.113.10:8443", Name: "Node_1", Uses: 1, TTL: time.Hour},
		{URL: "https://203.0.113.10:8443", Name: "node-1", Uses: 2, TTL: time.Hour},
		{URL: "https://203.0.113.10:8443", Uses: 0, TTL: time.Hour},
		{URL: "https://203.0.113.10:8443", Uses: 1, TTL: 0},
		{URL: "203.0.113.10:8443", Uses: 1, TTL: time.Hour},
		{URL: "", Uses: 1, TTL: time.Hour},
	} {
		var optErr *OptionError
		if _, _, err := CreateKey(dir, o); !errors.As(err, &optErr) {
			t.Errorf("CreateKey(%+v) = %v, want an OptionError", o, err)
		}
	}
	if keys, _ := ListKeys(dir); len(keys) != 0 {
		t.Fatalf("bad options created keys: %+v", keys)
	}
}
