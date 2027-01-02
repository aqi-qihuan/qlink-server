package storage

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newListMock(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") != "2" {
			t.Errorf("missing list-type=2: %s", r.URL.RawQuery)
		}
		token := r.URL.Query().Get("continuation-token")
		w.Header().Set("Content-Type", "application/xml")
		if token == "" {
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>page2</NextContinuationToken><Contents><Key>user/a.png</Key><LastModified>2026-12-15T10:00:00.000Z</LastModified></Contents></ListBucketResult>`)
			return
		}
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>user/b.png</Key><LastModified>2026-12-15T11:00:00.000Z</LastModified></Contents></ListBucketResult>`)
	}))
}

func TestObjectKeyFromURL(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want string
	}{
		{"public proxy url", "https://aqi125.cn/qlink-objects/user/2026/12/15/ABC.png", "user/2026/12/15/ABC.png"},
		{"direct bucket url", "http://host:9000/qlink/user/2026/12/15/ABC.png", "user/2026/12/15/ABC.png"},
		{"legacy aqicloud", "http://host:9000/aqicloud/user/2026/12/15/ABC.png", "user/2026/12/15/ABC.png"},
		{"no known prefix", "https://aqi125.cn/other/user/x.png", ""},
		{"traversal", "https://aqi125.cn/qlink-objects/user/../secret.png", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ObjectKeyFromURL(tc.url); got != tc.want {
				t.Fatalf("ObjectKeyFromURL(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestListObjectsPagination(t *testing.T) {
	// This test exercises the XML decoder path with a real signed request to a
	// local mock S3 server. The signature correctness is already covered by the
	// earlier end-to-end verification; here we focus on pagination parsing.
	srv := newListMock(t)
	defer srv.Close()
	s := &RustFSStorage{
		endpoint:  srv.URL,
		bucket:    "b",
		accessKey: "ak",
		secretKey: "sk",
		client:    httpClient(true),
	}
	objs, err := s.ListObjects("user/")
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(objs) != 2 {
		t.Fatalf("got %d objects, want 2: %+v", len(objs), objs)
	}
	if objs[0].Key != "user/a.png" || objs[1].Key != "user/b.png" {
		t.Fatalf("unexpected keys: %+v", objs)
	}
	if objs[0].LastModified.IsZero() {
		t.Fatal("LastModified not parsed")
	}
	_ = time.Now()
}

func TestValidateStorageEndpoint(t *testing.T) {
	valid := []string{
		"host.docker.internal:9000",
		"http://aurora-rustfs:9000",
		"https://s3.example.com:443",
	}
	for _, raw := range valid {
		if _, err := validateStorageEndpoint(raw); err != nil {
			t.Fatalf("validateStorageEndpoint(%q) unexpected error: %v", raw, err)
		}
	}
	invalid := []string{
		"ftp://aurora-rustfs:9000",
		"http://user:pass@aurora-rustfs:9000",
		"http://aurora-rustfs:9000?x=1",
		"http://aurora-rustfs:9000#frag",
		"http://169.254.169.254/latest/meta-data",
		"http://aurora-rustfs:99999",
	}
	for _, raw := range invalid {
		if _, err := validateStorageEndpoint(raw); err == nil {
			t.Fatalf("validateStorageEndpoint(%q) should fail", raw)
		}
	}
}

func TestHTTPClientSSRFGuard(t *testing.T) {
	// Production client must never dial loopback or follow redirects.
	client := httpClient(false)
	if _, err := client.Get("http://127.0.0.1:1/"); err == nil {
		t.Fatal("expected loopback dial to be blocked")
	}
	// Hostname form: passes endpoint validation (not an IP literal) but DNS
	// resolves to loopback; the socket Control hook must still block it.
	if _, err := client.Get("http://localhost:1/"); err == nil {
		t.Fatal("expected localhost DNS resolution to be blocked")
	}

	redirected := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected = true
		http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
	}))
	defer srv.Close()
	resp, err := httpClient(true).Get(srv.URL) // test client allows loopback target only
	if err != nil {
		t.Fatalf("redirect probe should return last response, got error: %v", err)
	}
	resp.Body.Close()
	if !redirected || resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 without following redirect, got %d (redirected=%v)", resp.StatusCode, redirected)
	}
}

func TestObjectKeyFromURLRejectsUntrustedHosts(t *testing.T) {
	if got := ObjectKeyFromURL("/qlink-objects/user/a.png"); got != "user/a.png" {
		t.Fatalf("relative proxy path = %q", got)
	}
	if got := ObjectKeyFromURL("https://aqi125.cn/qlink-objects/user/b.png"); got != "user/b.png" {
		t.Fatalf("public absolute URL = %q", got)
	}
	for _, bad := range []string{
		"http://127.0.0.1:9000/qlink-objects/user/c.png",
		"http://169.254.169.254/qlink-objects/user/c.png",
		"https://user:pass@aqi125.cn/qlink-objects/user/c.png",
		"/qlink-objects/../etc/passwd",
		"//evil.example/qlink-objects/user/c.png",
	} {
		if got := ObjectKeyFromURL(bad); got != "" {
			t.Fatalf("should reject %q, got %q", bad, got)
		}
	}
}
