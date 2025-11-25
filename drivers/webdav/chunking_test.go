package webdav

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsNextcloud(t *testing.T) {
	tests := []struct {
		name     string
		vendor   string
		expected bool
	}{
		{"nextcloud vendor", "nextcloud", true},
		{"sharepoint vendor", "sharepoint", false},
		{"other vendor", "other", false},
		{"empty vendor", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &WebDav{Addition: Addition{Vendor: tt.vendor}}
			assert.Equal(t, tt.expected, d.isNextcloud())
		})
	}
}

func TestShouldUseChunkedUpload(t *testing.T) {
	tests := []struct {
		name      string
		vendor    string
		chunkSize int64
		fileSize  int64
		expected  bool
	}{
		{"nextcloud with large file", "nextcloud", 1024, 2048, true},
		{"nextcloud with small file", "nextcloud", 1024, 512, false},
		{"nextcloud with exact chunk size", "nextcloud", 1024, 1024, false},
		{"nextcloud with chunking disabled", "nextcloud", 0, 2048, false},
		{"other vendor with large file", "other", 1024, 2048, false},
		{"sharepoint with large file", "sharepoint", 1024, 2048, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &WebDav{Addition: Addition{Vendor: tt.vendor, ChunkSize: tt.chunkSize}}
			assert.Equal(t, tt.expected, d.shouldUseChunkedUpload(tt.fileSize))
		})
	}
}

func TestGetChunksUploadURL(t *testing.T) {
	tests := []struct {
		name        string
		address     string
		expectedURL string
		expectError bool
	}{
		{
			name:        "valid nextcloud url",
			address:     "https://example.com/remote.php/dav/files/testuser/",
			expectedURL: "https://example.com/remote.php/dav/uploads/testuser/",
			expectError: false,
		},
		{
			name:        "valid nextcloud url without trailing slash",
			address:     "https://example.com/remote.php/dav/files/testuser",
			expectedURL: "https://example.com/remote.php/dav/uploads/testuser/",
			expectError: false,
		},
		{
			name:        "valid nextcloud url with http",
			address:     "http://localhost:8080/remote.php/dav/files/admin/",
			expectedURL: "http://localhost:8080/remote.php/dav/uploads/admin/",
			expectError: false,
		},
		{
			name:        "invalid webdav url",
			address:     "https://example.com/webdav/",
			expectedURL: "",
			expectError: true,
		},
		{
			name:        "completely invalid url",
			address:     "not-a-url",
			expectedURL: "",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &WebDav{Addition: Addition{Address: tt.address}}
			url, err := d.getChunksUploadURL()
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedURL, url)
			}
		})
	}
}

func TestGetChunksUploadDir(t *testing.T) {
	d := &WebDav{}

	// Test that different paths produce different directories
	dir1, err1 := d.getChunksUploadDir("/path/to/file1.txt")
	require.NoError(t, err1)

	// Wait a tiny bit to ensure different timestamp
	time.Sleep(time.Nanosecond)

	dir2, err2 := d.getChunksUploadDir("/path/to/file2.txt")
	require.NoError(t, err2)

	assert.NotEqual(t, dir1, dir2, "Different paths should produce different directory names")

	// Test that directory names have expected prefix
	assert.Contains(t, dir1, "openlist-chunked-upload-")
	assert.Contains(t, dir2, "openlist-chunked-upload-")
}

// mockFileStreamer implements model.FileStreamer for testing
type mockFileStreamer struct {
	name     string
	size     int64
	mimetype string
	data     []byte
	reader   io.Reader
	modTime  time.Time
	closers  utils.Closers
}

func (m *mockFileStreamer) GetName() string        { return m.name }
func (m *mockFileStreamer) GetSize() int64         { return m.size }
func (m *mockFileStreamer) GetMimetype() string    { return m.mimetype }
func (m *mockFileStreamer) ModTime() time.Time     { return m.modTime }
func (m *mockFileStreamer) CreateTime() time.Time  { return m.modTime }
func (m *mockFileStreamer) GetPath() string        { return "/" + m.name }
func (m *mockFileStreamer) GetID() string          { return m.name }
func (m *mockFileStreamer) IsDir() bool            { return false }
func (m *mockFileStreamer) GetHash() utils.HashInfo { return utils.HashInfo{} }
func (m *mockFileStreamer) SetPath(string)         {}
func (m *mockFileStreamer) Read(p []byte) (n int, err error) {
	if m.reader == nil {
		m.reader = bytes.NewReader(m.data)
	}
	return m.reader.Read(p)
}
func (m *mockFileStreamer) Close() error { return m.closers.Close() }
func (m *mockFileStreamer) Add(closer io.Closer) {
	m.closers.Add(closer)
}
func (m *mockFileStreamer) AddIfCloser(a any) {
	if c, ok := a.(io.Closer); ok {
		m.closers.Add(c)
	}
}
func (m *mockFileStreamer) NeedStore() bool           { return false }
func (m *mockFileStreamer) IsForceStreamUpload() bool { return false }
func (m *mockFileStreamer) GetExist() model.Obj       { return nil }
func (m *mockFileStreamer) SetExist(model.Obj)        {}
func (m *mockFileStreamer) RangeRead(hr http_range.Range) (io.Reader, error) {
	return bytes.NewReader(m.data[hr.Start:]), nil
}
func (m *mockFileStreamer) CacheFullAndWriter(*model.UpdateProgress, io.Writer) (model.File, error) {
	return nil, nil
}
func (m *mockFileStreamer) GetFile() model.File { return nil }

