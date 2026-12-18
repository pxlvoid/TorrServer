package torr

// homelab: on-the-fly audio transcoding (DTS / TrueHD / MLP -> AC-3) for players that cannot decode them
// (Samsung Tizen Smart TV, LG webOS, desktop browsers). Video is copied bit-for-bit (-c:v copy, keeping 4K HDR/DV)
// while only the chosen (or default) audio track is re-encoded to Dolby Digital AC-3 640 kbps (5.1/stereo/mono, 48 kHz).
// Everything else (AC3, EAC3, AAC, native players like VLC/Kodi/mpv/ExoPlayer) stays on the zero-CPU byte-range path.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/missinggo/v2/httptoo"
	"github.com/anacrolix/torrent"

	"server/log"
	"server/settings"
	"server/torr/storage/torrstor"
)

// hlServeStream — single hook in Torrent.Stream: transcodes unsupported DTS/TrueHD audio to AC-3 for TV/browser
// clients when needed, otherwise serves the byte-range stream with MKV header track reordering and client tracking.
func hlServeStream(t *Torrent, file *torrent.File, r *torrstor.Reader, modtime time.Time, req *http.Request, resp http.ResponseWriter) {
	if hlTryTranscodeAudio(t, file, r, req, resp) {
		return
	}
	http.ServeContent(resp, req, file.Path(), modtime, hlStreamReader(t, file, r, req, resp))
}

var (
	hlFFmpegOnce sync.Once
	hlFFmpegBin  string

	hlRawSrvOnce sync.Once
	hlRawSrvAddr string
	hlRawSources sync.Map // token -> *hlRawSource
)

type hlRawSource struct {
	t    *Torrent
	file *torrent.File
}

func hlFFmpegPath() string {
	hlFFmpegOnce.Do(func() {
		if p, err := exec.LookPath("ffmpeg"); err == nil {
			hlFFmpegBin = p
		}
	})
	return hlFFmpegBin
}

// hlEnsureRawServer starts a private loopback-only HTTP server so ffmpeg can read torrent pieces with Range/seeking
// without going through TorrServer HTTP auth or recursively entering Torrent.Stream.
func hlEnsureRawServer() string {
	hlRawSrvOnce.Do(func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.TLogln("homelab: transcode: listen loopback:", err)
			return
		}
		hlRawSrvAddr = ln.Addr().String()
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			token := strings.TrimPrefix(r.URL.Path, "/")
			v, ok := hlRawSources.Load(token)
			if !ok {
				http.NotFound(w, r)
				return
			}
			src := v.(*hlRawSource)
			rr := src.t.NewReader(src.file)
			if rr == nil {
				http.Error(w, "cannot create reader", http.StatusServiceUnavailable)
				return
			}
			defer src.t.CloseReader(rr)
			if settings.BTsets.ResponsiveMode {
				rr.SetResponsive()
			}
			http.ServeContent(w, r, src.file.Path(), time.Unix(src.t.Timestamp, 0), rr)
		})
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			_ = srv.Serve(ln)
		}()
	})
	return hlRawSrvAddr
}

func hlNewToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func hlIsInternalRequest(req *http.Request) bool {
	if req == nil {
		return true
	}
	ip, forwarded := hlClientIP(req)
	if parsed := net.ParseIP(ip); !forwarded && parsed != nil && parsed.IsLoopback() {
		return true
	}
	ua := strings.ToLower(req.UserAgent())
	return strings.Contains(ua, "lavf") || strings.Contains(ua, "ffmpeg")
}

