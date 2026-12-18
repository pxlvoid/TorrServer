package torr

// homelab: on-the-fly seekable audio transcoding (DTS / TrueHD / MLP -> AC-3) for players that cannot decode them
// (Samsung Tizen Smart TV, LG webOS, desktop browsers). Video is copied bit-for-bit (-c:v copy, keeping 4K HDR/DV)
// while only the chosen (or default) audio track is re-encoded to Dolby Digital AC-3 640 kbps (5.1/stereo/mono, 48 kHz).
//
// Seeking works over standard HTTP 206 byte ranges without changing Lampa URLs:
// - The stream advertises Accept-Ranges: bytes and Content-Length = file.Length() (virtual size V).
// - Range: bytes=0- streams a valid Matroska header (with Info->Duration, no Cues) followed by Clusters from t=0.
// - A rolling 8 MiB ring buffer keeps the active ffmpeg session alive across short disconnects/reconnects
//   (e.g. Tizen closing at 884 KB and resuming at Range: bytes=884736-) with exact byte continuity and backpressure.
// - A seek to Range: bytes=X- outside the rolling buffer maps X/V -> seekSec, starts ffmpeg with -ss/-output_ts_offset,
//   and strips its header so byte X begins right on the Matroska Cluster sync ID (0x1F43B675) at Timestamp=seekSec;
//   Chromium/FFmpeg's matroskadec.c resyncs directly on that Cluster.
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

const (
	hlTranscodeRing     = 8 << 20 // rolling byte buffer kept per active transcode session
	hlTranscodeAhead    = 4 << 20 // max bytes ffmpeg may stay ahead of the active reader (backpressure)
	hlTranscodeIdle     = 20 * time.Second
	hlTranscodeTailSize = 2 << 20 // probes in the last 2 MiB return Void padding (no ffmpeg spawn)
	hlTranscodeMaxHead  = 2 << 20 // max bytes scanned to locate first Cluster on seek
)

var hlClusterMagic = []byte{0x1F, 0x43, 0xB6, 0x75}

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

	hlSessionsMu sync.Mutex
	hlSessions   = map[string]*hlTranscodeSession{}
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

// hlParseByteRange parses a single HTTP Range header ("bytes=start-end", "bytes=start-", "bytes=-suffix").
// Returns hasRange=false when no Range header is present; ok=false on malformed or unsatisfiable range.
func hlParseByteRange(hdr string, total int64) (start, end int64, hasRange, ok bool) {
	if hdr == "" {
		return 0, total - 1, false, true
	}
	const prefix = "bytes="
	if !strings.HasPrefix(hdr, prefix) || total <= 0 {
		return 0, 0, true, false
	}
	spec := strings.TrimSpace(hdr[len(prefix):])
	if comma := strings.IndexByte(spec, ','); comma >= 0 {
		spec = strings.TrimSpace(spec[:comma])
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, true, false
	}
	a, b := strings.TrimSpace(spec[:dash]), strings.TrimSpace(spec[dash+1:])
	if a == "" {
		// Suffix range: last N bytes.
		suffix, err := strconv.ParseInt(b, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, true, false
		}
		if suffix > total {
			suffix = total
		}
		return total - suffix, total - 1, true, true
	}
	s, err := strconv.ParseInt(a, 10, 64)
	if err != nil || s < 0 || s >= total {
		return 0, 0, true, false
	}
	e := total - 1
	if b != "" {
		parsedEnd, err := strconv.ParseInt(b, 10, 64)
		if err != nil || parsedEnd < s {
			return 0, 0, true, false
		}
		if parsedEnd < e {
			e = parsedEnd
		}
	}
	return s, e, true, true
}

type hlLimitedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *hlLimitedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	b.mu.Unlock()
	return len(p), nil
}