func TestChunkedUploadIntegration(t *testing.T) {
	// Create a mock Nextcloud server
	uploadedChunks := make(map[string][]byte)
	mergeRequested := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case "PUT":
			data, _ := io.ReadAll(r.Body)
			uploadedChunks[r.URL.Path] = data
			w.WriteHeader(http.StatusCreated)
		case "MOVE":
			mergeRequested = true
			w.WriteHeader(http.StatusCreated)
		case "DELETE":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	// Create a WebDav driver configured for Nextcloud
	d := &WebDav{
		Addition: Addition{
			Vendor:    "nextcloud",
			Address:   server.URL + "/remote.php/dav/files/testuser/",
			Username:  "testuser",
			Password:  "testpass",
			ChunkSize: 10, // 10 bytes per chunk
		},
	}

	// Initialize the client
	err := d.setClient()
	require.NoError(t, err)

	// Create test data (25 bytes = 3 chunks)
	testData := []byte("This is test data content")
	fileStream := &mockFileStreamer{
		name:     "test.txt",
		size:     int64(len(testData)),
		mimetype: "text/plain",
		data:     testData,
		modTime:  time.Now(),
	}

	// Create destination directory mock
	dstDir := &model.Object{
		Name:     "uploads",
		Path:     "/uploads",
		IsFolder: true,
	}

	// Perform chunked upload
	ctx := context.Background()
	err = d.putChunked(ctx, dstDir, fileStream, func(progress float64) {
		t.Logf("Upload progress: %.2f%%", progress)
	})
	require.NoError(t, err)

	// Verify that chunks were uploaded
	assert.True(t, len(uploadedChunks) >= 1, "At least one chunk should have been uploaded")
	assert.True(t, mergeRequested, "Merge should have been requested")
}

func TestChunkedUploadWithContextCancellation(t *testing.T) {
	// Create a mock server that delays responses
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Delay the response
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	d := &WebDav{
		Addition: Addition{
			Vendor:    "nextcloud",
			Address:   server.URL + "/remote.php/dav/files/testuser/",
			Username:  "testuser",
			Password:  "testpass",
			ChunkSize: 10,
		},
	}

	err := d.setClient()
	require.NoError(t, err)

	testData := []byte("Test data for cancellation")
	fileStream := &mockFileStreamer{
		name:     "test.txt",
		size:     int64(len(testData)),
		mimetype: "text/plain",
		data:     testData,
	}

	dstDir := &model.Object{
		Name:     "uploads",
		Path:     "/uploads",
		IsFolder: true,
	}

	// Create a context that will be cancelled
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	// Upload should fail due to context cancellation
	err = d.putChunked(ctx, dstDir, fileStream, nil)
	assert.Error(t, err, "Upload should fail when context is cancelled")
}

func TestChunkedUpload423Retry(t *testing.T) {
	// Simulate 423 LOCKED responses followed by success
	retryCount := 0
	maxRetries := 2

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "MKCOL" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method == "PUT" {
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method == "MOVE" {
			retryCount++
			if retryCount <= maxRetries {
				w.WriteHeader(http.StatusLocked) // 423 LOCKED
				return
			}
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method == "DELETE" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer server.Close()

	d := &WebDav{
		Addition: Addition{
			Vendor:    "nextcloud",
			Address:   server.URL + "/remote.php/dav/files/testuser/",
			Username:  "testuser",
			Password:  "testpass",
			ChunkSize: 100,
		},
	}

	err := d.setClient()
	require.NoError(t, err)

	testData := []byte("Test data")
	fileStream := &mockFileStreamer{
		name:     "test.txt",
		size:     int64(len(testData)),
		mimetype: "text/plain",
		data:     testData,
	}

	dstDir := &model.Object{
		Name:     "uploads",
		Path:     "/uploads",
		IsFolder: true,
	}

	ctx := context.Background()
	err = d.putChunked(ctx, dstDir, fileStream, nil)
	require.NoError(t, err)
	assert.Greater(t, retryCount, 0, "Should have retried due to 423 LOCKED")
}
