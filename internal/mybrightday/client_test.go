package mybrightday

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Error-path fakes must respond with non-retryable statuses (404/400): the
// client's RetryTransport uses the default 1s/5-attempt policy, so a 5xx
// would stall the test for ~15 seconds.

func TestNewClientCookieNormalisation(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"abc", "session=abc"},
		{"session=abc", "session=abc"},
		{"", ""},
	}
	for _, tt := range tests {
		c := NewClient("http://example.test", tt.in)
		if c.cookie != tt.want {
			t.Errorf("cookie %q normalised to %q, want %q", tt.in, c.cookie, tt.want)
		}
	}
}

func TestGetCenterInfo(t *testing.T) {
	center := Center{ID: "c1", Name: "Sunny Daycare", Timezone: "America/Los_Angeles"}
	center.Address.AddressLine1 = "1 Main St"
	center.Address.City = "Springfield"
	center.Address.State = "CA"
	center.Address.PostalCode = "90001"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/center/c1" {
			t.Errorf("path = %q, want /api/v2/center/c1", r.URL.Path)
		}
		if got := r.Header.Get("Cookie"); got != "session=tok" {
			t.Errorf("cookie = %q, want session=tok", got)
		}
		json.NewEncoder(w).Encode(center)
	}))
	defer ts.Close()

	c := NewClient(ts.URL, "tok")
	got, err := c.GetCenterInfo(context.Background(), "c1")
	if err != nil {
		t.Fatalf("GetCenterInfo: %v", err)
	}
	if got.Name != "Sunny Daycare" || got.Timezone != "America/Los_Angeles" || got.Address.City != "Springfield" {
		t.Errorf("center = %+v", got)
	}
}

func TestGetCenterInfoErrors(t *testing.T) {
	t.Run("non-200", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusNotFound)
		}))
		defer ts.Close()

		_, err := NewClient(ts.URL, "tok").GetCenterInfo(context.Background(), "c1")
		if err == nil || !strings.Contains(err.Error(), "status 404") {
			t.Errorf("err = %v, want status 404 error", err)
		}
	})

	t.Run("bad json", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("{not json"))
		}))
		defer ts.Close()

		_, err := NewClient(ts.URL, "tok").GetCenterInfo(context.Background(), "c1")
		if err == nil || !strings.Contains(err.Error(), "parsing center") {
			t.Errorf("err = %v, want parsing center error", err)
		}
	})
}

func TestGetDependentIDs(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/user/profile":
			json.NewEncoder(w).Encode(guardianProfile{ID: "g1"})
		case "/api/v2/dependents/guardian/g1":
			json.NewEncoder(w).Encode([]dependent{
				{ID: "d1", Center: "c1"},
				{ID: "d2", Center: "c2"},
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ids, centers, err := NewClient(ts.URL, "tok").GetDependentIDs(context.Background())
	if err != nil {
		t.Fatalf("GetDependentIDs: %v", err)
	}
	if len(ids) != 2 || ids[0] != "d1" || ids[1] != "d2" {
		t.Errorf("ids = %v, want [d1 d2]", ids)
	}
	if centers["d1"] != "c1" || centers["d2"] != "c2" {
		t.Errorf("centers = %v", centers)
	}
}

func TestGetDependentIDsErrors(t *testing.T) {
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		errContains string
	}{
		{
			name: "profile fails",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "denied", http.StatusUnauthorized)
			},
			errContains: "fetching profile",
		},
		{
			name: "profile bad json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("{oops"))
			},
			errContains: "parsing profile",
		},
		{
			name: "dependents fails",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v2/user/profile" {
					json.NewEncoder(w).Encode(guardianProfile{ID: "g1"})
					return
				}
				http.Error(w, "nope", http.StatusNotFound)
			},
			errContains: "fetching dependents",
		},
		{
			name: "dependents bad json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v2/user/profile" {
					json.NewEncoder(w).Encode(guardianProfile{ID: "g1"})
					return
				}
				w.Write([]byte("[broken"))
			},
			errContains: "parsing dependents",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(tt.handler)
			defer ts.Close()

			_, _, err := NewClient(ts.URL, "tok").GetDependentIDs(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.errContains) {
				t.Errorf("err = %v, want containing %q", err, tt.errContains)
			}
		})
	}
}

