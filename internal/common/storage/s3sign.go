package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// parseValidatedEndpoint validates the untrusted endpoint first and returns the
// already-parsed URL, so request builders never call url.Parse on raw input.
func parseValidatedEndpoint(raw string) (*url.URL, error) {
	validated, err := validateStorageEndpoint(raw)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(validated)
	if err != nil {
		return nil, fmt.Errorf("parse validated url: %w", err)
	}
	return u, nil
}

// newS3Request creates an HTTP request with AWS S3 Signature V4.
// Minimal S3 implementation used for RustFS (bucket-level operations use an
// empty objectKey, e.g. HEAD/PUT /<bucket>).
func newS3Request(method, rawURL string, body []byte, bucket, objectKey, accessKey, secretKey, contentType string) (*http.Request, error) {
	u, err := parseValidatedEndpoint(rawURL)
	if err != nil {
		return nil, err
	}
	// Encode each object-key segment individually, preserving '/'
	objectPath := ""
	if objectKey != "" {
		segments := strings.Split(strings.Trim(objectKey, "/"), "/")
		for i, seg := range segments {
			segments[i] = url.PathEscape(seg)
		}
		objectPath = "/" + strings.Join(segments, "/")
	}
	rawPath := "/" + bucket + objectPath
	decodedPath, err := url.PathUnescape(rawPath)
	if err != nil {
		return nil, fmt.Errorf("unescape path: %w", err)
	}
	u.Path = decodedPath
	u.RawPath = rawPath

	var bodyReader io.Reader
	if body != nil {
		bodyReader = strings.NewReader(string(body))
	}

	req, err := http.NewRequest(method, u.String(), bodyReader)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	dateStr := now.Format("20060102T150405Z")
	dateShort := now.Format("20060102")

	hostValue := req.Host
	req.Header.Set("Host", hostValue)
	req.Header.Set("X-Amz-Date", dateStr)

	// Compute payload hash
	payloadHash := sha256Hex(body)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	// Build canonical headers (must be sorted alphabetically, lowercase keys)
	var canonicalHeaders string
	var signedHeaders string
	if contentType != "" {
		canonicalHeaders = fmt.Sprintf("content-type:%s\nhost:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n",
			contentType, hostValue, payloadHash, dateStr)
		signedHeaders = "content-type;host;x-amz-content-sha256;x-amz-date"
	} else {
		canonicalHeaders = fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n",
			hostValue, payloadHash, dateStr)
		signedHeaders = "host;x-amz-content-sha256;x-amz-date"
	}

	// Canonical URI — S3 signature requires the URL-encoded path
	canonicalURI := u.EscapedPath()

	canonicalRequest := fmt.Sprintf("%s\n%s\n\n%s\n%s\n%s",
		method, canonicalURI,
		canonicalHeaders, signedHeaders, payloadHash)

	// String to sign
	credentialScope := fmt.Sprintf("%s/us-east-1/s3/aws4_request", dateShort)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s",
		dateStr, credentialScope, sha256Hex([]byte(canonicalRequest)))

	// Signing key
	dateKey := hmacSHA256([]byte("AWS4"+secretKey), dateShort)
	regionKey := hmacSHA256(dateKey, "us-east-1")
	serviceKey := hmacSHA256(regionKey, "s3")
	signingKey := hmacSHA256(serviceKey, "aws4_request")

	signature := fmt.Sprintf("%x", hmacSHA256(signingKey, stringToSign))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)

	return req, nil
}

// newS3RequestWithQuery builds a signed S3 request that includes a canonical
// query string (needed for ListObjectsV2: list-type=2&prefix=...).
// query must already be URL-encoded and sorted as required by SigV4.
func newS3RequestWithQuery(method, rawURL string, body []byte, bucket, accessKey, secretKey string, query url.Values) (*http.Request, error) {
	u, err := parseValidatedEndpoint(rawURL)
	if err != nil {
		return nil, err
	}
	u.Path = "/" + bucket
	u.RawPath = ""
	u.RawQuery = query.Encode()

	var bodyReader io.Reader
	if body != nil {
		bodyReader = strings.NewReader(string(body))
	}
	req, err := http.NewRequest(method, u.String(), bodyReader)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	dateStr := now.Format("20060102T150405Z")
	dateShort := now.Format("20060102")
	hostValue := req.Host
	req.Header.Set("Host", hostValue)
	req.Header.Set("X-Amz-Date", dateStr)
	payloadHash := sha256Hex(body)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n",
		hostValue, payloadHash, dateStr)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		method, u.EscapedPath(), u.RawQuery, canonicalHeaders, signedHeaders, payloadHash)

	credentialScope := fmt.Sprintf("%s/us-east-1/s3/aws4_request", dateShort)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s",
		dateStr, credentialScope, sha256Hex([]byte(canonicalRequest)))
	dateKey := hmacSHA256([]byte("AWS4"+secretKey), dateShort)
	regionKey := hmacSHA256(dateKey, "us-east-1")
	serviceKey := hmacSHA256(regionKey, "s3")
	signingKey := hmacSHA256(serviceKey, "aws4_request")
	signature := fmt.Sprintf("%x", hmacSHA256(signingKey, stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, credentialScope, signedHeaders, signature))
	return req, nil
}

func sha256Hex(data []byte) string {
	if data == nil {
		data = []byte{}
	}
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h)
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// validateStorageEndpoint enforces a minimal, admin-controlled S3 endpoint:
// http(s) only, no embedded credentials/query/fragment, valid port, and no
// loopback/link-local/multicast/unspecified literal host. Internal private
// hosts (e.g. host.docker.internal, aurora-rustfs) remain allowed.
func validateStorageEndpoint(raw string) (string, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse storage endpoint: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("storage endpoint scheme must be http or https")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("storage endpoint must not contain credentials, query or fragment")
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("storage endpoint host is required")
	}
	if strings.Contains(u.Path, "..") {
		return "", fmt.Errorf("storage endpoint path traversal is not allowed")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("invalid storage endpoint port %q", port)
		}
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !allowedStorageIP(ip, testing.Testing()) {
		return "", fmt.Errorf("storage endpoint host %s is not allowed", ip)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func allowedStorageIP(ip net.IP, allowLoopback bool) bool {
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if ip.IsLoopback() && !allowLoopback {
		return false
	}
	return true
}

// httpClient returns a hardened S3 client. allowLoopback is true only for
// httptest-based unit tests; production must pass false.
func httpClient(allowLoopback bool) *http.Client {
	// Control runs on the actual connected socket address, i.e. after DNS
	// resolution. This closes the private-DNS / DNS-rebinding gap where a
	// hostname passes endpoint validation but resolves to 127.0.0.1 or a
	// link-local metadata address.
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip != nil && !allowedStorageIP(ip, allowLoopback) {
				return fmt.Errorf("blocked storage endpoint IP: %s", ip)
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: 30 * time.Second,
		// S3 APIs never legitimately redirect. Following a 3xx would let a
		// compromised or misconfigured storage host steer authenticated
		// requests to arbitrary internal addresses (SSRF).
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			// Never route internal storage traffic through an HTTP proxy.
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, _, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				if ip := net.ParseIP(host); ip != nil && !allowedStorageIP(ip, allowLoopback) {
					return nil, fmt.Errorf("blocked storage endpoint IP: %s", ip)
				}
				return dialer.DialContext(ctx, network, addr)
			},
		},
	}
}
