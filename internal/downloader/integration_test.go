package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aeneaj/qobuz-dl-go/internal/api"
)

// Integration tests for the album/track download flow: a fake Qobuz API plus a
// file server, driven through the real Downloader. They cover what the unit
// tests cannot — that metadata, path building, the worker pool, tagging and
// the downloads DB actually fit together.

const qobuzBase = "https://www.qobuz.com/api.json/0.2/"

// rewriteTransport redirects Qobuz API calls to the test server. File URLs are
// already absolute test-server URLs, so they pass through untouched.
type rewriteTransport struct {
	target  string // e.g. srv.URL + "/api.json/0.2/"
	wrapped http.RoundTripper
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if raw := req.URL.String(); strings.HasPrefix(raw, qobuzBase) {
		u, err := url.Parse(rt.target + strings.TrimPrefix(raw, qobuzBase))
		if err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		req.URL = u
		req.Host = u.Host
	}
	return rt.wrapped.RoundTrip(req)
}

// fakeTrack is the subset of a Qobuz track object the downloader reads.
type fakeTrack struct {
	ID          int
	Title       string
	Number      int
	MediaNumber int // 0 leaves media_number out of the track object
	Performer   string
}

// fakeQobuz serves album metadata, file URLs, audio bytes and cover art.
type fakeQobuz struct {
	srv    *httptest.Server
	tracks []fakeTrack

	// knobs for the failure-path tests
	noFileURLFor map[int]bool // track IDs that fail track/getFileUrl
	sampleOnly   map[int]bool // track IDs returned as unstreamable samples
	onlyQuality  int          // when set, every other format_id fails (quality fallback path)
	zeroRateFor  map[int]bool // track IDs served with sampling_rate 0 (nothing usable)
	// degraded answers 200 with a response that holds no full track — a
	// "preview", a "zero-rate" or a "no-url" one — for format_ids above
	// degradeAbove, and the normal response at or below it. "cut" is a
	// normal response whose audio sends 1 byte and hangs up, as the CDN did
	// for album 0060254736219. "lower" is a full track at degradeAbove instead
	// of the format_id asked for, with the restriction Qobuz flags it with.
	degraded     map[int]string
	degradeAbove int
	audioPad     int64 // extra audio bytes per file, for the memory benchmarks

	// knobs for the latency benchmarks (bench_test.go). apiDelay is added to
	// every API answer — a warm call to www.qobuz.com measured 145–320 ms,
	// median ~180 ms. audioRate caps each audio response in bytes/s, the
	// per-connection CDN limit the worker pool exists to work around.
	apiDelay  time.Duration
	audioRate int64

	firstAudio atomic.Int64 // UnixNano of the first audio request; 0 until then
	fileHits   atomic.Int64 // audio files actually served
	inFlight   atomic.Int64 // audio responses being written right now
	peakFlight atomic.Int64 // the most there ever were at once
	mu         sync.Mutex
	seenURLs   []string
	fileReqs   []string    // "trackID@format_id" of every track/getFileUrl request
	gone       map[int]int // track ID → audio requests still to answer 410 Gone, as for an expired link
}

func newFakeQobuz(t testing.TB, tracks []fakeTrack) *fakeQobuz {
	t.Helper()
	q := &fakeQobuz{
		tracks:       tracks,
		noFileURLFor: map[int]bool{},
		sampleOnly:   map[int]bool{},
		zeroRateFor:  map[int]bool{},
		degraded:     map[int]string{},
		gone:         map[int]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api.json/0.2/album/get", q.handleAlbumGet)
	mux.HandleFunc("/api.json/0.2/track/getFileUrl", q.handleFileURL)
	mux.HandleFunc("/api.json/0.2/track/get", q.handleTrackGet)
	mux.HandleFunc("/api.json/0.2/album/search", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{"albums": map[string]interface{}{"items": []interface{}{
			map[string]interface{}{"id": "alb1", "title": "Test Album", "duration": float64(60), "artist": map[string]interface{}{"name": "Test Artist"}},
		}}})
	})
	// track/search finds the first track whose title the query contains.
	mux.HandleFunc("/api.json/0.2/track/search", func(w http.ResponseWriter, r *http.Request) {
		q.record(r.URL.Path)
		items := []interface{}{}
		for _, tr := range q.tracks {
			if strings.Contains(r.URL.Query().Get("query"), tr.Title) {
				items = append(items, map[string]interface{}{"id": float64(tr.ID), "title": tr.Title})
				break
			}
		}
		writeJSON(w, map[string]interface{}{"tracks": map[string]interface{}{"items": items}})
	})
	mux.HandleFunc("/audio/", q.handleAudio)
	mux.HandleFunc("/img/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		q.record(r.URL.Path)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 'J', 'F', 'I', 'F', 0xFF, 0xD9})
	})
	q.srv = httptest.NewServer(mux)
	t.Cleanup(q.srv.Close)
	return q
}

func (q *fakeQobuz) record(path string) {
	q.mu.Lock()
	q.seenURLs = append(q.seenURLs, path)
	q.mu.Unlock()
}

