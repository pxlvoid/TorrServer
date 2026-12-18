package torr

// homelab: tests of preferred audio track for players (homelab_audio.go) on synthetic MKV headers.

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"math"
	"sync"
	"testing"

	"server/settings"
)

// ebml element: id bytes as written, size as an 8-byte vint (like mkvmerge for big elements) or 1 byte
func ebml(id []byte, data ...[]byte) []byte {
	body := bytes.Join(data, nil)
	out := append([]byte{}, id...)
	if len(body) < 127 {
		out = append(out, 0x80|byte(len(body)))
	} else {
		size := uint64(len(body))
		out = append(out, 0x01, byte(size>>48), byte(size>>40), byte(size>>32), byte(size>>24), byte(size>>16), byte(size>>8), byte(size))
	}
	return append(out, body...)
}

func ebmlUint(id []byte, v byte) []byte { return ebml(id, []byte{v}) }

var (
	idEBML    = []byte{0x1A, 0x45, 0xDF, 0xA3}
	idSegment = []byte{0x18, 0x53, 0x80, 0x67}
	idInfo    = []byte{0x15, 0x49, 0xA9, 0x66}
	idTracks  = []byte{0x16, 0x54, 0xAE, 0x6B}
	idEntry   = []byte{0xAE}
	idNumber  = []byte{0xD7}
	idType    = []byte{0x83}
	idDefault = []byte{0x88}
	idEnabled = []byte{0xB9}
	idForced  = []byte{0x55, 0xAA}
	idVoid    = []byte{0xEC}
	idCRC32   = []byte{0xBF}
	idName    = []byte{0x53, 0x6E}
	idLang    = []byte{0x22, 0xB5, 0x9C}
	idCodec   = []byte{0x86}
	idCluster = []byte{0x1F, 0x43, 0xB6, 0x75}
)

func ebmlCRC32(children ...[]byte) []byte {
	rest := bytes.Join(children, nil)
	sum := make([]byte, 4)
	binary.LittleEndian.PutUint32(sum, crc32.ChecksumIEEE(rest))
	return append(ebml(idCRC32, sum), rest...)
}

