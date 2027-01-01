package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawstore"
)

func TestOpenRawStore(t *testing.T) {
	dir := t.TempDir()
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	sup := privacy.NewSuppressor(k)
	t.Setenv(EnvRawStorageFile, filepath.Join(dir, "missing.json"))
	if s, _, err := openRawStore(quietLog, 0.01, 2, false, nil, sup); err != nil || s != nil {
		t.Fatalf("no settings file: store %v, err %v; want off", s, err)
	}
	objects := filepath.Join(dir, "objects")
	settings := filepath.Join(dir, "raw_storage.json")
	if err := os.WriteFile(settings, []byte(`{"type": "dir", "dir": "`+objects+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvRawStorageFile, settings)
	s, objects2, err := openRawStore(quietLog, 1, 2, false, nil, sup)
	if err != nil || s == nil {
		t.Fatalf("store %v, err %v", s, err)
	}
	if _, ok := objects2.(rawscrub.Store); !ok {
		t.Errorf("the raw bucket (%T) can't be listed: erasures can't reach its files", objects2)
	}
	stop := s.Start(5 * time.Second)
	ref := s.Capture(context.Background(), rawstore.Record{At: time.Now(), Endpoint: "browse"}, []byte(`{}`), "")
	stop()
	if !strings.HasPrefix(ref, "file:yts/keep/") {
		t.Fatalf("ref = %s", ref)
	}
	if _, err := os.Stat(filepath.Join(objects, strings.TrimPrefix(ref, "file:"))); err != nil {
		t.Errorf("object not written: %v", err)
	}
	if err := os.WriteFile(settings, []byte(`{"type": "s3", "endpoint": "http://example.com", "region": "x", "bucket": "b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openRawStore(quietLog, 0.01, 2, false, nil, sup); err == nil {
		t.Error("bad settings must stop the worker")
	}
}
