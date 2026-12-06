package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memoryStorage struct {
	mu    sync.RWMutex
	files map[string][]byte
}

func newMemoryStorage() *memoryStorage {
	return &memoryStorage{
		files: make(map[string][]byte),
	}
}

func (m *memoryStorage) Open(_ context.Context, key string) (io.ReadCloser, int64, error) {
	m.mu.RLock()
	data, ok := m.files[key]
	m.mu.RUnlock()
	if !ok {
		return nil, 0, os.ErrNotExist
	}

	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func (m *memoryStorage) Download(ctx context.Context, key string, localPath string) error {
	m.mu.RLock()
	data, ok := m.files[key]
	m.mu.RUnlock()
	if !ok {
		return os.ErrNotExist
	}

	dir := filepath.Dir(localPath)
	err := os.MkdirAll(dir, 0o755)
	if err != nil {
		return fmt.Errorf("os.MkdirAll: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, "plugin-*.tmp")
	if err != nil {
		return fmt.Errorf("os.CreateTemp: %w", err)
	}
	tmpPath := tmpFile.Name()

	_, err = tmpFile.Write(data)
	if closeErr := tmpFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmpPath)

		return fmt.Errorf("tmpFile.Write: %w", err)
	}

	err = os.Rename(tmpPath, localPath)
	if err != nil {
		return fmt.Errorf("os.Rename: %w", err)
	}

	return nil
}

func (m *memoryStorage) Exists(ctx context.Context, key string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.files[key]

	return ok, nil
}

func (m *memoryStorage) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, key)

	return nil
}

const testStorageKey = "grpc/go/v1.5.1/plugin"

// seededStore returns a store already holding content under testStorageKey, so
// each subtest is independent and can run in parallel.
func seededStore(content []byte) *memoryStorage {
	store := newMemoryStorage()
	store.put(testStorageKey, content)

	return store
}

func TestMemoryStorage(t *testing.T) {
	t.Parallel()

	content := []byte("binary-content")

	t.Run("put_and_exists", func(t *testing.T) {
		t.Parallel()

		exists, err := seededStore(content).Exists(t.Context(), testStorageKey)
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("open", func(t *testing.T) {
		t.Parallel()

		reader, size, err := seededStore(content).Open(t.Context(), testStorageKey)
		require.NoError(t, err)
		defer func() { _ = reader.Close() }()

		gotContent, err := io.ReadAll(reader)
		require.NoError(t, err)
		assert.Equal(t, content, gotContent)
		assert.Equal(t, int64(len(content)), size)
	})

	t.Run("download", func(t *testing.T) {
		t.Parallel()

		destFile := filepath.Join(t.TempDir(), "downloaded_plugin")
		err := seededStore(content).Download(t.Context(), testStorageKey, destFile)
		require.NoError(t, err)

		gotContent, err := os.ReadFile(destFile)
		require.NoError(t, err)
		assert.Equal(t, content, gotContent)
	})

	t.Run("delete", func(t *testing.T) {
		t.Parallel()

		store := seededStore(content)

		err := store.Delete(t.Context(), testStorageKey)
		require.NoError(t, err)

		exists, err := store.Exists(t.Context(), testStorageKey)
		require.NoError(t, err)
		assert.False(t, exists)
	})
}

// TestConcurrentDownloadSamePath verifies that concurrent downloads into the
// same destination never produce a corrupted file: each writer uses a unique
// temp file and atomically renames it into place.
func TestConcurrentDownloadSamePath(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newMemoryStorage()
	tmpDir := t.TempDir()

	content := bytes.Repeat([]byte("plugin-payload-"), 4096)
	key := "grpc/go/v1.6.2/plugin"
	store.put(key, content)

	destFile := filepath.Join(tmpDir, "grpc", "go", "v1.6.2", "plugin")

	const workers = 16
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			errs[i] = store.Download(ctx, key, destFile)
		})
	}
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "worker %d", i)
	}

	gotContent, err := os.ReadFile(destFile)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(content, gotContent))

	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(destFile), "plugin-*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "temp files must not leak")
}

func TestFormatKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		prefix string
		key    string
		want   string
	}{
		{name: "no_prefix", prefix: "", key: "grpc/go/v1.6.2/plugin", want: "grpc/go/v1.6.2/plugin"},
		{name: "with_prefix", prefix: "plugins/", key: "grpc/go/v1.6.2/plugin", want: "plugins/grpc/go/v1.6.2/plugin"},
		{name: "leading_slash_trimmed", prefix: "plugins/", key: "/grpc/go/v1.6.2/plugin", want: "plugins/grpc/go/v1.6.2/plugin"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := &S3Storage{prefix: tt.prefix}
			assert.Equal(t, tt.want, s.formatKey(tt.key))
		})
	}
}

