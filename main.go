
package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/joho/godotenv"

	"telegram_bot_downloader/internal/cache"
	"telegram_bot_downloader/internal/dlerr"
	"telegram_bot_downloader/internal/downloader"
	"telegram_bot_downloader/internal/fidcache"
	"telegram_bot_downloader/internal/health"
	"telegram_bot_downloader/internal/music"
	"telegram_bot_downloader/internal/platforms"
	"telegram_bot_downloader/internal/tokenstore"
	"telegram_bot_downloader/internal/urlx"
	"telegram_bot_downloader/internal/worker"
)

/* ================= CONFIG ================= */

const (
	downloadsDir = "downloads"
)

// Tune based on your CPU + bandwidth. 8 is a good default on most servers.
const maxConcurrentDownloads = 8

var linkURLRe = regexp.MustCompile(`https?://\S+`)

// fidCache maps a link to the Telegram file_id(s) of media already uploaded for
// it. Repeat requests re-send by file_id (instant, no download/upload) and keep
// nothing on disk.
var fidCache = fidcache.New(5000)

/* ================= SHAZAM / MUSIC ================= */

// musicSvc identifies the song inside a video (shazamio) and searches/downloads
// matching audio (yt-dlp: YouTube + SoundCloud). Built in main().
var musicSvc *music.Service

// callbackTokens backs the inline buttons: callback_data is capped at 64 bytes,
// so we store the real state (source URL, or a list of search results) here and
// put only a short token in the button. Entries expire after 30 minutes.
var callbackTokens = tokenstore.New(20000, 30*time.Minute)

// audioFidCache re-sends an already-uploaded track by Telegram file_id, keyed by
// the chosen result's URL — picking the same song twice is then instant.
var audioFidCache = fidcache.New(5000)

// musicSem bounds concurrent recognition/audio jobs so a burst of button taps
// can't exhaust CPU/network the way unbounded yt-dlp+ffmpeg spawns would.
var musicSem = worker.NewSemaphore(4)

// songState is the callback state behind a "download the song" button.
type songState struct{ url string }

// pickState is the callback state behind a results list: the recognized label
// plus the searchable/downloadable matches, indexed by button.
type pickState struct {
	label   string
	results []music.Result
}

/* ================= MAIN ================= */

