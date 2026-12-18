package torr

// homelab: unit tests for DTS/TrueHD -> AC-3 audio transcode selection (homelab_transcode.go).

import (
	"net/http/httptest"
	"testing"
)

func TestHomelabClientNeedsAudioTranscode(t *testing.T) {
	cases := []struct {
		ua   string
		want bool
	}{
		{"Mozilla/5.0 (SMART-TV; LINUX; Tizen 9.0) AppleWebKit/537.36 (KHTML, like Gecko) 120.0.6099.5/9.0 TV Safari/537.36", true},
		{"Mozilla/5.0 (Web0S; Linux/SmartTV) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/94.0.4606.128 Safari/537.36 WebAppManager", true},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36", true},
		{"VLC/3.0.21 LibVLC/3.0.21", false},
		{"Kodi/21.0 (Linux; Android 11)", false},
		{"mpv 0.38.0", false},
		{"Infuse-Direct/7.8", false},
		{"ExoPlayerLib/2.19.1", false},
		{"Lavf/61.7.100", false},
		{"Mozilla/5.0 (Linux; Android 11; MiTV-MOOQ1) AppleWebKit/537.36 Chrome/120.0.0.0 Safari/537.36", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := hlClientNeedsAudioTranscode(tc.ua); got != tc.want {
			t.Fatalf("UA %q: got %v, want %v", tc.ua, got, tc.want)
		}
	}
}

func TestHomelabNeedsTranscodeCodec(t *testing.T) {
	for _, c := range []struct {
		codec string
		want  bool
	}{
		{"DTS", true},
		{"DTS/EXPRESS", true},
		{"TRUEHD", true},
		{"MLP", true},
		{"dts", true},
		{"AC3", false},
		{"EAC3", false},
		{"AAC", false},
		{"OPUS", false},
		{"FLAC", false},
		{"", false},
	} {
		if got := hlNeedsTranscodeCodec(c.codec); got != c.want {
			t.Fatalf("codec %q: got %v, want %v", c.codec, got, c.want)
		}
	}
}

func TestHomelabParseTimeSeek(t *testing.T) {
	for _, c := range []struct {
		hdr  string
		want float64
	}{
		{"npt=125.5-", 125.5},
		{"npt=01:02:03-", 3723},
		{"npt=0-", 0},
		{"", 0},
		{"bytes=0-100", 0},
	} {
		if got := hlParseTimeSeek(c.hdr); got != c.want {
			t.Fatalf("hdr %q: got %v, want %v", c.hdr, got, c.want)
		}
	}
}

func TestHomelabIsInternalRequest(t *testing.T) {
	reqLocal := httptest.NewRequest("GET", "/stream/a.mkv", nil)
	reqLocal.RemoteAddr = "127.0.0.1:54321"
	if !hlIsInternalRequest(reqLocal) {
		t.Fatal("direct loopback must be internal")
	}

	reqCaddy := httptest.NewRequest("GET", "/stream/a.mkv", nil)
	reqCaddy.RemoteAddr = "127.0.0.1:54321"
	reqCaddy.Header.Set("X-Forwarded-For", "77.37.178.89")
	reqCaddy.Header.Set("User-Agent", "Mozilla/5.0 (SMART-TV; LINUX; Tizen 9.0)")
	if hlIsInternalRequest(reqCaddy) {
		t.Fatal("forwarded TV request must not be internal")
	}

	reqFF := httptest.NewRequest("GET", "/stream/a.mkv", nil)
	reqFF.RemoteAddr = "172.19.0.17:443"
	reqFF.Header.Set("X-Forwarded-For", "77.37.178.89")
	reqFF.Header.Set("User-Agent", "Lavf/61.7.100")
	if !hlIsInternalRequest(reqFF) {
		t.Fatal("Lavf request must be internal")
	}
}

func TestHomelabParseByteRange(t *testing.T) {
	const total = int64(1000)
	cases := []struct {
		hdr             string
		start, end      int64
		hasRange, valid bool
	}{
		{"", 0, 999, false, true},
		{"bytes=0-", 0, 999, true, true},
		{"bytes=100-200", 100, 200, true, true},
		{"bytes=100-5000", 100, 999, true, true},
		{"bytes=-100", 900, 999, true, true},
		{"bytes=-5000", 0, 999, true, true},
		{"bytes=1000-", 0, 0, true, false},
		{"bytes=500-400", 0, 0, true, false},
		{"items=0-10", 0, 0, true, false},
	}
	for _, c := range cases {
		s, e, hr, ok := hlParseByteRange(c.hdr, total)
		if s != c.start || e != c.end || hr != c.hasRange || ok != c.valid {
			t.Fatalf("range %q: got (%d,%d,%v,%v), want (%d,%d,%v,%v)", c.hdr, s, e, hr, ok, c.start, c.end, c.hasRange, c.valid)
		}
	}
}

func TestHomelabWriteVoidPadding(t *testing.T) {
	for _, n := range []int64{1, 2, 5, 9, 128, 129, 70000} {
		rec := httptest.NewRecorder()
		hlWriteVoidPadding(rec, n)
		got := rec.Body.Bytes()
		if int64(len(got)) != n {
			t.Fatalf("n=%d: wrote %d bytes", n, len(got))
		}
		if n >= 2 {
			el, ok := hlBufElem(got, 0)
			if !ok || el.id != mkvVoid || int64(el.next) != n {
				t.Fatalf("n=%d: invalid Void element %+v (ok=%v)", n, el, ok)
			}
		}
	}
}