func applyTestPatches(t *testing.T, file []byte, patches []hlPatch) []byte {
	t.Helper()
	// read in odd chunks after seeks, as http.ServeContent does
	r := &hlPatchReader{ReadSeeker: bytes.NewReader(file), patches: patches}
	if size, _ := r.Seek(0, io.SeekEnd); size != int64(len(file)) {
		t.Fatalf("size: %d, want %d", size, len(file))
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	var out []byte
	buf := make([]byte, 7)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(out) != len(file) {
		t.Fatalf("patched length %d, file %d", len(out), len(file))
	}
	return out
}

// Info with TimecodeScale 1 ms and Duration 6 000 000 ms as a float64: 100 minutes
func testInfo() []byte {
	d := make([]byte, 8)
	binary.BigEndian.PutUint64(d, math.Float64bits(6000000))
	return ebml(idInfo, ebml([]byte{0x2A, 0xD7, 0xB1}, []byte{0x0F, 0x42, 0x40}), ebml([]byte{0x44, 0x89}, d))
}

func testMkv() []byte {
	tracks := ebml(idTracks,
		ebml(idEntry, ebmlUint(idNumber, 1), ebmlUint(idType, 1), ebml(idCodec, []byte("V_MPEG4/ISO/AVC"))),
		ebml(idEntry, ebmlUint(idNumber, 2), ebmlUint(idType, 2), ebml(idCodec, []byte("A_AC3")),
			ebml(idName, []byte("DVO - Кубик в Кубе")), ebml(idLang, []byte("rus"))),
		// no FlagDefault element: default by the spec
		ebml(idEntry, ebmlUint(idNumber, 3), ebmlUint(idType, 2), ebml(idCodec, []byte("A_AC3")),
			ebmlUint(idDefault, 0), ebml(idName, []byte("Original"))),
		ebml(idEntry, ebmlUint(idNumber, 4), ebmlUint(idType, 0x11), ebml(idCodec, []byte("S_TEXT/UTF8"))),
	)
	segment := ebml(idSegment, testInfo(), tracks, ebml(idCluster, make([]byte, 200)))
	return append(ebml(idEBML, []byte{0x42, 0x86, 0x81, 0x01}), segment...)
}

func TestHomelabMkvTracks(t *testing.T) {
	hdr, err := hlParseMkv(bytes.NewReader(testMkv()))
	if err != nil {
		t.Fatal(err)
	}
	if len(hdr.tracks) != 2 {
		t.Fatalf("audio tracks: got %d, want 2", len(hdr.tracks))
	}
	if hdr.duration != 6000 {
		t.Fatalf("duration: %v, want 6000 s", hdr.duration)
	}
	a, b := hdr.tracks[0], hdr.tracks[1]
	if a.Number != 2 || a.Name != "DVO - Кубик в Кубе" || a.Lang != "rus" || a.Codec != "AC3" || !a.Default || a.hasDef {
		t.Fatalf("first track: %+v", a)
	}
	if b.Number != 3 || b.Name != "Original" || b.Lang != "eng" || b.Default || !b.hasDef || b.Index != 1 {
		t.Fatalf("second track: %+v", b)
	}
}

// Choosing "Original": Original moves first among audio tracks with FlagDefault=1, and the previous default
// gets FlagDefault=0; all audio tracks stay valid audio tracks, the file keeps its exact size, and every byte
// outside Tracks (including the Cluster) stays identical.
func TestHomelabMkvPatchedStream(t *testing.T) {
	file := testMkv()
	hdr, err := hlParseMkv(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	patches, chosen := hdr.patches(settings.HomelabAudioChoice{Tracks: []settings.HomelabAudioPref{{Name: "Original", Lang: "eng"}}}, "e1.mkv")
	if chosen != 3 || len(patches) != 1 {
		t.Fatalf("chosen %d, patches %+v", chosen, patches)
	}

	out := applyTestPatches(t, file, patches)

	// Everything before Tracks and from the Cluster onward must be byte-for-byte unchanged.
	clusterOff := bytes.Index(file, idCluster)
	if !bytes.Equal(out[:hdr.tracksOff], file[:hdr.tracksOff]) {
		t.Fatal("bytes before Tracks changed")
	}
	if !bytes.Equal(out[clusterOff:], file[clusterOff:]) {
		t.Fatal("bytes from Cluster onward changed")
	}

	patched, err := hlParseMkv(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(patched.tracks) != 2 {
		t.Fatalf("all audio tracks must stay valid audio tracks: got %d (%+v)", len(patched.tracks), patched.tracks)
	}
	if patched.tracks[0].Number != 3 || patched.tracks[0].Name != "Original" || !patched.tracks[0].Default {
		t.Fatalf("first audio track must be Original and default: %+v", patched.tracks[0])
	}
	if patched.tracks[1].Number != 2 || patched.tracks[1].Name != "DVO - Кубик в Кубе" || patched.tracks[1].Default {
		t.Fatalf("second audio track must be DVO and non-default: %+v", patched.tracks[1])
	}
}

// Choosing a track that is already first and the only default produces no patches at all.
func TestHomelabMkvAlreadyFirstNoOp(t *testing.T) {
	file := testMkv()
	hdr, err := hlParseMkv(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	patches, chosen := hdr.patches(settings.HomelabAudioChoice{Tracks: []settings.HomelabAudioPref{{Name: "Кубик в Кубе", Lang: "rus"}}}, "e1.mkv")
	if len(patches) != 0 || chosen != 0 {
		t.Fatalf("already first & default: got patches=%d chosen=%d, want 0", len(patches), chosen)
	}
}

// When Tracks has a CRC-32 element, rewriting Tracks updates the CRC-32 to match the new body.
func TestHomelabMkvCRC32Updated(t *testing.T) {
	tracksBody := ebmlCRC32(
		ebml(idEntry, ebmlUint(idNumber, 1), ebmlUint(idType, 1), ebml(idCodec, []byte("V_MPEG4/ISO/AVC"))),
		ebml(idEntry, ebmlUint(idNumber, 2), ebmlUint(idType, 2), ebml(idCodec, []byte("A_EAC3")),
			ebml(idName, []byte("Dub")), ebml(idLang, []byte("rus"))),
		ebml(idEntry, ebmlUint(idNumber, 3), ebmlUint(idType, 2), ebml(idCodec, []byte("A_EAC3")),
			ebmlUint(idDefault, 0), ebml(idName, []byte("Original")), ebml(idLang, []byte("eng"))),
	)
	segment := ebml(idSegment, testInfo(), ebml(idTracks, tracksBody), ebml(idCluster, make([]byte, 64)))
	file := append(ebml(idEBML, []byte{0x42, 0x86, 0x81, 0x01}), segment...)

	hdr, err := hlParseMkv(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	patches, chosen := hdr.patches(prefs([2]string{"Original", "eng"}), "e1.mkv")
	if chosen != 3 || len(patches) == 0 {
		t.Fatalf("chosen=%d patches=%d", chosen, len(patches))
	}
	out := applyTestPatches(t, file, patches)
	patched, err := hlParseMkv(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(patched.tracks) != 2 || patched.tracks[0].Number != 3 || !patched.tracks[0].Default || patched.tracks[1].Default {
		t.Fatalf("unexpected tracks after CRC patch: %+v", patched.tracks)
	}
	// Verify CRC-32 inside Tracks matches IEEE CRC-32 over the rest of Tracks body.
	e, ok := hlBufElem(patched.tracksBody, 0)
	if !ok || e.id != mkvCRC32 || e.size != 4 {
		t.Fatalf("expected CRC-32 first child in Tracks, got %+v", e)
	}
	gotCRC := binary.LittleEndian.Uint32(patched.tracksBody[e.data:e.next])
	wantCRC := crc32.ChecksumIEEE(patched.tracksBody[e.next:])
	if gotCRC != wantCRC {
		t.Fatalf("CRC-32 mismatch: got 0x%08x, want 0x%08x", gotCRC, wantCRC)
	}
}

// When multiple audio tracks omit FlagDefault (needing +6B total) or cross a 1-byte->2-byte VINT size boundary,
// growth is absorbed into the adjacent sibling Void after Tracks while keeping Cluster offset unchanged.
func TestHomelabMkvAbsorbsTrailingVoid(t *testing.T) {
	// Make track 2 body 125 bytes so adding 3 bytes (FlagDefault=0) crosses 127 and grows its VINT header 1->2 bytes (+4B).
	longName := bytes.Repeat([]byte("a"), 102)
	t2 := ebml(idEntry, ebmlUint(idNumber, 2), ebmlUint(idType, 2), ebml(idCodec, []byte("A_EAC3")),
		ebml(idName, longName), ebml(idLang, []byte("rus")))
	t3 := ebml(idEntry, ebmlUint(idNumber, 3), ebmlUint(idType, 2), ebml(idCodec, []byte("A_EAC3")),
		ebml(idName, []byte("LostFilm")), ebml(idLang, []byte("rus")))
	t4 := ebml(idEntry, ebmlUint(idNumber, 4), ebmlUint(idType, 2), ebml(idCodec, []byte("A_EAC3")),
		ebml(idName, []byte("Original")), ebml(idLang, []byte("eng")))
	tracks := ebml(idTracks,
		ebml(idEntry, ebmlUint(idNumber, 1), ebmlUint(idType, 1)),
		t2, t3, t4,
	)
	trailingVoid, ok := hlMakeVoid(256)
	if !ok {
		t.Fatal("hlMakeVoid failed")
	}
	cluster := ebml(idCluster, []byte("cluster-payload-must-not-move"))
	segment := ebml(idSegment, testInfo(), tracks, trailingVoid, cluster)
	file := append(ebml(idEBML, []byte{0x42, 0x86, 0x81, 0x01}), segment...)
	clusterOff := bytes.Index(file, idCluster)

	hdr, err := hlParseMkv(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	patches, chosen := hdr.patches(prefs([2]string{"Original", "eng"}), "e1.mkv")
	if chosen != 4 || len(patches) == 0 {
		t.Fatalf("chosen=%d patches=%d", chosen, len(patches))
	}
	out := applyTestPatches(t, file, patches)
	if !bytes.Equal(out[clusterOff:], file[clusterOff:]) {
		t.Fatal("Cluster bytes or offset changed")
	}
	patched, err := hlParseMkv(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(patched.tracks) != 3 {
		t.Fatalf("got %d tracks", len(patched.tracks))
	}
	if patched.tracks[0].Number != 4 || !patched.tracks[0].Default {
		t.Fatalf("first track should be #4 default: %+v", patched.tracks[0])
	}
	if patched.tracks[1].Default || patched.tracks[2].Default {
		t.Fatalf("other tracks should have FlagDefault=0: %+v", patched.tracks[1:])
	}
}

// Even without any Void padding and with multiple tracks omitting FlagDefault, reordering still succeeds
// without changing the file size; FlagEnabled=0 on chosen and FlagForced=1 on others are also normalized.
func TestHomelabMkvNoVoidFallbackAndFlags(t *testing.T) {
	tracks := ebml(idTracks,
		ebml(idEntry, ebmlUint(idNumber, 1), ebmlUint(idType, 1)),
		ebml(idEntry, ebmlUint(idNumber, 2), ebmlUint(idType, 2), ebmlUint(idForced, 1),
			ebml(idName, []byte("Dub")), ebml(idLang, []byte("rus"))),
		ebml(idEntry, ebmlUint(idNumber, 3), ebmlUint(idType, 2), ebmlUint(idEnabled, 0),
			ebml(idName, []byte("Original")), ebml(idLang, []byte("eng"))),
	)
	segment := ebml(idSegment, tracks, ebml(idCluster, make([]byte, 32)))
	file := append(ebml(idEBML, []byte{0x42, 0x86, 0x81, 0x01}), segment...)
	clusterOff := bytes.Index(file, idCluster)

	hdr, err := hlParseMkv(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	patches, chosen := hdr.patches(prefs([2]string{"Original", "eng"}), "e1.mkv")
	if chosen != 3 || len(patches) == 0 {
		t.Fatalf("chosen=%d patches=%d", chosen, len(patches))
	}
	out := applyTestPatches(t, file, patches)
	if !bytes.Equal(out[clusterOff:], file[clusterOff:]) {
		t.Fatal("Cluster changed")
	}
	patched, err := hlParseMkv(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(patched.tracks) != 2 || patched.tracks[0].Number != 3 || !patched.tracks[0].enabled {
		t.Fatalf("chosen track should be first and enabled: %+v", patched.tracks)
	}
	if patched.tracks[1].Number != 2 || patched.tracks[1].forced {
		t.Fatalf("non-chosen track should not stay forced: %+v", patched.tracks[1])
	}
}

// Concurrent calls to hdr.patches must not mutate shared header state.
func TestHomelabMkvPatchesConcurrent(t *testing.T) {
	file := testMkv()
	hdr, err := hlParseMkv(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				p, chosen := hdr.patches(prefs([2]string{"Original", "eng"}), "e1.mkv")
				if chosen != 3 || len(p) == 0 {
					t.Errorf("unexpected chosen=%d patches=%d", chosen, len(p))
				}
			}
		}()
	}
	wg.Wait()
}

// an MKV header with a video track and these audio tracks ({name, language}), in this order
func testMkvAudio(audio ...[2]string) *hlMkvHeader {
	entries := [][]byte{ebml(idEntry, ebmlUint(idNumber, 1), ebmlUint(idType, 1))}
	for i, a := range audio {
		entries = append(entries, ebml(idEntry, ebmlUint(idNumber, byte(i+2)), ebmlUint(idType, 2),
			ebml(idName, []byte(a[0])), ebml(idLang, []byte(a[1]))))
	}
	segment := ebml(idSegment, ebml(idTracks, entries...), ebml(idCluster, make([]byte, 10)))
	hdr, err := hlParseMkv(bytes.NewReader(append(ebml(idEBML, []byte{0x42, 0x86, 0x81, 0x01}), segment...)))
	if err != nil {
		panic(err)
	}
	return hdr
}

func prefs(p ...[2]string) settings.HomelabAudioChoice {
	c := settings.HomelabAudioChoice{}
	for _, x := range p {
		c.Tracks = append(c.Tracks, settings.HomelabAudioPref{Name: x[0], Lang: x[1]})
	}
	return c
}

func TestHomelabMkvPick(t *testing.T) {
	hdr, _ := hlParseMkv(bytes.NewReader(testMkv())) // DVO - Кубик в Кубе (rus), Original (eng)
	cases := []struct {
		choice settings.HomelabAudioChoice
		want   int
		how    string
	}{
		{prefs([2]string{"Original", "eng"}), 1, "1"},
		{prefs([2]string{"LostFilm", "rus"}, [2]string{"Кубик в Кубе", "rus"}), 0, "2"}, // the second preference, by a part of the name
		{prefs([2]string{"LostFilm", "rus"}), 0, "lang"},                                // none by name: the same language
		{prefs([2]string{"LostFilm", "ukr"}), -1, ""},                                   // nothing fits: the file as is
		{settings.HomelabAudioChoice{}, -1, ""},
	}
	for _, c := range cases {
		if got, how := hdr.pick(c.choice, "e1.mkv"); got != c.want || how != c.how {
			t.Fatalf("%+v: got %d %q, want %d %q", c.choice, got, how, c.want, c.how)
		}
	}
	if _, err := hlParseMkv(bytes.NewReader([]byte("not an mkv at all"))); err == nil {
		t.Fatal("garbage must not parse")
	}
}

// A season: LostFilm dubbed episodes 1-3 only, HDRezka the rest. "LostFilm, else HDRezka" — and even with only
// "LostFilm" chosen an episode without it gets the Russian dub, never the original that comes first in the file.
func TestHomelabMkvPickSeries(t *testing.T) {
	early := testMkvAudio([2]string{"LostFilm.TV", "rus"}, [2]string{"HDrezka Studio", "rus"}, [2]string{"Original", "eng"})
	late := testMkvAudio([2]string{"Original", "eng"}, [2]string{"HDrezka Studio", "rus"})

	both := prefs([2]string{"LostFilm", "rus"}, [2]string{"HDrezka Studio", "rus"})
	if got, how := early.pick(both, "e1.mkv"); got != 0 || how != "1" {
		t.Fatalf("early episode: got %d %q", got, how)
	}
	if got, how := late.pick(both, "e4.mkv"); got != 1 || how != "2" {
		t.Fatalf("late episode: got %d %q, want HDrezka by the second preference", got, how)
	}
	if got, how := late.pick(prefs([2]string{"LostFilm", "rus"}), "e4.mkv"); got != 1 || how != "lang" {
		t.Fatalf("late episode, only LostFilm chosen: got %d %q, want the Russian HDrezka", got, how)
	}
}

// A track chosen for one episode wins over the torrent's list there, and only there.
func TestHomelabMkvPickOwnTrack(t *testing.T) {
	ep := testMkvAudio([2]string{"LostFilm.TV", "rus"}, [2]string{"HDrezka Studio", "rus"}, [2]string{"Original", "eng"})
	choice := prefs([2]string{"LostFilm", "rus"})
	choice.Files = map[string]settings.HomelabAudioPref{"s/e2.mkv": {Name: "Original", Lang: "eng", Index: 2}}

	if got, how := ep.pick(choice, "s/e2.mkv"); got != 2 || how != "file" {
		t.Fatalf("own track of the episode: got %d %q", got, how)
	}
	if got, how := ep.pick(choice, "s/e3.mkv"); got != 0 || how != "1" {
		t.Fatalf("other episodes keep the torrent's choice: got %d %q", got, how)
	}
	// the torrent's list empty: only that episode is changed
	choice.Tracks = nil
	if got, _ := ep.pick(choice, "s/e3.mkv"); got != -1 {
		t.Fatalf("no list, no own track: the file as is, got %d", got)
	}
	// the file changed (another release under the same name): the position no longer has that name — by the name
	choice.Files["s/e2.mkv"] = settings.HomelabAudioPref{Name: "HDrezka Studio", Index: 0}
	if got, how := ep.pick(choice, "s/e2.mkv"); got != 1 || how != "file" {
		t.Fatalf("own track by the name: got %d %q", got, how)
	}
}

func TestHomelabSameName(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"LostFilm", "LostFilm.TV", true},
		{"lostfilm tv", "LostFilm.TV 18+", true},
		{"HDrezka Studio", "HDRezka", true},
		{"Original", "Кубик в Кубе", false},
		{"a", "abc", false}, // too short to be a part of a name
		{"", "", false},
	} {
		if got := hlSameName(c.a, c.b); got != c.want {
			t.Fatalf("%q vs %q: got %v", c.a, c.b, got)
		}
	}
}
