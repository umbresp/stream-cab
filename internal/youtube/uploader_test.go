package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestResumableChunkedUploadWithRetry(t *testing.T) {
	data := bytes.Repeat([]byte("CAB-VIDEO-DATA!"), 20000) // ~300 KB
	videoPath := filepath.Join(t.TempDir(), "replay.mkv")
	if err := os.WriteFile(videoPath, data, 0o644); err != nil {
		t.Fatalf("write video: %v", err)
	}

	var received bytes.Buffer
	var chunk2Attempts atomic.Int32
	var gotMeta map[string]any

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/upload" {
			if r.Header.Get("Authorization") != "Bearer tok-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&gotMeta)
			w.Header().Set("Location", srv.URL+"/session/abc")
			w.WriteHeader(http.StatusOK)
			return
		}

		if r.Method == http.MethodPut && r.URL.Path == "/session/abc" {
			// Handle resume status probe ("bytes */total")
			if bytes.HasPrefix([]byte(r.Header.Get("Content-Range")), []byte("bytes */")) {
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(received.Len()-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}

			chunk, _ := io.ReadAll(r.Body)
			if received.Len() == 0 {
				received.Write(chunk)
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(received.Len()-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}

			// Simulate a transient 503 on the first attempt of chunk 2.
			if chunk2Attempts.Add(1) == 1 {
				http.Error(w, "temporary backend error", http.StatusServiceUnavailable)
				return
			}

			received.Write(chunk)
			if received.Len() < len(data) {
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(received.Len()-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"yt_video_999","status":{"privacyStatus":"private"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	uploader := &Uploader{
		HTTPClient:    srv.Client(),
		UploadInitURL: srv.URL + "/upload",
		ChunkSize:     128 * 1024, // 128 KiB -> 3 chunks
	}

	var lastUploaded, lastTotal int64
	video, err := uploader.Upload(context.Background(), UploadRequest{
		AccessToken: "tok-123",
		FilePath:    videoPath,
		Title:       "Cab Replay — Test",
		Privacy:     "unlisted",
		OnProgress: func(up, total int64) {
			lastUploaded = up
			lastTotal = total
		},
	})
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if want := (UploadedVideo{ID: "yt_video_999", Privacy: "private"}); video != want {
		t.Fatalf("video = %+v, want %+v, with the privacy that YouTube set", video, want)
	}
	if !bytes.Equal(received.Bytes(), data) {
		t.Fatalf("uploaded bytes mismatch: got %d, want %d", received.Len(), len(data))
	}
	if lastUploaded != int64(len(data)) || lastTotal != int64(len(data)) {
		t.Fatalf("progress = %d/%d, want %d/%d", lastUploaded, lastTotal, len(data), len(data))
	}

	statusObj := gotMeta["status"].(map[string]any)
	if statusObj["privacyStatus"] != "unlisted" {
		t.Fatalf("privacyStatus = %v, want unlisted", statusObj["privacyStatus"])
	}
	ppp := gotMeta["paidProductPlacementDetails"].(map[string]any)
	if ppp["hasPaidProductPlacement"] != false {
		t.Fatalf("hasPaidProductPlacement = %v, want false", ppp["hasPaidProductPlacement"])
	}
}

func TestFriendlyYouTubeErrorMapping(t *testing.T) {
	body := []byte(`{"error":{"message":"Video too long","errors":[{"reason":"videoTooLong","message":"Video too long"}]}}`)
	err := parseYouTubeError(http.StatusBadRequest, body)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatal("expected *APIError")
	}
	if apiErr.Reason != "videoTooLong" {
		t.Fatalf("Reason = %q, want videoTooLong", apiErr.Reason)
	}
	if apiErr.FriendlyMsg == "" {
		t.Fatal("expected FriendlyMsg for videoTooLong")
	}
}

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Upload errors end up in logs and on the clip's page.
func TestUploadErrorsLeaveOutTheTitleAndTheSession(t *testing.T) {
	const title, session = "NOVA Gargoyle S21", "secret-session"
	video := filepath.Join(t.TempDir(), "v.mp4")
	if err := os.WriteFile(video, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	respond := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	for name, reply := range map[string]func() (*http.Response, error){
		"no video ID":        func() (*http.Response, error) { return respond(http.StatusOK, `{"snippet":{"title":"`+title+`"}}`) },
		"not JSON":           func() (*http.Response, error) { return respond(http.StatusBadRequest, "bad title "+title) },
		"dropped connection": func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { // Skips the waits between retries.
				u := NewUploader()
				u.HTTPClient = &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						resp, err := respond(http.StatusOK, "")
						resp.Header.Set("Location", "https://upload.example/?upload_id="+session)
						return resp, err
					}
					return reply()
				})}
				_, err := u.Upload(t.Context(), UploadRequest{AccessToken: "t", FilePath: video, Title: title})
				if err == nil {
					t.Fatal("the upload did not fail")
				}
				if s := err.Error(); strings.Contains(s, title) || strings.Contains(s, session) {
					t.Errorf("error = %q", s)
				}
			})
		})
	}
}

func TestUploadCompletesOnResumeProbe200AfterDroppedFinalChunk(t *testing.T) {
	data := bytes.Repeat([]byte("FINAL-CHUNK!"), 1024)
	videoPath := filepath.Join(t.TempDir(), "final.mkv")
	if err := os.WriteFile(videoPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	var putAttempts atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/upload" {
			w.Header().Set("Location", srv.URL+"/session/final")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == "/session/final" {
			if bytes.HasPrefix([]byte(r.Header.Get("Content-Range")), []byte("bytes */")) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":"yt_dedup_42"}`))
				return
			}
			// Simulate YouTube accepting the upload but dropping/503-ing the response.
			putAttempts.Add(1)
			http.Error(w, "dropped response", http.StatusBadGateway)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	uploader := &Uploader{
		HTTPClient:    srv.Client(),
		UploadInitURL: srv.URL + "/upload",
		ChunkSize:     128 * 1024,
	}
	video, err := uploader.Upload(context.Background(), UploadRequest{
		AccessToken: "tok-123",
		FilePath:    videoPath,
		Title:       "Final Chunk Dedup",
		Privacy:     "unlisted",
	})
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if video.ID != "yt_dedup_42" {
		t.Fatalf("video ID = %q, want yt_dedup_42", video.ID)
	}
	if putAttempts.Load() != 1 {
		t.Fatalf("expected 1 chunk PUT attempt before dedup probe succeeded, got %d", putAttempts.Load())
	}
}
