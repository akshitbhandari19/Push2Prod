// Package s3store is the minimal object-storage interface the routing
// service needs, plus the AWS SDK v2 implementation (S3 / MinIO via
// path-style + custom endpoint). The interface lets handler logic be
// unit-tested with an in-memory fake — no cloud needed.
package s3store

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// Store abstracts the two S3 operations routing depends on.
type Store interface {
	// GetObject returns the object body. NotFound errors satisfy IsNotFound.
	GetObject(ctx context.Context, bucket, key string) (body io.ReadCloser, contentLength int64, err error)
	// ListKeys returns all keys under prefix (all pages).
	ListKeys(ctx context.Context, bucket, prefix string) ([]string, error)
}

// Config controls client construction (mirrors the TS s3 config).
type Config struct {
	Region          string
	Endpoint        string // custom endpoint for MinIO; empty = real AWS
	AccessKeyID     string
	SecretAccessKey string
	ForcePathStyle  bool
}

// AWSStore is the SDK v2 backed Store.
type AWSStore struct {
	client *s3.Client
}

// New builds an AWSStore. Static credentials are used only when both keys
// are set; otherwise the default chain applies (env → IMDS/EC2 role).
func New(ctx context.Context, cfg Config) (*AWSStore, error) {
	loadOpts := []func(*awsconfig.LoadOptions) error{}
	if cfg.Region != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(cfg.Region))
	}
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			endpoint := cfg.Endpoint
			o.BaseEndpoint = &endpoint
		}
		if cfg.ForcePathStyle {
			o.UsePathStyle = true
		}
	})
	return &AWSStore{client: client}, nil
}

// GetObject fetches one object.
func (s *AWSStore) GetObject(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, 0, err
	}
	var length int64
	if out.ContentLength != nil {
		length = *out.ContentLength
	}
	return out.Body, length, nil
}

// ListKeys pages through ListObjectsV2 under prefix.
func (s *AWSStore) ListKeys(ctx context.Context, bucket, prefix string) ([]string, error) {
	paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})

	var keys []string
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Contents {
			if obj.Key != nil {
				keys = append(keys, *obj.Key)
			}
		}
	}
	return keys, nil
}

// IsNotFound reports whether err means the S3 object does not exist.
// Matches the typed AWS errors, smithy HTTP 404s, and any error exposing
// HTTPStatusCode() int (keeps unit-test fakes honest without the SDK).
func IsNotFound(err error) bool {
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return true
	}
	var notFound *types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var statusCoder interface{ HTTPStatusCode() int }
	if errors.As(err, &statusCoder) && statusCoder.HTTPStatusCode() == 404 {
		return true
	}
	var httpErr *smithyhttp.ResponseError
	if errors.As(err, &httpErr) && httpErr.HTTPStatusCode() == 404 {
		return true
	}
	return false
}
