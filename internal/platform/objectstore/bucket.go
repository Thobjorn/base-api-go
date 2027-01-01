// Package objectstore writes objects to an S3-compatible bucket whose
// objects can be neither changed nor deleted (Object Lock).
//
// The retention period is the default one of the bucket, set where the
// bucket is created: this code can only check it, never shorten it.
package objectstore

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // G501: transport checksum required by the S3 protocol, not a security feature.
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// Config locates the bucket and holds the credentials writing to it.
type Config struct {
	// Endpoint is the URL of the S3 service, e.g. https://s3.fr-par.scw.cloud
	Endpoint string
	Region   string
	Name     string
	// PathStyle puts the bucket name in the path instead of the host name:
	// needed by most self-hosted servers.
	PathStyle       bool
	AccessKeyID     string
	SecretAccessKey string
}

// Bucket is a bucket protected by Object Lock.
type Bucket struct {
	client *s3.Client
	name   string
}

// ErrNotImmutable means the bucket does not protect its objects as required.
var ErrNotImmutable = errors.New("objectstore: bucket is not immutable")

// NewBucket builds the client. It does not connect yet.
func NewBucket(cfg Config) *Bucket {
	return &Bucket{
		name: cfg.Name,
		client: s3.New(s3.Options{
			BaseEndpoint: aws.String(cfg.Endpoint),
			Region:       cfg.Region,
			UsePathStyle: cfg.PathStyle,
			Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey}, nil
			}),
			// The checksums the SDK adds by default are not supported by
			// every S3-compatible provider. Create sends Content-MD5.
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		}),
	}
}

// Create writes a JSON object, unless one already exists under key: the first
// version is kept and Create succeeds, so a write can safely be repeated.
func (b *Bucket) Create(ctx context.Context, key string, body []byte) error {
	sum := md5.Sum(body) //nolint:gosec // G401: transport checksum required by the S3 protocol, not a security feature.
	_, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(b.name),
		Key:         aws.String(key),
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
		ContentMD5:  aws.String(base64.StdEncoding.EncodeToString(sum[:])),
		IfNoneMatch: aws.String("*"),
	})
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusPreconditionFailed {
		return nil // already there
	}
	if err != nil {
		return fmt.Errorf("objectstore: create %s: %w", key, err)
	}
	return nil
}

// CheckImmutable returns ErrNotImmutable unless every new object is locked
// for a default retention period. With strict, the lock must be in compliance
// mode, which nobody can lift, not even the administrator of the account.
func (b *Bucket) CheckImmutable(ctx context.Context, strict bool) error {
	out, err := b.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{
		Bucket: aws.String(b.name),
	})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ObjectLockConfigurationNotFoundError" {
		return fmt.Errorf("%w: Object Lock is not configured on %s", ErrNotImmutable, b.name)
	}
	if err != nil {
		return fmt.Errorf("objectstore: read the Object Lock configuration of %s: %w", b.name, err)
	}

	lock := out.ObjectLockConfiguration
	if lock == nil || lock.ObjectLockEnabled != types.ObjectLockEnabledEnabled {
		return fmt.Errorf("%w: Object Lock is not enabled on %s", ErrNotImmutable, b.name)
	}
	if lock.Rule == nil || lock.Rule.DefaultRetention == nil ||
		(aws.ToInt32(lock.Rule.DefaultRetention.Days) <= 0 && aws.ToInt32(lock.Rule.DefaultRetention.Years) <= 0) {
		return fmt.Errorf("%w: %s has no default retention period", ErrNotImmutable, b.name)
	}
	if mode := lock.Rule.DefaultRetention.Mode; strict && mode != types.ObjectLockRetentionModeCompliance {
		return fmt.Errorf("%w: the default retention of %s is in %s mode, want COMPLIANCE", ErrNotImmutable, b.name, mode)
	}
	return nil
}