func main() {
	_ = godotenv.Load()

	token := os.Getenv("BOT_TOKEN")
	if token == "" {
		log.Fatal("BOT_TOKEN missing")
	}

	// Optional Netscape cookies (see yt-dlp --cookies). Base64 writes the file at startup.
	ensureCookiesFileFromEnv("INSTAGRAM_COOKIES_B64", "instagram.txt")
	ensureCookiesFileFromEnv("TWITTER_COOKIES_B64", "twitter.txt")
	ensureCookiesFileFromEnv("FACEBOOK_COOKIES_B64", "facebook.txt")
	ensureCookiesFileFromEnv("PINTEREST_COOKIES_B64", "pinterest.txt")

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// Startup diagnostics: yt-dlp presence + version, ffmpeg, PO-token plugin +
	// provider server, temp dir. Internal logs only; contains no credentials.
	// The bot keeps running in degraded mode when something is missing (e.g.
	// Instagram's native engines work without yt-dlp), but it is loud about it.
	rep := health.CheckDownloaderHealth(context.Background(), "yt-dlp", platforms.PotProviderURL(), downloadsDir)
	for _, line := range rep.LogLines() {
		log.Print(line)
	}
	if !rep.YtDlpInstalled {
		log.Print("[health] ERROR: yt-dlp not found — most downloads will fail")
	}
	if !rep.FFmpegInstalled {
		log.Print("[health] ERROR: ffmpeg not found — merges, YouTube mp4 normalization and audio extraction will fail")
	}
	if !rep.POTServerUp {
		log.Print("[health] WARN: bgutil PO-token provider not reachable — YouTube may hit bot-check from datacenter IPs")
	}
	if !rep.TempDirWritable {
		log.Fatal("[health] FATAL: downloads/temp directory is not writable")
	}

	dl := &downloader.PipelineDownloader{
		Detector: downloader.YtDlpDetector{Cmd: "yt-dlp"},
		Registry: platforms.DefaultRegistry(),
		// Cache disabled (Root left empty): media is deleted right after it is
		// sent, so nothing is kept on disk. (Enable via CacheRootDefault() if
		// instant re-sends of identical links ever become worth the disk.)
		Cache:         cache.FileCache{Root: ""},
		Semaphore:     worker.NewSemaphore(maxConcurrentDownloads),
		DownloadsRoot: downloadsDir,
	}
	if err := dl.EnsureDirs(); err != nil {
		log.Fatal(err)
	}

	// Music/Shazam service shares yt-dlp's browser impersonation (same anti-block
	// posture as the download engine) so audio fetches from a datacenter IP work.
	// Its YouTube searches/downloads are pinned to the bgutil PO-token provider
	// (started by entrypoint.sh in the container); POT_PROVIDER_URL overrides the
	// address, e.g. to point at a provider running on another host.
	musicSvc = &music.Service{
		YtDlp:          "yt-dlp",
		Impersonate:    platforms.DetectImpersonateTarget("yt-dlp"),
		PotProviderURL: platforms.PotProviderURL(),
	}
	// SHAZAM_PYTHON lets a deployment / local dev point recognition at a specific
	// Python that has shazamio (mirrors INSTALOADER_PYTHON). Empty => the service's
	// built-in candidate list, which includes the Docker image's /opt/yt venv.
	if sp := strings.TrimSpace(os.Getenv("SHAZAM_PYTHON")); sp != "" {
		musicSvc.Pythons = []string{sp}
	}

	// Optional TTL cleanup for old job folders (best-effort).
	_ = worker.StartTTLReaper(downloadsDir, "job_", 2*time.Hour, 30*time.Minute)

	bot, err := tgbotapi.NewBotAPI(token)
	if err != nil {
		log.Fatal(err)
	}
	bot.Debug = false

	// Ensure long-polling works even if a webhook was previously set.
	_, _ = bot.Request(tgbotapi.DeleteWebhookConfig{DropPendingUpdates: true})

	log.Printf("Bot started: @%s", bot.Self.UserName)

	// Warm the Instagram native extractor (CSRF token + connection pool) so the
	// first reel/photo request is already on the fast path.
	go platforms.WarmInstagram()

	// Health check (Render / Railway)
	go func() {
		http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("OK"))
		})
		if err := http.ListenAndServe(":"+port, nil); err != nil {
			log.Printf("health server stopped: %v", err)
		}
	}()

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	for update := range bot.GetUpdatesChan(u) {
		switch {
		case update.Message != nil:
			log.Printf("[update] chat_id=%d from=%s text=%q", update.Message.Chat.ID, update.Message.From.UserName, update.Message.Text)
			go handleMessage(bot, dl, update.Message)
		case update.CallbackQuery != nil:
			log.Printf("[update] callback data=%q", update.CallbackQuery.Data)
			go handleCallback(bot, update.CallbackQuery)
		default:
			log.Printf("[update] non-message update received")
		}
	}
}

func ensureCookiesFileFromEnv(envVar string, targetPath string) {
	// Strip ALL whitespace/newlines so wrapped base64 (e.g. `base64` without -w0)
	// still decodes.
	b64 := strings.Join(strings.Fields(os.Getenv(envVar)), "")
	if b64 == "" {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		log.Printf("cookies env decode failed (%s): %v", envVar, err)
		return
	}
	// Normalize CRLF -> LF; yt-dlp rejects Windows line endings in cookie files on Linux.
	raw = []byte(strings.ReplaceAll(string(raw), "\r\n", "\n"))
	if err := os.WriteFile(targetPath, raw, 0600); err != nil {
		log.Printf("cookies write failed (%s -> %s): %v", envVar, targetPath, err)
		return
	}
	log.Printf("cookies file written: %s (%d bytes)", targetPath, len(raw))
}

/* ================= MESSAGE HANDLER ================= */