// count returns how many requests hit an endpoint suffix so far.
func (q *fakeQobuz) count(suffix string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, u := range q.seenURLs {
		if strings.HasSuffix(u, suffix) {
			n++
		}
	}
	return n
}

func (q *fakeQobuz) handleAlbumGet(w http.ResponseWriter, r *http.Request) {
	q.record(r.URL.Path)
	time.Sleep(q.apiDelay)
	if r.URL.Query().Get("album_id") == "gone" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	items := make([]interface{}, 0, len(q.tracks))
	for _, tr := range q.tracks {
		items = append(items, map[string]interface{}{
			"id":                    float64(tr.ID),
			"title":                 tr.Title,
			"track_number":          float64(tr.Number),
			"maximum_bit_depth":     float64(24),
			"maximum_sampling_rate": float64(96),
			"streamable":            true,
			"performer":             map[string]interface{}{"name": tr.Performer},
		})
		if tr.MediaNumber != 0 {
			items[len(items)-1].(map[string]interface{})["media_number"] = float64(tr.MediaNumber)
		}
	}
	writeJSON(w, map[string]interface{}{
		"id":                    "alb1",
		"title":                 "Test Album",
		"streamable":            true,
		"release_date_original": "2021-05-04",
		"tracks_count":          float64(len(q.tracks)),
		"artist":                map[string]interface{}{"name": "Test Artist"},
		"image":                 map[string]interface{}{"large": q.srv.URL + "/img/cover.jpg"},
		"tracks":                map[string]interface{}{"items": items},
	})
}

// handleTrackGet serves track/get: one track with its album, the shape
// downloadTrackByID reads for playlists and the CSV import.
func (q *fakeQobuz) handleTrackGet(w http.ResponseWriter, r *http.Request) {
	q.record(r.URL.Path)
	time.Sleep(q.apiDelay)
	var n int
	fmt.Sscanf(r.URL.Query().Get("track_id"), "%d", &n)
	for _, tr := range q.tracks {
		if tr.ID != n {
			continue
		}
		writeJSON(w, map[string]interface{}{
			"id":           float64(tr.ID),
			"title":        tr.Title,
			"track_number": float64(tr.Number),
			"performer":    map[string]interface{}{"name": tr.Performer},
			"album": map[string]interface{}{
				"title":                 "Test Album",
				"release_date_original": "2021-05-04",
				"tracks_count":          float64(len(q.tracks)),
				"artist":                map[string]interface{}{"name": "Test Artist"},
				"image":                 map[string]interface{}{"large": q.srv.URL + "/img/cover.jpg"},
			},
		})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (q *fakeQobuz) handleFileURL(w http.ResponseWriter, r *http.Request) {
	q.record(r.URL.Path)
	time.Sleep(q.apiDelay)
	id := r.URL.Query().Get("track_id")
	var n int
	fmt.Sscanf(id, "%d", &n)

	var fid int
	fmt.Sscanf(r.URL.Query().Get("format_id"), "%d", &fid)
	q.mu.Lock()
	q.fileReqs = append(q.fileReqs, fmt.Sprintf("%d@%d", n, fid))
	q.mu.Unlock()
	if q.onlyQuality != 0 && fid != q.onlyQuality {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"message": "not available at this quality"})
		return
	}

	if q.noFileURLFor[n] {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"message": "no file url"})
		return
	}
	ext := "flac"
	if fid == 5 {
		ext = "mp3"
	}
	resp := map[string]interface{}{
		"track_id":      float64(n),
		"format_id":     float64(fid),
		"bit_depth":     float64(24),
		"sampling_rate": float64(96),
		"url":           fmt.Sprintf("%s/audio/%d.%s", q.srv.URL, n, ext),
	}
	if q.zeroRateFor[n] {
		resp["bit_depth"], resp["sampling_rate"] = float64(0), float64(0)
	}
	if q.sampleOnly[n] {
		// A preview carries preview-quality numbers, so a caller that reads
		// the format off a sample gets the wrong answer, not just a useless one.
		resp["sample"] = true
		resp["bit_depth"], resp["sampling_rate"] = float64(16), float64(44.1)
	}
	if fid > q.degradeAbove {
		switch q.degraded[n] {
		case "preview":
			resp["sample"] = true
		case "zero-rate":
			resp["bit_depth"], resp["sampling_rate"] = float64(0), float64(0)
		case "no-url":
			delete(resp, "url")
		case "cut":
			resp["url"] = fmt.Sprintf("%s/audio/cut/%d.%s", q.srv.URL, n, ext)
		case "lower":
			resp["format_id"] = float64(q.degradeAbove)
			resp["bit_depth"], resp["sampling_rate"] = float64(16), float64(44.1)
			resp["restrictions"] = []interface{}{map[string]interface{}{"code": "FormatRestrictedByFormatAvailability"}}
		}
	}
	writeJSON(w, resp)
}

