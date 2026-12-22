package util

import (
	"crypto/md5"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var legacyURLPrefix = regexp.MustCompile(`^\d{1,20}&(.*)$`)

// MD5 computes MD5 hash and returns uppercase hex string.
// Compatible with Java's CommonUtil.md5() which does toUpperCase().
func MD5(data string) string {
	h := md5.Sum([]byte(data))
	return fmt.Sprintf("%X", h) // %X = uppercase hex
}

// AddUrlPrefix prepends a snowflake ID to the URL: "snowflakeId&url"
func AddUrlPrefix(url string) string {
	return fmt.Sprintf("%d&%s", GenerateSnowflakeID(), url)
}

// RemoveUrlPrefix strips ONLY the legacy "snowflakeId&https://..." prefix.
// Bare URLs containing '&' (query parameters) must remain untouched.
func RemoveUrlPrefix(raw string) string {
	if m := legacyURLPrefix.FindStringSubmatch(raw); m != nil {
		return m[1]
	}
	return raw
}

// AddUrlPrefixVersion increments ONLY a numeric legacy prefix. For bare URLs
// it returns the input unchanged instead of mis-parsing query strings.
func AddUrlPrefixVersion(raw string) string {
	idx := strings.IndexByte(raw, '&')
	if idx <= 0 {
		return raw
	}
	v, err := strconv.ParseInt(raw[:idx], 10, 64)
	if err != nil {
		return raw
	}
	return fmt.Sprintf("%d&%s", v+1, raw[idx+1:])
}

// ValidateRedirectURL enforces http(s) targets with a valid host, no control
// characters and a bounded length. Used on every write path and before 302.
func ValidateRedirectURL(raw string) error {
	if raw == "" {
		return errors.New("url is required")
	}
	if len(raw) > 2048 {
		return errors.New("url too long")
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("url contains control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("url scheme must be http or https")
	}
	if u.Host == "" {
		return errors.New("url host is required")
	}
	return nil
}