func (b *hlLimitedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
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

// hlTranscodeSession runs one ffmpeg instance feeding a bounded rolling byte buffer anchored at a virtual
// file offset. Short reconnects (e.g. Tizen closing after probing and resuming at the next byte) hit the
// rolling buffer directly; seeks outside the buffer replace the session with a new ffmpeg at the seek time.
type hlTranscodeSession struct {
	key        string
	startOff   int64
	seekSec    float64
	stripHead  bool
	token      string
	filePath   string
	trackNum   int
	trackCodec string
	trackLang  string

	cancel context.CancelFunc
	cmd    *exec.Cmd
	stderr hlLimitedBuf

	mu        sync.Mutex
	cond      *sync.Cond
	buf       []byte // bytes for virtual range [bufStart, writePos)
	bufStart  int64
	writePos  int64
	readPos   int64
	active    int
	eof       bool
	closed    bool
	idleTimer *time.Timer
}

func hlStartTranscodeSession(key string, t *Torrent, file *torrent.File, targetIdx int, track HomelabAudioTrack, startOff int64, seekSec float64, stripHead bool, ua string) (*hlTranscodeSession, error) {
	addr := hlEnsureRawServer()
	if addr == "" {
		return nil, fmt.Errorf("loopback server unavailable")
	}
	token := hlNewToken()
	hlRawSources.Store(token, &hlRawSource{t: t, file: file})

	inputURL := fmt.Sprintf("http://%s/%s", addr, token)
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-fflags", "+genpts+discardcorrupt",
		"-probesize", "2M", "-analyzeduration", "2M",
	}
	if seekSec > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", seekSec))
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
	)
	if seekSec > 0 {
		args = append(args, "-output_ts_offset", fmt.Sprintf("%.3f", seekSec))
	}
	args = append(args, "-f", "matroska", "pipe:1")

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, hlFFmpegPath(), args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		hlRawSources.Delete(token)
		return nil, err
	}

	s := &hlTranscodeSession{
		key:        key,
		startOff:   startOff,
		seekSec:    seekSec,
		stripHead:  stripHead,
		token:      token,
		filePath:   file.Path(),
		trackNum:   track.Number,
		trackCodec: track.Codec,
		trackLang:  track.Lang,
		cancel:     cancel,
		cmd:        cmd,
		stderr:     hlLimitedBuf{max: 4096},
		bufStart:   startOff,
		writePos:   startOff,
		readPos:    startOff,
	}
	s.cond = sync.NewCond(&s.mu)
	cmd.Stderr = &s.stderr

	if err := cmd.Start(); err != nil {
		cancel()
		hlRawSources.Delete(token)
		return nil, err
	}

	if seekSec > 0 {
		log.TLogln("homelab: transcode:", file.Path(), fmt.Sprintf("seek %.1fs audio #%d (%s %s -> ac3) for %s", seekSec, track.Number, track.Codec, track.Lang, hlDevice(ua)))
	} else {
		log.TLogln("homelab: transcode:", file.Path(), fmt.Sprintf("audio #%d (%s %s -> ac3) for %s", track.Number, track.Codec, track.Lang, hlDevice(ua)))
	}

	go s.pump(stdout)
	return s, nil
}