func (q *fakeQobuz) handleAudio(w http.ResponseWriter, r *http.Request) {
	var n int
	fmt.Sscanf(strings.TrimSuffix(path.Base(r.URL.Path), path.Ext(r.URL.Path)), "%d", &n)
	q.mu.Lock()
	expired := q.gone[n] > 0
	if expired {
		q.gone[n]--
	}
	q.mu.Unlock()
	if expired {
		http.Error(w, "Gone", http.StatusGone)
		return
	}
	q.record(r.URL.Path)
	q.fileHits.Add(1)
	q.firstAudio.CompareAndSwap(0, time.Now().UnixNano())
	now := q.inFlight.Add(1)
	defer q.inFlight.Add(-1)
	for peak := q.peakFlight.Load(); now > peak && !q.peakFlight.CompareAndSwap(peak, now); peak = q.peakFlight.Load() {
	}
	body, ctype := makeFakeFLAC(), "audio/flac"
	if strings.HasSuffix(r.URL.Path, ".mp3") {
		body, ctype = makeFakeMP3(), "audio/mpeg"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", fmt.Sprint(int64(len(body))+q.audioPad))
	if strings.Contains(r.URL.Path, "/cut/") {
		w.Write(body[:1]) // short of Content-Length: net/http drops the conn
		return
	}
	w.Write(body)
	// Streamed from one small buffer so the server's own allocations stay
	// out of the client's memory numbers.
	pad := make([]byte, 32<<10)
	start, sent := time.Now(), int64(0)
	for n := q.audioPad; n > 0; n -= int64(len(pad)) {
		k := min(n, int64(len(pad)))
		if q.audioRate > 0 {
			// Paced against the start, not chunk by chunk, so sleep
			// granularity does not drift the rate. The wait comes before the
			// write: after the last one the client already has the whole file,
			// and a request still sleeping here counted as in flight.
			sent += k
			time.Sleep(time.Until(start.Add(time.Duration(sent * int64(time.Second) / q.audioRate))))
		}
		w.Write(pad[:k])
	}
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// newTestDownloader wires a Downloader to the fake server. opts is applied on
// top of sensible defaults so each test only states what it cares about.
func newTestDownloader(t testing.TB, q *fakeQobuz, tweak func(*Options)) (*Downloader, string) {
	t.Helper()
	dir := t.TempDir()

	hc := q.srv.Client()
	hc.Transport = &rewriteTransport{target: q.srv.URL + "/api.json/0.2/", wrapped: hc.Transport}
	c := api.NewWithHTTP("appid", []string{"secret"}, hc)
	c.UAT, c.UserID, c.Secret = "token", "1", "secret"

	opts := Options{
		Directory:    dir,
		Quality:      7,
		Workers:      3,
		NoDB:         true,
		NoCover:      false,
		FolderFormat: "{artist} - {album}",
		TrackFormat:  "{tracknumber}. {tracktitle}",
	}
	if tweak != nil {
		tweak(&opts)
	}
	d, err := New(c, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d, dir
}

// captureStdout returns what fn wrote to stdout. A pipe is not a terminal, so
// this is also what running with "> log.txt" looks like.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	out := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); out <- b }()
	fn()
	os.Stdout = stdout
	w.Close()
	return string(<-out)
}

// relFiles lists every file under root, as slash-separated relative paths.
func relFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(out)
	return out
}

func threeTracks() []fakeTrack {
	return []fakeTrack{
		{ID: 101, Title: "First Song", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 102, Title: "Second Song", Number: 2, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 103, Title: "Third Song", Number: 3, MediaNumber: 1, Performer: "Test Artist"},
	}
}

// ---- tests --------------------------------------------------------------

func TestIntegration_DownloadAlbum(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	d, dir := newTestDownloader(t, q, nil)

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	want := []string{
		"Test Artist - Test Album/01. First Song.flac",
		"Test Artist - Test Album/02. Second Song.flac",
		"Test Artist - Test Album/03. Third Song.flac",
		"Test Artist - Test Album/cover.jpg",
	}
	got := relFiles(t, dir)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files on disk:\ngot:\n  %s\nwant:\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}

	// No .tmp leftovers: downloadAndTag must rename, not copy.
	for _, f := range got {
		if strings.Contains(f, ".tmp") {
			t.Errorf("temporary file left behind: %s", f)
		}
	}

	// One link per track: each call costs ~180 ms against the real API, and
	// resolveFormat's answer for the first track used to be asked for again.
	if want := []string{"101@7", "102@7", "103@7"}; !slices.Equal(q.fileReqs, want) {
		t.Errorf("getFileUrl requests = %v, want %v", q.fileReqs, want)
	}
}

// TestIntegration_TracksAreTagged checks the downloaded file really went
// through tagFLAC — a rename-only path would still produce the right names.
func TestIntegration_TracksAreTagged(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, nil)

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	path := filepath.Join(dir, "Test Artist - Test Album", "01. First Song.flac")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read track: %v", err)
	}
	if string(data[:4]) != "fLaC" {
		t.Fatalf("not a FLAC file: % x", data[:4])
	}
	for _, want := range []string{"First Song", "Test Album", "Test Artist"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("Vorbis comments missing %q", want)
		}
	}
}