// hlClientNeedsAudioTranscode — true for Smart TVs and browsers that cannot decode DTS / TrueHD / MLP natively
// (Samsung Tizen, LG webOS, desktop browsers). Native players (VLC, Kodi, mpv, Infuse, ExoPlayer, Android apps)
// decode or passthrough these codecs themselves and keep the direct byte-range stream.
func hlClientNeedsAudioTranscode(ua string) bool {
	l := strings.ToLower(ua)
	if l == "" {
		return false
	}
	for _, native := range []string{"vlc", "kodi", "mpv", "infuse", "exoplayer", "lavf", "ffmpeg", "mxplayer", "nova", "vimu", "android"} {
		if strings.Contains(l, native) {
			return false
		}
	}
	if strings.Contains(l, "tizen") || strings.Contains(l, "web0s") || strings.Contains(l, "webos") {
		return true
	}
	return strings.Contains(l, "mozilla/") && (strings.Contains(l, "chrome/") || strings.Contains(l, "safari/") || strings.Contains(l, "firefox/"))
}

// hlNeedsTranscodeCodec — Matroska audio codecs (with A_ stripped) unsupported by Samsung Tizen / browsers.
func hlNeedsTranscodeCodec(codec string) bool {
	c := strings.ToUpper(strings.TrimSpace(codec))
	return strings.HasPrefix(c, "DTS") || strings.HasPrefix(c, "TRUEHD") || strings.HasPrefix(c, "MLP")
}

// hlParseTimeSeek parses DLNA TimeSeekRange.dlna.org ("npt=123.45-" or "npt=01:02:03-") into seconds.
func hlParseTimeSeek(hdr string) float64 {
	if hdr == "" {
		return 0
	}
	idx := strings.Index(strings.ToLower(hdr), "npt=")
	if idx < 0 {
		return 0
	}
	val := hdr[idx+4:]
	if dash := strings.IndexByte(val, '-'); dash >= 0 {
		val = val[:dash]
	}
	val = strings.TrimSpace(val)
	if val == "" || val == "0" {
		return 0
	}
	if strings.Contains(val, ":") {
		parts := strings.Split(val, ":")
		if len(parts) == 3 {
			h, e1 := strconv.ParseFloat(parts[0], 64)
			m, e2 := strconv.ParseFloat(parts[1], 64)
			s, e3 := strconv.ParseFloat(parts[2], 64)
			if e1 == nil && e2 == nil && e3 == nil && h >= 0 && m >= 0 && s >= 0 {
				return h*3600 + m*60 + s
			}
		}
		return 0
	}
	if s, err := strconv.ParseFloat(val, 64); err == nil && s > 0 {
		return s
	}
	return 0
}

type hlLimitedBuf struct {
	buf bytes.Buffer
	max int
}

func (b *hlLimitedBuf) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func hlTargetAudioIndex(hdr *hlMkvHeader, hash, path string) int {
	if hdr == nil || len(hdr.tracks) == 0 {
		return -1
	}
	if choice, ok := settings.GetHomelabAudio(hash); ok {
		if picked, _ := hdr.pick(choice, path); picked >= 0 {
			return picked
		}
	}
	for i, a := range hdr.tracks {
		if a.Default {
			return i
		}
	}
	return 0
}

