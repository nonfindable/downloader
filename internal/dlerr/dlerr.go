// Package dlerr normalizes raw downloader failures (yt-dlp output, exec errors,
// context timeouts) into stable internal error codes. The codes drive the
// user-facing Telegram message and the structured logs; the raw output stays
// server-side only and is never sent to users.
package dlerr

import (
	"context"
	"errors"
	"strings"
)

// Code is a stable internal error code. String values are logged verbatim, so
// they must never change once shipped.
type Code string

const (
	// YouTube's "Sign in to confirm you're not a bot" gate. A PO token usually
	// clears this; if it still appears the provider is down or the IP is burned.
	CodeBotCheckRequired Code = "BOT_CHECK_REQUIRED"
	// Login / age verification required (not merely a private post).
	CodeAuthRequired Code = "AUTH_REQUIRED"
	// The CDN (e.g. googlevideo.com) refuses this server's IP outright — a
	// datacenter-IP block that a valid PO token does NOT fix. Kept separate from
	// BOT_CHECK_REQUIRED so IP blocks are never misread as a cookie problem.
	CodeIPRestricted Code = "IP_RESTRICTED"
	CodePrivateMedia Code = "PRIVATE_MEDIA"
	CodeGeoRestricted Code = "GEO_RESTRICTED"
	// Deleted / never existed / taken down.
	CodeMediaUnavailable Code = "MEDIA_UNAVAILABLE"
	// The bgutil PO-token provider could not mint a token.
	CodePOTokenFailed Code = "PO_TOKEN_FAILED"
	CodeRateLimited   Code = "RATE_LIMITED"
	CodeNetworkError  Code = "NETWORK_ERROR"
	CodeFFmpegMissing Code = "FFMPEG_MISSING"
	// Larger than the Telegram bot upload limit (yt-dlp --max-filesize skip).
	CodeFileTooLarge Code = "FILE_TOO_LARGE"
	CodeUnsupported  Code = "UNSUPPORTED_URL"
	// Catch-all when no signature matched.
	CodeUnknown Code = "DOWNLOAD_FAILED"
)

// Error carries a normalized code alongside the full underlying error. The
// underlying error (with raw yt-dlp output) is for server logs only.
type Error struct {
	Code Code
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return string(e.Code) + ": " + e.Err.Error()
	}
	return string(e.Code)
}

func (e *Error) Unwrap() error { return e.Err }

// New wraps err with an explicit code (no classification).
func New(code Code, err error) *Error { return &Error{Code: code, Err: err} }

// Wrap classifies err (plus any extra tool output) and attaches the code. If
// err is already a *Error it is returned unchanged so the first (most
// specific) classification wins.
func Wrap(err error, output string) error {
	if err == nil {
		return nil
	}
	var de *Error
	if errors.As(err, &de) {
		return err
	}
	return &Error{Code: Classify(err, output), Err: err}
}

// CodeOf extracts the normalized code from any error chain.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var de *Error
	if errors.As(err, &de) {
		return de.Code
	}
	return Classify(err, "")
}

