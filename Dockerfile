# ============================
# 🏗️ STAGE 1 — Build Go binary
# ============================
FROM golang:1.24.4 AS builder

WORKDIR /app

# Install build dependencies
RUN apt-get update && apt-get install -y --no-install-recommends build-essential && \
    rm -rf /var/lib/apt/lists/*

# Download Go modules
COPY go.mod go.sum ./
RUN go mod download

# Copy app source
COPY . .

# Build a static, portable Go binary (no glibc/runtime linkage surprises)
RUN CGO_ENABLED=0 GOOS=linux go build -o downloader-bot .

# ==============================
# 🎫 STAGE 2 — bgutil PO-token provider (prebuilt: node runtime + built server)
# ==============================
# Bundled so YouTube's "confirm you're not a bot" gate can be cleared from a
# datacenter IP for FREE (no cookies, no proxies). This image is Debian bookworm
# + glibc 2.36 — identical to the final image — so its node binary runs as-is, and
# canvas's native libraries are vendored inside node_modules (no extra apt deps).
# Started alongside the bot by entrypoint.sh on localhost:4416.
# Pinned to the same version as the pip plugin below — the provider docs say
# server and plugin versions must match. Bump BOTH together.
FROM brainicism/bgutil-ytdlp-pot-provider:1.3.2 AS potserver

# ==============================
# 🚀 STAGE 3 — Final lightweight image
# ==============================
FROM debian:bookworm-slim

# Install runtime dependencies. libatomic1 + libstdc++6 are needed by the bundled
# node binary copied from the POT-provider stage.
RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        ffmpeg \
        python3-full \
        python3-pip \
        ca-certificates \
        curl \
        wget \
        git \
        libatomic1 \
        libstdc++6 && \
    apt-get clean && rm -rf /var/lib/apt/lists/*

# ✅ Install yt-dlp + instaloader (Instagram photos) + shazamio in an isolated venv.
# gallery-dl is intentionally NOT installed — it login-redirects on these
# platforms and was causing media download errors; the bot never invokes it.
# curl_cffi enables yt-dlp's browser impersonation (--impersonate), which lets us
# fetch public media from this datacenter IP without cookies by presenting a real
# browser TLS fingerprint. Without it yt-dlp still runs, just without impersonation.
#
# shazamio powers the "download the song" (Shazam) button: the Go bot extracts a
# short audio snippet with ffmpeg (installed above) and calls this venv's Python
# to identify the track. It's an unofficial Shazam client — no API key needed.
#
# instaloader is pinned to the hyperplural fork (PR #2706, commit b1d2333): around
# June 2026 Instagram deprecated the GraphQL doc_id the released instaloader (<=4.15.2)
# used, so anonymous photo/carousel fetches started 403-ing ("Fetching Post metadata
# failed"). The fork switches to the new PolarisPostRootQuery endpoint + CSRF token,
# restoring anonymous IG image downloads. Revert to plain "instaloader" once upstream
# merges & releases the fix. (git is already installed above for the git+ install.)
# bgutil-ytdlp-pot-provider is the yt-dlp PLUGIN side of the PO-token flow: it
# makes yt-dlp fetch a token from the provider server (STAGE 2, started by
# entrypoint.sh) to clear YouTube's bot-check. Installed into the same venv as
# yt-dlp so yt-dlp auto-discovers it.
# yt-dlp is PINNED to the latest stable release (2026.08.19 as of 2026-08-29) so
# every deploy gets a known-good, current version instead of whatever pip had
# cached or an outdated OS package. Bump the pin when upgrading (YouTube
# extraction breaks fast on stale versions). bgutil plugin is pinned to match
# the potserver image above (STAGE 2) — bump both together.
RUN python3 -m venv /opt/yt && \
    /opt/yt/bin/pip install --no-cache-dir \
        "yt-dlp==2026.08.19" \
        "bgutil-ytdlp-pot-provider==1.3.2" \
        curl_cffi shazamio \
        "git+https://github.com/hyperplural/instaloader.git@b1d233362e335cbbccba5c5e4b614a1032764118" && \
    ln -s /opt/yt/bin/yt-dlp /usr/local/bin/yt-dlp && \
    ln -s /opt/yt/bin/instaloader /usr/local/bin/instaloader

# bgutil PO-token provider server: the node runtime + the built server. Its
# native deps (canvas) are self-vendored inside node_modules, so nothing else is
# needed. entrypoint.sh launches it on localhost:4416 alongside the bot.
COPY --from=potserver /usr/local/bin/node /usr/local/bin/node
COPY --from=potserver /app /opt/bgutil

# Create app directory
WORKDIR /app

# Copy Go binary + entrypoint
COPY --from=builder /app/downloader-bot .
COPY entrypoint.sh /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh && mkdir -p downloads

# Environment variables
ENV PORT=10000
EXPOSE 10000

# Health check
HEALTHCHECK CMD curl -f http://localhost:${PORT}/health || exit 1

# Start the PO-token provider, then exec the bot.
CMD ["/app/entrypoint.sh"]