// put seeds the fake with an object.
func (m *memoryStorage) put(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[key] = bytes.Clone(data)
}

// TestMetadataValueIgnoresCase covers the stores that hand user metadata back
// with the case the uploader used rather than lowercased, as S3 itself does.
func TestMetadataValueIgnoresCase(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "abc", metadataSha256(map[string]string{"sha256": "abc"}))
	assert.Equal(t, "abc", metadataSha256(map[string]string{"Sha256": "abc"}))
	assert.Empty(t, metadataSha256(map[string]string{"other": "abc"}))
	assert.Empty(t, metadataSha256(nil))
}

// TestUploadFileSendsChecksumHeader pins how an archive reaches the store: one
// plain PUT with the archive's sha256 in x-amz-checksum-sha256, so the store
// verifies what it receives. Without a checksum header the SDK computes its own
// and, over HTTPS, streams the body aws-chunked with the whole file as a single
// chunk; MinIO refuses chunks above 16 MiB, hence an archive just past that.
//
//nolint:paralleltest // newTLSTestStorage sets AWS_* variables for the process
func TestUploadFileSendsChecksumHeader(t *testing.T) {
	archive := make([]byte, 17<<20)
	_, err := rand.Read(archive)
	require.NoError(t, err)

	digest := sha256.Sum256(archive)
	hexSum := hex.EncodeToString(digest[:])

	type upload struct {
		header http.Header
		body   []byte
	}

	uploads := make(chan upload, 4)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)

			return
		}

		uploads <- upload{header: r.Header.Clone(), body: body}

		w.Header().Set("ETag", `"etag"`)
	}))
	t.Cleanup(srv.Close)

	store := newTLSTestStorage(t, srv)
	path := filepath.Join(t.TempDir(), "plugin.tar.gz")
	require.NoError(t, os.WriteFile(path, archive, 0o600))

	require.NoError(t, store.UploadFile(t.Context(), "community/mypy/v5.1.0.tar.gz", path, hexSum))
	require.Len(t, uploads, 1)

	got := <-uploads
	assert.NotContains(t, got.header.Get("Content-Encoding"), "aws-chunked")
	assert.Empty(t, got.header.Get("X-Amz-Trailer"))
	assert.Equal(t, base64.StdEncoding.EncodeToString(digest[:]), got.header.Get("X-Amz-Checksum-Sha256"))
	assert.Equal(t, hexSum, got.header.Get("X-Amz-Meta-Sha256"))
	assert.True(t, bytes.Equal(archive, got.body), "the body must be the archive itself, %d bytes received", len(got.body))
}

//nolint:paralleltest // newTLSTestStorage sets AWS_* variables for the process
func TestUploadFileRejectsMalformedChecksum(t *testing.T) {
	requests := make(chan struct{}, 4)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests <- struct{}{}
	}))
	t.Cleanup(srv.Close)

	store := newTLSTestStorage(t, srv)
	path := filepath.Join(t.TempDir(), "plugin.tar.gz")
	require.NoError(t, os.WriteFile(path, []byte("archive"), 0o600))

	for _, sum := range []string{"", "not-hex", "abcd", strings.Repeat("a", 66)} {
		err := store.UploadFile(t.Context(), "k", path, sum)
		require.ErrorIs(t, err, errBadChecksum, "sha256 %q", sum)
	}

	assert.Empty(t, requests, "nothing may be sent with a checksum that cannot be right")
}

// newTLSTestStorage points an S3Storage at srv, trusting its certificate, with
// the developer's own AWS configuration kept out of the way.
func newTLSTestStorage(t *testing.T, srv *httptest.Server) *S3Storage {
	t.Helper()

	dir := t.TempDir()
	caBundle := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(caBundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))

	empty := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))

	t.Setenv("AWS_CA_BUNDLE", caBundle)
	t.Setenv("AWS_CONFIG_FILE", empty)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REQUEST_CHECKSUM_CALCULATION", "")

	store, err := NewS3Storage(t.Context(), S3Options{
		Endpoint:        srv.URL,
		Bucket:          "easyp-plugins",
		Region:          "us-east-1",
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		ForcePathStyle:  true,
	})
	require.NoError(t, err)

	return store
}
