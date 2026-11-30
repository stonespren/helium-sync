package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const multipartPartSize = 8 * 1024 * 1024

// S3Options configures an S3 store.
type S3Options struct {
	Bucket    string
	Region    string
	Profile   string
	Endpoint  string // empty for AWS; set for S3-compatible stores
	PathStyle bool
	SSE       bool
	KeyPrefix string
}

// S3 stores objects in an S3 bucket.
type S3 struct {
	client   *s3.Client
	uploader *manager.Uploader
	opts     S3Options
}

func NewS3(ctx context.Context, o S3Options) (*S3, error) {
	var loadOpts []func(*awsconfig.LoadOptions) error
	loadOpts = append(loadOpts, awsconfig.WithRegion(o.Region))
	if o.Profile != "" {
		loadOpts = append(loadOpts, awsconfig.WithSharedConfigProfile(o.Profile))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(so *s3.Options) {
		if o.Endpoint != "" {
			so.BaseEndpoint = aws.String(o.Endpoint)
		}
		so.UsePathStyle = o.PathStyle
	})
	uploader := manager.NewUploader(client, func(u *manager.Uploader) {
		u.PartSize = multipartPartSize
	})
	o.KeyPrefix = strings.Trim(o.KeyPrefix, "/")
	return &S3{client: client, uploader: uploader, opts: o}, nil
}

func (c *S3) key(k string) string {
	if c.opts.KeyPrefix == "" {
		return k
	}
	return c.opts.KeyPrefix + "/" + k
}

func (c *S3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := c.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.opts.Bucket),
		Key:    aws.String(c.key(key)),
	})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return out.Body, nil
}

func (c *S3) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	in := &s3.PutObjectInput{
		Bucket: aws.String(c.opts.Bucket),
		Key:    aws.String(c.key(key)),
		Body:   r,
	}
	if c.opts.SSE {
		in.ServerSideEncryption = types.ServerSideEncryptionAes256
	}
	_, err := c.uploader.Upload(ctx, in)
	return err
}

func (c *S3) Delete(ctx context.Context, key string) error {
	_, err := c.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(c.opts.Bucket),
		Key:    aws.String(c.key(key)),
	})
	return err
}

func (c *S3) list(ctx context.Context, prefix string, delimiter bool) (keys, dirs []string, err error) {
	full := c.key(strings.TrimSuffix(prefix, "/")) + "/"
	in := &s3.ListObjectsV2Input{Bucket: aws.String(c.opts.Bucket), Prefix: aws.String(full)}
	if delimiter {
		in.Delimiter = aws.String("/")
	}
	strip := c.key("")
	if strip != "" {
		strip += "/"
	}
	p := s3.NewListObjectsV2Paginator(c.client, in)
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range page.Contents {
			keys = append(keys, strings.TrimPrefix(aws.ToString(o.Key), strip))
		}
		for _, cp := range page.CommonPrefixes {
			name := strings.TrimSuffix(strings.TrimPrefix(aws.ToString(cp.Prefix), full), "/")
			if name != "" {
				dirs = append(dirs, name)
			}
		}
	}
	return keys, dirs, nil
}

func (c *S3) List(ctx context.Context, prefix string) ([]string, error) {
	keys, _, err := c.list(ctx, prefix, false)
	return keys, err
}

func (c *S3) ListDirs(ctx context.Context, prefix string) ([]string, error) {
	_, dirs, err := c.list(ctx, prefix, true)
	return dirs, err
}

func (c *S3) Check(ctx context.Context) error {
	_, err := c.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(c.opts.Bucket)})
	if err != nil {
		return fmt.Errorf("cannot access bucket %s: %w", c.opts.Bucket, err)
	}
	return nil
}

// Encrypted is false: server-side encryption gives the provider the key.
func (c *S3) Encrypted() bool { return false }
