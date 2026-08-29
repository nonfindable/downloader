// Package music implements the Shazam-style flow: identify the song inside a
// source video, search YouTube + SoundCloud for it, and download a chosen match
// as an mp3.
//
//   - Recognition uses the shazamio Python library, invoked as a subprocess
//     (same pattern as the instaloader engine). ffmpeg trims a short mono
//     snippet from the source audio first, which is all Shazam needs.
//   - Search and download reuse yt-dlp (ytsearch/scsearch + audio extraction),
//     sharing the download engine's browser impersonation, and pin YouTube
//     requests to the bundled bgutil PO-token provider so the "confirm you're
//     not a bot" gate is cleared from a flagged datacenter IP.
//
// Nothing here is kept on disk: callers pass a scratch dir and remove it.
package music

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"telegram_bot_downloader/internal/execx"
)

// browserUA mirrors the download engine's User-Agent so source fetches present
// an identical, ordinary-browser identity.
const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36"

// Track is a recognized song.
type Track struct {
	Title  string
	Artist string
}

// Query is the search string used to find downloadable audio for the track.
func (t Track) Query() string {
	return strings.TrimSpace(t.Artist + " " + t.Title)
}

// Label is a human-readable "Artist — Title" for display.
func (t Track) Label() string {
	switch {
	case t.Artist != "" && t.Title != "":
		return t.Artist + " — " + t.Title
	case t.Title != "":
		return t.Title
	default:
		return t.Artist
	}
}

// Result is one searchable/downloadable audio match.
type Result struct {
	Source   string // "youtube" | "soundcloud"
	URL      string
	Title    string
	Uploader string
	Duration int // seconds
}

// AudioMeta is the metadata attached to a sent Telegram audio.
type AudioMeta struct {
	Title     string
	Performer string
	Duration  int
}

// Service performs recognition, search, and audio download. The zero value is
// usable (yt-dlp on PATH, no impersonation); set fields to override.
type Service struct {
	YtDlp       string   // default "yt-dlp"
	Pythons     []string // candidate interpreters that may have shazamio; empty => built-in list
	Impersonate string   // e.g. "chrome"; "" disables --impersonate
	UserAgent   string   // default browserUA

	// PotProviderURL pins yt-dlp's bgutil PO-token provider (HTTP mode) to this
	// base URL on YouTube requests — the PO token is what clears YouTube's
	// "confirm you're not a bot" gate from a flagged datacenter IP. It's the
	// same provider the video engine relies on (entrypoint.sh starts it on
	// localhost:4416). Empty => rely on the plugin's default auto-discovery.
	PotProviderURL string
}

func (s *Service) ytdlp() string {
	if strings.TrimSpace(s.YtDlp) == "" {
		return "yt-dlp"
	}
	return s.YtDlp
}

func (s *Service) ua() string {
	if strings.TrimSpace(s.UserAgent) == "" {
		return browserUA
	}
	return s.UserAgent
}

// potArgs returns the --extractor-args flag that pins yt-dlp's bgutil PO-token
// provider to PotProviderURL for YouTube targets (watch URLs or ytsearch
// specs); nil for other targets (PO tokens are a YouTube-only mechanism) or
// when no provider URL is configured. Safe on hosts without the bgutil plugin:
// yt-dlp ignores extractor args for extractors it doesn't know.
func (s *Service) potArgs(target string) []string {
	base := strings.TrimSpace(s.PotProviderURL)
	if base == "" {
		return nil
	}
	t := strings.ToLower(target)
	if !strings.HasPrefix(t, "ytsearch") &&
		!strings.Contains(t, "youtube.com") && !strings.Contains(t, "youtu.be") {
		return nil
	}
	return []string{"--extractor-args", "youtubepot-bgutilhttp:base_url=" + base}
}

/* ================= RECOGNITION ================= */

// RecognizeFromSource downloads the audio of sourceURL, extracts a short mono
// snippet, and identifies the song with shazamio. workDir is a scratch dir the
// caller cleans up.
//
// Returns (track, nil) on a match, (nil, nil) when recognition ran but found no
// match, and (nil, err) when a step failed (download blocked, shazamio missing…).
func (s *Service) RecognizeFromSource(ctx context.Context, sourceURL, workDir string) (*Track, error) {
	audio, err := s.fetchSourceAudio(ctx, sourceURL, workDir)
	if err != nil {
		return nil, fmt.Errorf("fetch source audio: %w", err)
	}
	snippet := filepath.Join(workDir, "snippet.wav")
	if err := extractSnippet(ctx, audio, snippet); err != nil {
		return nil, fmt.Errorf("extract snippet: %w", err)
	}
	return s.recognizeFile(ctx, snippet)
}