func TestGetMediaForDateRange(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/dependent/memories/media" {
			t.Errorf("path = %q", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("start_date") != "2024-01-01" || q.Get("end_date") != "2024-01-31" {
			t.Errorf("dates = %s..%s", q.Get("start_date"), q.Get("end_date"))
		}
		var ids []string
		if err := json.NewDecoder(r.Body).Decode(&ids); err != nil || len(ids) != 2 {
			t.Errorf("posted ids = %v (err %v), want 2 ids", ids, err)
		}
		json.NewEncoder(w).Encode([]mediaEntry{
			{AttachmentID: "a1", CaptureTime: "2024-01-15T10:30:00"},
			{AttachmentID: "a1", CaptureTime: "2024-01-15T10:30:00"}, // duplicate
			{AttachmentID: "", CaptureTime: "2024-01-15T11:00:00"},   // empty id
			{AttachmentID: "a2", CaptureTime: "2024-01-16T09:00:00"},
		})
	}))
	defer ts.Close()

	items, err := NewClient(ts.URL, "tok").GetMediaForDateRange(
		context.Background(), []string{"d1", "d2"}, "2024-01-01", "2024-01-31")
	if err != nil {
		t.Fatalf("GetMediaForDateRange: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2 (dedup + empty skip)", len(items))
	}
	wantTime := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	if items[0].AttachmentID != "a1" || !items[0].CaptureTime.Equal(wantTime) {
		t.Errorf("item[0] = %+v, want a1 at %v UTC", items[0], wantTime)
	}
}

func TestGetMediaForDateRangeErrors(t *testing.T) {
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		errContains string
	}{
		{
			name: "non-200",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "nope", http.StatusBadRequest)
			},
			errContains: "status 400",
		},
		{
			name: "bad json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("[broken"))
			},
			errContains: "parsing memories",
		},
		{
			name: "bad capture time",
			handler: func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode([]mediaEntry{{AttachmentID: "a1", CaptureTime: "yesterday"}})
			},
			errContains: "parsing capture_time",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(tt.handler)
			defer ts.Close()

			_, err := NewClient(ts.URL, "tok").GetMediaForDateRange(
				context.Background(), []string{"d1"}, "2024-01-01", "2024-01-31")
			if err == nil || !strings.Contains(err.Error(), tt.errContains) {
				t.Errorf("err = %v, want containing %q", err, tt.errContains)
			}
		})
	}
}

func TestDownloadMedia(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/remote/v1/file_attachment" {
			t.Errorf("path = %q, want /remote/v1/file_attachment", r.URL.Path)
		}
		if r.URL.Query().Get("key") != "att1" {
			t.Errorf("key = %q, want att1", r.URL.Query().Get("key"))
		}
		w.Header().Set("Content-Type", "image/jpeg; charset=binary")
		w.Write([]byte("image-bytes"))
	}))
	defer ts.Close()

	data, mediaType, err := NewClient(ts.URL, "tok").DownloadMedia(context.Background(), "att1")
	if err != nil {
		t.Fatalf("DownloadMedia: %v", err)
	}
	if string(data) != "image-bytes" {
		t.Errorf("data = %q", data)
	}
	if mediaType != "image/jpeg" {
		t.Errorf("mediaType = %q, want image/jpeg (parameters stripped)", mediaType)
	}
}

func TestDownloadMediaContentTypeFallback(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ";;;garbage")
		w.Write([]byte("x"))
	}))
	defer ts.Close()

	_, mediaType, err := NewClient(ts.URL, "tok").DownloadMedia(context.Background(), "att1")
	if err != nil {
		t.Fatalf("DownloadMedia: %v", err)
	}
	if mediaType != ";;;garbage" {
		t.Errorf("mediaType = %q, want raw header fallback", mediaType)
	}
}

func TestDownloadMediaError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer ts.Close()

	_, _, err := NewClient(ts.URL, "tok").DownloadMedia(context.Background(), "att1")
	if !errors.Is(err, ErrMediaGone) {
		t.Errorf("err = %v, want ErrMediaGone for a 404", err)
	}
}

func TestDownloadMediaSignedURLGone(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer storage.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"signed_url":"` + storage.URL + `/x","mime_type":"image/jpeg"}`))
	}))
	defer api.Close()

	_, _, err := NewClient(api.URL, "tok").DownloadMedia(context.Background(), "att1")
	if !errors.Is(err, ErrMediaGone) {
		t.Errorf("err = %v, want ErrMediaGone for a 404 from storage", err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer other.Close()
	api2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"signed_url":"` + other.URL + `/x","mime_type":"image/jpeg"}`))
	}))
	defer api2.Close()
	_, _, err = NewClient(api2.URL, "tok").DownloadMedia(context.Background(), "att1")
	if err == nil || errors.Is(err, ErrMediaGone) {
		t.Errorf("err = %v, want a plain error for a 403 from storage", err)
	}
}

