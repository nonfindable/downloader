package dlerr

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		name   string
		output string
		err    error
		want   Code
	}{
		{"youtube bot check", "ERROR: [youtube] abc: Sign in to confirm you're not a bot. Use --cookies-from-browser", nil, CodeBotCheckRequired},
		// Real 2026 message uses a curly apostrophe (verified against live yt-dlp).
		{"youtube bot check curly", "ERROR: [youtube] jNQXAC9IVRw: Sign in to confirm you’re not a bot. Use --cookies-from-browser or --cookies", nil, CodeBotCheckRequired},
		{"age gate", "ERROR: Sign in to confirm your age. This video may be inappropriate for some users.", nil, CodeAuthRequired},
		{"private video", "ERROR: Private video. Sign in if you've been granted access", nil, CodePrivateMedia},
		{"private ig account", "This account is private", nil, CodePrivateMedia},
		{"geo", "ERROR: The uploader has not made this video available in your country", nil, CodeGeoRestricted},
		{"deleted", "ERROR: Video unavailable. This video has been removed by the uploader", nil, CodeMediaUnavailable},
		{"404", "ERROR: Unable to download webpage: HTTP Error 404: Not Found", nil, CodeMediaUnavailable},
		{"rate limit", "ERROR: HTTP Error 429: Too Many Requests", nil, CodeRateLimited},
		{"cdn 403 datacenter block", "ERROR: unable to download video data: HTTP Error 403: Forbidden", nil, CodeIPRestricted},
		{"pot failed", "WARNING: [youtube] BgUtilHTTP: Error reaching provider, PO Token fetch failed", nil, CodePOTokenFailed},
		{"ffmpeg missing", "ERROR: You have requested merging of multiple formats but ffmpeg is not installed", nil, CodeFFmpegMissing},
		{"too large", "[download] File is larger than max-filesize (75000000 bytes > 49000000 bytes)", nil, CodeFileTooLarge},
		{"unsupported", "ERROR: Unsupported URL: https://example.com/x", nil, CodeUnsupported},
		{"timeout ctx", "", context.DeadlineExceeded, CodeNetworkError},
		{"socket timeout", "ERROR: Unable to download webpage: The read operation timed out", nil, CodeNetworkError},
		{"unknown", "something completely different", nil, CodeUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Classify(c.err, c.output); got != c.want {
				t.Fatalf("Classify(%q) = %s, want %s", c.output, got, c.want)
			}
		})
	}
}

func TestWrapPreservesFirstCode(t *testing.T) {
	inner := New(CodeBotCheckRequired, errors.New("bot check"))
	wrapped := Wrap(fmt.Errorf("attempt 2: %w", inner), "HTTP Error 403")
	if got := CodeOf(wrapped); got != CodeBotCheckRequired {
		t.Fatalf("CodeOf = %s, want BOT_CHECK_REQUIRED (first classification must win)", got)
	}
}

func TestCodeOfPlainError(t *testing.T) {
	err := errors.New("exit status 1: ERROR: HTTP Error 429: Too Many Requests")
	if got := CodeOf(err); got != CodeRateLimited {
		t.Fatalf("CodeOf = %s, want RATE_LIMITED", got)
	}
}
