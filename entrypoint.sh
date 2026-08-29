#!/bin/sh
# Container entrypoint: start the bgutil PO-token provider in the background, then
# hand off to the bot.
#
# The provider (localhost:4416) is what lets yt-dlp clear YouTube's "confirm
# you're not a bot" gate from a flagged datacenter IP, for free — no cookies, no
# proxies. yt-dlp's bgutil plugin (installed in the venv) auto-discovers it on the
# default port, so no extra yt-dlp flags are needed.
#
# It's best-effort: if node/the server fails to start, the bot still runs — every
# other platform (Instagram, TikTok, X, Facebook, Pinterest) works without it.
# Only YouTube depends on it — including the music/Shazam feature's YouTube
# search + mp3 downloads, which pin this provider via POT_PROVIDER_URL
# (default http://127.0.0.1:4416); SoundCloud results still work without it.
if [ -f /opt/bgutil/build/main.js ]; then
  echo "[entrypoint] starting bgutil PO-token provider on :4416"
  /usr/local/bin/node /opt/bgutil/build/main.js >/tmp/bgutil.log 2>&1 &
else
  echo "[entrypoint] bgutil provider not found; YouTube may be blocked from this IP"
fi

exec /app/downloader-bot