// TestIntegration_SkipsUnavailableTracks covers the two guards in
// collectTrackJobs: a failed track/getFileUrl and a sample-only response.
// Neither may abort the album.
func TestIntegration_SkipsUnavailableTracks(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.noFileURLFor[102] = true
	q.sampleOnly[103] = true

	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.QualityFallback = false // otherwise 102 retries at other qualities
		o.NoCover = true
	})

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	want := []string{"Test Artist - Test Album/01. First Song.flac"}
	if got := relFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// Issue #12: a track that would not download at 7 came down fine at 6. Qobuz
// rarely refuses a quality with an HTTP error; it answers 200 with something
// that holds no full track, and each of those used to skip the track silently,
// bypassing the fallback that only ran on errors.
func TestIntegration_FallbackOnDegradedResponse(t *testing.T) {
	all := []string{
		"Test Artist - Test Album/01. First Song.flac",
		"Test Artist - Test Album/02. Second Song.flac",
		"Test Artist - Test Album/03. Third Song.flac",
	}
	cases := []struct {
		how      string
		fallback bool
		want     []string
	}{
		{"preview", true, all},
		{"zero-rate", true, all},
		{"no-url", true, all},
		// getFileUrl is fine but the bytes never arrive: the quality below
		// is asked for after the retries run out, not the track dropped.
		{"cut", true, all},
		{"cut", false, []string{all[0], all[2]}},
		// Without the fallback the track is still skipped, but as an error
		// naming the reason, and nothing below 7 is asked for.
		{"preview", false, []string{all[0], all[2]}},
		// Issue #24: a 200 with no URL returned nil after its bar was made,
		// so the bar never finished and p.Wait() hung the whole album.
		{"no-url", false, []string{all[0], all[2]}},
		// One track the album has only at a lower quality is skipped; the
		// album is, when it is the first one (the test below).
		{"lower", false, []string{all[0], all[2]}},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/fallback=%v", c.how, c.fallback), func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			q.degraded[102], q.degradeAbove = c.how, 6

			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Quality = 7
				o.QualityFallback = c.fallback
				o.NoCover = true
			})
			d.retryDelay = time.Millisecond
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Fatalf("downloadAlbum: %v", err)
			}
			if got := relFiles(t, dir); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Errorf("files = %v, want %v", got, c.want)
			}

			// The file on disk alone proves little: the fake serves full audio
			// even for a preview URL. What matters is where the bytes came from.
			reqs := strings.Join(q.fileReqs, " ")
			if got := strings.Contains(reqs, "102@6"); got != c.fallback {
				t.Errorf("asked for track 102 at quality 6: %v, want %v (requests: %s)", got, c.fallback, reqs)
			}
			// Falling back means going down: 27 is above the cap the user set.
			if strings.Contains(reqs, "@27") {
				t.Errorf("asked for quality 27 with 7 requested (requests: %s)", reqs)
			}
		})
	}
}

// Qobuz answers a quality the release does not have with a lower one, a 200 and
// a restriction. --no-fallback only stopped the program's own fallback, so the
// album it promises to skip was downloaded at the lower quality.
func TestIntegration_NoFallbackSkipsLowerQualityRelease(t *testing.T) {
	cases := []struct {
		name     string
		fallback bool
		run      func(*Downloader, string) error
		want     int // audio files
	}{
		{"album", false, func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}, 0},
		{"album with fallback", true, func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}, 3},
		{"loose track", false, func(d *Downloader, dir string) error {
			return d.downloadTrackByID(context.Background(), "101", dir)
		}, 0},
		{"loose track with fallback", true, func(d *Downloader, dir string) error {
			return d.downloadTrackByID(context.Background(), "101", dir)
		}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			q.degraded[101], q.degraded[102], q.degraded[103] = "lower", "lower", "lower"
			q.degradeAbove = 6
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Quality = 27
				o.QualityFallback = c.fallback
			})

			var err error
			captureStdout(t, func() { err = c.run(d, dir) })

			if got := q.fileHits.Load(); got != int64(c.want) {
				t.Errorf("%d tracks downloaded, want %d", got, c.want)
			}
			if c.fallback {
				if err != nil {
					t.Errorf("err = %v, want nil", err)
				}
				// The lower quality came with the answer: nothing to ask again.
				if got := q.count("track/getFileUrl"); got != c.want {
					t.Errorf("%d links asked for, want %d", got, c.want)
				}
				return
			}
			// Returned, not printed: under the TUI nobody would see it.
			if !errors.Is(err, errDowngraded) {
				t.Errorf("err = %v, want errDowngraded", err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("a skipped release left %v behind", entries)
			}
			if got := q.count("track/getFileUrl"); got != 1 {
				t.Errorf("%d links asked for, want 1: the first answer settles it", got)
			}
		})
	}
}

// TestIntegration_FailureReachesRedirectedStdout: with stdout sent to a file,
// mpb never renders, and what went through it waited for a render that never
// came. The failure notice was lost and the run looked clean.
func TestIntegration_FailureReachesRedirectedStdout(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.noFileURLFor[102] = true
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	var err error
	got := captureStdout(t, func() { err = d.downloadAlbum(context.Background(), "alb1", dir) })

	if err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}
	if !strings.Contains(got, "(track 102)") {
		t.Errorf("the failure of track 102 never reached stdout:\n%s", got)
	}
}

