package main

import "testing"

// Regression: every URL shape the bot has historically accepted must still be
// accepted after the hostname-based validation, and junk/lookalike hosts must
// be rejected.
func TestIsSupported(t *testing.T) {
	accept := []string{
		"https://www.instagram.com/reel/ABC123/",
		"https://instagram.com/p/ABC123/?igsh=xyz",
		"https://www.tiktok.com/@user/video/123",
		"https://vm.tiktok.com/ZM123/",
		"https://vt.tiktok.com/ZS123/",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://youtu.be/dQw4w9WgXcQ",
		"https://m.youtube.com/shorts/abc",
		"https://twitter.com/user/status/123",
		"https://x.com/user/status/123",
		"https://mobile.twitter.com/user/status/123",
		"https://www.facebook.com/watch?v=123",
		"https://fb.watch/abc/",
		"https://m.facebook.com/reel/123",
		"https://www.pinterest.com/pin/123/",
		"https://pinterest.de/pin/123/",
		"https://www.pinterest.co.uk/pin/123/",
		"https://pin.it/abc",
		"http://youtube.com/watch?v=x", // plain http still allowed
	}
	reject := []string{
		"https://evil.com/?ref=instagram.com",
		"https://instagram.com.evil.net/p/ABC/",
		"https://notyoutube.be/x",
		"ftp://youtube.com/watch?v=x",
		"file:///etc/passwd",
		"https://example.com/video",
		"https://snapchat.com/t/abc", // not in the current platform set
		"not a url at all",
	}
	for _, u := range accept {
		if !isSupported(u) {
			t.Errorf("isSupported(%q) = false, want true", u)
		}
	}
	for _, u := range reject {
		if isSupported(u) {
			t.Errorf("isSupported(%q) = true, want false", u)
		}
	}
}

// Regression: link extraction from mixed message text keeps working.
func TestExtractLinks(t *testing.T) {
	text := "look at this https://youtu.be/abc and this https://x.com/u/status/1 plus junk https://example.com/z"
	links := extractLinks(text)
	if len(links) != 2 {
		t.Fatalf("extractLinks = %v, want 2 links", links)
	}
	if links[0] != "https://youtu.be/abc" || links[1] != "https://x.com/u/status/1" {
		t.Fatalf("extractLinks = %v", links)
	}
}
