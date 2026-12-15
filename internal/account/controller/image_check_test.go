package controller

import "testing"

func TestIsImageContent(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\nxxxx")
	jpg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00}
	gif := []byte("GIF89a123456")
	fake := []byte("<script>alert(1)</script>")

	cases := []struct {
		name string
		data []byte
		ct   string
		want bool
	}{
		{"valid png", png, "image/png", true},
		{"valid jpeg", jpg, "image/jpeg", true},
		{"valid gif", gif, "image/gif", true},
		{"png bytes declared jpeg", png, "image/jpeg", false},
		{"fake png", fake, "image/png", false},
		{"fake jpeg", fake, "image/jpeg", false},
		{"fake gif", fake, "image/gif", false},
		{"empty png", []byte{}, "image/png", false},
		{"unknown type", png, "application/octet-stream", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isImageContent(tc.data, tc.ct); got != tc.want {
				t.Fatalf("isImageContent(%q) = %v, want %v", tc.ct, got, tc.want)
			}
		})
	}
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
		{"unrelated host", "https://evil.com/qlink-objects/user/x.png", "user/x.png"},
		{"no known prefix", "https://aqi125.cn/other/user/x.png", ""},
		{"traversal", "https://aqi125.cn/qlink-objects/user/../secret.png", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := objectKeyFromURL(tc.url); got != tc.want {
				t.Fatalf("objectKeyFromURL(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}