func handleMessage(bot *tgbotapi.BotAPI, dl *downloader.PipelineDownloader, msg *tgbotapi.Message) {
	chatID := msg.Chat.ID
	text := strings.TrimSpace(msg.Text)

	if text == "/start" {
		if _, err := bot.Send(tgbotapi.NewMessage(
			chatID,
			"👋 Salom!\n\nInstagram, TikTok, X, Facebook yoki Pinterest link yuboring.\nVideo va rasmlarni **eng mos va ochiladigan formatda** yuklab beraman 🚀",
		)); err != nil {
			log.Printf("[send] chat_id=%d err=%v", chatID, err)
		}
		return
	}

	links := extractLinks(text)
	if len(links) == 0 {
		return
	}

	for _, link := range links {
		// YouTube is now supported (re-enabled via the bundled bgutil PO-token
		// provider; see the Dockerfile). It flows through the same pipeline as every
		// other platform — the engine's isYT branch handles Telegram-playable format.
		key := cacheKeyForURL(link)

		// Fast path: this link was uploaded before -> re-send by Telegram file_id.
		// No download, no re-upload, no loading message => ~1s, and nothing on disk.
		if items, ok := fidCache.Get(key); ok {
			if sendCachedAll(bot, chatID, items, msg.MessageID, link) {
				log.Printf("[cache] file_id hit url=%q files=%d", link, len(items))
				continue
			}
			fidCache.Delete(key) // stale file_id(s) -> fall through to a fresh fetch
		}

		// Cold path: show a loading indicator, but send it CONCURRENTLY so the
		// download starts immediately instead of blocking on the Telegram round-trip.
		loading := startLoading(bot, chatID)

		// Heuristic platform/type avoids an expensive yt-dlp --dump-json probe.
		info := heuristicInfo(link)

		jobID, jobDir, jerr := downloader.NewJobDir(downloadsDir)
		if jerr != nil {
			bot.Send(tgbotapi.NewMessage(chatID, "❌ Yuklab bo‘lmadi"))
			loading.delete(bot, chatID)
			continue
		}
		// Overall job timeout for yt-dlp / instaloader.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		ctx = downloader.ContextWithJobLogger(ctx, func(format string, args ...any) {
			log.Printf("["+jobID+"] "+format, args...)
		})

		start := time.Now()
		res, derr := dl.DownloadWithInfo(ctx, link, jobDir, info)
		log.Printf("[%s] download_time=%s", jobID, time.Since(start).Truncate(10*time.Millisecond))
		cancel()

		if derr != nil || res == nil || len(res.Files) == 0 {
			if derr != nil {
				log.Printf("[%s] download_failed url=%q err=%v", jobID, link, derr)
			} else {
				log.Printf("[%s] download_failed url=%q (empty result)", jobID, link)
			}
			bot.Send(tgbotapi.NewMessage(chatID, userMessageForError(derr)))
			_ = os.RemoveAll(jobDir)
			loading.delete(bot, chatID)
			continue
		}

		sendStart := time.Now()
		var captured []fidcache.Item
		for _, f := range res.Files {
			if kind, fid := sendMedia(bot, chatID, f, msg.MessageID, link); fid != "" {
				captured = append(captured, fidcache.Item{Kind: kind, FileID: fid})
			}
		}
		log.Printf("[%s] send_time=%s files=%d", jobID, time.Since(sendStart).Truncate(10*time.Millisecond), len(res.Files))

		// Cache the file_ids so the next request for this link is instant.
		fidCache.Put(key, captured)

		// Free disk immediately: media is sent, nothing is kept on disk.
		_ = os.RemoveAll(jobDir)
		loading.delete(bot, chatID)
	}
}