func TestDownloadMediaSignedURL(t *testing.T) {
	var signedURLCookie string
	signedURLCalled := false

	mux := http.NewServeMux()
	mux.HandleFunc("/signed", func(w http.ResponseWriter, r *http.Request) {
		signedURLCalled = true
		signedURLCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("real-image-bytes"))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	mux.HandleFunc("/remote/v1/file_attachment", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"signed_url":%q,"mime_type":"image/png","expires_in":300}`, ts.URL+"/signed")
	})

	data, mediaType, err := NewClient(ts.URL, "tok").DownloadMedia(context.Background(), "att1")
	if err != nil {
		t.Fatalf("DownloadMedia: %v", err)
	}
	if !signedURLCalled {
		t.Error("signed url was not fetched")
	}
	if string(data) != "real-image-bytes" {
		t.Errorf("data = %q, want real-image-bytes", data)
	}
	// Media type comes from the JSON envelope, not the signed URL response.
	if mediaType != "image/png" {
		t.Errorf("mediaType = %q, want image/png (from envelope)", mediaType)
	}
	if signedURLCookie != "" {
		t.Errorf("signed url request carried cookie %q, want none", signedURLCookie)
	}
}

func TestDownloadMediaSignedURLMissing(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"signed_url":"","mime_type":"image/jpeg","expires_in":300}`))
	}))
	defer ts.Close()

	_, _, err := NewClient(ts.URL, "tok").DownloadMedia(context.Background(), "att1")
	if err == nil || !strings.Contains(err.Error(), "no signed_url") {
		t.Errorf("err = %v, want no signed_url error", err)
	}
}

func TestFormatOffset(t *testing.T) {
	tests := []struct {
		seconds int
		want    string
	}{
		{0, "+00:00"},
		{-28800, "-08:00"},
		{19800, "+05:30"},
		{-16200, "-04:30"},
		{3600, "+01:00"},
	}
	for _, tt := range tests {
		if got := FormatOffset(tt.seconds); got != tt.want {
			t.Errorf("FormatOffset(%d) = %q, want %q", tt.seconds, got, tt.want)
		}
	}
}

func TestCheckSessionStatusMapping(t *testing.T) {
	for _, tt := range []struct {
		status       int
		wantRejected bool
		wantErr      bool
	}{
		{http.StatusOK, false, false},
		{http.StatusUnauthorized, true, true},
		{http.StatusForbidden, false, true},
		{http.StatusBadGateway, false, true},
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Cookie") != "session=abc" {
				t.Errorf("cookie = %q", r.Header.Get("Cookie"))
			}
			w.WriteHeader(tt.status)
		}))
		c := NewClient(ts.URL, "abc")
		err := c.CheckSession(context.Background())
		ts.Close()
		if (err != nil) != tt.wantErr {
			t.Errorf("status %d: err = %v, wantErr %v", tt.status, err, tt.wantErr)
		}
		if errors.Is(err, ErrSessionRejected) != tt.wantRejected {
			t.Errorf("status %d: rejected = %v, want %v (403 must not delete a session)", tt.status, !tt.wantRejected, tt.wantRejected)
		}
	}
}

func TestCheckSessionCapturesReissuedCookie(t *testing.T) {
	t.Run("re-issued value is reported", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "newer-value", Path: "/"})
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()
		c := NewClient(ts.URL, "older-value")
		if err := c.CheckSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := c.RefreshedSession(); got != "newer-value" {
			t.Errorf("RefreshedSession = %q, want newer-value", got)
		}
	})
	t.Run("same value or no cookie means nothing to save", func(t *testing.T) {
		for _, reissue := range []string{"", "same-value"} {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if reissue != "" {
					http.SetCookie(w, &http.Cookie{Name: "session", Value: reissue, Path: "/"})
				}
				w.WriteHeader(http.StatusOK)
			}))
			c := NewClient(ts.URL, "same-value")
			if err := c.CheckSession(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := c.RefreshedSession(); got != "" {
				t.Errorf("reissue=%q: RefreshedSession = %q, want empty", reissue, got)
			}
			ts.Close()
		}
	})
}
