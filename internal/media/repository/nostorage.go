package repository

import (
	"context"
	"errors"
	"io"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
)

// NoStorage stands in when MINIO_URL is not set: Pilot uploads fail with
// storage_unavailable and the photos page lists rows without images.
type NoStorage struct{}

var _ usecase.Objects = NoStorage{}

var errNoStorage = errors.New("MINIO_URL not set")

func (NoStorage) MediaBucket() string { return "c2-media" }
func (NoStorage) ThumbBucket() string { return "c2-thumbs" }
func (NoStorage) Endpoint() string    { return "" }
func (NoStorage) Region() string      { return "" }
func (NoStorage) UploadCredentials(context.Context, string, time.Duration) (usecase.UploadCredentials, error) {
	return usecase.UploadCredentials{}, errNoStorage
}
func (NoStorage) Stat(context.Context, string, string) (int64, error) { return 0, errNoStorage }
func (NoStorage) Get(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errNoStorage
}
func (NoStorage) Put(context.Context, string, string, []byte, string) error { return errNoStorage }
func (NoStorage) Remove(context.Context, string, []string) error            { return errNoStorage }
func (NoStorage) PresignGet(context.Context, string, string, time.Duration, string) (string, error) {
	return "", errNoStorage
}