// TestIntegration_MultiDisc pins the "Disc N" layout, which only triggers when
// media_number varies across the tracklist.
// A track without media_number on a multi-disc album used to crash the whole
// program: detectMultiDisc tolerates the missing field, but the per-track
// disc lookup asserted its type unchecked. The track goes to Disc 1.
func TestIntegration_MultiDiscTrackWithoutMediaNumber(t *testing.T) {
	q := newFakeQobuz(t, []fakeTrack{
		{ID: 201, Title: "Opener", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 202, Title: "Closer", Number: 1, MediaNumber: 2, Performer: "Test Artist"},
		{ID: 203, Title: "Stray", Number: 2, Performer: "Test Artist"},
	})
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}
	want := []string{
		"Test Artist - Test Album/Disc 1/01. Opener.flac",
		"Test Artist - Test Album/Disc 1/02. Stray.flac",
		"Test Artist - Test Album/Disc 2/01. Closer.flac",
	}
	if got := relFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

func TestIntegration_MultiDisc(t *testing.T) {
	q := newFakeQobuz(t, []fakeTrack{
		{ID: 201, Title: "Opener", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 202, Title: "Closer", Number: 1, MediaNumber: 2, Performer: "Test Artist"},
	})
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	want := []string{
		"Test Artist - Test Album/Disc 1/01. Opener.flac",
		"Test Artist - Test Album/Disc 2/01. Closer.flac",
	}
	if got := relFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestIntegration_DBSkipsSecondRun exercises the downloads DB across two full
// runs.
//
// Asserting "no audio re-downloaded" is not enough: downloadAndTag also bails
// out on an os.Stat of the final file, so that holds even with the DB
// disabled. The DB acts earlier, in collectTrackJobs, and its observable
// effect is that no track/getFileUrl call is made at all. resolveFormat still
// makes exactly one for the first track, so that is the expected floor.
func TestIntegration_DBSkipsSecondRun(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	dbPath := filepath.Join(t.TempDir(), "downloads.db")
	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.NoDB = false
		o.DBPath = dbPath
		o.NoCover = true
	})

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if got := q.fileHits.Load(); got != 3 {
		t.Fatalf("first run served %d audio files, want 3", got)
	}
	// One per track: collectTrackJobs reuses resolveFormat's answer.
	if got := q.count("/track/getFileUrl"); got != 3 {
		t.Fatalf("first run made %d getFileUrl calls, want 3", got)
	}

	before := q.count("/track/getFileUrl")
	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := q.fileHits.Load(); got != 3 {
		t.Errorf("second run re-downloaded audio: %d files served in total, want 3", got)
	}
	if got := q.count("/track/getFileUrl") - before; got != 1 {
		t.Errorf("second run made %d getFileUrl calls, want 1 (resolveFormat only) — "+
			"the DB did not skip the tracks", got)
	}
}

// TestIntegration_WorkerCounts runs the same album at several pool sizes. All
// must produce identical output; serial (1) is the control.
//
// It also checks that links are asked for in a pipeline, not all before the
// first download: they expire, and asking for every one first kept each
// download waiting on all of them. The resolver can be at most 2W+1 jobs
// ahead of the downloads that have started — W wait in the channel, one is
// in its hands, and W more may be held by workers yet to request audio — so
// link k comes after at least k-(2W+1) audio requests.
func TestIntegration_WorkerCounts(t *testing.T) {
	const tracks = 12
	var reference []string
	for _, workers := range []int{1, 2, 3, 8} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			q := newFakeQobuz(t, benchTracks(tracks))
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Workers = workers
				o.NoCover = true
			})
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Fatalf("downloadAlbum: %v", err)
			}
			got := relFiles(t, dir)
			if reference == nil {
				reference = got
			} else if strings.Join(got, "\n") != strings.Join(reference, "\n") {
				t.Errorf("workers=%d produced %v, want %v", workers, got, reference)
			}
			if n := q.fileHits.Load(); n != tracks {
				t.Errorf("served %d audio files, want %d", n, tracks)
			}

			q.mu.Lock()
			defer q.mu.Unlock()
			links, audio := 0, 0
			for _, u := range q.seenURLs {
				switch {
				case strings.HasSuffix(u, "/track/getFileUrl"):
					links++
					if audio < links-(2*workers+1) {
						t.Fatalf("link %d asked for after only %d downloads began, want at least %d: %v",
							links, audio, links-(2*workers+1), q.seenURLs)
					}
				case strings.HasPrefix(u, "/audio/"):
					audio++
				}
			}
		})
	}
}

// TestIntegration_CancelledContext checks that cancelling before the run
// leaves no partial files behind.
func TestIntegration_CancelledContext(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// An aborted run may report an error or return cleanly having done
	// nothing; what matters is that no audio lands on disk.
	_ = d.downloadAlbum(ctx, "alb1", dir)

	for _, f := range relFiles(t, dir) {
		if strings.HasSuffix(f, ".flac") || strings.Contains(f, ".tmp") {
			t.Errorf("cancelled run left %s on disk", f)
		}
	}
}

