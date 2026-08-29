// Package health verifies the downloader's runtime dependencies at startup:
// yt-dlp presence + version, ffmpeg, the bgutil PO-token plugin + provider
// server, and temp-dir writability. Results are logged internally only (never
// sent to Telegram users) and contain no tokens or credentials.
package health

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Report struct {
	YtDlpInstalled bool
	YtDlpVersion   string
	YtDlpPath      string

	FFmpegInstalled bool
	FFmpegVersion   string

	// POTPluginInstalled: the bgutil yt-dlp plugin is importable by the yt-dlp
	// we invoke (checked via its venv's pip / plugin directory).
	POTPluginInstalled bool
	POTPluginVersion   string
	// POTServerUp: the provider server answered GET /ping.
	POTServerUp      bool
	POTServerVersion string

	// NodeAvailable is informational: the Docker image bundles its own node for
	// the provider, so a missing node on PATH is not necessarily a problem.
	NodeAvailable bool

	TempDirWritable bool

	// Ready: the minimum needed to serve downloads at all.
	Ready bool
}

// CheckDownloaderHealth probes every runtime dependency. ytdlpCmd is the
// yt-dlp executable name/path, potBaseURL the provider server base URL
// (e.g. http://127.0.0.1:4416), tmpRoot the downloads/temp root directory.
func CheckDownloaderHealth(ctx context.Context, ytdlpCmd, potBaseURL, tmpRoot string) Report {
	var r Report

	if ytdlpCmd == "" {
		ytdlpCmd = "yt-dlp"
	}

	// yt-dlp
	if p, err := exec.LookPath(ytdlpCmd); err == nil {
		r.YtDlpInstalled = true
		r.YtDlpPath = p
		r.YtDlpVersion = runFirstLine(ctx, 15*time.Second, ytdlpCmd, "--version")
	}

	// ffmpeg
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		r.FFmpegInstalled = true
		if line := runFirstLine(ctx, 10*time.Second, "ffmpeg", "-version"); line != "" {
			r.FFmpegVersion = strings.TrimPrefix(line, "ffmpeg version ")
			if i := strings.Index(r.FFmpegVersion, " "); i > 0 {
				r.FFmpegVersion = r.FFmpegVersion[:i]
			}
		}
	}

	// bgutil PO-token plugin, checked against the venv the yt-dlp binary lives
	// in ("yt-dlp -v --version" prints no plugin info, so the CLI can't tell us).
	if r.YtDlpInstalled {
		r.POTPluginInstalled, r.POTPluginVersion = potPluginInstalled(ctx, r.YtDlpPath)
	}

	// bgutil PO-token provider server (GET /ping -> {"version": ..., "server_uptime": ...})
	if potBaseURL != "" {
		r.POTServerUp, r.POTServerVersion = potServerPing(ctx, potBaseURL)
	}

	// node (informational; the provider server bundles its own runtime in Docker)
	if _, err := exec.LookPath("node"); err == nil {
		r.NodeAvailable = true
	}

	// temp dir writable
	r.TempDirWritable = tempWritable(tmpRoot)

	r.Ready = r.YtDlpInstalled && r.TempDirWritable
	return r
}

// LogLines renders the report as structured, credential-free log lines.
func (r Report) LogLines() []string {
	yn := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	lines := []string{
		fmt.Sprintf("[health] yt-dlp installed=%s version=%s path=%s", yn(r.YtDlpInstalled), orDash(r.YtDlpVersion), orDash(r.YtDlpPath)),
		fmt.Sprintf("[health] ffmpeg installed=%s version=%s", yn(r.FFmpegInstalled), orDash(r.FFmpegVersion)),
		fmt.Sprintf("[health] pot_plugin installed=%s version=%s", yn(r.POTPluginInstalled), orDash(r.POTPluginVersion)),
		fmt.Sprintf("[health] pot_server up=%s version=%s", yn(r.POTServerUp), orDash(r.POTServerVersion)),
		fmt.Sprintf("[health] node available=%s (informational; docker bundles its own)", yn(r.NodeAvailable)),
		fmt.Sprintf("[health] temp_dir writable=%s", yn(r.TempDirWritable)),
		fmt.Sprintf("[health] downloader ready=%s", yn(r.Ready)),
	}
	return lines
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// runFirstLine runs a command with a timeout and returns the first output line.
func runFirstLine(ctx context.Context, timeout time.Duration, name string, args ...string) string {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(cctx, name, args...).CombinedOutput()
	if err != nil && len(out) == 0 {
		return ""
	}
	line := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	return strings.TrimSpace(line)
}

// potPluginInstalled reports whether the bgutil yt-dlp plugin package is
// installed next to the given yt-dlp binary (same venv), plus its version.
func potPluginInstalled(ctx context.Context, ytdlpPath string) (bool, string) {
	resolved, err := filepath.EvalSymlinks(ytdlpPath)
	if err != nil {
		resolved = ytdlpPath
	}
	binDir := filepath.Dir(resolved)

	// Preferred: ask the venv's pip (authoritative for that interpreter).
	pip := filepath.Join(binDir, "pip")
	if _, err := os.Stat(pip); err == nil {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(cctx, pip, "show", "bgutil-ytdlp-pot-provider").CombinedOutput()
		if err == nil {
			for _, ln := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(ln, "Version:") {
					return true, strings.TrimSpace(strings.TrimPrefix(ln, "Version:"))
				}
			}
			return true, ""
		}
	}

	// Fallback: look for the plugin module in the venv's site-packages.
	venvRoot := filepath.Dir(binDir)
	pattern := filepath.Join(venvRoot, "lib", "python*", "site-packages", "yt_dlp_plugins", "extractor", "getpot_bgutil*")
	if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
		return true, ""
	}
	return false, ""
}

// potServerPing hits the provider's /ping endpoint (3s budget).
func potServerPing(ctx context.Context, baseURL string) (bool, string) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/ping", nil)
	if err != nil {
		return false, ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var pong struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(body, &pong)
	return true, pong.Version
}

// tempWritable verifies the temp/downloads root exists and accepts writes.
func tempWritable(root string) bool {
	if root == "" {
		root = "downloads"
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return false
	}
	probe := filepath.Join(root, ".health_probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return false
	}
	_ = os.Remove(probe)
	return true
}
