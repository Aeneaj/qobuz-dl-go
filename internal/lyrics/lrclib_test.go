package lyrics

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testClient returns a Client that points at serverURL with zero delays.
func testClient(serverURL string) *Client {
	return &Client{
		http:       &http.Client{Timeout: 5 * time.Second},
		baseURL:    serverURL,
		retryDelay: 0,
		StepDelay:  0,
	}
}

func serveLRCLIB(t *testing.T, handler http.HandlerFunc) (*Client, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	return testClient(srv.URL), srv.Close
}

// ---- Fetch tests --------------------------------------------------------

func TestFetch_SyncedLyricsPreferred(t *testing.T) {
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(lrclibResponse{
			SyncedLyrics: "[00:00.00] Synced line",
			PlainLyrics:  "Plain line",
		})
	})
	defer close()

	got, err := client.Fetch(context.Background(), AudioInfo{Title: "T", Artist: "A"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !strings.Contains(got, "[00:00.00]") {
		t.Errorf("synced lyrics not returned; got %q", got)
	}
}

func TestFetch_PlainFallback(t *testing.T) {
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(lrclibResponse{
			SyncedLyrics: "",
			PlainLyrics:  "Just plain text",
		})
	})
	defer close()

	got, err := client.Fetch(context.Background(), AudioInfo{Title: "T", Artist: "A"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got != "Just plain text" {
		t.Errorf("got %q", got)
	}
}

func TestFetch_NeitherLyricsFieldSet(t *testing.T) {
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(lrclibResponse{})
	})
	defer close()

	got, err := client.Fetch(context.Background(), AudioInfo{Title: "T", Artist: "A"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got != "" {
		t.Errorf("expected empty string for response with no lyrics; got %q", got)
	}
}

func TestFetch_NotFound(t *testing.T) {
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	defer close()

	got, err := client.Fetch(context.Background(), AudioInfo{Title: "Unknown", Artist: "Nobody"})
	if err != nil {
		t.Fatalf("404 must not produce an error; got %v", err)
	}
	if got != "" {
		t.Errorf("expected empty string on 404; got %q", got)
	}
}

func TestFetch_RateLimited(t *testing.T) {
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	defer close()

	_, err := client.Fetch(context.Background(), AudioInfo{Title: "T", Artist: "A"})
	if err == nil {
		t.Fatal("expected error for HTTP 429")
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("error should mention 429; got %q", err.Error())
	}
}

func TestFetch_QueryParams(t *testing.T) {
	var gotQuery map[string]string
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		gotQuery = map[string]string{
			"track_name":  q.Get("track_name"),
			"artist_name": q.Get("artist_name"),
			"album_name":  q.Get("album_name"),
			"duration":    q.Get("duration"),
		}
		w.WriteHeader(http.StatusNotFound)
	})
	defer close()

	client.Fetch(context.Background(), AudioInfo{
		Title:    "My Song",
		Artist:   "My Artist",
		Album:    "My Album",
		Duration: 213,
	})

	checks := map[string]string{
		"track_name":  "My Song",
		"artist_name": "My Artist",
		"album_name":  "My Album",
		"duration":    "213",
	}
	for param, want := range checks {
		if got := gotQuery[param]; got != want {
			t.Errorf("query param %q = %q, want %q", param, got, want)
		}
	}
}

func TestFetch_OmitsDurationWhenZero(t *testing.T) {
	var durationParam string
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, r *http.Request) {
		durationParam = r.URL.Query().Get("duration")
		w.WriteHeader(http.StatusNotFound)
	})
	defer close()

	client.Fetch(context.Background(), AudioInfo{Title: "T", Artist: "A", Duration: 0})

	if durationParam != "" {
		t.Errorf("duration param should be absent when Duration=0; got %q", durationParam)
	}
}

// ---- FetchWithRetry tests -----------------------------------------------

// LRCLIB answers 503 in bursts: 7 to 9 tracks of an 11-track album failed on
// one that the same request, seconds later, answered 200. Only 429 was retried.
func TestFetchWithRetry_Statuses(t *testing.T) {
	cases := []struct {
		name      string
		statuses  []int // answered in order; the last one repeats
		wantCalls int
		wantErr   string // "" = lyrics expected
	}{
		{"429 once", []int{429, 200}, 2, ""},
		{"429 is retried only once", []int{429}, 2, "429"},
		{"502", []int{502, 200}, 2, ""},
		{"503", []int{503, 200}, 2, ""},
		{"504", []int{504, 200}, 2, ""},
		{"503 up to the last retry", []int{503, 503, 503, 200}, 4, ""},
		{"503 for good", []int{503}, 4, "503"},
		{"503 then 429", []int{503, 429, 200}, 3, ""},
		{"500 is not retried", []int{500}, 1, "500"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			call := 0
			client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
				status := c.statuses[min(call, len(c.statuses)-1)]
				call++
				if status != http.StatusOK {
					w.WriteHeader(status)
					return
				}
				json.NewEncoder(w).Encode(lrclibResponse{SyncedLyrics: "[00:00.00] OK"})
			})
			defer close()

			got, err := client.FetchWithRetry(context.Background(), AudioInfo{Title: "T", Artist: "A"})
			if c.wantErr == "" && (err != nil || !strings.Contains(got, "[00:00.00]")) {
				t.Errorf("got %q, %v; want the synced lyrics", got, err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Errorf("err = %v, want it to name %s", err, c.wantErr)
			}
			if call != c.wantCalls {
				t.Errorf("%d HTTP calls, want %d", call, c.wantCalls)
			}
		})
	}
}

// Ctrl+C must not wait for the backoff to end.
func TestFetchWithRetry_CancelledWhileWaiting(t *testing.T) {
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	defer close()
	client.unavailableDelay = 20 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := client.FetchWithRetry(ctx, AudioInfo{Title: "T", Artist: "A"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("returned after %v, want it at once", took)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A network error quotes the URL, and a 7:09 track has "duration=429" in it. The
// retry looked for "429" in the error text, so that track waited out the
// rate-limit backoff for a limit nobody had hit.
func TestFetchWithRetry_NoRetryOnErrorThatQuotes429(t *testing.T) {
	call := 0
	client := testClient("http://lrclib.test/api/get")
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		call++
		return nil, errors.New("connection reset")
	})

	_, err := client.FetchWithRetry(context.Background(), AudioInfo{Title: "T", Artist: "A", Duration: 429})
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err = %v, want the URL quoted, or this test proves nothing", err)
	}
	if call != 1 {
		t.Errorf("expected 1 HTTP call, got %d", call)
	}
}

func TestFetchWithRetry_NoRetryOn404(t *testing.T) {
	call := 0
	client, close := serveLRCLIB(t, func(w http.ResponseWriter, _ *http.Request) {
		call++
		w.WriteHeader(http.StatusNotFound)
	})
	defer close()

	got, err := client.FetchWithRetry(context.Background(), AudioInfo{Title: "T", Artist: "A"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "" {
		t.Errorf("expected empty string on 404; got %q", got)
	}
	if call != 1 {
		t.Errorf("404 should not retry; expected 1 call, got %d", call)
	}
}