// TestIntegration_HandleURL covers the dispatch layer: a Qobuz album URL must
// reach downloadAlbum and land files in Options.Directory.
func TestIntegration_HandleURL(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.HandleURL(context.Background(), "https://open.qobuz.com/album/alb1"); err != nil {
		t.Fatalf("HandleURL: %v", err)
	}
	want := []string{"Test Artist - Test Album/01. First Song.flac"}
	if got := relFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestIntegration_DownloadURLsLeavesForeignFilesAlone: Directory can be "." or
// "~", so a run must not delete what it did not write. DownloadURLs used to
// finish with a recursive sweep of every ".*.tmp" under Directory, which
// matches Syncthing's in-flight ".syncthing.<name>.tmp" files.
func TestIntegration_DownloadURLsLeavesForeignFilesAlone(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	foreign := []string{
		filepath.Join(dir, ".syncthing.song.flac.tmp"),
		filepath.Join(dir, "Other", ".01.tmp"),
	}
	for _, f := range foreign {
		if err := os.MkdirAll(filepath.Dir(f), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("not ours"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})

	for _, f := range foreign {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s was removed: %v", f, err)
		}
	}
}

// Under the TUI what is printed is discarded, so a failure has to come back or
// nobody hears of it. Past a failure the run carries on, and each one is printed
// once: a list of URLs goes through DownloadURLs twice.
func TestIntegration_DownloadURLsReturnsFailures(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })
	list := filepath.Join(t.TempDir(), "urls.txt")
	if err := os.WriteFile(list, []byte("https://open.qobuz.com/album/gone\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var err error
	out := captureStdout(t, func() {
		err = d.DownloadURLs(context.Background(), []string{"not a url", list, "https://open.qobuz.com/album/alb1"})
	})

	for _, want := range []string{"not a url", "album metadata gone"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to name %q", err, want)
		}
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%q printed %d times, want once:\n%s", want, n, out)
		}
	}
	if len(relFiles(t, dir)) != 1 {
		t.Errorf("the run stopped at the failures: %v", relFiles(t, dir))
	}
}

// Playlists and CSV imports used to download one track at a time, whatever
// --workers said. They go through the worker pool now, and their tracks — all
// from one album here — share a folder: each must arrive whole under its own
// temporary name, and the shared cover must be fetched once.
func TestIntegration_LooseTracksUseThePool(t *testing.T) {
	const tracks = 6
	cases := []struct {
		name string
		run  func(*testing.T, *Downloader)
	}{
		{"playlist", func(t *testing.T, d *Downloader) {
			items := make([]interface{}, tracks)
			for i := range items {
				items[i] = map[string]interface{}{"id": float64(101 + i)}
			}
			pages := []map[string]interface{}{{"name": "P", "tracks": map[string]interface{}{"items": items}}}
			if err := d.downloadPlaylist(context.Background(), pages); err != nil {
				t.Fatalf("downloadPlaylist: %v", err)
			}
		}},
		{"csv", func(t *testing.T, d *Downloader) {
			body := "Track name,Artist name\n"
			for i := range tracks {
				body += fmt.Sprintf("Song %d,A\n", i+1)
			}
			body += "Nothing Like This,A\n"
			failed, err := d.DownloadCSV(context.Background(), writeCSV(t, body), "")
			if err != nil || failed != 1 {
				t.Fatalf("DownloadCSV = %d, %v; want 1 (the row Qobuz does not have), nil", failed, err)
			}
		}},
	}
	for _, c := range cases {
		for _, workers := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s/workers=%d", c.name, workers), func(t *testing.T) {
				q := newFakeQobuz(t, benchTracks(tracks))
				q.audioPad, q.audioRate = 64<<10, 512<<10 // 1/8 s per track, so they overlap
				d, dir := newTestDownloader(t, q, func(o *Options) { o.Workers = workers; o.NoM3U = true })
				captureStdout(t, func() { c.run(t, d) })

				if got := q.peakFlight.Load(); got != int64(workers) {
					t.Errorf("at most %d tracks downloaded at once, want %d", got, workers)
				}
				if got := q.count("/img/cover.jpg"); got != 1 {
					t.Errorf("the shared cover was fetched %d times, want 1", got)
				}
				var audio int
				for _, f := range relFiles(t, dir) {
					if strings.Contains(f, ".tmp") {
						t.Errorf("temporary file left behind: %s", f)
					}
					if !strings.HasSuffix(f, ".flac") {
						continue
					}
					audio++
					data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
					if err != nil || len(data) < 64<<10 || string(data[:4]) != "fLaC" {
						t.Errorf("%s: not a whole tagged FLAC (%d bytes, err %v)", f, len(data), err)
					}
				}
				if audio != tracks {
					t.Errorf("%d tracks on disk, want %d: %v", audio, tracks, relFiles(t, dir))
				}
			})
		}
	}
}

