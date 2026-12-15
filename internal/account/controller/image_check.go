package controller

// isImageContent checks that the file bytes actually start with the magic
// signature expected for the declared content type. This prevents an attacker
// from renaming an arbitrary file (e.g. HTML or a script) to .png and having
// it stored and served as an image.
func isImageContent(data []byte, contentType string) bool {
	switch contentType {
	case "image/jpeg":
		// JPEG: FF D8 FF
		return len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF
	case "image/png":
		// PNG: 89 50 4E 47 0D 0A 1A 0A
		return len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n"
	case "image/gif":
		// GIF87a / GIF89a
		return len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a")
	default:
		return false
	}
}