// fetchSourceAudio pulls just the audio track of url into workDir as "src.<ext>".
func (s *Service) fetchSourceAudio(ctx context.Context, url, workDir string) (string, error) {
	out := filepath.Join(workDir, "src.%(ext)s")
	args := []string{
		"--no-warnings", "--no-part", "--no-playlist",
		"--socket-timeout", "30",
		"--retries", "2", "--fragment-retries", "2",
		"-f", "bestaudio/best",
		"--user-agent", s.ua(),
	}
	if t := strings.TrimSpace(s.Impersonate); t != "" {
		args = append(args, "--impersonate", t)
	}
	args = append(args, s.potArgs(url)...)
	args = append(args, "-o", out, "--", url)

	res, err := execx.Run(ctx, s.ytdlp(), args...)
	path := firstFileWithPrefix(workDir, "src.")
	if path == "" {
		if err != nil {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(res.Output))
		}
		return "", fmt.Errorf("yt-dlp produced no audio")
	}
	return path, nil
}

// extractSnippet writes ~24s of mono 16 kHz PCM from the start of in — plenty
// for a Shazam match, small and fast to fingerprint. ffmpeg reads any container
// (bare audio or muxed video); -t before -i caps decoding to the first 24s.
func extractSnippet(ctx context.Context, in, out string) error {
	res, err := execx.Run(ctx, "ffmpeg",
		"-y", "-hide_banner", "-loglevel", "error",
		"-t", "24", "-i", in,
		"-vn", "-ac", "1", "-ar", "16000", out,
	)
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(res.Output))
	}
	if st, e := os.Stat(out); e != nil || st.Size() == 0 {
		return fmt.Errorf("empty snippet")
	}
	return nil
}

// shazamPy recognizes a local audio file with shazamio and prints one of:
//
//	MATCH\t<title>\t<artist>
//	NO_MATCH
//	IMPORT_ERROR:<repr>       (shazamio not importable)
//	RECOGNIZE_ERROR:<detail>  (shazamio ran but failed)
//
// The recognize call is tried several ways because the API changed across
// shazamio versions (recognize(path)/recognize(bytes)/recognize_song(path)).
const shazamPy = `
import sys, asyncio

async def _run(path):
    try:
        from shazamio import Shazam
    except Exception as e:
        print("IMPORT_ERROR:" + repr(e))
        return
    shazam = Shazam()
    out = None
    errors = []
    data = None
    attempts = []
    if hasattr(shazam, "recognize"):
        attempts.append(("recognize", "path"))
        attempts.append(("recognize", "bytes"))
    if hasattr(shazam, "recognize_song"):
        attempts.append(("recognize_song", "path"))
    for name, kind in attempts:
        fn = getattr(shazam, name)
        try:
            if kind == "bytes":
                if data is None:
                    with open(path, "rb") as f:
                        data = f.read()
                out = await fn(data)
            else:
                out = await fn(path)
            break
        except Exception as e:
            errors.append(name + "/" + kind + ":" + repr(e))
            out = None
    if out is None:
        print("RECOGNIZE_ERROR:" + " | ".join(errors) if errors else "RECOGNIZE_ERROR:no method")
        return
    track = (out or {}).get("track") or {}
    title = (track.get("title") or "").strip()
    artist = (track.get("subtitle") or "").strip()
    if not title and not artist:
        print("NO_MATCH")
        return
    print("MATCH\t" + title + "\t" + artist)

def main():
    if len(sys.argv) < 2:
        print("RECOGNIZE_ERROR:no input")
        return
    try:
        asyncio.run(_run(sys.argv[1]))
    except Exception as e:
        print("RECOGNIZE_ERROR:" + repr(e))

main()
`

// recognizeFile runs shazamio over file across candidate interpreters, stopping
// at the first one that actually has the module (its result is authoritative).
func (s *Service) recognizeFile(ctx context.Context, file string) (*Track, error) {
	pys := s.resolvePythons()
	if len(pys) == 0 {
		return nil, fmt.Errorf("no python interpreter available for shazamio")
	}

	var lastOut string
	var lastErr error
	for _, py := range pys {
		res, err := execx.Run(ctx, py, "-c", shazamPy, file)
		out := strings.TrimSpace(res.Output)
		lastOut, lastErr = out, err
		if moduleMissing(out) {
			continue // this interpreter lacks shazamio; try the next
		}
		// Authoritative interpreter (has shazamio): trust its output.
		if track, matched := parseShazam(out); matched {
			return track, nil
		}
		if strings.Contains(out, "NO_MATCH") {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("shazam failed: %v: %s", err, out)
		}
		return nil, fmt.Errorf("shazam: unexpected output: %s", out)
	}
	if moduleMissing(lastOut) {
		return nil, fmt.Errorf("shazamio not installed: %s", lastOut)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("shazam failed: %v: %s", lastErr, lastOut)
	}
	return nil, fmt.Errorf("shazam produced no output")
}

func (s *Service) resolvePythons() []string {
	cands := s.Pythons
	if len(cands) == 0 {
		cands = []string{
			// Docker image venv (Render/Railway) where shazamio is installed.
			"/opt/yt/bin/python3", "/opt/yt/bin/python",
			"/usr/bin/python3", "/usr/local/bin/python3",
			"python3", "python",
		}
	}
	var out []string
	for _, c := range cands {
		if p, err := exec.LookPath(c); err == nil && p != "" {
			out = append(out, c)
		}
	}
	return out
}