// A loose track carries its album under "album", not at the root as an album's
// tracks do: {albumartist}, and {artist} with no performer to name, used to
// come out as n_a. The skip check builds the same name on its own, so a track
// just downloaded must also be found again.
func TestIntegration_LooseTrackNames(t *testing.T) {
	cases := []struct {
		name, performer, want string
	}{
		{"performer", "Björk", "Test Artist/Björk - Jóga.flac"},
		{"no performer", "", "Test Artist/Test Artist - Jóga.flac"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, []fakeTrack{{ID: 101, Title: "Jóga", Number: 1, Performer: c.performer}})
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.TrackFormat = "{albumartist}/{artist} - {tracktitle}"
				o.NoCover = true
				o.NoDB = false
				o.DBPath = filepath.Join(t.TempDir(), "downloads.db")
			})
			captureStdout(t, func() {
				if err := d.downloadTrackByID(context.Background(), "101", dir); err != nil {
					t.Fatalf("downloadTrackByID: %v", err)
				}
				if again, err := d.prepareTrack(context.Background(), "101", dir, 1); err != nil || again != nil {
					t.Errorf("second run did not skip a track on disk and in the DB (err %v)", err)
				}
			})
			want := []string{"Test Artist - Test Album/" + c.want}
			if got := relFiles(t, dir); !slices.Equal(got, want) {
				t.Errorf("files = %q, want %q", got, want)
			}
		})
	}
}

func TestIntegration_CollectionsReturnFailures(t *testing.T) {
	items := func(ids ...string) map[string]interface{} {
		list := make([]interface{}, len(ids))
		for i, id := range ids {
			list[i] = map[string]interface{}{"id": id}
		}
		return map[string]interface{}{"items": list}
	}
	cases := []struct {
		name string
		run  func(context.Context, *Downloader) error
		want string
	}{
		{"discography", func(ctx context.Context, d *Downloader) error {
			pages := []map[string]interface{}{{"name": "A", "albums": items("gone", "alb1")}}
			return d.downloadAlbumCollection(ctx, pages, "albums", "discography", false)
		}, "album gone"},
		{"playlist", func(ctx context.Context, d *Downloader) error {
			// track/get answers 404 for a track the fake does not list.
			return d.downloadPlaylist(ctx, []map[string]interface{}{{"name": "P", "tracks": items("999")}})
		}, "track 999"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks()[:1])
			d, _ := newTestDownloader(t, q, func(o *Options) { o.NoCover = true; o.NoM3U = true })

			var err error
			out := captureStdout(t, func() { err = c.run(context.Background(), d) })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to name %q", err, c.want)
			}
			if strings.Contains(out, c.want) {
				t.Errorf("DownloadURLs prints what comes back, so this prints it twice:\n%s", out)
			}

			// Ctrl+C makes everything left fail, and none of that is a failure.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := c.run(ctx, d); err != nil {
				t.Errorf("after cancelling: %v", err)
			}
		})
	}

	t.Run("DownloadURLs", func(t *testing.T) {
		d, _ := newTestDownloader(t, newFakeQobuz(t, nil), nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := d.DownloadURLs(ctx, []string{"https://open.qobuz.com/album/alb1"}); err != nil {
			t.Errorf("after cancelling: %v", err)
		}
	})
}

// TestIntegration_FolderFormatSurvivesUnresolvableTrack is the regression test
// for issue #22: a folder_format made only of valid placeholders was ignored
// and the album got the default naming instead.
//
// resolveFormat used to ask items[0] alone for the delivered format. Any single
// failure there returned "Unknown", which is what makes cleanFormatStr throw
// away the user's whole template — so one track unavailable at the requested
// quality renamed the entire album, even though every other track downloaded
// fine.
func TestIntegration_FolderFormatSurvivesUnresolvableTrack(t *testing.T) {
	tracks := []fakeTrack{
		{ID: 1, Title: "One", Number: 1, MediaNumber: 1, Performer: "P"},
		{ID: 2, Title: "Two", Number: 2, MediaNumber: 1, Performer: "P"},
		{ID: 3, Title: "Three", Number: 3, MediaNumber: 1, Performer: "P"},
	}
	// The reporter's own format, valid placeholders only.
	const folderFmt = "{year}-{album}-{bit_depth}.{sampling_rate}"
	const want = "2021-Test Album-24.96"

	cases := []struct {
		name   string
		break_ func(*fakeQobuz, *Options)
		want   string
	}{
		{"every track resolves", nil, want},
		{"first track has no file URL", func(q *fakeQobuz, _ *Options) { q.noFileURLFor[1] = true }, want},
		{"first track is a sample", func(q *fakeQobuz, _ *Options) { q.sampleOnly[1] = true }, want},
		{"first track has no usable rate", func(q *fakeQobuz, _ *Options) { q.zeroRateFor[1] = true }, want},
		{
			// The issue #12 shape: not offered at the requested quality, fine
			// one step down. The fallback must feed the folder name too.
			"album only available below the requested quality",
			func(q *fakeQobuz, o *Options) { q.onlyQuality = 6; o.QualityFallback = true },
			"2021-Test Album-24.96",
		},
		{
			// Last resort: nothing resolves at all. The template cannot be
			// honoured (there is no bit depth to report) and cleanFormatStr's
			// substitute stands — announced, since 42ae84d.
			"no track resolves",
			func(q *fakeQobuz, _ *Options) {
				q.noFileURLFor[1], q.noFileURLFor[2], q.noFileURLFor[3] = true, true, true
			},
			"Test Artist - Test Album",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, tracks)
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.FolderFormat = folderFmt
				if c.break_ != nil {
					c.break_(q, o)
				}
			})
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Fatalf("downloadAlbum: %v", err)
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read dir: %v", err)
			}
			var dirs []string
			for _, e := range entries {
				if e.IsDir() {
					dirs = append(dirs, e.Name())
				}
			}
			if len(dirs) != 1 || dirs[0] != c.want {
				t.Errorf("album folder = %v, want [%q]", dirs, c.want)
			}
		})
	}
}