// userMessageForError maps a normalized failure onto a short, friendly Telegram
// message. Raw yt-dlp output and stack traces are NEVER sent to users — the
// full error stays in the server logs only.
func userMessageForError(err error) string {
	if err == nil {
		return "❌ Yuklab bo‘lmadi"
	}
	// Legacy sentinels from the detector path.
	if err == downloader.ErrPrivate {
		return "🔒 Bu kontent private (login kerak bo‘lishi mumkin)."
	}
	if err == downloader.ErrNotFound {
		return "❌ Kontent topilmadi yoki o‘chirib yuborilgan."
	}
	switch dlerr.CodeOf(err) {
	case dlerr.CodeBotCheckRequired, dlerr.CodeIPRestricted, dlerr.CodePOTokenFailed:
		// Distinct codes internally (logs), one honest message externally:
		// the platform is blocking this server right now.
		return "🤖 Platforma bu serverdan yuklashni vaqtincha cheklab qo‘ydi. Birozdan so‘ng qayta urinib ko‘ring."
	case dlerr.CodePrivateMedia:
		return "🔒 Bu kontent private (login kerak bo‘lishi mumkin)."
	case dlerr.CodeAuthRequired:
		return "🔞 Bu kontent login yoki yosh tasdiqlashni talab qiladi — yuklab bo‘lmaydi."
	case dlerr.CodeGeoRestricted:
		return "🌍 Bu kontent sizning hududingizda mavjud emas."
	case dlerr.CodeMediaUnavailable:
		return "❌ Kontent topilmadi yoki o‘chirib yuborilgan."
	case dlerr.CodeFileTooLarge:
		return "📦 Fayl juda katta — bot 50MB gacha yuklab bera oladi."
	case dlerr.CodeRateLimited:
		return "⏳ Juda ko‘p so‘rov bo‘ldi. Birozdan so‘ng qayta urinib ko‘ring."
	case dlerr.CodeNetworkError:
		return "🌐 Tarmoq xatosi yuz berdi. Qayta urinib ko‘ring."
	case dlerr.CodeUnsupported:
		return "❌ Bu havola qo‘llab-quvvatlanmaydi."
	case dlerr.CodeFFmpegMissing:
		return "❌ Serverda texnik nosozlik. Keyinroq urinib ko‘ring."
	}
	return "❌ Yuklab bo‘lmadi"
}

func heuristicInfo(rawURL string) *downloader.MediaInfo {
	u := strings.ToLower(rawURL)
	plat := urlx.PlatformFromURL(u)
	typ := "unknown"
	// Instagram has clear URL shapes.
	if plat == "instagram" {
		switch {
		case strings.Contains(u, "/reel/") || strings.Contains(u, "/tv/"):
			typ = "video"
		case strings.Contains(u, "/p/"):
			// A /p/ post can be a single photo, a multi-item carousel, or a video;
			// "carousel" routes it through the permissive all-items image path.
			typ = "carousel"
		}
	}
	if plat == "facebook" {
		// Tag the type so yt-dlp picks a video vs. permissive (photo) format pass;
		// Facebook runs on yt-dlp only (no gallery-dl).
		videoish := strings.Contains(u, "fb.watch") ||
			strings.Contains(u, "/reel") ||
			strings.Contains(u, "/videos/") ||
			strings.Contains(u, "video.php") ||
			(strings.Contains(u, "facebook.com/watch") && strings.Contains(u, "v="))
		if videoish {
			typ = "video"
		} else {
			typ = "carousel"
		}
	}
	return &downloader.MediaInfo{Platform: plat, Type: typ}
}

/* ================= LINK PARSER ================= */

func extractLinks(text string) []string {
	raw := linkURLRe.FindAllString(text, -1)

	var links []string
	for _, u := range raw {
		if isSupported(u) {
			links = append(links, u)
		}
	}
	return links
}

// supportedHostSuffixes are the registrable domains the bot accepts. URLs are
// validated by parsing and matching the HOSTNAME — not a substring of the whole
// URL — so "https://evil.com/?x=instagram.com" is rejected and only http/https
// ever reaches yt-dlp. (yt-dlp itself is always invoked argv-style with the URL
// after "--", so this is validation, not shell escaping — there is no shell.)
var supportedHostSuffixes = []string{
	"instagram.com",
	"tiktok.com",
	"youtube.com", "youtu.be",
	"twitter.com", "x.com",
	"facebook.com", "fb.watch", "fb.com",
	"pin.it",
}

// pinterestHostRe covers Pinterest's regional domains (pinterest.com,
// pinterest.de, pinterest.co.uk, …) that the bot has always accepted.
var pinterestHostRe = regexp.MustCompile(`(^|\.)pinterest\.[a-z]{2,3}(\.[a-z]{2})?$`)

func isSupported(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return false
	}
	for _, s := range supportedHostSuffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return pinterestHostRe.MatchString(host)
}

// isVideoFile reports whether a downloaded file is a video (sent as a Telegram
// video with an inline player) vs an image (sent as a photo). Detected per file
// so a mixed carousel sends each item with the correct type.
func isVideoFile(file string) bool {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".mp4", ".mov", ".webm", ".mkv", ".avi", ".m4v":
		return true
	}
	return false
}

