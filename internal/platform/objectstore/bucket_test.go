//go:build integration

package objectstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"api/internal/platform/objectstore"
	"api/internal/platform/objectstore/s3test"
)

func TestCreatedObjectCannotBeDeleted(t *testing.T) {
	t.Parallel()
	cfg := s3test.Bucket(t, s3test.Compliance)

	if err := objectstore.NewBucket(cfg).Create(context.Background(), "a/one.json", []byte(`{"n":1}`)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got := s3test.Read(t, cfg, "a/one.json"); got != `{"n":1}` {
		t.Errorf("object = %s, want what was written", got)
	}
	key := "a/one.json"
	for _, version := range s3test.Versions(t, cfg, key) {
		_, err := s3test.Client(cfg).DeleteObject(context.Background(),
			&s3.DeleteObjectInput{Bucket: &cfg.Name, Key: &key, VersionId: &version})
		if err == nil {
			t.Error("the object was deleted, want it locked by the retention of the bucket")
		}
	}
}

func TestCreatingAnObjectAgainKeepsTheFirstOne(t *testing.T) {
	t.Parallel()
	cfg := s3test.Bucket(t, s3test.Compliance)
	b := objectstore.NewBucket(cfg)

	for _, body := range []string{`{"n":1}`, `{"n":2}`} {
		if err := b.Create(context.Background(), "a/one.json", []byte(body)); err != nil {
			t.Fatalf("Create %s: %v", body, err)
		}
	}

	if got := s3test.Read(t, cfg, "a/one.json"); got != `{"n":1}` {
		t.Errorf("object = %s, want the first one", got)
	}
	if n := len(s3test.Versions(t, cfg, "a/one.json")); n != 1 {
		t.Errorf("object has %d versions, want 1", n)
	}
}

func TestCreateFailsWhenTheObjectIsNotWritten(t *testing.T) {
	t.Parallel()
	cfg := s3test.Bucket(t, s3test.Compliance)
	cfg.SecretAccessKey = "wrong"

	if err := objectstore.NewBucket(cfg).Create(context.Background(), "a/one.json", []byte(`{}`)); err == nil {
		t.Error("Create succeeded with invalid credentials")
	}
}

func TestOnlyALockedBucketIsImmutable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		lock            s3test.Lock
		strict, relaxed bool
	}{
		{lock: s3test.Unlocked},
		{lock: s3test.NoRetention},
		{lock: s3test.Governance, relaxed: true}, // can be lifted by an administrator
		{lock: s3test.Compliance, strict: true, relaxed: true},
	} {
		t.Run(string(tc.lock), func(t *testing.T) {
			t.Parallel()
			b := objectstore.NewBucket(s3test.Bucket(t, tc.lock))
			for strict, want := range map[bool]bool{true: tc.strict, false: tc.relaxed} {
				err := b.CheckImmutable(context.Background(), strict)
				if want && err != nil {
					t.Errorf("strict=%v: %v, want the bucket accepted", strict, err)
				}
				if !want && !errors.Is(err, objectstore.ErrNotImmutable) {
					t.Errorf("strict=%v: %v, want ErrNotImmutable", strict, err)
				}
			}
		})
	}
}

func TestUnreachableBucketIsNotReportedAsUnprotected(t *testing.T) {
	t.Parallel()
	cfg := s3test.Bucket(t, s3test.Compliance)
	cfg.Name = "test-does-not-exist"

	err := objectstore.NewBucket(cfg).CheckImmutable(context.Background(), true)
	if err == nil || errors.Is(err, objectstore.ErrNotImmutable) {
		t.Errorf("CheckImmutable = %v, want the reason the bucket cannot be read", err)
	}
}
