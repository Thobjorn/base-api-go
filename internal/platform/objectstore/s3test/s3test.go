//go:build integration

// Package s3test gives integration tests a real S3 server with Object Lock.
//
// Tests read its URL, with the credentials, from TEST_S3_URL. An integration
// run without server fails instead of skipping: a green run must mean the
// tests ran.
package s3test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/url"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"api/internal/platform/objectstore"
)

// EnvURL is the environment variable holding the test server URL, e.g.
// http://access-key:secret-key@localhost:7070
const EnvURL = "TEST_S3_URL"

const region = "us-east-1"

// Lock is the protection of a test bucket.
type Lock string

const (
	// Unlocked is a bucket without Object Lock.
	Unlocked Lock = "unlocked"
	// NoRetention has Object Lock enabled, but no default retention.
	NoRetention Lock = "no-retention"
	// Governance and Compliance lock new objects for a day.
	Governance Lock = "governance"
	Compliance Lock = "compliance"
)

// Bucket creates a bucket of its own for the test and returns its
// configuration. It is not removed: locked objects cannot be, so the server
// must be a throwaway one.
func Bucket(t testing.TB, lock Lock) objectstore.Config {
	t.Helper()
	raw := os.Getenv(EnvURL)
	if raw == "" {
		t.Fatalf("%s is not set: integration tests need an S3 server", EnvURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("%s is not a URL", EnvURL)
	}
	secret, _ := u.User.Password()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	cfg := objectstore.Config{
		Endpoint:        u.Scheme + "://" + u.Host,
		Region:          region,
		Name:            "test-" + hex.EncodeToString(b),
		PathStyle:       true,
		AccessKeyID:     u.User.Username(),
		SecretAccessKey: secret,
	}
	create(t, cfg, lock)
	return cfg
}

func create(t testing.TB, cfg objectstore.Config, lock Lock) {
	t.Helper()
	ctx, client := context.Background(), Client(cfg)
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket:                     &cfg.Name,
		ObjectLockEnabledForBucket: aws.Bool(lock != Unlocked),
	}); err != nil {
		t.Fatalf("create the test bucket: %v", err)
	}
	mode := map[Lock]types.ObjectLockRetentionMode{
		Governance: types.ObjectLockRetentionModeGovernance,
		Compliance: types.ObjectLockRetentionModeCompliance,
	}[lock]
	if mode == "" {
		return
	}
	if _, err := client.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{
		Bucket: &cfg.Name,
		ObjectLockConfiguration: &types.ObjectLockConfiguration{
			ObjectLockEnabled: types.ObjectLockEnabledEnabled,
			Rule: &types.ObjectLockRule{
				DefaultRetention: &types.DefaultRetention{Mode: mode, Days: aws.Int32(1)},
			},
		},
	}); err != nil {
		t.Fatalf("lock the test bucket: %v", err)
	}
}

// Client returns a plain S3 client, to inspect what the code under test did.
func Client(cfg objectstore.Config) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: &cfg.Endpoint,
		Region:       cfg.Region,
		UsePathStyle: cfg.PathStyle,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey}, nil
		}),
	})
}

// Read returns the content of an object.
func Read(t testing.TB, cfg objectstore.Config, key string) string {
	t.Helper()
	out, err := Client(cfg).GetObject(context.Background(), &s3.GetObjectInput{Bucket: &cfg.Name, Key: &key})
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return string(b)
}

// Versions lists the version identifiers of an object.
func Versions(t testing.TB, cfg objectstore.Config, key string) []string {
	t.Helper()
	out, err := Client(cfg).ListObjectVersions(context.Background(), &s3.ListObjectVersionsInput{Bucket: &cfg.Name, Prefix: &key})
	if err != nil {
		t.Fatalf("list the versions of %s: %v", key, err)
	}
	ids := make([]string, 0, len(out.Versions))
	for i := range out.Versions {
		ids = append(ids, aws.ToString(out.Versions[i].VersionId))
	}
	return ids
}