func hlTryTranscodeAudio(t *Torrent, file *torrent.File, r *torrstor.Reader, req *http.Request, resp http.ResponseWriter) bool {
	if req == nil || !hlIsMkv(file.Path()) || req.URL.Query().Get("hlraw") == "1" {
		return false
	}
	if hlIsInternalRequest(req) || !hlClientNeedsAudioTranscode(req.UserAgent()) {
		return false
	}
	ffmpegBin := hlFFmpegPath()
	if ffmpegBin == "" {
		return false
	}

	hash := t.Hash().HexString()
	hdr := hlHeaderOf(hash+"/"+file.Path(), r)
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return false
	}
	targetIdx := hlTargetAudioIndex(hdr, hash, file.Path())
	if targetIdx < 0 || targetIdx >= len(hdr.tracks) {
		return false
	}
	track := hdr.tracks[targetIdx]
	if !hlNeedsTranscodeCodec(track.Codec) {
		return false
	}

	setHeaders := func() {
		resp.Header().Set("Content-Type", "video/x-matroska")
		resp.Header().Set("Accept-Ranges", "none")
		resp.Header().Set("Cache-Control", "no-store")
		resp.Header().Del("Content-Length")
		resp.Header().Del("contentFeatures.dlna.org")
		if etag := resp.Header().Get("ETag"); etag != "" {
			resp.Header().Set("ETag", httptoo.EncodeQuotedString(fmt.Sprintf("%s-ac3-%d", strings.Trim(etag, `"`), track.Number)))
		}
	}

	if req.Method == http.MethodHead {
		setHeaders()
		resp.WriteHeader(http.StatusOK)
		return true
	}
	if req.Method != http.MethodGet {
		return false
	}

	addr := hlEnsureRawServer()
	if addr == "" {
		return false
	}

	// Hide the unused initial reader from the player buffer / /cache Readers while ffmpeg uses its own reader(s).
	torrstor.HomelabMarkDownloadReader(r)
	defer torrstor.HomelabUnmarkDownloadReader(r)

	token := hlNewToken()
	hlRawSources.Store(token, &hlRawSource{t: t, file: file})
	defer hlRawSources.Delete(token)

	inputURL := fmt.Sprintf("http://%s/%s", addr, token)
	startSec := hlParseTimeSeek(req.Header.Get("TimeSeekRange.dlna.org"))

	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-fflags", "+genpts+discardcorrupt",
		"-probesize", "2M", "-analyzeduration", "2M",
	}
	if startSec > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", startSec))
	}
	args = append(args,
		"-i", inputURL,
		"-map", "0:v:0",
		"-map", fmt.Sprintf("0:a:%d", targetIdx),
		"-sn",
		"-c:v", "copy",
		"-c:a", "ac3", "-b:a", "640k",
		"-af", "aformat=sample_rates=48000:channel_layouts=5.1|stereo|mono",
		"-disposition:a:0", "default",
		"-max_muxing_queue_size", "4096",
		"-f", "matroska",
		"pipe:1",
	)

	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()

	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.TLogln("homelab: transcode: stdout pipe:", err)
		return false
	}
	stderrBuf := &hlLimitedBuf{max: 4096}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		log.TLogln("homelab: transcode: start ffmpeg:", err)
		return false
	}

	// Wait for the first bytes before committing HTTP 200 so startup failures can fall back cleanly.
	buf := make([]byte, 64<<10)
	firstN, firstErr := stdout.Read(buf)
	if firstN == 0 {
		cancel()
		_ = cmd.Wait()
		if ctx.Err() != nil {
			return true // client already disconnected
		}
		log.TLogln("homelab: transcode: ffmpeg produced no output for", file.Path(), "err:", firstErr, "stderr:", strings.TrimSpace(stderrBuf.buf.String()))
		return false
	}

	log.TLogln("homelab: transcode:", file.Path(), fmt.Sprintf("audio #%d (%s %s -> ac3) for %s", track.Number, track.Codec, track.Lang, hlDevice(req.UserAgent())))

	setHeaders()
	resp.WriteHeader(http.StatusOK)

	s := hlStreamOpen(req, t, file)
	flusher, _ := resp.(http.Flusher)

	var sent int64
	writeChunk := func(chunk []byte) bool {
		nw, werr := resp.Write(chunk)
		if nw > 0 {
			if s != nil {
				s.read(sent, nw)
			}
			sent += int64(nw)
			if flusher != nil {
				flusher.Flush()
			}
		}
		return werr == nil
	}

	if writeChunk(buf[:firstN]) && firstErr == nil {
		for {
			n, rerr := stdout.Read(buf)
			if n > 0 {
				if !writeChunk(buf[:n]) {
					cancel()
					break
				}
			}
			if rerr != nil {
				break
			}
		}
	} else {
		cancel()
	}

	_ = cmd.Wait()
	return true
}