// trackingParams are share/analytics query params that don't change the media,
// so they're stripped from the cache key to maximize file_id cache hits across
// differently-shared copies of the same link.
var trackingParams = map[string]bool{
	"igsh": true, "igshid": true, "si": true, "feature": true,
	"utm_source": true, "utm_medium": true, "utm_campaign": true,
	"utm_term": true, "utm_content": true, "fbclid": true, "gclid": true,
}

// cacheKeyForURL builds the file_id cache key: the URL minus fragment and
// tracking params, lower-cased host. Essential params (e.g. YouTube's v=) stay.
func cacheKeyForURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return downloader.HashURL(downloader.NormalizeURL(raw))
	}
	q := u.Query()
	for p := range trackingParams {
		q.Del(p)
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	return downloader.HashURL(u.String())
}

/* ================= SENDER ================= */

// sendMedia uploads a downloaded file and returns the Telegram kind + file_id of
// the resulting message (empty on failure) so the link can be cached for instant
// re-sends. Videos carry the "download the song" (Shazam) button; sourceURL is
// the original link the button recognizes audio from.
func sendMedia(bot *tgbotapi.BotAPI, chatID int64, file string, replyTo int, sourceURL string) (kind, fileID string) {
	caption := "⬇️ @downloaderin123_bot"

	if isVideoFile(file) {
		v := tgbotapi.NewVideo(chatID, tgbotapi.FilePath(file))
		v.Caption = caption
		v.SupportsStreaming = true
		v.ReplyToMessageID = replyTo
		v.ReplyMarkup = songKeyboard(sourceURL)
		// Duration is intentionally not probed (no per-video ffprobe spawn) —
		// Telegram derives it from the MP4 container itself.
		m, err := bot.Send(v)
		if err != nil {
			log.Printf("[send] video chat_id=%d err=%v", chatID, err)
			return "", ""
		}
		return classifyMedia(m)
	}

	p := tgbotapi.NewPhoto(chatID, tgbotapi.FilePath(file))
	p.Caption = caption
	p.ReplyToMessageID = replyTo
	m, err := bot.Send(p)
	if err != nil {
		log.Printf("[send] photo chat_id=%d err=%v", chatID, err)
		return "", ""
	}
	return classifyMedia(m)
}

// classifyMedia extracts the kind + file_id Telegram assigned to a sent message.
func classifyMedia(m tgbotapi.Message) (kind, fileID string) {
	switch {
	case m.Video != nil:
		return "video", m.Video.FileID
	case m.Animation != nil:
		return "animation", m.Animation.FileID
	case m.Document != nil:
		return "document", m.Document.FileID
	case len(m.Photo) > 0:
		return "photo", m.Photo[len(m.Photo)-1].FileID // largest size
	}
	return "", ""
}

// sendCachedAll re-sends previously-uploaded media by file_id. Returns false only
// when nothing was sent (stale first file_id), so the caller can re-download
// without producing duplicates. sourceURL feeds the video's Shazam button.
func sendCachedAll(bot *tgbotapi.BotAPI, chatID int64, items []fidcache.Item, replyTo int, sourceURL string) bool {
	for i, it := range items {
		if err := sendByFileID(bot, chatID, it, replyTo, sourceURL); err != nil {
			log.Printf("[cache] file_id send failed (item %d): %v", i, err)
			if i == 0 {
				return false // nothing sent yet -> safe to re-download
			}
			return true // partial send already happened; don't duplicate
		}
	}
	return true
}

