package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"gitlab.com/djic2poc/djic2poc-api/internal/media/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
)

// MinIOConfig says how to reach MinIO.
type MinIOConfig struct {
	// Endpoint is how c2-server reaches MinIO, e.g. http://minio:9000.
	Endpoint string
	// PublicEndpoint is what Pilot 2 and browsers use, e.g.
	// https://c2.example:9000. Presigned URLs are signed for this host.
	PublicEndpoint string
	Region         string
	AccessKey      string // c2-server's own MinIO user (not root)
	SecretKey      string
	MediaBucket    string
	ThumbBucket    string
}

// MinIO implements usecase.Objects.
type MinIO struct {
	cfg     MinIOConfig
	client  *minio.Client // internal endpoint
	signer  *minio.Client // public endpoint, only used to presign (no network)
	stsURL  string
	httpCli *http.Client
}

var _ usecase.Objects = (*MinIO)(nil)

func newClient(endpoint, region, ak, sk string) (*minio.Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("minio endpoint %q must be http(s)://host[:port]", endpoint)
	}
	return minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(ak, sk, ""),
		Secure: u.Scheme == "https",
		Region: region, // set, so presigning never asks the server for it
	})
}

func NewMinIO(cfg MinIOConfig) (*MinIO, error) {
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	c, err := newClient(cfg.Endpoint, cfg.Region, cfg.AccessKey, cfg.SecretKey)
	if err != nil {
		return nil, err
	}
	pub := cfg.PublicEndpoint
	if pub == "" {
		pub = cfg.Endpoint
	}
	cfg.PublicEndpoint = strings.TrimRight(pub, "/")
	sig, err := newClient(cfg.PublicEndpoint, cfg.Region, cfg.AccessKey, cfg.SecretKey)
	if err != nil {
		return nil, err
	}
	return &MinIO{cfg: cfg, client: c, signer: sig, stsURL: strings.TrimRight(cfg.Endpoint, "/"),
		httpCli: &http.Client{Timeout: 15 * time.Second}}, nil
}

// EnsureBuckets creates the buckets when missing. The MinIO user needs
// s3:CreateBucket for that; the init container normally created them.
func (m *MinIO) EnsureBuckets(ctx context.Context) error {
	for _, b := range []string{m.cfg.MediaBucket, m.cfg.ThumbBucket} {
		ok, err := m.client.BucketExists(ctx, b)
		if err != nil {
			return fmt.Errorf("minio bucket %s: %w", b, err)
		}
		if !ok {
			if err := m.client.MakeBucket(ctx, b, minio.MakeBucketOptions{Region: m.cfg.Region}); err != nil {
				return fmt.Errorf("minio create bucket %s: %w", b, err)
			}
		}
	}
	return nil
}

// Ping checks MinIO for /readyz.
func (m *MinIO) Ping(ctx context.Context) error {
	_, err := m.client.BucketExists(ctx, m.cfg.MediaBucket)
	return err
}

func (m *MinIO) MediaBucket() string { return m.cfg.MediaBucket }
func (m *MinIO) ThumbBucket() string { return m.cfg.ThumbBucket }
func (m *MinIO) Endpoint() string    { return m.cfg.PublicEndpoint }
func (m *MinIO) Region() string      { return m.cfg.Region }

// UploadPolicy is the session policy of Pilot's STS keys: put (and the
// multipart calls) under one prefix of the media bucket, nothing else.
func UploadPolicy(bucket, prefix string) (string, error) {
	p := map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{{
			"Effect": "Allow",
			"Action": []string{
				"s3:PutObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts",
			},
			"Resource": []string{"arn:aws:s3:::" + bucket + "/" + strings.TrimSuffix(prefix, "/") + "/*"},
		}},
	}
	b, err := json.Marshal(p)
	return string(b), err
}

func (m *MinIO) UploadCredentials(ctx context.Context, prefix string, ttl time.Duration) (usecase.UploadCredentials, error) {
	policy, err := UploadPolicy(m.cfg.MediaBucket, prefix)
	if err != nil {
		return usecase.UploadCredentials{}, err
	}
	creds, err := credentials.NewSTSAssumeRole(m.stsURL, credentials.STSAssumeRoleOptions{
		AccessKey: m.cfg.AccessKey, SecretKey: m.cfg.SecretKey,
		Policy: policy, Location: m.cfg.Region, DurationSeconds: int(ttl.Seconds()),
	})
	if err != nil {
		return usecase.UploadCredentials{}, err
	}
	v, err := creds.GetWithContext(&credentials.CredContext{Client: m.httpCli, Context: ctx})
	if err != nil {
		return usecase.UploadCredentials{}, err
	}
	exp := ttl
	if !v.Expiration.IsZero() {
		exp = time.Until(v.Expiration).Round(time.Second)
	}
	return usecase.UploadCredentials{
		AccessKeyID: v.AccessKeyID, SecretAccessKey: v.SecretAccessKey,
		SessionToken: v.SessionToken, Expire: exp,
	}, nil
}

func (m *MinIO) Stat(ctx context.Context, bucket, key string) (int64, error) {
	info, err := m.client.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if r := minio.ToErrorResponse(err); r.Code == minio.NoSuchKey || r.StatusCode == http.StatusNotFound {
			return 0, domain.ErrObjectMissing
		}
		return 0, err
	}
	return info.Size, nil
}

func (m *MinIO) Get(ctx context.Context, bucket, key string) (io.ReadCloser, error) {
	return m.client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
}

func (m *MinIO) Put(ctx context.Context, bucket, key string, data []byte, contentType string) error {
	_, err := m.client.PutObject(ctx, bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: contentType, CacheControl: "private, max-age=86400"})
	return err
}

func (m *MinIO) Remove(ctx context.Context, bucket string, keys []string) error {
	ch := make(chan minio.ObjectInfo, len(keys))
	for _, k := range keys {
		ch <- minio.ObjectInfo{Key: k}
	}
	close(ch)
	var first error
	for e := range m.client.RemoveObjects(ctx, bucket, ch, minio.RemoveObjectsOptions{}) {
		if first == nil && e.Err != nil {
			first = e.Err
		}
	}
	return first
}

func (m *MinIO) PresignGet(ctx context.Context, bucket, key string, ttl time.Duration, downloadName string) (string, error) {
	q := url.Values{}
	if downloadName != "" {
		q.Set("response-content-disposition", mime.FormatMediaType("attachment", map[string]string{"filename": downloadName}))
	}
	u, err := m.signer.PresignedGetObject(ctx, bucket, key, ttl, q)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}
