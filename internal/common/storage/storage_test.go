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
		client:    httpClient(),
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