// sendByFileID re-sends one cached media item by its Telegram file_id. Videos
// get the Shazam button (when sourceURL is set); other kinds don't.
func sendByFileID(bot *tgbotapi.BotAPI, chatID int64, it fidcache.Item, replyTo int, sourceURL string) error {
	caption := "⬇️ @downloaderin123_bot"
	ref := tgbotapi.FileID(it.FileID)

	var c tgbotapi.Chattable
	switch it.Kind {
	case "video":
		v := tgbotapi.NewVideo(chatID, ref)
		v.Caption = caption
		v.SupportsStreaming = true
		v.ReplyToMessageID = replyTo
		if sourceURL != "" {
			v.ReplyMarkup = songKeyboard(sourceURL)
		}
		c = v
	case "animation":
		a := tgbotapi.NewAnimation(chatID, ref)
		a.Caption = caption
		a.ReplyToMessageID = replyTo
		c = a
	case "audio":
		au := tgbotapi.NewAudio(chatID, ref)
		au.Caption = caption
		au.ReplyToMessageID = replyTo
		c = au
	case "document":
		d := tgbotapi.NewDocument(chatID, ref)
		d.Caption = caption
		d.ReplyToMessageID = replyTo
		c = d
	default: // photo
		p := tgbotapi.NewPhoto(chatID, ref)
		p.Caption = caption
		p.ReplyToMessageID = replyTo
		c = p
	}
	_, err := bot.Send(c)
	return err
}

// loadingMsg is a "⏳ Yuklanmoqda..." message sent in the background so the
// download doesn't wait on the Telegram round-trip. delete() joins the send
// before removing it.
type loadingMsg struct {
	done chan struct{}
	id   int
	ok   bool
}

func startLoading(bot *tgbotapi.BotAPI, chatID int64) *loadingMsg {
	lm := &loadingMsg{done: make(chan struct{})}
	go func() {
		defer close(lm.done)
		if m, err := bot.Send(tgbotapi.NewMessage(chatID, "⏳ Yuklanmoqda...")); err == nil {
			lm.id, lm.ok = m.MessageID, true
		}
	}()
	return lm
}

// delete removes the transient loading message once it has actually been sent.
func (lm *loadingMsg) delete(bot *tgbotapi.BotAPI, chatID int64) {
	<-lm.done
	if lm.ok {
		_, _ = bot.Request(tgbotapi.DeleteMessageConfig{ChatID: chatID, MessageID: lm.id})
	}
}

/* ================= SHAZAM CALLBACKS ================= */

// songKeyboard is the single "download the song" button attached to a video. It
// mints a token that maps to the video's source URL (callback_data can't hold a
// URL directly — it's capped at 64 bytes).
func songKeyboard(sourceURL string) tgbotapi.InlineKeyboardMarkup {
	tok := callbackTokens.Put(songState{url: sourceURL})
	btn := tgbotapi.NewInlineKeyboardButtonData("🎵 Qo‘shiqni yuklab olish", "s|"+tok)
	return tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(btn))
}

// handleCallback dispatches inline-button presses. Callback data is
// "s|<token>" (recognize the song) or "p|<token>|<index>" (download a result).
func handleCallback(bot *tgbotapi.BotAPI, cq *tgbotapi.CallbackQuery) {
	if cq.Message == nil {
		return
	}
	// Stop the button's loading spinner right away; the real work runs async and
	// can exceed Telegram's callback-answer window.
	_, _ = bot.Request(tgbotapi.NewCallback(cq.ID, ""))

	data := cq.Data
	switch {
	case strings.HasPrefix(data, "s|"):
		handleSongRecognize(bot, cq, strings.TrimPrefix(data, "s|"))
	case strings.HasPrefix(data, "p|"):
		parts := strings.SplitN(strings.TrimPrefix(data, "p|"), "|", 2)
		if len(parts) == 2 {
			handlePickAudio(bot, cq, parts[0], parts[1])
		}
	}
}