func (s *hlTranscodeSession) pump(stdout io.ReadCloser) {
	defer func() {
		_ = stdout.Close()
		_ = s.cmd.Wait()
		hlRawSources.Delete(s.token)
		s.mu.Lock()
		s.eof = true
		s.cond.Broadcast()
		s.mu.Unlock()
	}()

	chunk := make([]byte, 64<<10)
	if s.stripHead {
		// On seek (startOff > 0), skip EBML/Info/Tracks header so byte startOff is the first Cluster (0x1F43B675).
		var head []byte
		for len(head) < hlTranscodeMaxHead {
			n, err := stdout.Read(chunk)
			if n > 0 {
				head = append(head, chunk[:n]...)
				if idx := bytes.Index(head, hlClusterMagic); idx >= 0 {
					s.appendBytes(head[idx:])
					head = nil
					break
				}
			}
			if err != nil {
				return
			}
		}
		if head != nil {
			// Cluster sync not found within cap.
			return
		}
	}

	for {
		s.mu.Lock()
		for !s.closed && (s.writePos-s.readPos) >= hlTranscodeAhead {
			s.cond.Wait()
		}
		if s.closed {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()

		n, err := stdout.Read(chunk)
		if n > 0 {
			s.appendBytes(chunk[:n])
		}
		if err != nil {
			return
		}
	}
}

func (s *hlTranscodeSession) appendBytes(p []byte) {
	s.mu.Lock()
	s.buf = append(s.buf, p...)
	s.writePos += int64(len(p))
	if excess := len(s.buf) - hlTranscodeRing; excess > 0 {
		// Never discard bytes still needed by an active reader behind writePos.
		maxDrop := int(s.readPos - s.bufStart)
		if drop := min(excess, maxDrop); drop > 0 {
			copy(s.buf, s.buf[drop:])
			s.buf = s.buf[:len(s.buf)-drop]
			s.bufStart += int64(drop)
		}
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *hlTranscodeSession) attach() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	s.active++
	return true
}

func (s *hlTranscodeSession) detach() {
	s.mu.Lock()
	s.active--
	if s.active <= 0 && !s.closed {
		s.active = 0
		s.idleTimer = time.AfterFunc(hlTranscodeIdle, func() {
			s.mu.Lock()
			stillIdle := s.active == 0 && !s.closed
			s.mu.Unlock()
			if stillIdle {
				hlDropSession(s)
			}
		})
	}
	s.mu.Unlock()
}

func (s *hlTranscodeSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	s.buf = nil
	s.cond.Broadcast()
	s.mu.Unlock()
	s.cancel()
}

func hlDropSession(s *hlTranscodeSession) {
	hlSessionsMu.Lock()
	if hlSessions[s.key] == s {
		delete(hlSessions, s.key)
	}
	hlSessionsMu.Unlock()
	s.close()
}

// hlGetOrStartSession reuses the active rolling session if startOff is within its buffered window (or slightly
// ahead while ffmpeg is still catching up); otherwise closes any stale session and starts a fresh ffmpeg at startOff.
func hlGetOrStartSession(key string, t *Torrent, file *torrent.File, targetIdx int, track HomelabAudioTrack, startOff int64, seekSec float64, stripHead bool, ua string) (*hlTranscodeSession, error) {
	hlSessionsMu.Lock()
	if cur := hlSessions[key]; cur != nil {
		cur.mu.Lock()
		usable := !cur.closed && startOff >= cur.bufStart && startOff <= cur.writePos+512<<10 && !(startOff > cur.writePos && cur.eof)
		cur.mu.Unlock()
		if usable && cur.attach() {
			hlSessionsMu.Unlock()
			return cur, nil
		}
		delete(hlSessions, key)
		hlSessionsMu.Unlock()
		cur.close()
	} else {
		hlSessionsMu.Unlock()
	}

	ns, err := hlStartTranscodeSession(key, t, file, targetIdx, track, startOff, seekSec, stripHead, ua)
	if err != nil {
		return nil, err
	}
	ns.attach()

	hlSessionsMu.Lock()
	prev := hlSessions[key]
	hlSessions[key] = ns
	hlSessionsMu.Unlock()
	if prev != nil {
		prev.close()
	}
	return ns, nil
}

// hlWriteVoidPadding writes exactly n bytes of valid EBML Void (0xEC) padding to satisfy Content-Length
// on EOF probes or when transcoded AC-3 output finishes slightly shorter than the original multi-track file.
func hlWriteVoidPadding(w http.ResponseWriter, n int64) {
	if n <= 0 {
		return
	}
	if n == 1 {
		_, _ = w.Write([]byte{0})
		return
	}
	// Write an EBML Void header (0xEC + 8-byte size VINT) when n >= 9, or minimal Void for 2..8 bytes.
	var hdr []byte
	if n < 9 {
		if v, ok := hlMakeVoid(int(n)); ok {
			_, _ = w.Write(v)
			return
		}
	} else if enc, ok := hlEncodeVint(uint64(n-9), 8); ok {
		hdr = make([]byte, 9)
		hdr[0] = mkvVoid
		copy(hdr[1:], enc)
	}
	rem := n
	if len(hdr) > 0 {
		if _, err := w.Write(hdr); err != nil {
			return
		}
		rem -= int64(len(hdr))
	}
	zeros := make([]byte, 64<<10)
	for rem > 0 {
		step := int64(len(zeros))
		if step > rem {
			step = rem
		}
		if _, err := w.Write(zeros[:step]); err != nil {
			return
		}
		rem -= step
	}
}

func hlTryTranscodeAudio(t *Torrent, file *torrent.File, r *torrstor.Reader, req *http.Request, resp http.ResponseWriter) bool {
	if req == nil || !hlIsMkv(file.Path()) || req.URL.Query().Get("hlraw") == "1" {
		return false
	}
	if hlIsInternalRequest(req) || !hlClientNeedsAudioTranscode(req.UserAgent()) {
		return false
	}
	if hlFFmpegPath() == "" {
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

	vsize := file.Length()
	seekable := vsize > 0 && hdr.duration > 0

	setCommonHeaders := func() {
		resp.Header().Set("Content-Type", "video/x-matroska")
		resp.Header().Set("Cache-Control", "no-store")
		resp.Header().Del("contentFeatures.dlna.org")
		if etag := resp.Header().Get("ETag"); etag != "" {
			resp.Header().Set("ETag", httptoo.EncodeQuotedString(fmt.Sprintf("%s-ac3-%d", strings.Trim(etag, `"`), track.Number)))
		}
	}

	if req.Method == http.MethodHead {
		setCommonHeaders()
		if seekable {
			resp.Header().Set("Accept-Ranges", "bytes")
			resp.Header().Set("Content-Length", strconv.FormatInt(vsize, 10))
		} else {
			resp.Header().Set("Accept-Ranges", "none")
			resp.Header().Del("Content-Length")
		}
		resp.WriteHeader(http.StatusOK)
		return true
	}
	if req.Method != http.MethodGet {
		return false
	}

	var startOff, endOff int64
	var hasRange bool
	if seekable {
		var ok bool
		startOff, endOff, hasRange, ok = hlParseByteRange(req.Header.Get("Range"), vsize)
		if !ok {
			resp.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", vsize))
			http.Error(resp, "invalid range", http.StatusRequestedRangeNotSatisfiable)
			return true
		}
		// Tail probe (last 2 MiB, e.g. player looking for trailing Cues): answer cleanly with Void padding.
		if startOff >= vsize-hlTranscodeTailSize {
			want := endOff - startOff + 1
			setCommonHeaders()
			resp.Header().Set("Accept-Ranges", "bytes")
			resp.Header().Set("Content-Length", strconv.FormatInt(want, 10))
			if hasRange {
				resp.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", startOff, endOff, vsize))
				resp.WriteHeader(http.StatusPartialContent)
			} else {
				resp.WriteHeader(http.StatusOK)
			}
			hlWriteVoidPadding(resp, want)
			return true
		}
	}

	// Hide the unused initial reader from the player buffer / /cache Readers while ffmpeg uses its own reader(s).
	torrstor.HomelabMarkDownloadReader(r)
	defer torrstor.HomelabUnmarkDownloadReader(r)

	seekSec := hlParseTimeSeek(req.Header.Get("TimeSeekRange.dlna.org"))
	stripHead := false
	if seekable && startOff > 0 {
		if seekSec == 0 {
			seekSec = (float64(startOff) / float64(vsize)) * hdr.duration
		}
		stripHead = true
	}

	ip, _ := hlClientIP(req)
	sessKey := fmt.Sprintf("%s|%s|%s|%d", ip, hash, file.Path(), targetIdx)
	sess, err := hlGetOrStartSession(sessKey, t, file, targetIdx, track, startOff, seekSec, stripHead, req.UserAgent())
	if err != nil {
		log.TLogln("homelab: transcode: start session:", err)
		return false
	}
	defer sess.detach()

	stopWake := context.AfterFunc(req.Context(), func() {
		sess.mu.Lock()
		sess.cond.Broadcast()
		sess.mu.Unlock()
	})
	defer stopWake()

	// Wait for the first bytes at startOff before writing HTTP headers so startup failures can fall back cleanly.
	sess.mu.Lock()
	if startOff > sess.readPos {
		sess.readPos = startOff
		sess.cond.Broadcast()
	}
	for startOff >= sess.writePos && !sess.eof && !sess.closed && req.Context().Err() == nil {
		sess.cond.Wait()
	}
	noData := startOff >= sess.writePos || startOff < sess.bufStart
	sess.mu.Unlock()
	if noData {
		if req.Context().Err() != nil {
			return true
		}
		log.TLogln("homelab: transcode: ffmpeg produced no output for", file.Path(), "stderr:", strings.TrimSpace(sess.stderr.String()))
		hlDropSession(sess)
		return false
	}

	setCommonHeaders()
	if seekable {
		want := endOff - startOff + 1
		resp.Header().Set("Accept-Ranges", "bytes")
		resp.Header().Set("Content-Length", strconv.FormatInt(want, 10))
		if hasRange {
			resp.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", startOff, endOff, vsize))
			resp.WriteHeader(http.StatusPartialContent)
		} else {
			resp.WriteHeader(http.StatusOK)
		}
	} else {
		resp.Header().Set("Accept-Ranges", "none")
		resp.Header().Del("Content-Length")
		resp.WriteHeader(http.StatusOK)
	}

	streamClient := hlStreamOpen(req, t, file)
	flusher, _ := resp.(http.Flusher)
	tmp := make([]byte, 64<<10)
	pos := startOff

	for {
		if seekable && pos > endOff {
			break
		}
		if req.Context().Err() != nil {
			break
		}
		sess.mu.Lock()
		for pos >= sess.writePos && !sess.eof && !sess.closed && req.Context().Err() == nil {
			sess.cond.Wait()
		}
		if pos < sess.bufStart || sess.closed || req.Context().Err() != nil {
			sess.mu.Unlock()
			break
		}
		if pos >= sess.writePos && sess.eof {
			sess.mu.Unlock()
			if seekable && pos <= endOff {
				hlWriteVoidPadding(resp, endOff-pos+1)
			}
			break
		}
		avail := sess.writePos - pos
		if seekable {
			if rem := endOff - pos + 1; rem < avail {
				avail = rem
			}
		}
		if avail > int64(len(tmp)) {
			avail = int64(len(tmp))
		}
		offInBuf := int(pos - sess.bufStart)
		copy(tmp[:avail], sess.buf[offInBuf:offInBuf+int(avail)])
		if pos+avail > sess.readPos {
			sess.readPos = pos + avail
		}
		sess.cond.Broadcast()
		sess.mu.Unlock()

		nw, werr := resp.Write(tmp[:avail])
		if nw > 0 {
			if streamClient != nil {
				streamClient.read(pos, nw)
			}
			pos += int64(nw)
			if flusher != nil {
				flusher.Flush()
			}
		}
		if werr != nil {
			break
		}
	}
	return true
}