func parseShazam(out string) (*Track, bool) {
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimRight(ln, "\r")
		if !strings.HasPrefix(ln, "MATCH\t") {
			continue
		}
		parts := strings.SplitN(ln, "\t", 3)
		t := &Track{}
		if len(parts) >= 2 {
			t.Title = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			t.Artist = strings.TrimSpace(parts[2])
		}
		if t.Title == "" && t.Artist == "" {
			return nil, false
		}
		return t, true
	}
	return nil, false
}

func moduleMissing(out string) bool {
	return strings.Contains(out, "No module named 'shazamio'") ||
		(strings.Contains(out, "IMPORT_ERROR:") && strings.Contains(out, "ModuleNotFound"))
}

/* ================= SEARCH ================= */

// Search queries YouTube (ytN results) and SoundCloud (scN results) for query
// and returns the merged list (YouTube first). Errors from either source are
// swallowed: a partial list is more useful than none.
func (s *Service) Search(ctx context.Context, query string, ytN, scN int) []Result {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	var results []Result
	if ytN > 0 {
		results = append(results, s.searchOne(ctx, fmt.Sprintf("ytsearch%d:%s", ytN, query), "youtube")...)
	}
	if scN > 0 {
		results = append(results, s.searchOne(ctx, fmt.Sprintf("scsearch%d:%s", scN, query), "soundcloud")...)
	}
	return results
}

type flatEntry struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	URL      string  `json:"url"`
	Uploader string  `json:"uploader"`
	Channel  string  `json:"channel"`
	Duration float64 `json:"duration"`
}

func (e flatEntry) toResult(source string) Result {
	up := e.Uploader
	if up == "" {
		up = e.Channel
	}
	url := strings.TrimSpace(e.URL)
	if source == "youtube" && e.ID != "" {
		// Flat YouTube entries may give a bare id or a watch URL; normalize.
		url = "https://www.youtube.com/watch?v=" + e.ID
	}
	return Result{
		Source:   source,
		URL:      url,
		Title:    strings.TrimSpace(e.Title),
		Uploader: strings.TrimSpace(up),
		Duration: int(e.Duration + 0.5),
	}
}

func (s *Service) searchOne(ctx context.Context, spec, source string) []Result {
	args := []string{
		"--no-warnings", "--flat-playlist", "--dump-json",
		"--socket-timeout", "20",
		"--user-agent", s.ua(),
	}
	if t := strings.TrimSpace(s.Impersonate); t != "" {
		args = append(args, "--impersonate", t)
	}
	args = append(args, s.potArgs(spec)...)
	args = append(args, "--", spec)

	// Ignore the error: yt-dlp may exit non-zero yet still have emitted valid
	// JSON lines for the entries it did resolve.
	res, _ := execx.Run(ctx, s.ytdlp(), args...)

	var out []Result
	for _, line := range strings.Split(res.Output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var e flatEntry
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		r := e.toResult(source)
		if r.URL == "" || r.Title == "" {
			continue
		}
		out = append(out, r)
	}
	return out
}

/* ================= DOWNLOAD ================= */

// DownloadAudio downloads r as an mp3 into workDir and returns its path plus the
// metadata to attach to the Telegram audio message.
func (s *Service) DownloadAudio(ctx context.Context, r Result, workDir string) (string, AudioMeta, error) {
	out := filepath.Join(workDir, "audio.%(ext)s")
	args := []string{
		"--no-warnings", "--no-part", "--no-playlist",
		"--socket-timeout", "30",
		"--retries", "2", "--fragment-retries", "2",
		"-f", "bestaudio/best",
		"-x", "--audio-format", "mp3", "--audio-quality", "2",
		"--add-metadata",
		// Stay under the Telegram bot upload limit (50 MB); songs are far smaller.
		"--max-filesize", "49M",
		"--user-agent", s.ua(),
	}
	if t := strings.TrimSpace(s.Impersonate); t != "" {
		args = append(args, "--impersonate", t)
	}
	args = append(args, s.potArgs(r.URL)...)
	args = append(args, "-o", out, "--", r.URL)

	res, err := execx.Run(ctx, s.ytdlp(), args...)
	// After -x the extracted file is "audio.mp3"; the pre-extraction file is
	// removed by yt-dlp, so a directory scan is the reliable way to find it.
	path := firstFileWithExt(workDir, ".mp3")
	if path == "" {
		if err != nil {
			return "", AudioMeta{}, fmt.Errorf("%w: %s", err, strings.TrimSpace(res.Output))
		}
		return "", AudioMeta{}, fmt.Errorf("no audio produced")
	}
	meta := AudioMeta{Title: r.Title, Performer: r.Uploader, Duration: r.Duration}
	return path, meta, nil
}

/* ================= HELPERS ================= */

func firstFileWithPrefix(dir, prefix string) string {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

func firstFileWithExt(dir, ext string) string {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ext) {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}