// Classify pattern-matches raw failure text against known yt-dlp / network
// signatures. Order matters: the most specific signatures are checked first so
// e.g. a bot-check page is never misfiled under the generic 403 bucket.
func Classify(err error, output string) Code {
	text := output
	if err != nil {
		text += "\n" + err.Error()
	}
	low := strings.ToLower(text)

	switch {
	// --- explicit YouTube bot-check gate ---
	case strings.Contains(low, "confirm you're not a bot"),
		strings.Contains(low, "confirm you’re not a bot"),
		strings.Contains(low, "sign in to confirm that you're not a bot"):
		return CodeBotCheckRequired

	// --- PO token machinery failed (bgutil plugin / provider messages) ---
	case strings.Contains(low, "po token") && containsAny(low, "failed", "error", "unable", "could not"),
		strings.Contains(low, "getpot") && containsAny(low, "failed", "error", "unable"),
		strings.Contains(low, "bgutil") && containsAny(low, "failed", "error", "unreachable", "refused"):
		return CodePOTokenFailed

	// --- private content (before generic auth: more specific message) ---
	case strings.Contains(low, "private video"),
		strings.Contains(low, "private account"),
		strings.Contains(low, "this account is private"),
		strings.Contains(low, "post is private"),
		strings.Contains(low, "protected tweet"),
		strings.Contains(low, "private or login-required"):
		return CodePrivateMedia

	// --- login / age-verification required ---
	case strings.Contains(low, "sign in to confirm your age"),
		strings.Contains(low, "age-restricted"),
		strings.Contains(low, "age restricted"),
		strings.Contains(low, "inappropriate for some users"),
		strings.Contains(low, "login required"),
		strings.Contains(low, "requires authentication"),
		strings.Contains(low, "login page"),
		strings.Contains(low, "--cookies") && strings.Contains(low, "use"),
		strings.Contains(low, "account cookies are needed"),
		strings.Contains(low, "requested content is not available, rate-limit reached"): // IG anon wall
		return CodeAuthRequired

	// --- geo restriction ---
	case strings.Contains(low, "not available in your country"),
		strings.Contains(low, "geo restricted"),
		strings.Contains(low, "geo-restricted"),
		strings.Contains(low, "blocked it in your country"),
		strings.Contains(low, "not made this video available in your country"),
		strings.Contains(low, "video is not available in your region"):
		return CodeGeoRestricted

	// --- deleted / unavailable ---
	case strings.Contains(low, "video unavailable"),
		strings.Contains(low, "this video is unavailable"),
		strings.Contains(low, "has been removed"),
		strings.Contains(low, "no longer available"),
		strings.Contains(low, "content isn't available"),
		strings.Contains(low, "content is not available"),
		strings.Contains(low, "http error 404"),
		strings.Contains(low, "http error 410"),
		strings.Contains(low, "404 not found"),
		strings.Contains(low, "content not found"),
		strings.Contains(low, "tweet does not exist"),
		strings.Contains(low, "no video could be found"),
		strings.Contains(low, "unable to extract") && strings.Contains(low, "id"):
		return CodeMediaUnavailable

	// --- rate limiting (before 403: 429 is its own signal) ---
	case strings.Contains(low, "http error 429"),
		strings.Contains(low, "too many requests"),
		strings.Contains(low, "rate limit"),
		strings.Contains(low, "rate-limit"):
		return CodeRateLimited

	// --- datacenter-IP block: CDN 403s despite valid extraction/PO token ---
	case strings.Contains(low, "http error 403"),
		strings.Contains(low, "403 forbidden"),
		strings.Contains(low, "access denied"),
		strings.Contains(low, "ip address is blocked"),
		strings.Contains(low, "requests from your ip"):
		return CodeIPRestricted

	// --- ffmpeg missing ---
	case strings.Contains(low, "ffmpeg is not installed"),
		strings.Contains(low, "ffmpeg not found"),
		strings.Contains(low, "ffprobe and ffmpeg not found"):
		return CodeFFmpegMissing

	// --- too large for Telegram (yt-dlp --max-filesize skip message) ---
	case strings.Contains(low, "larger than max-filesize"),
		strings.Contains(low, "exceeds max-filesize"),
		strings.Contains(low, "file is larger than the maximum"):
		return CodeFileTooLarge

	// --- unsupported URL ---
	case strings.Contains(low, "unsupported url"),
		strings.Contains(low, "is not a valid url"):
		return CodeUnsupported

	// --- network / timeout (broad; keep near the end) ---
	case errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, context.Canceled),
		strings.Contains(low, "timed out"),
		strings.Contains(low, "timeout"),
		strings.Contains(low, "connection refused"),
		strings.Contains(low, "connection reset"),
		strings.Contains(low, "network is unreachable"),
		strings.Contains(low, "temporary failure in name resolution"),
		strings.Contains(low, "unable to download webpage"),
		strings.Contains(low, "eof occurred"),
		strings.Contains(low, "remote end closed connection"):
		return CodeNetworkError
	}
	return CodeUnknown
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
