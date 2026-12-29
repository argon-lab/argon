package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
)

// GCSConfig selects the bucket and optional key prefix for snapshot chunks.
type GCSConfig struct {
	Bucket string
	Prefix string
}

type gcsChunkStore struct {
	bucket *storage.BucketHandle
	prefix string
}

// NewGCSChunkStore uses Application Default Credentials or STORAGE_EMULATOR_HOST.
func NewGCSChunkStore(ctx context.Context, cfg GCSConfig) (ChunkStore, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("gcs chunk store requires a bucket")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = defaultChunkPrefix
	}
	client, err := storage.NewClient(ctx, storage.WithJSONReads())
	if err != nil {
		return nil, fmt.Errorf("failed to create GCS client: %w", err)
	}
	return &gcsChunkStore{bucket: client.Bucket(cfg.Bucket), prefix: cfg.Prefix}, nil
}

func (s *gcsChunkStore) Put(ctx context.Context, data []byte) (string, error) {
	id := chunkID(data)
	object := s.bucket.Object(chunkKey(s.prefix, id))
	writer := object.If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	writer.ContentType = "application/octet-stream"
	_, err := writer.Write(data)
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	// A concurrent writer may already have created this immutable chunk.
	var apiErr *googleapi.Error
	if err != nil && (!errors.As(err, &apiErr) || apiErr.Code != http.StatusPreconditionFailed) {
		return "", fmt.Errorf("failed to store chunk %s: %w", id, err)
	}
	return id, nil
}

func (s *gcsChunkStore) Get(ctx context.Context, id string) ([]byte, error) {
	reader, err := s.bucket.Object(chunkKey(s.prefix, id)).NewReader(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load chunk %s: %w", id, err)
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read chunk %s: %w", id, err)
	}
	return data, nil
}

func (s *gcsChunkStore) Delete(ctx context.Context, ids []string) error {
	for _, id := range ids {
		err := s.bucket.Object(chunkKey(s.prefix, id)).Delete(ctx)
		if err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
			return fmt.Errorf("failed to delete chunk %s: %w", id, err)
		}
	}
	return nil
}
