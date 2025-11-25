package webdav

/*
	Chunked upload for Nextcloud
	See https://docs.nextcloud.com/server/20/developer_manual/client_apis/WebDAV/chunking.html
*/

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	log "github.com/sirupsen/logrus"
)

// nextCloudURLRegex matches Nextcloud WebDAV URLs and extracts base URL and username
// Example: https://example.com/remote.php/dav/files/username/ -> baseURL=https://example.com, user=username
var nextCloudURLRegex = regexp.MustCompile(`^(https?://[^/]+)/remote\.php/dav/files/([^/]+)/?`)

// shouldUseChunkedUpload determines if chunked upload should be used for the given file
func (d *WebDav) shouldUseChunkedUpload(fileSize int64) bool {
	return d.isNextcloud() && d.ChunkSize > 0 && fileSize > d.ChunkSize
}

// isNextcloud returns true if the vendor is nextcloud
func (d *WebDav) isNextcloud() bool {
	return d.Vendor == "nextcloud"
}

// getChunksUploadURL returns the Nextcloud uploads endpoint URL
// Nextcloud uses /dav/uploads/USER/ for chunked uploads
func (d *WebDav) getChunksUploadURL() (string, error) {
	submatch := nextCloudURLRegex.FindStringSubmatch(d.Address)
	if submatch == nil {
		return "", errors.New("the remote url looks incorrect. Note that Nextcloud chunked uploads require you to use the /dav/files/USER endpoint instead of /webdav. Please check your configuration to verify that the url field ends in /dav/files/USERNAME")
	}

	baseURL, user := submatch[1], submatch[2]
	chunksUploadURL := fmt.Sprintf("%s/remote.php/dav/uploads/%s/", baseURL, user)

	return chunksUploadURL, nil
}

// getChunksUploadDir generates a unique directory name for the upload based on the file path
func (d *WebDav) getChunksUploadDir(filePath string) (string, error) {
	hasher := md5.New()
	_, err := hasher.Write([]byte(filePath))
	if err != nil {
		return "", fmt.Errorf("chunked upload couldn't hash path: %w", err)
	}
	// Include timestamp to ensure uniqueness
	uploadDir := fmt.Sprintf("openlist-chunked-upload-%s-%d", hex.EncodeToString(hasher.Sum(nil)), time.Now().UnixNano())
	return uploadDir, nil
}

// putChunked performs a chunked upload for Nextcloud
func (d *WebDav) putChunked(ctx context.Context, dstDir model.Obj, s model.FileStreamer, up driver.UpdateProgress) error {
	filePath := dstDir.GetPath() + "/" + s.GetName()
	fileSize := s.GetSize()

	// Get the chunks upload base URL
	chunksUploadURL, err := d.getChunksUploadURL()
	if err != nil {
		return err
	}

	// Generate a unique upload directory
	uploadDir, err := d.getChunksUploadDir(filePath)
	if err != nil {
		return err
	}

	log.Debugf("Starting chunked upload to %s, upload dir: %s, file size: %d", filePath, uploadDir, fileSize)

	// Create the upload directory
	err = d.createChunksUploadDirectory(ctx, chunksUploadURL, uploadDir)
	if err != nil {
		return fmt.Errorf("failed to create chunks upload directory: %w", err)
	}

	// Cleanup on failure
	defer func() {
		if err != nil {
			_ = d.purgeUploadedChunks(ctx, chunksUploadURL, uploadDir)
		}
	}()

	// Upload chunks
	err = d.uploadChunks(ctx, s, fileSize, chunksUploadURL, uploadDir, up)
	if err != nil {
		return fmt.Errorf("failed to upload chunks: %w", err)
	}

	// Merge chunks
	err = d.mergeChunks(ctx, chunksUploadURL, uploadDir, filePath, s)
	if err != nil {
		return fmt.Errorf("failed to merge chunks: %w", err)
	}

	log.Debugf("Chunked upload completed successfully for %s", filePath)
	return nil
}

// createChunksUploadDirectory creates the temporary directory for chunk uploads
func (d *WebDav) createChunksUploadDirectory(ctx context.Context, chunksUploadURL, uploadDir string) error {
	// First purge any existing directory (in case of retry)
	_ = d.purgeUploadedChunks(ctx, chunksUploadURL, uploadDir)

	// Create new directory using MKCOL
	fullURL := chunksUploadURL + uploadDir + "/"

	req, err := http.NewRequestWithContext(ctx, "MKCOL", fullURL, nil)
	if err != nil {
		return err
	}

	d.setAuthHeaders(req)

	resp, err := d.getHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 201 && resp.StatusCode != 405 {
		return fmt.Errorf("MKCOL failed with status %d", resp.StatusCode)
	}

	return nil
}

