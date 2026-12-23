package mybrightday

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/dipeshc/mybrightday-backup/internal/httpx"
)

const captureTimeLayout = "2006-01-02T15:04:05"

// nominatimSearchURL is a variable so tests can point geocoding at a fake server.
var nominatimSearchURL = "https://nominatim.openstreetmap.org/search"

// ErrMediaGone is returned (wrapped) when MyBrightDay or its storage answers
// 404 for an attachment: the feed still lists it but the file is no longer
// there. Callers should skip it rather than treat the run as failed, since it
// will stay missing for as long as it stays in the date window.
var ErrMediaGone = errors.New("attachment no longer available")

// Client makes authenticated requests to the MyBrightDay API.
type Client struct {
	httpClient *http.Client
	baseURL    string
	cookie     string
	// refreshed is the newest session value the API re-issued during this
	// run, or "" if none was seen.
	refreshed string
}

// MediaItem is a single photo attachment returned by the media feed.
type MediaItem struct {
	AttachmentID string
	CaptureTime  time.Time // UTC
}

// Center represents information about a daycare center.
type Center struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Timezone string `json:"timezone"`
	Address  struct {
		AddressLine1 string `json:"address_line_1"`
		City         string `json:"city"`
		State        string `json:"state"`
		PostalCode   string `json:"postal_code"`
	} `json:"address"`
}

// guardianProfile is the JSON shape returned by GET /user/profile.
type guardianProfile struct {
	ID string `json:"id"`
}

// dependent is the JSON shape of a single entry from GET /dependents/guardian/{id}.
type dependent struct {
	ID     string `json:"id"`
	Center string `json:"center"`
}

// GeocodeResult is the JSON shape returned by Nominatim.
type GeocodeResult struct {
	Lat string `json:"lat"`
	Lon string `json:"lon"`
}

// mediaEntry is the JSON shape of a single item in the POST /dependent/memories/media response.
type mediaEntry struct {
	AttachmentID string `json:"attachment_id"`
	CaptureTime  string `json:"capture_time"`
	EntryType    string `json:"entry_type"`
}

// fileAttachmentResponse is the JSON envelope returned by the file_attachment
// endpoint for attachments served via a presigned storage URL.
type fileAttachmentResponse struct {
	SignedURL string `json:"signed_url"`
	MimeType  string `json:"mime_type"`
	ExpiresIn int    `json:"expires_in"`
}

var (
	geocodeCache   = make(map[string]struct{ lat, lon float64 })
	geocodeCacheMu sync.RWMutex
)

// NewClient creates an authenticated MyBrightDay API client.
func NewClient(baseURL, cookie string) *Client {
	if cookie != "" && !strings.HasPrefix(cookie, "session=") {
		cookie = "session=" + cookie
	}
	return &Client{
		httpClient: &http.Client{
			// Timeout covers the entire client.Do, including retry backoff and
			// Retry-After sleeps across all 5 attempts. A request that exhausts
			// it surfaces as context deadline exceeded.
			Timeout:   120 * time.Second,
			Transport: &httpx.RetryTransport{},
		},
		baseURL: baseURL,
		cookie:  cookie,
	}
}

// CheckSession verifies the session cookie against the API. A 401 means the
// session has expired or was revoked (the API answers 401 for a missing,
// garbage, or stale cookie alike) and maps to ErrSessionRejected. A 403 is
// deliberately not treated as rejection: the API does not use it for
// sessions, and a WAF block in front of it must not destroy a good one.
func (c *Client) CheckSession(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v2/user/profile", nil)
	if err != nil {
		return fmt.Errorf("creating session check request: %w", err)
	}
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("session check: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	c.noteRefreshedSession(resp)

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return ErrSessionRejected
	case http.StatusForbidden:
		return errors.New("session check was refused (status 403); the session was kept since this usually means a temporary block rather than an expired login")
	default:
		return fmt.Errorf("session check returned status %d", resp.StatusCode)
	}
}

// noteRefreshedSession records a session cookie the API re-issued on resp.
// The server re-signs the session with a fresh timestamp on every response
// and only honours a signature from the last 14 days, so the newest value is
// the one worth keeping.
func (c *Client) noteRefreshedSession(resp *http.Response) {
	for _, ck := range resp.Cookies() {
		if ck.Name == "session" && ck.Value != "" {
			c.refreshed = ck.Value
		}
	}
}

