package lyrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const lrclibBase = "https://lrclib.net/api/get"

var (
	errRateLimited = errors.New("rate limited (HTTP 429)")
	errUnavailable = errors.New("lrclib unavailable")
)

// maxUnavailableRetries is how often a request answered 502, 503 or 504 is
// repeated.
const maxUnavailableRetries = 3

type lrclibResponse struct {
	SyncedLyrics string `json:"syncedLyrics"`
	PlainLyrics  string `json:"plainLyrics"`
}

// Client is an HTTP client for the LRCLIB public API.
type Client struct {
	http             *http.Client
	baseURL          string
	retryDelay       time.Duration // backoff after HTTP 429
	unavailableDelay time.Duration // backoff after HTTP 502/503/504, doubled each time
	StepDelay        time.Duration // pause between consecutive requests
}

// NewClient returns a ready-to-use LRCLIB client with production defaults.
func NewClient() *Client {
	return &Client{
		http:             &http.Client{Timeout: 15 * time.Second},
		baseURL:          lrclibBase,
		retryDelay:       10 * time.Second,
		unavailableDelay: time.Second,
		StepDelay:        500 * time.Millisecond,
	}
}

// Fetch retrieves lyrics for info from LRCLIB.
// Returns ("", nil) when the track is not found (HTTP 404).
// Synced lyrics (with timestamps) are preferred over plain lyrics.
// ctx is used to cancel the in-flight request.
func (c *Client) Fetch(ctx context.Context, info AudioInfo) (string, error) {
	q := url.Values{}
	q.Set("track_name", info.Title)
	q.Set("artist_name", info.Artist)
	if info.Album != "" {
		q.Set("album_name", info.Album)
	}
	if info.Duration > 0 {
		q.Set("duration", fmt.Sprintf("%d", info.Duration))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "qobuz-dl-go (github.com/Aeneaj/qobuz-dl-go)")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("lrclib: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// handled below
	case http.StatusNotFound:
		return "", nil
	case http.StatusTooManyRequests:
		return "", errRateLimited
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "", fmt.Errorf("%w (HTTP %d)", errUnavailable, resp.StatusCode)
	default:
		return "", fmt.Errorf("lrclib HTTP %d", resp.StatusCode)
	}

	var result lrclibResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("lrclib decode: %w", err)
	}
	if result.SyncedLyrics != "" {
		return result.SyncedLyrics, nil
	}
	return result.PlainLyrics, nil
}

// FetchWithRetry wraps Fetch and repeats the requests worth repeating: one
// answered 429 once, after retryDelay, and one answered 502, 503 or 504 up to
// maxUnavailableRetries times, from unavailableDelay up. LRCLIB answers 503 in
// bursts and serves the same request seconds later; those tracks used to fail
// for good. The waits are cancellable via ctx, so Ctrl+C aborts immediately
// instead of sleeping the full backoff.
func (c *Client) FetchWithRetry(ctx context.Context, info AudioInfo) (string, error) {
	rateLimited, unavailable := 0, 0
	for {
		content, err := c.Fetch(ctx, info)
		var wait time.Duration
		switch {
		case errors.Is(err, errRateLimited) && rateLimited < 1:
			rateLimited++
			wait = c.retryDelay
		case errors.Is(err, errUnavailable) && unavailable < maxUnavailableRetries:
			wait = c.unavailableDelay << unavailable
			unavailable++
		default:
			return content, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
}