// A lossless request that the API can only satisfy at 320 comes back as MP3.
// The extension and the tagger used to follow Options.Quality, so those bytes
// were written to a .flac name and run through the FLAC tagger.
func TestIntegration_QualityFallbackToMP3WritesMP3(t *testing.T) {
	tracks := []fakeTrack{
		{ID: 1, Title: "One", Number: 1, MediaNumber: 1, Performer: "P"},
		{ID: 2, Title: "Two", Number: 2, MediaNumber: 1, Performer: "P"},
	}
	q := newFakeQobuz(t, tracks)
	q.onlyQuality = 5 // nothing available losslessly

	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.Quality = 7
		o.QualityFallback = true
		o.NoCover = true
		// {format} makes resolveFormat's answer observable: it must report what
		// was delivered, not what was asked for.
		o.FolderFormat = "{album} [{format}]"
	})
	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	if entries, _ := os.ReadDir(dir); len(entries) != 1 || entries[0].Name() != "Test Album [MP3]" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("album folder = %v, want [\"Test Album [MP3]\"]", names)
	}

	files := relFiles(t, dir)
	var audio []string
	for _, f := range files {
		if strings.HasSuffix(f, ".mp3") || strings.HasSuffix(f, ".flac") {
			audio = append(audio, f)
		}
	}
	if len(audio) != 2 {
		t.Fatalf("audio files = %v, want 2", audio)
	}
	for _, f := range audio {
		if !strings.HasSuffix(f, ".mp3") {
			t.Errorf("%q: MP3 bytes written under a lossless extension", f)
		}
		head, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		// ID3v2 means the MP3 tagger ran; "fLaC" would mean the FLAC one did.
		if len(head) < 3 || string(head[:3]) != "ID3" {
			t.Errorf("%q does not start with an ID3 header: % x", f, head[:min(8, len(head))])
		}
	}
}

// The CDN answers 410 Gone once a signed link expires. That says nothing about
// the quality, but it used to trigger the quality fallback: a 24-bit track was
// saved at 16 bits, or failed with --no-fallback. The link is renewed at the
// same quality first — once, so a link that keeps failing still ends.
func TestIntegration_ExpiredLinkIsRenewedAtSameQuality(t *testing.T) {
	cases := []struct {
		name     string
		gone     int // audio requests for track 103 answered 410
		fallback bool
		wantReqs []string // track/getFileUrl requests for track 103, in order
		wantFile string   // the track's file afterwards; "" = none
	}{
		{"renewed", 1, true, []string{"103@7", "103@7"}, "03. Song 3.flac"},
		{"renewed without fallback", 1, false, []string{"103@7", "103@7"}, "03. Song 3.flac"},
		{"renewed once, then the fallback", 2, true, []string{"103@7", "103@7", "103@6"}, "03. Song 3.flac"},
		{"renewed once, then it fails", 2, false, []string{"103@7", "103@7"}, ""},
		{"never served: the ladder still ends", 100, true, []string{"103@7", "103@7", "103@6", "103@5"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, benchTracks(3))
			q.gone[103] = c.gone
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Quality = 7
				o.QualityFallback = c.fallback
				o.NoCover = true
			})
			captureStdout(t, func() {
				if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
					t.Fatalf("downloadAlbum: %v", err)
				}
			})

			var reqs []string
			for _, r := range q.fileReqs {
				if strings.HasPrefix(r, "103@") {
					reqs = append(reqs, r)
				}
			}
			if !slices.Equal(reqs, c.wantReqs) {
				t.Errorf("getFileUrl for track 103 = %v, want %v", reqs, c.wantReqs)
			}

			var got string
			for _, f := range relFiles(t, dir) {
				if base := path.Base(f); strings.HasPrefix(base, "03.") {
					got = base
				}
			}
			if got != c.wantFile {
				t.Errorf("track 103 on disk = %q, want %q", got, c.wantFile)
			}
		})
	}
}

// A track that never reached its final name must not count as downloaded:
// tagAndRename used to swallow that failure and the album finished as if
// nothing had happened.
func TestIntegration_RenameFailureIsNotRecorded(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("needs a user that read-only permissions apply to")
	}
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.NoDB = false
		o.DBPath = filepath.Join(t.TempDir(), "db")
		o.TrackFormat = "locked/{tracktitle}"
	})
	locked := filepath.Join(dir, "Test Artist - Test Album", "locked")
	if err := os.MkdirAll(locked, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0755) })

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	if d.db.has("101") {
		t.Error("the track was recorded as downloaded")
	}
	for _, f := range relFiles(t, dir) {
		if strings.Contains(f, ".tmp") {
			t.Errorf("temporary file left behind: %s", f)
		}
	}
}
