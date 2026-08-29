package platforms

import (
	"os"
	"strings"

	"telegram_bot_downloader/internal/model"
	"telegram_bot_downloader/internal/urlx"
)

type Registry struct {
	Instagram  Strategy
	YouTube    Strategy
	TikTok     Strategy
	Twitter    Strategy
	Facebook   Strategy
	Pinterest  Strategy
	Default    Strategy
}

func DefaultRegistry() Registry {
	yt := YtDlpEngine{
		CompatMP4Fallback: true,
		// Height cap (env MAX_HEIGHT, default 1080). Smaller = faster download AND
		// upload; 1080 keeps horizontal videos crisp. Set MAX_HEIGHT=720 to trade
		// quality for speed.
		MaxHeight:           maxHeight(),
		ConcurrentFragments: 16,
		// yt-dlp: YouTube and others throttle http chunk sizes >10M (FAQ).
		HTTPChunkSize:   "10M",
		Retries:         2,
		FragmentRetries: 2,
		// No per-attempt timeout: a slow-but-progressing datacenter download must
		// be allowed to finish. Stalls are caught by --socket-timeout, and the
		// whole job is still bounded by the 5-minute context in main.go.
		//
		// Browser impersonation (curl_cffi) is the strongest way to fetch public
		// media from a flagged datacenter IP without cookies. Auto-detected so it
		// self-disables when curl_cffi isn't installed.
		Impersonate: detectImpersonateTarget("yt-dlp"),
		// bgutil PO-token provider address, used for YouTube requests only.
		PotBaseURL: PotProviderURL(),
	}
	// INSTALOADER_PYTHON lets a deployment point at a specific Python that has
	// instaloader installed (e.g. a local venv). Empty => the engine's built-in
	// candidate list, which includes the Docker image's /opt/yt venv.
	ig := InstaloaderImagesEngine{Python: strings.TrimSpace(os.Getenv("INSTALOADER_PYTHON"))}

	return Registry{
		// Instagram: curl_cffi graphql extractor first (fast + works on datacenter
		// IPs), then the pure-Go extractor, Instaloader, and yt-dlp as fallbacks.
		Instagram: instagramStrategy{fast: FastInstagramEngine{}, native: NativeInstagramEngine{}, insta: ig, yt: yt},
		// YouTube: re-enabled via the bundled bgutil PO-token provider, which clears
		// the "confirm you're not a bot" gate from a datacenter IP for free (no
		// cookies/proxies). The engine's isYT branch forces a Telegram-playable
		// H.264/AAC mp4 within the 50MB bot-upload limit.
		YouTube: youtubeStrategy{yt: yt},
		// gallery-dl is never used (it login-redirects on these platforms and was
		// causing media download errors). Instaloader is Instagram-specific, so
		// every other platform runs on yt-dlp alone — for both video and images.
		TikTok:    ytOnlyStrategy{yt: yt},
		Twitter:   ytOnlyStrategy{yt: yt},
		Pinterest: ytOnlyStrategy{yt: yt},
		Facebook:  ytOnlyStrategy{yt: yt},
		Default:   ytOnlyStrategy{yt: yt},
	}
}

// PotProviderURL is the bgutil PO-token provider server address (env
// POT_PROVIDER_URL, default the sidecar started by entrypoint.sh). Shared by
// the YouTube download path, the music/Shazam flow, and the startup health check.
func PotProviderURL() string {
	if v := strings.TrimSpace(os.Getenv("POT_PROVIDER_URL")); v != "" {
		return v
	}
	return "http://127.0.0.1:4416"
}

// maxHeight is the video height cap, overridable via MAX_HEIGHT. Default 1080:
// 720 made horizontal videos look soft (especially on laptops). Vertical videos
// fall through to full resolution either way. Set MAX_HEIGHT=720 to trade
// quality for faster downloads/uploads.
func maxHeight() string {
	if v := strings.TrimSpace(os.Getenv("MAX_HEIGHT")); v != "" {
		return v
	}
	return "1080"
}

// youtubeMaxHeight caps YouTube video height (env YT_MAX_HEIGHT, default 720).
// Lower it (e.g. 480) if too many videos exceed Telegram's 50MB upload limit;
// raise it (1080) for quality if your videos are short enough to fit.
func youtubeMaxHeight() string {
	if v := strings.TrimSpace(os.Getenv("YT_MAX_HEIGHT")); v != "" {
		return v
	}
	return "720"
}

func (r Registry) StrategyFor(info *model.MediaInfo, url string) Strategy {
	ul := strings.ToLower(url)
	if strings.Contains(ul, "youtube.com") || strings.Contains(ul, "youtu.be") {
		return r.YouTube
	}

	plat := ""
	if info != nil && info.Platform != "" {
		plat = info.Platform
	} else {
		plat = urlx.PlatformFromURL(url)
	}
	plat = strings.ToLower(plat)

	switch {
	case strings.Contains(plat, "instagram"):
		return r.Instagram
	case strings.Contains(plat, "youtube"):
		return r.YouTube
	case strings.Contains(plat, "tiktok"):
		return r.TikTok
	case strings.Contains(plat, "twitter") || strings.Contains(plat, "x"):
		return r.Twitter
	case strings.Contains(plat, "facebook"):
		return r.Facebook
	case strings.Contains(plat, "pinterest"):
		return r.Pinterest
	default:
		return r.Default
	}
}

