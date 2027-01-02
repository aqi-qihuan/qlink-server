package storage

import (
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ObjectInfo describes a stored object for cleanup scans.
type ObjectInfo struct {
	Key          string
	LastModified time.Time
}

// Storage defines the interface for file storage backends.
type Storage interface {
	// Upload stores a file and returns its public URL.
	Upload(objectKey string, reader io.Reader, contentType string) (string, error)
	// Delete removes a file.
	Delete(objectKey string) error
	// GetURL returns the public URL for an object key.
	GetURL(objectKey string) string
	// ListObjects lists objects under a key prefix. Backends that do not
	// support listing return an empty slice and nil error.
	ListObjects(prefix string) ([]ObjectInfo, error)
}

// LocalStorage stores files on the local filesystem.
type LocalStorage struct {
	basePath string // e.g. "/data/uploads"
	baseURL  string // e.g. "http://localhost:8001/uploads"
}

func NewLocalStorage(basePath, baseURL string) *LocalStorage {
	os.MkdirAll(basePath, 0755)
	return &LocalStorage{basePath: basePath, baseURL: baseURL}
}

func (s *LocalStorage) Upload(objectKey string, reader io.Reader, contentType string) (string, error) {
	fullPath := filepath.Join(s.basePath, objectKey)
	dir := filepath.Dir(fullPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("create dir failed: %w", err)
	}

	f, err := os.Create(fullPath)
	if err != nil {
		return "", fmt.Errorf("create file failed: %w", err)
	}
	defer f.Close()

	if _, err := io.Copy(f, reader); err != nil {
		return "", fmt.Errorf("write file failed: %w", err)
	}

	return s.GetURL(objectKey), nil
}

func (s *LocalStorage) Delete(objectKey string) error {
	fullPath := filepath.Join(s.basePath, objectKey)
	return os.Remove(fullPath)
}

func (s *LocalStorage) GetURL(objectKey string) string {
	return strings.TrimRight(s.baseURL, "/") + "/" + strings.TrimLeft(objectKey, "/")
}

// ListObjects is not implemented for local storage (dev-only backend).
func (s *LocalStorage) ListObjects(prefix string) ([]ObjectInfo, error) {
	return nil, nil
}

// RustFSStorage stores files in a RustFS (S3-compatible) server using AWS
// Signature V4 over plain HTTP. It has no third-party SDK dependency; the
// signing logic lives in s3sign.go.
type RustFSStorage struct {
	endpoint    string // e.g. "http://rustfs:9000" (S3 API endpoint)
	bucket      string // e.g. "aqicloud-link"
	publicURL   string // e.g. "http://localhost:9010/aqicloud-link"
	accessKey   string
	secretKey   string
	client      *http.Client
	once        sync.Once
	retryMu     sync.Mutex
	bucketErr   error
	endpointErr error
}

func NewRustFSStorage(endpoint, bucket, accessKey, secretKey, publicURL string, useSSL bool) (*RustFSStorage, error) {
	if !strings.Contains(endpoint, "://") {
		scheme := "http"
		if useSSL {
			scheme = "https"
		}
		endpoint = scheme + "://" + endpoint
	}
	validated, err := validateStorageEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	s := &RustFSStorage{
		endpoint:  validated,
		bucket:    bucket,
		publicURL: publicURL,
		accessKey: accessKey,
		secretKey: secretKey,
		client:    httpClient(false),
	}
	s.initBucket()
	return s, nil
}

// initBucket creates the bucket once at startup if it does not exist yet.
// Failure is recorded and retried on the first Upload/Delete call, so a
// temporarily unavailable RustFS does not prevent the service from starting.
func (s *RustFSStorage) initBucket() {
	s.once.Do(func() {
		s.bucketErr = s.ensureBucket()
		if s.bucketErr != nil {
			log.Printf("RustFS bucket init failed (%s): %v (will retry on first upload)", s.bucket, s.bucketErr)
		} else {
			log.Printf("RustFS bucket ready: %s at %s", s.bucket, s.endpoint)
		}
	})
}

// ensureBucket does a HEAD bucket request and creates the bucket with PUT
// when RustFS reports 404 (bucket not found).
func (s *RustFSStorage) ensureBucket() error {
	if s.endpointErr != nil {
		return s.endpointErr
	}
	req, err := newS3Request(http.MethodHead, s.endpoint, nil, s.bucket, "", s.accessKey, s.secretKey, "")
	if err != nil {
		return fmt.Errorf("build bucket check request: %w", err)
	}
	// Defense-in-depth: re-validate endpoint immediately before the network sink.
	if _, err := validateStorageEndpoint(s.endpoint); err != nil {
		return err
	}
	resp, err := s.client.Do(req) // #nosec G107 -- endpoint validated + Dialer.Control checks connected IP // #nosec G107 -- endpoint validated + Dialer.Control checks connected IP
	if err != nil {
		return fmt.Errorf("check bucket: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	switch resp.StatusCode {
	case http.StatusOK, http.StatusForbidden:
		// Bucket exists (403 means it exists but is not accessible to us;
		// CreateBucket would fail too, so surface the error on upload).
		if resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("check bucket: HTTP 403 (check RustFS credentials)")
		}
		return nil
	case http.StatusNotFound:
		// Create bucket
		createReq, err := newS3Request(http.MethodPut, s.endpoint, nil, s.bucket, "", s.accessKey, s.secretKey, "")
		if err != nil {
			return fmt.Errorf("build create bucket request: %w", err)
		}
		// Defense-in-depth: re-validate endpoint immediately before the network sink.
		if _, err := validateStorageEndpoint(s.endpoint); err != nil {
			return err
		}
		createResp, err := s.client.Do(createReq) // #nosec G107 -- endpoint validated + Dialer.Control checks connected IP
		if err != nil {
			return fmt.Errorf("create bucket: %w", err)
		}
		defer createResp.Body.Close()
		io.Copy(io.Discard, createResp.Body)
		if createResp.StatusCode != http.StatusOK {
			return fmt.Errorf("create bucket: HTTP %d", createResp.StatusCode)
		}
		return nil
	default:
		return fmt.Errorf("check bucket: HTTP %d", resp.StatusCode)
	}
}

func (s *RustFSStorage) Upload(objectKey string, reader io.Reader, contentType string) (string, error) {
	if s.endpointErr != nil {
		return "", s.endpointErr
	}
	// Retry bucket init if the startup attempt failed (e.g. RustFS started late).
	s.retryMu.Lock()
	if s.bucketErr != nil {
		s.once = sync.Once{}
		s.initBucket()
	}
	err := s.bucketErr
	s.retryMu.Unlock()
	if err != nil {
		return "", fmt.Errorf("rustfs bucket unavailable: %w", err)
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return "", fmt.Errorf("read data failed: %w", err)
	}

	req, err := newS3Request(http.MethodPut, s.endpoint, data, s.bucket, objectKey, s.accessKey, s.secretKey, contentType)
	if err != nil {
		return "", fmt.Errorf("build upload request: %w", err)
	}
	// Defense-in-depth: re-validate endpoint immediately before the network sink.
	if _, err := validateStorageEndpoint(s.endpoint); err != nil {
		return "", err
	}
	resp, err := s.client.Do(req) // #nosec G107 -- endpoint validated + Dialer.Control checks connected IP
	if err != nil {
		return "", fmt.Errorf("upload failed: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("upload failed: HTTP %d", resp.StatusCode)
	}

	return s.GetURL(objectKey), nil
}

func (s *RustFSStorage) Delete(objectKey string) error {
	if s.endpointErr != nil {
		return s.endpointErr
	}
	req, err := newS3Request(http.MethodDelete, s.endpoint, nil, s.bucket, objectKey, s.accessKey, s.secretKey, "")
	if err != nil {
		return fmt.Errorf("build delete request: %w", err)
	}
	// Defense-in-depth: re-validate endpoint immediately before the network sink.
	if _, err := validateStorageEndpoint(s.endpoint); err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("delete failed: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("delete failed: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *RustFSStorage) GetURL(objectKey string) string {
	return strings.TrimRight(s.publicURL, "/") + "/" + strings.TrimLeft(objectKey, "/")
}

// listObjectsV2Result is the subset of the S3 ListObjectsV2 XML response we need.
type listObjectsV2Result struct {
	Contents []struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// ListObjects lists all objects under prefix using S3 ListObjectsV2 with
// continuation-token pagination.
func (s *RustFSStorage) ListObjects(prefix string) ([]ObjectInfo, error) {
	if s.endpointErr != nil {
		return nil, s.endpointErr
	}
	var out []ObjectInfo
	token := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", prefix)
		if token != "" {
			q.Set("continuation-token", token)
		}
		req, err := newS3RequestWithQuery(http.MethodGet, s.endpoint, nil, s.bucket, s.accessKey, s.secretKey, q)
		if err != nil {
			return nil, fmt.Errorf("build list request: %w", err)
		}
		// Defense-in-depth: re-validate endpoint immediately before the network sink.
		if _, err := validateStorageEndpoint(s.endpoint); err != nil {
			return nil, err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("list objects: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return nil, fmt.Errorf("list objects: HTTP %d: %s", resp.StatusCode, string(body[:min(len(body), 200)]))
		}
		var result listObjectsV2Result
		err = xml.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode list response: %w", err)
		}
		for _, obj := range result.Contents {
			t, _ := time.Parse(time.RFC3339, obj.LastModified)
			out = append(out, ObjectInfo{Key: obj.Key, LastModified: t})
		}
		if !result.IsTruncated || result.NextContinuationToken == "" {
			break
		}
		token = result.NextContinuationToken
	}
	return out, nil
}

// ObjectKeyFromURL extracts a storage object key from a public avatar URL.
// Supports path-style proxy (/qlink-objects/<key>) and direct bucket URLs
// (/<bucket>/<key>). Returns "" for unrelated URLs or traversal attempts.
func ObjectKeyFromURL(rawURL string) string {
	if rawURL == "" || strings.Contains(rawURL, "..") {
		return ""
	}
	var (
		u   *url.URL
		err error
	)
	if strings.HasPrefix(rawURL, "/") && !strings.HasPrefix(rawURL, "//") {
		// Relative proxy path (/qlink-objects/<key>) cannot carry a scheme,
		// host, credentials or query — parse it directly.
		u, err = url.Parse(rawURL)
	} else {
		// Absolute avatar URLs go through the same SSRF validation as S3
		// endpoints before parsing (no private/loopback hosts, credentials,
		// query, fragment or traversal).
		u, err = parseValidatedEndpoint(rawURL)
	}
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil &&
		(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast()) {
		return ""
	}
	path := strings.Trim(u.Path, "/")
	for _, prefix := range []string{"qlink-objects/", "aqicloud/", "aqicloud-link/", "qlink/"} {
		if strings.HasPrefix(path, prefix) {
			key := strings.TrimPrefix(path, prefix)
			if key != "" && !strings.Contains(key, "..") {
				return key
			}
		}
	}
	return ""
}

// GenerateObjectKey creates a unique object key based on date and hash.
func GenerateObjectKey(originalFilename string, hash string) string {
	ext := filepath.Ext(originalFilename)
	date := time.Now().Format("2006/01/02")
	return fmt.Sprintf("user/%s/%s%s", date, hash, ext)
}