// RefreshedSession returns the newest session value the API re-issued during
// this run, or "" if it has not re-issued one. Persist it so the session's
// 14-day window restarts from this run.
func (c *Client) RefreshedSession() string {
	if c.refreshed == "" || "session="+c.refreshed == c.cookie {
		return ""
	}
	return c.refreshed
}

// GetCenterInfo fetches center information from the MyBrightDay API.
func (c *Client) GetCenterInfo(ctx context.Context, centerID string) (*Center, error) {
	url := fmt.Sprintf("%s/api/v2/center/%s", c.baseURL, centerID)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating center request: %w", err)
	}
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching center: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading center response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("center request failed with status %d: %s", resp.StatusCode, string(data))
	}

	var center Center
	if err := json.Unmarshal(data, &center); err != nil {
		return nil, fmt.Errorf("parsing center: %w", err)
	}

	return &center, nil
}

// GeocodeCenterAddress converts a center's address to latitude and longitude using Nominatim.
func (c *Client) GeocodeCenterAddress(ctx context.Context, center *Center) (float64, float64, error) {
	addr := center.Address

	// Attempt 1: Using the street address.
	queryAddr := fmt.Sprintf("%s, %s, %s %s, USA",
		addr.AddressLine1, addr.City, addr.State, addr.PostalCode)
	lat, lon, err := c.geocode(ctx, queryAddr)
	if err == nil {
		return lat, lon, nil
	}

	// Attempt 2: Fallback to using the center name.
	queryName := fmt.Sprintf("%s, %s, %s %s, USA",
		center.Name, addr.City, addr.State, addr.PostalCode)
	slog.Debug("Geocoding address failed, falling back to center name",
		"address", queryAddr,
		"fallback", queryName,
		"error", err)
	return c.geocode(ctx, queryName)
}

func (c *Client) geocode(ctx context.Context, query string) (float64, float64, error) {
	geocodeCacheMu.RLock()
	if res, ok := geocodeCache[query]; ok {
		geocodeCacheMu.RUnlock()
		return res.lat, res.lon, nil
	}
	geocodeCacheMu.RUnlock()

	v := url.Values{}
	v.Set("format", "json")
	v.Set("limit", "1")
	v.Set("q", query)

	searchURL := nominatimSearchURL + "?" + v.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("creating geocode request: %w", err)
	}
	req.Header.Set("User-Agent", "mbdb/1.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, 0, fmt.Errorf("geocoding address: %w", err)
	}
	defer resp.Body.Close()

	var results []GeocodeResult
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		return 0, 0, fmt.Errorf("parsing geocode response: %w", err)
	}

	if len(results) == 0 {
		return 0, 0, fmt.Errorf("no geocode results for: %s", query)
	}

	var lat, lon float64
	fmt.Sscanf(results[0].Lat, "%f", &lat)
	fmt.Sscanf(results[0].Lon, "%f", &lon)

	geocodeCacheMu.Lock()
	geocodeCache[query] = struct{ lat, lon float64 }{lat, lon}
	geocodeCacheMu.Unlock()
	return lat, lon, nil
}

// FormatOffset converts seconds east of UTC to a string like "-07:00".
func FormatOffset(seconds int) string {
	sign := "+"
	if seconds < 0 {
		sign = "-"
		seconds = -seconds
	}
	hours := seconds / 3600
	minutes := (seconds % 3600) / 60
	return fmt.Sprintf("%s%02d:%02d", sign, hours, minutes)
}

// GetDependentIDs returns the IDs of all dependents for the authenticated guardian and their associated center IDs.
func (c *Client) GetDependentIDs(ctx context.Context) ([]string, map[string]string, error) {
	profile, err := c.getProfile(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching profile: %w", err)
	}

	deps, err := c.getDependents(ctx, profile.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching dependents: %w", err)
	}

	ids := make([]string, len(deps))
	centerIDs := make(map[string]string)
	for i, d := range deps {
		ids[i] = d.ID
		centerIDs[d.ID] = d.Center
	}
	return ids, centerIDs, nil
}

