package storage

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// newS3Request creates an HTTP request with AWS S3 Signature V4.
// Minimal S3 implementation used for RustFS (bucket-level operations use an
// empty objectKey, e.g. HEAD/PUT /<bucket>).
func newS3Request(method, rawURL string, body []byte, bucket, objectKey, accessKey, secretKey, contentType string) (*http.Request, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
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
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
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

func httpClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		// S3 APIs never legitimately redirect. Following a 3xx would let a
		// compromised or misconfigured storage host steer authenticated
		// requests to arbitrary internal addresses (SSRF). Return the 3xx
		// as-is so callers surface it via their status-code checks.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