// uploadChunks uploads all chunks of the file
func (d *WebDav) uploadChunks(ctx context.Context, reader io.Reader, fileSize int64, chunksUploadURL, uploadDir string, up driver.UpdateProgress) error {
	chunkSize := d.ChunkSize
	totalChunks := (fileSize + chunkSize - 1) / chunkSize
	var uploadedBytes int64

	for chunkNum := int64(0); chunkNum < totalChunks; chunkNum++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		offset := chunkNum * chunkSize
		currentChunkSize := chunkSize
		if offset+chunkSize > fileSize {
			currentChunkSize = fileSize - offset
		}

		endOffset := offset + currentChunkSize - 1

		// Chunk filename format: 000000000000000-000000000000001
		chunkPath := fmt.Sprintf("%s%s/%015d-%015d", chunksUploadURL, uploadDir, offset, endOffset)

		err := d.uploadChunk(ctx, reader, chunkPath, currentChunkSize)
		if err != nil {
			return fmt.Errorf("failed to upload chunk %d: %w", chunkNum, err)
		}

		uploadedBytes += currentChunkSize
		if up != nil {
			up(float64(uploadedBytes) / float64(fileSize) * 100)
		}
	}

	return nil
}

// uploadChunk uploads a single chunk
func (d *WebDav) uploadChunk(ctx context.Context, reader io.Reader, chunkPath string, chunkSize int64) error {
	// Create a limited reader for this chunk
	chunkReader := io.LimitReader(reader, chunkSize)

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, chunkPath, chunkReader)
	if err != nil {
		return err
	}

	req.ContentLength = chunkSize
	req.Header.Set("Content-Type", "application/octet-stream")
	d.setAuthHeaders(req)

	resp, err := d.getHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 204 {
		return fmt.Errorf("chunk upload failed with status %d", resp.StatusCode)
	}

	return nil
}

// mergeChunks merges all uploaded chunks into the final file using MOVE
func (d *WebDav) mergeChunks(ctx context.Context, chunksUploadURL, uploadDir, destPath string, src model.FileStreamer) error {
	// The source is the .file marker in the upload directory
	sourcePath := fmt.Sprintf("%s%s/.file", chunksUploadURL, uploadDir)

	// Get the destination URL
	destURL := d.client.GetRootURL() + destPath

	maxRetries := 10
	sleepTime := 5 * time.Second
	wasLocked := false

	for attempt := 0; attempt < maxRetries; attempt++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		req, err := http.NewRequestWithContext(ctx, "MOVE", sourcePath, nil)
		if err != nil {
			return err
		}

		req.Header.Set("Destination", destURL)
		req.Header.Set("Overwrite", "T")

		// Set modtime if available
		if src.ModTime().Unix() > 0 {
			req.Header.Set("X-OC-Mtime", fmt.Sprintf("%d", src.ModTime().Unix()))
		}

		d.setAuthHeaders(req)

		resp, err := d.getHTTPClient().Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()

		switch resp.StatusCode {
		case 200, 201, 204:
			// Success
			return nil
		case 404:
			if wasLocked {
				// 404 after 423 is likely success - chunks were merged
				log.Debug("Got 404 after 423 LOCKED - assuming chunks were merged successfully")
				return nil
			}
			// Retry on 404
			log.Debugf("Got 404, retrying merge (attempt %d/%d)", attempt+1, maxRetries)
			time.Sleep(sleepTime)
			continue
		case 423:
			// 423 LOCKED - chunks are being merged
			wasLocked = true
			log.Debugf("Got 423 LOCKED, waiting %v for chunks to be merged (attempt %d/%d)", sleepTime, attempt+1, maxRetries)
			time.Sleep(sleepTime)
			sleepTime *= 2 // Exponential backoff
			if sleepTime > 60*time.Second {
				sleepTime = 60 * time.Second
			}
			continue
		default:
			return fmt.Errorf("merge failed with status %d", resp.StatusCode)
		}
	}

	return errors.New("failed to merge chunks after maximum retries")
}

// purgeUploadedChunks cleans up the upload directory
func (d *WebDav) purgeUploadedChunks(ctx context.Context, chunksUploadURL, uploadDir string) error {
	fullURL := chunksUploadURL + uploadDir

	req, err := http.NewRequestWithContext(ctx, "DELETE", fullURL, nil)
	if err != nil {
		return err
	}

	d.setAuthHeaders(req)

	resp, err := d.getHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// 404 is acceptable - directory doesn't exist
	if resp.StatusCode != 200 && resp.StatusCode != 204 && resp.StatusCode != 404 {
		return fmt.Errorf("DELETE failed with status %d", resp.StatusCode)
	}

	return nil
}

// setAuthHeaders sets the authentication headers for the request
func (d *WebDav) setAuthHeaders(req *http.Request) {
	// Get auth from client's interceptor or use basic auth
	if d.Username != "" {
		req.SetBasicAuth(d.Username, d.Password)
	}

	// Also handle any cookies from the client
	if d.client != nil {
		// The client's jar will be used automatically by the HTTP client
	}
}

// getHTTPClient returns the HTTP client to use for requests
func (d *WebDav) getHTTPClient() *http.Client {
	if d.client != nil {
		return d.client.GetHTTPClient()
	}
	return http.DefaultClient
}