// GetMediaForDateRange returns all photo attachments for the given dependents on the given date range.
// Dates must be in YYYY-MM-DD format. capture_time values are in UTC.
func (c *Client) GetMediaForDateRange(ctx context.Context, dependentIDs []string, startDate, endDate string) ([]MediaItem, error) {
	body, err := json.Marshal(dependentIDs)
	if err != nil {
		return nil, fmt.Errorf("marshaling dependent IDs: %w", err)
	}

	url := fmt.Sprintf("%s/api/v2/dependent/memories/media?start_date=%s&end_date=%s",
		c.baseURL, startDate, endDate)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating memories request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching memories: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading memories response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("memories request failed with status %d: %s", resp.StatusCode, string(data))
	}

	var entries []mediaEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("parsing memories response: %w", err)
	}

	seen := make(map[string]bool)
	var items []MediaItem

	for _, e := range entries {
		if e.AttachmentID == "" || seen[e.AttachmentID] {
			continue
		}
		seen[e.AttachmentID] = true

		ct, err := time.ParseInLocation(captureTimeLayout, e.CaptureTime, time.UTC)
		if err != nil {
			return nil, fmt.Errorf("parsing capture_time %q: %w", e.CaptureTime, err)
		}

		items = append(items, MediaItem{
			AttachmentID: e.AttachmentID,
			CaptureTime:  ct,
		})
	}

	return items, nil
}

// DownloadMedia downloads the bytes for the given attachment ID and returns
// them alongside the media type (e.g. "image/jpeg").
//
// The file_attachment endpoint may respond in one of two ways: directly with the
// binary, or with a JSON envelope pointing at a short-lived presigned storage URL
// that must be fetched in a second step. Both are handled transparently here.
//
// The returned media type is informational only — it reflects what the API
// claims and can disagree with the actual bytes, so callers must still sniff the
// content before processing it.
func (c *Client) DownloadMedia(ctx context.Context, attachmentID string) ([]byte, string, error) {
	url := fmt.Sprintf("%s/remote/v1/file_attachment?key=%s", c.baseURL, attachmentID)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", fmt.Errorf("creating download request: %w", err)
	}
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("downloading media: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, "", fmt.Errorf("attachment %s: %w", attachmentID, ErrMediaGone)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("media download returned status %d for attachment %s", resp.StatusCode, attachmentID)
	}

	rawContentType := resp.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(rawContentType)
	if err != nil {
		// Fall back to the raw header so the caller can still log it.
		mediaType = rawContentType
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, mediaType, fmt.Errorf("reading media data: %w", err)
	}

	if mediaType != "application/json" {
		// Legacy path: the response body is the attachment binary itself.
		return data, mediaType, nil
	}

	var envelope fileAttachmentResponse
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, "", fmt.Errorf("decoding file_attachment envelope for %s: %w", attachmentID, err)
	}
	if envelope.SignedURL == "" {
		return nil, "", fmt.Errorf("file_attachment envelope for %s has no signed_url", attachmentID)
	}

	signedData, err := c.fetchSignedURL(ctx, envelope.SignedURL)
	if err != nil {
		return nil, "", fmt.Errorf("fetching signed url for %s: %w", attachmentID, err)
	}

	return signedData, envelope.MimeType, nil
}

// fetchSignedURL downloads the bytes from a presigned storage URL.
func (c *Client) fetchSignedURL(ctx context.Context, signedURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating signed url request: %w", err)
	}

	// Deliberately no session cookie: the URL is already signed and points at
	// third-party storage, so sending our cookie would leak it and is needless.

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// The presigned URL is itself a credential; keep it out of the error.
		return nil, fmt.Errorf("requesting signed url: %w", withoutURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrMediaGone
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("signed url returned status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading signed url data: %w", err)
	}

	return data, nil
}

// getProfile fetches the authenticated user's guardian profile.
func (c *Client) getProfile(ctx context.Context) (*guardianProfile, error) {
	url := c.baseURL + "/api/v2/user/profile"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating profile request: %w", err)
	}
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching profile: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading profile response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("profile request failed with status %d: %s", resp.StatusCode, string(data))
	}

	var profile guardianProfile
	if err := json.Unmarshal(data, &profile); err != nil {
		return nil, fmt.Errorf("parsing profile: %w", err)
	}

	return &profile, nil
}

// getDependents returns all dependents for the given guardian ID.
func (c *Client) getDependents(ctx context.Context, guardianID string) ([]dependent, error) {
	url := fmt.Sprintf("%s/api/v2/dependents/guardian/%s", c.baseURL, guardianID)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating dependents request: %w", err)
	}
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching dependents: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading dependents response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dependents request failed with status %d: %s", resp.StatusCode, string(data))
	}

	var deps []dependent
	if err := json.Unmarshal(data, &deps); err != nil {
		return nil, fmt.Errorf("parsing dependents: %w", err)
	}

	return deps, nil
}