// handleSongRecognize identifies the song in the video behind token, then
// searches YouTube + SoundCloud and shows the matches as numbered buttons.
func handleSongRecognize(bot *tgbotapi.BotAPI, cq *tgbotapi.CallbackQuery, token string) {
	chatID := cq.Message.Chat.ID

	v, ok := callbackTokens.Get(token)
	st, isSong := v.(songState)
	if !ok || !isSong || st.url == "" {
		sendPlain(bot, chatID, "⌛ Bu tugma eskirgan. Havolani qayta yuboring.")
		return
	}

	// Immediate feedback, then queue behind the concurrency limit.
	status := sendReply(bot, chatID, cq.Message.MessageID, "🔎 Musiqa aniqlanmoqda...")
	musicSem.Acquire()
	defer musicSem.Release()

	jobID, jobDir, err := downloader.NewJobDir(downloadsDir)
	if err != nil {
		editText(bot, chatID, status, "❌ Xatolik yuz berdi.")
		return
	}
	defer os.RemoveAll(jobDir)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	start := time.Now()
	track, rerr := musicSvc.RecognizeFromSource(ctx, st.url, jobDir)
	log.Printf("[shazam %s] recognize_time=%s err=%v", jobID, time.Since(start).Truncate(10*time.Millisecond), rerr)

	if rerr != nil {
		log.Printf("[shazam %s] recognize_failed url=%q err=%v", jobID, st.url, rerr)
		editText(bot, chatID, status, "😔 Musiqani aniqlab bo‘lmadi.")
		return
	}
	if track == nil {
		editText(bot, chatID, status, "😔 Bu videoda musiqa topilmadi.")
		return
	}

	editText(bot, chatID, status, "🎧 Topildi: "+track.Label()+"\n\n🔎 Audiolar qidirilmoqda...")

	results := capResults(musicSvc.Search(ctx, track.Query(), 6, 4), 8)
	if len(results) == 0 {
		editText(bot, chatID, status, "🎧 "+track.Label()+"\n\n😔 Yuklab olish uchun audio topilmadi.")
		return
	}

	ptok := callbackTokens.Put(pickState{label: track.Label(), results: results})
	text := "🎧 " + track.Label() + "\n\nQuyidagilardan birini tanlang:"
	editTextKb(bot, chatID, status, text, resultsKeyboard(ptok, results))
}

// handlePickAudio downloads the chosen search result as mp3 and sends it as a
// Telegram audio. token identifies the results list; idxStr the picked entry.
func handlePickAudio(bot *tgbotapi.BotAPI, cq *tgbotapi.CallbackQuery, token, idxStr string) {
	chatID := cq.Message.Chat.ID

	v, ok := callbackTokens.Get(token)
	st, isPick := v.(pickState)
	if !ok || !isPick {
		sendPlain(bot, chatID, "⌛ Ro‘yxat eskirgan. Qo‘shiqni qayta qidiring.")
		return
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 || idx >= len(st.results) {
		return
	}
	chosen := st.results[idx]

	// Instant re-send if this exact track was uploaded before.
	akey := downloader.HashURL(chosen.URL)
	if items, hit := audioFidCache.Get(akey); hit && len(items) > 0 {
		if err := sendByFileID(bot, chatID, items[0], cq.Message.MessageID, ""); err == nil {
			return
		}
		audioFidCache.Delete(akey)
	}

	status := sendReply(bot, chatID, cq.Message.MessageID, "⏳ Yuklanmoqda: "+chosen.Title)
	musicSem.Acquire()
	defer musicSem.Release()

	jobID, jobDir, jerr := downloader.NewJobDir(downloadsDir)
	if jerr != nil {
		editText(bot, chatID, status, "❌ Xatolik yuz berdi.")
		return
	}
	defer os.RemoveAll(jobDir)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	start := time.Now()
	path, meta, derr := musicSvc.DownloadAudio(ctx, chosen, jobDir)
	log.Printf("[audio %s] download_time=%s source=%s err=%v", jobID, time.Since(start).Truncate(10*time.Millisecond), chosen.Source, derr)
	if derr != nil {
		log.Printf("[audio %s] download_failed url=%q err=%v", jobID, chosen.URL, derr)
		editText(bot, chatID, status, "❌ Bu audioni yuklab bo‘lmadi. Boshqasini tanlab ko‘ring.")
		return
	}

	fid := sendAudio(bot, chatID, path, meta, cq.Message.MessageID)
	// Free disk immediately: the mp3 is uploaded, nothing is kept on disk. The
	// deferred os.RemoveAll(jobDir) is the safety net for early-return paths.
	_ = os.Remove(path)
	if fid != "" {
		audioFidCache.Put(akey, []fidcache.Item{{Kind: "audio", FileID: fid}})
	}
	// Drop the transient "downloading" line; the results list stays for more picks.
	deleteMessage(bot, chatID, status)
}

// resultsKeyboard renders the numbered, one-per-row result buttons.
func resultsKeyboard(token string, results []music.Result) tgbotapi.InlineKeyboardMarkup {
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(results))
	for i, r := range results {
		label := fmt.Sprintf("%d. %s %s", i+1, sourceIcon(r.Source), buttonLabel(r))
		btn := tgbotapi.NewInlineKeyboardButtonData(label, fmt.Sprintf("p|%s|%d", token, i))
		rows = append(rows, tgbotapi.NewInlineKeyboardRow(btn))
	}
	return tgbotapi.NewInlineKeyboardMarkup(rows...)
}

// sendAudio uploads an mp3 as a Telegram audio and returns its file_id (for the
// instant-resend cache), or "" on failure.
func sendAudio(bot *tgbotapi.BotAPI, chatID int64, file string, meta music.AudioMeta, replyTo int) string {
	a := tgbotapi.NewAudio(chatID, tgbotapi.FilePath(file))
	a.Title = meta.Title
	a.Performer = meta.Performer
	if meta.Duration > 0 {
		a.Duration = meta.Duration
	}
	a.Caption = "⬇️ @downloaderin123_bot"
	if replyTo != 0 {
		a.ReplyToMessageID = replyTo
	}
	m, err := bot.Send(a)
	if err != nil {
		log.Printf("[send] audio chat_id=%d err=%v", chatID, err)
		return ""
	}
	if m.Audio != nil {
		return m.Audio.FileID
	}
	return ""
}

/* ---- small Telegram + formatting helpers ---- */

// sendReply sends text as a reply to replyTo and returns the new message id (0
// on failure).
func sendReply(bot *tgbotapi.BotAPI, chatID int64, replyTo int, text string) int {
	m := tgbotapi.NewMessage(chatID, text)
	if replyTo != 0 {
		m.ReplyToMessageID = replyTo
	}
	sent, err := bot.Send(m)
	if err != nil {
		log.Printf("[send] status chat_id=%d err=%v", chatID, err)
		return 0
	}
	return sent.MessageID
}

func sendPlain(bot *tgbotapi.BotAPI, chatID int64, text string) {
	if _, err := bot.Send(tgbotapi.NewMessage(chatID, text)); err != nil {
		log.Printf("[send] plain chat_id=%d err=%v", chatID, err)
	}
}

// editText replaces a message's text (and clears any keyboard). Falls back to a
// fresh message when there's no message to edit.
func editText(bot *tgbotapi.BotAPI, chatID int64, msgID int, text string) {
	if msgID == 0 {
		sendPlain(bot, chatID, text)
		return
	}
	if _, err := bot.Request(tgbotapi.NewEditMessageText(chatID, msgID, text)); err != nil {
		log.Printf("[edit] chat_id=%d err=%v", chatID, err)
	}
}

// editTextKb replaces a message's text and attaches an inline keyboard.
func editTextKb(bot *tgbotapi.BotAPI, chatID int64, msgID int, text string, kb tgbotapi.InlineKeyboardMarkup) {
	if msgID == 0 {
		m := tgbotapi.NewMessage(chatID, text)
		m.ReplyMarkup = kb
		if _, err := bot.Send(m); err != nil {
			log.Printf("[send] kb chat_id=%d err=%v", chatID, err)
		}
		return
	}
	if _, err := bot.Request(tgbotapi.NewEditMessageTextAndMarkup(chatID, msgID, text, kb)); err != nil {
		log.Printf("[edit] chat_id=%d err=%v", chatID, err)
	}
}

func deleteMessage(bot *tgbotapi.BotAPI, chatID int64, msgID int) {
	if msgID != 0 {
		_, _ = bot.Request(tgbotapi.DeleteMessageConfig{ChatID: chatID, MessageID: msgID})
	}
}

func sourceIcon(source string) string {
	if source == "soundcloud" {
		return "☁️"
	}
	return "🎵"
}

// buttonLabel is "Title — Uploader (m:ss)", collapsed and truncated to fit.
func buttonLabel(r music.Result) string {
	t := collapseSpaces(r.Title)
	if r.Uploader != "" {
		t += " — " + collapseSpaces(r.Uploader)
	}
	if d := fmtDuration(r.Duration); d != "" {
		t += " (" + d + ")"
	}
	return truncate(t, 56)
}

func capResults(r []music.Result, n int) []music.Result {
	if len(r) > n {
		return r[:n]
	}
	return r
}

func fmtDuration(sec int) string {
	if sec <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}
