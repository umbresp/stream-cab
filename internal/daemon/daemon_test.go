package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

type fakeOBS struct {
	mu          sync.Mutex
	status      obs.Status
	splitPath   string
	splitErr    error
	splitCalls  int
	startCalled int
}

func newFakeOBS(st obs.Status) *fakeOBS {
	return &fakeOBS{status: st}
}

func (f *fakeOBS) Status() obs.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeOBS) SetStatus(st obs.Status) {
	f.mu.Lock()
	f.status = st
	f.mu.Unlock()
}

func (f *fakeOBS) StartRecord(_ context.Context) error {
	f.mu.Lock()
	f.startCalled++
	f.mu.Unlock()
	return nil
}

func (f *fakeOBS) SplitRecordFile(_ context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.splitCalls++
	if f.splitErr != nil {
		return "", f.splitErr
	}
	return f.splitPath, nil
}

func (f *fakeOBS) SplitCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.splitCalls
}

func newHeartbeatServer(t *testing.T, desired, repo string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cab_id":          "cab-1",
			"next_poll_sec":   1,
			"desired_version": desired,
			"release_repo":    repo,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestDVR(t *testing.T, ffmpegPath string) (*media.DVRManager, string, string, string) {
	t.Helper()
	base := t.TempDir()
	dvrDir := filepath.Join(base, "dvr")
	clipsDir := filepath.Join(base, "clips")
	spritesDir := filepath.Join(base, "sprites")
	tmpDir := filepath.Join(base, "tmp")
	trackFile := filepath.Join(base, "tracked-dvr-chunks.json")
	for _, dir := range []string{dvrDir, clipsDir, spritesDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if ffmpegPath == "" {
		ffmpegPath = "nonexistent-ffmpeg-bin"
	}
	dvr := media.NewDVRManager(dvrDir, 6*time.Hour, clipsDir, spritesDir, tmpDir, trackFile, ffmpegPath, "nonexistent-ffprobe-bin", nil)
	return dvr, dvrDir, clipsDir, spritesDir
}

func writeFakeChunk(t *testing.T, dvrDir, name string, data []byte, modTime time.Time) string {
	t.Helper()
	p := filepath.Join(dvrDir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write chunk %s: %v", name, err)
	}
	if err := os.Chtimes(p, modTime, modTime); err != nil {
		t.Fatalf("chtimes chunk %s: %v", name, err)
	}
	return p
}

var (
	fakeFFmpegOnce sync.Once
	fakeFFmpegBin  []byte
	fakeFFmpegErr  error
)

func buildFakeFFmpegBinary(t *testing.T) []byte {
	t.Helper()
	fakeFFmpegOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "stream-cab-fake-ffmpeg-*")
		if err != nil {
			fakeFFmpegErr = fmt.Errorf("create temp dir: %w", err)
			return
		}
		defer os.RemoveAll(tmpDir)

		if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module fakeffmpeg\n\ngo 1.21\n"), 0o644); err != nil {
			fakeFFmpegErr = fmt.Errorf("write go.mod: %w", err)
			return
		}
		src := `package main

import (
	"os"
	"strings"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	if markerRef, err := os.ReadFile(exe + ".marker"); err == nil {
		target := strings.TrimSpace(string(markerRef))
		if f, err := os.OpenFile(target, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString("x\n")
			_ = f.Close()
		}
		os.Exit(1)
	}
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	payload, err := os.ReadFile(exe + ".payload")
	if err != nil {
		os.Exit(2)
	}
	if err := os.WriteFile(os.Args[len(os.Args)-1], payload, 0o644); err != nil {
		os.Exit(2)
	}
}
`
		if err := os.WriteFile(filepath.Join(tmpDir, "main.go"), []byte(src), 0o644); err != nil {
			fakeFFmpegErr = fmt.Errorf("write main.go: %w", err)
			return
		}
		outName := "fake-ffmpeg"
		if runtime.GOOS == "windows" {
			outName += ".exe"
		}
		outBin := filepath.Join(tmpDir, outName)
		cmd := exec.Command("go", "build", "-o", outBin, ".")
		cmd.Dir = tmpDir
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeFFmpegErr = fmt.Errorf("build fake ffmpeg: %w\n%s", err, string(out))
			return
		}
		bin, err := os.ReadFile(outBin)
		if err != nil {
			fakeFFmpegErr = fmt.Errorf("read fake ffmpeg binary: %w", err)
			return
		}
		fakeFFmpegBin = bin
	})
	if fakeFFmpegErr != nil {
		t.Fatalf("%v", fakeFFmpegErr)
	}
	return fakeFFmpegBin
}

func writeFakeFFmpegBinary(t *testing.T, dir, baseName string) string {
	t.Helper()
	name := baseName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exePath := filepath.Join(dir, name)
	if err := os.WriteFile(exePath, buildFakeFFmpegBinary(t), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg binary: %v", err)
	}
	return exePath
}

func writeFakeFFmpeg(t *testing.T, payload []byte) string {
	t.Helper()
	dir := t.TempDir()
	exePath := writeFakeFFmpegBinary(t, dir, "fake-ffmpeg")
	if err := os.WriteFile(exePath+".payload", payload, 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	return exePath
}

func writeFailingMarkerFFmpeg(t *testing.T, dir, markerPath string) string {
	t.Helper()
	exePath := writeFakeFFmpegBinary(t, dir, "fail-ffmpeg")
	if err := os.WriteFile(exePath+".marker", []byte(markerPath), 0o644); err != nil {
		t.Fatalf("write marker ref: %v", err)
	}
	return exePath
}

func TestDefaultUploadHTTPClientHasNoTimeout(t *testing.T) {
	d := New(Config{
		ServerURL: "https://example.invalid",
		CabToken:  "tok",
	}, newFakeOBS(obs.Status{}), nil, nil)
	if d.uploadHTTP == nil {
		t.Fatal("uploadHTTP must not be nil")
	}
	if d.uploadHTTP.Timeout != 0 {
		t.Fatalf("uploadHTTP.Timeout = %v, want 0", d.uploadHTTP.Timeout)
	}
	if d.http.Timeout == 0 {
		t.Fatal("control plane http client should keep a finite timeout")
	}
}

func TestPollOnceTriggersLockstepUpdateWhenIdle(t *testing.T) {
	srv := newHeartbeatServer(t, "v0.6.0", "kevinmost/stream-cab")
	done := make(chan string, 1)
	var appliedRepo, appliedTag atomic.Value

	ag := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "tok",
		DaemonVersion: "v0.5.0",
		HTTPClient:    srv.Client(),
		ApplyUpdate: func(_ context.Context, repo, tag string) error {
			appliedRepo.Store(repo)
			appliedTag.Store(tag)
			return nil
		},
		OnUpdated: func(tag string) {
			done <- tag
		},
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	select {
	case tag := <-done:
		if tag != "v0.6.0" {
			t.Fatalf("OnUpdated tag = %q, want v0.6.0", tag)
		}
		if appliedRepo.Load() != "kevinmost/stream-cab" || appliedTag.Load() != "v0.6.0" {
			t.Fatalf("unexpected ApplyUpdate args: repo=%v tag=%v", appliedRepo.Load(), appliedTag.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for lockstep update")
	}
}

func TestPollOnceDefersUpdateWhileClipOrJobActive(t *testing.T) {
	for _, kind := range []string{"clip", "job"} {
		t.Run(kind, func(t *testing.T) {
			srv := newHeartbeatServer(t, "v0.6.0", "")
			var calls atomic.Int32
			done := make(chan string, 1)

			ag := New(Config{
				ServerURL:     srv.URL,
				CabToken:      "tok",
				DaemonVersion: "v0.5.0",
				HTTPClient:    srv.Client(),
				ApplyUpdate: func(_ context.Context, _, _ string) error {
					calls.Add(1)
					return nil
				},
				OnUpdated: func(tag string) {
					done <- tag
				},
			}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)

			ag.mu.Lock()
			if kind == "clip" {
				ag.activeClips["clip-1"] = struct{}{}
			} else {
				ag.activeJobs["job-1"] = struct{}{}
			}
			ag.mu.Unlock()

			if _, err := ag.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce with active %s: %v", kind, err)
			}
			time.Sleep(80 * time.Millisecond)
			if calls.Load() != 0 {
				t.Fatalf("expected update deferred while %s active, got %d calls", kind, calls.Load())
			}

			ag.mu.Lock()
			if kind == "clip" {
				delete(ag.activeClips, "clip-1")
			} else {
				delete(ag.activeJobs, "job-1")
			}
			ag.mu.Unlock()

			if _, err := ag.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce after %s finish: %v", kind, err)
			}
			select {
			case tag := <-done:
				if tag != "v0.6.0" || calls.Load() != 1 {
					t.Fatalf("unexpected update result: tag=%q calls=%d", tag, calls.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for deferred update")
			}
		})
	}
}

func TestPollOnceSkipsDevAndMatchingVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		desired string
	}{
		{"dev", "dev"},
		{"empty", ""},
		{"matching", "v0.6.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newHeartbeatServer(t, tc.desired, "")
			var calls atomic.Int32
			ag := New(Config{
				ServerURL:     srv.URL,
				CabToken:      "tok",
				DaemonVersion: "v0.6.0",
				HTTPClient:    srv.Client(),
				ApplyUpdate: func(_ context.Context, _, _ string) error {
					calls.Add(1)
					return nil
				},
			}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)
			if _, err := ag.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce: %v", err)
			}
			time.Sleep(80 * time.Millisecond)
			if calls.Load() != 0 {
				t.Fatalf("expected 0 update calls for desired=%q, got %d", tc.desired, calls.Load())
			}
		})
	}
}

func TestPollOnceRespectsRetryCooldown(t *testing.T) {
	srv := newHeartbeatServer(t, "v0.6.0", "")
	var calls atomic.Int32
	failed := make(chan struct{}, 2)

	ag := New(Config{
		ServerURL:           srv.URL,
		CabToken:            "tok",
		DaemonVersion:       "v0.5.0",
		HTTPClient:          srv.Client(),
		UpdateRetryCooldown: 10 * time.Minute,
		ApplyUpdate: func(_ context.Context, _, _ string) error {
			calls.Add(1)
			failed <- struct{}{}
			return errors.New("network timeout")
		},
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("first PollOnce: %v", err)
	}
	<-failed
	time.Sleep(80 * time.Millisecond)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("expected cooldown to block immediate retry, got %d calls", calls.Load())
	}
}

func TestPollOnceIgnoresServerReleaseRepoOverride(t *testing.T) {
	srv := newHeartbeatServer(t, "v0.6.0", "attacker/evil")
	done := make(chan string, 1)

	ag := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "tok",
		DaemonVersion: "v0.5.0",
		ReleaseRepo:   "kevinmost/stream-cab",
		HTTPClient:    srv.Client(),
		ApplyUpdate: func(_ context.Context, repo, _ string) error {
			done <- repo
			return nil
		},
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	select {
	case repo := <-done:
		if repo != "kevinmost/stream-cab" {
			t.Fatalf("ApplyUpdate received repo %q, want local kevinmost/stream-cab", repo)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ApplyUpdate")
	}
}

func TestPollOnceOnHeartbeatOKFiresOnce(t *testing.T) {
	srv := newHeartbeatServer(t, "", "")
	var count atomic.Int32

	ag := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "tok",
		DaemonVersion: "v0.5.0",
		HTTPClient:    srv.Client(),
		OnHeartbeatOK: func() {
			count.Add(1)
		},
	}, newFakeOBS(obs.Status{}), nil, nil)

	for range 3 {
		if _, err := ag.PollOnce(context.Background()); err != nil {
			t.Fatalf("PollOnce: %v", err)
		}
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("OnHeartbeatOK calls = %d, want 1", got)
	}
}

func TestPollOnceSkipsBlockedRolledBackVersionAndProcessesWork(t *testing.T) {
	h := newRestartHarness(t)
	var updateCalls atomic.Int32
	d := h.newDaemon(Config{
		DaemonVersion: "v0.5.0",
		IsBlockedVersion: func(tag string) bool {
			return tag == "v0.6.0"
		},
		ApplyUpdate: func(context.Context, string, string) error {
			updateCalls.Add(1)
			return nil
		},
	})
	h.serve("v0.6.0", true)
	pollOnce(t, d)
	h.expectUnordered(t, "claim clip-1", "claim job-1")
	waitIdle(t, d)
	if updateCalls.Load() != 0 {
		t.Fatalf("expected 0 update calls for blocked version, got %d", updateCalls.Load())
	}
}

func TestPollOnceSendsHeartbeatFields(t *testing.T) {
	dvr, dvrDir, _, _ := newTestDVR(t, "")
	writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("chunk1"), time.Now().Add(-5*time.Minute))

	var gotHB cloudstore.CabHeartbeat
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotHB); err != nil {
			t.Errorf("decode heartbeat: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"next_poll_sec": 3})
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "cab-secret",
		DaemonVersion: "v0.6.0",
		HTTPClient:    srv.Client(),
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true, OBSVersion: "5.5.2"}), dvr, nil)

	next, err := d.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if next != 3*time.Second {
		t.Fatalf("next poll = %v, want 3s", next)
	}
	if !gotHB.OBSConnected || !gotHB.RecordingActive || !gotHB.SplitSupported {
		t.Fatalf("unexpected heartbeat flags: %+v", gotHB)
	}
	if gotHB.DVRRetentionHours != 6 || gotHB.DVRChunkCount != 1 {
		t.Fatalf("unexpected DVR stats in heartbeat: %+v", gotHB)
	}
	if gotHB.OBSVersion != "5.5.2" || gotHB.DaemonVersion != "v0.6.0" {
		t.Fatalf("unexpected versions in heartbeat: %+v", gotHB)
	}
}

func TestPollOncePropagatesOBSConfigDrift(t *testing.T) {
	var mu sync.Mutex
	var gotHB cloudstore.CabHeartbeat
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var hb cloudstore.CabHeartbeat
		if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
			t.Errorf("decode heartbeat: %v", err)
		}
		gotHB = hb
		_ = json.NewEncoder(w).Encode(map[string]any{"next_poll_sec": 3})
	}))
	defer srv.Close()

	const warnMsg = "OBS DVR config issue: Automatic File Splitting is disabled. Run stream-cab-daemon.exe configure-obs on the cab PC."
	fake := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: true,
		ProfileChecked:  true,
		SplitConfigOK:   false,
		ConfigWarning:   warnMsg,
	})
	d := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "cab-secret",
		DaemonVersion: "v0.6.3",
		HTTPClient:    srv.Client(),
	}, fake, nil, nil)

	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce (drift): %v", err)
	}
	mu.Lock()
	if gotHB.SplitSupported || gotHB.RecordingError != warnMsg {
		t.Fatalf("expected SplitSupported=false and warning %q, got %+v", warnMsg, gotHB)
	}
	mu.Unlock()

	// Seed a stale runtime split error and verify clearing when OBS profile becomes valid.
	d.mu.Lock()
	d.splitSupported = false
	d.recordingError = splitUnsupportedErrMsg
	d.wasRecording = false
	d.mu.Unlock()

	fake.SetStatus(obs.Status{
		Connected:       true,
		RecordingActive: true,
		ProfileChecked:  true,
		SplitConfigOK:   true,
		ConfigWarning:   "",
	})
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce (recovered): %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !gotHB.SplitSupported || gotHB.RecordingError != "" {
		t.Fatalf("expected SplitSupported=true and empty RecordingError after recovery, got %+v", gotHB)
	}
}

func decodeJSONBody(r *http.Request, dst any) error {
	var rd io.Reader = r.Body
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			return err
		}
		defer gz.Close()
		rd = gz
	}
	return json.NewDecoder(rd).Decode(dst)
}

func TestSyncDVRLocalSpriteAndTimelineManifest(t *testing.T) {
	dvr, dvrDir, _, spritesDir := newTestDVR(t, "")
	mod := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	chunkPath := writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("mkv-bytes"), mod)
	chunks, err := dvr.ListChunks(context.Background(), "")
	if err != nil || len(chunks) != 1 {
		t.Fatalf("ListChunks = %v, err=%v", chunks, err)
	}
	chunk := chunks[0]
	if err := os.WriteFile(filepath.Join(spritesDir, chunk.ID+".jpg"), []byte("fake-sprite-jpeg"), 0o644); err != nil {
		t.Fatalf("write sprite: %v", err)
	}

	var (
		mu        sync.Mutex
		timelines []map[string]any
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/dvr/timeline":
			if got := r.Header.Get("Content-Encoding"); got != "gzip" {
				t.Errorf("Content-Encoding = %q, want gzip", got)
			}
			var body map[string]any
			if err := decodeJSONBody(r, &body); err != nil {
				t.Errorf("decode timeline: %v", err)
			}
			mu.Lock()
			timelines = append(timelines, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"count":1}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	d := New(Config{
		ServerURL:  apiSrv.URL,
		CabToken:   "cab-secret",
		HTTPClient: apiSrv.Client(),
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)

	d.SyncDVR(context.Background())

	mu.Lock()
	if len(timelines) != 1 {
		mu.Unlock()
		t.Fatalf("timeline posts = %d, want 1", len(timelines))
	}
	rawChunks := timelines[0]["chunks"].([]any)
	if len(rawChunks) != 1 {
		mu.Unlock()
		t.Fatalf("manifest chunks = %d, want 1", len(rawChunks))
	}
	entry := rawChunks[0].(map[string]any)
	wantKeys := []string{
		"id", "filename", "start_time", "end_time", "duration_sec", "size_bytes",
		"sprite_file", "sprite_cols", "sprite_rows", "sprite_tile_w",
		"sprite_tile_h", "sprite_interval_sec", "sprite_frames",
	}
	for _, k := range wantKeys {
		if _, ok := entry[k]; !ok {
			mu.Unlock()
			t.Fatalf("timeline chunk missing key %q: %+v", k, entry)
		}
	}
	if entry["sprite_file"] != chunk.ID+".jpg" {
		mu.Unlock()
		t.Fatalf("sprite_file = %v, want %s.jpg", entry["sprite_file"], chunk.ID)
	}
	mu.Unlock()

	// Second sync with unchanged state reuses cached sprite metadata and skips redundant POST.
	d.SyncDVR(context.Background())
	mu.Lock()
	if len(timelines) != 1 {
		mu.Unlock()
		t.Fatalf("timelines = %d after unchanged sync, want 1", len(timelines))
	}
	mu.Unlock()

	// Removing chunk prunes spriteCache and pushes empty manifest.
	_ = os.Remove(chunkPath)
	d.SyncDVR(context.Background())

	mu.Lock()
	if len(timelines) != 2 {
		mu.Unlock()
		t.Fatalf("timelines = %d after chunk removal, want 2", len(timelines))
	}
	mu.Unlock()

	d.mu.Lock()
	cacheLen := len(d.spriteCache)
	d.mu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("spriteCache len = %d after chunk removal, want 0", cacheLen)
	}
}

func TestPackHLSGenerations(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	segs := []media.HLSSegment{
		{Generation: "g1", MediaFile: "seg-g1-000000.m4s", StartTime: t0, DurationSec: 4.0},
		{Generation: "g1", MediaFile: "seg-g1-000001.m4s", StartTime: t0.Add(4 * time.Second), DurationSec: 3.95},
		// Gap in sequence splits into a new generation run.
		{Generation: "g1", MediaFile: "seg-g1-000005.m4s", StartTime: t0.Add(20 * time.Second), DurationSec: 4.1},
		{Generation: "g2", MediaFile: "seg-g2-000000.m4s", StartTime: t0.Add(30 * time.Second), DurationSec: 4.0},
	}
	gens := packHLSGenerations(segs)
	if len(gens) != 3 {
		t.Fatalf("len(gens) = %d, want 3: %+v", len(gens), gens)
	}
	if gens[0].ID != "g1" || gens[0].FirstSeq != 0 || len(gens[0].DurationsMs) != 2 || gens[0].DurationsMs[1] != 3950 {
		t.Fatalf("gens[0] = %+v", gens[0])
	}
	if gens[1].ID != "g1" || gens[1].FirstSeq != 5 || len(gens[1].DurationsMs) != 1 {
		t.Fatalf("gens[1] = %+v", gens[1])
	}
	if gens[2].ID != "g2" || gens[2].FirstSeq != 0 || len(gens[2].DurationsMs) != 1 {
		t.Fatalf("gens[2] = %+v", gens[2])
	}
}

func TestPollOnceStoresLowBitratePreview(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cab_id":              "cab-1",
			"next_poll_sec":       5,
			"low_bitrate_preview": true,
		})
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, newFakeOBS(obs.Status{}), nil, nil)

	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if !d.getLowBitratePreview() {
		t.Fatal("expected lowBitratePreview=true after heartbeat")
	}
}

func TestIdleViewersSkipsLivePreviewRefreshAndThrottles(t *testing.T) {
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "ffmpeg-calls")
	fakeFFmpeg := writeFailingMarkerFFmpeg(t, dir, markerPath)
	dvr, dvrDir, _, _ := newTestDVR(t, fakeFFmpeg)
	activePath := writeFakeChunk(t, dvrDir, "2026-12-28 12-00-00.mkv", make([]byte, 32<<10), time.Now().Add(-30*time.Second))

	var viewers atomic.Bool
	viewers.Store(false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cab_id":        "cab-1",
			"next_poll_sec": 5,
			"has_viewers":   viewers.Load(),
		})
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true, CurrentRecordPath: activePath}), dvr, nil)

	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce idle: %v", err)
	}
	if d.viewersActive() {
		t.Fatal("expected viewersActive=false after idle heartbeat")
	}
	d.runDVRBackfillAndThumbsOnce(context.Background())
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("idle cab must not invoke ffmpeg for live-edge preview (err=%v)", err)
	}

	viewers.Store(true)
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce active: %v", err)
	}
	if !d.viewersActive() {
		t.Fatal("expected viewersActive=true after active heartbeat")
	}
	select {
	case <-d.syncTrigger:
	default:
		t.Fatal("expected false->true viewer transition to trigger syncTrigger")
	}
	select {
	case <-d.bgWorkTrigger:
	default:
		t.Fatal("expected false->true viewer transition to trigger bgWorkTrigger")
	}
}

func TestCheckAutoSplitWaitsFullIntervalAndTracksErrors(t *testing.T) {
	obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
	obsMock.splitPath = "/obs/2026-12-22 10-00-00.mkv"
	dvr, _, _, _ := newTestDVR(t, "")

	d := New(Config{
		ServerURL:        "https://example.invalid",
		CabToken:         "tok",
		DVRChunkInterval: 5 * time.Minute,
	}, obsMock, dvr, nil)

	// First check when recording becomes active must NOT split immediately.
	d.checkAutoSplit(context.Background())
	if obsMock.SplitCalls() != 0 {
		t.Fatalf("expected 0 splits on initial recording detection, got %d", obsMock.SplitCalls())
	}

	// Simulate interval elapsed -> should split and clear error.
	d.mu.Lock()
	d.lastSplitAt = time.Now().Add(-6 * time.Minute)
	d.mu.Unlock()
	d.checkAutoSplit(context.Background())
	if obsMock.SplitCalls() != 1 {
		t.Fatalf("expected 1 split after interval elapsed, got %d", obsMock.SplitCalls())
	}

	// Failure sets splitSupported=false and recordingError.
	obsMock.mu.Lock()
	obsMock.splitErr = errors.New("not supported")
	obsMock.mu.Unlock()
	d.mu.Lock()
	d.lastSplitAt = time.Now().Add(-6 * time.Minute)
	d.mu.Unlock()
	d.checkAutoSplit(context.Background())

	d.mu.Lock()
	if d.splitSupported || d.recordingError != splitUnsupportedErrMsg {
		d.mu.Unlock()
		t.Fatalf("expected splitSupported=false and recordingError set, got splitSupported=%v err=%q", d.splitSupported, d.recordingError)
	}
	d.mu.Unlock()
}

func TestExecuteCommandSplitNowSuccessAndFailure(t *testing.T) {
	type cmdReport struct {
		Status       string `json:"status"`
		StatusDetail string `json:"status_detail"`
		ErrorMessage string `json:"error_message"`
	}

	t.Run("success", func(t *testing.T) {
		dvr, dvrDir, _, _ := newTestDVR(t, "")
		closedChunk := writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("mkv"), time.Now().Add(-1*time.Minute))
		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		obsMock.splitPath = closedChunk

		var (
			mu          sync.Mutex
			reports     []cmdReport
			timelineHit bool
		)
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/commands/cmd-1/result":
				var rep cmdReport
				_ = json.NewDecoder(r.Body).Decode(&rep)
				mu.Lock()
				reports = append(reports, rep)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case "/daemon/v1/dvr/timeline":
				mu.Lock()
				timelineHit = true
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, obsMock, dvr, nil)
		// Start with splitSupported=false to verify success clears it.
		d.mu.Lock()
		d.splitSupported = false
		d.recordingError = "old error"
		d.mu.Unlock()

		d.executeCommand(context.Background(), cloudstore.Command{
			ID:             "cmd-1",
			Type:           "split_now",
			RequestedBySub: "sub-1",
		})

		mu.Lock()
		defer mu.Unlock()
		if !timelineHit {
			t.Fatal("expected SyncDVR to POST /daemon/v1/dvr/timeline after split_now")
		}
		if len(reports) != 3 {
			t.Fatalf("reports = %+v, want 3 reports", reports)
		}
		if reports[0].Status != "running" || reports[0].StatusDetail != "Splitting active OBS recording chunk…" {
			t.Fatalf("report[0] = %+v", reports[0])
		}
		if reports[1].Status != "running" || reports[1].StatusDetail != "Generating 5-second timeline thumbnails…" {
			t.Fatalf("report[1] = %+v", reports[1])
		}
		if reports[2].Status != "done" || reports[2].StatusDetail != "Live chunk flushed to timeline." {
			t.Fatalf("report[2] = %+v", reports[2])
		}
		d.mu.Lock()
		ok := d.splitSupported && d.recordingError == ""
		d.mu.Unlock()
		if !ok {
			t.Fatal("expected successful split_now to restore splitSupported=true and clear recordingError")
		}
	})

	t.Run("failure", func(t *testing.T) {
		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		obsMock.splitErr = errors.New("SplitRecordFile unsupported")

		var reports []cmdReport
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/daemon/v1/commands/cmd-2/result" {
				var rep cmdReport
				_ = json.NewDecoder(r.Body).Decode(&rep)
				reports = append(reports, rep)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, obsMock, nil, nil)

		d.executeCommand(context.Background(), cloudstore.Command{
			ID:   "cmd-2",
			Type: "split_now",
		})

		if len(reports) != 2 || reports[1].Status != "failed" {
			t.Fatalf("reports = %+v, want running then failed", reports)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.splitSupported || d.recordingError != splitUnsupportedErrMsg {
			t.Fatalf("expected splitSupported=false and exact recordingError, got splitSupported=%v err=%q", d.splitSupported, d.recordingError)
		}
	})
}

func TestExecuteClipReadyImmediatelyAndAutoSplitsLiveEdge(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16) // 256 bytes
	fakeFFmpeg := writeFakeFFmpeg(t, payload)

	t.Run("finalized_chunk_no_split_no_upload", func(t *testing.T) {
		dvr, dvrDir, clipsDir, _ := newTestDVR(t, fakeFFmpeg)
		end := time.Now().Add(-1 * time.Minute).UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("source"), end)

		var (
			mu         sync.Mutex
			progresses []map[string]any
		)
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-1/claim":
				_ = json.NewEncoder(w).Encode(clipClaimResponse{
					ClipID:    "clip-1",
					StartTime: end.Add(-30 * time.Second),
					EndTime:   end,
				})
			case "/daemon/v1/clips/clip-1/progress":
				var p map[string]any
				_ = json.NewDecoder(r.Body).Decode(&p)
				mu.Lock()
				progresses = append(progresses, p)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected path (uploads should be removed): %s", r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, obsMock, dvr, nil)

		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-1"})

		if obsMock.SplitCalls() != 0 {
			t.Fatalf("SplitCalls = %d, want 0 when clip fits finalized chunks", obsMock.SplitCalls())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(progresses) != 2 {
			t.Fatalf("progresses = %+v, want extracting then ready", progresses)
		}
		if progresses[0]["status"] != "extracting" || progresses[1]["status"] != "ready" {
			t.Fatalf("progresses = %+v", progresses)
		}
		if int64(progresses[1]["size_bytes"].(float64)) != int64(len(payload)) {
			t.Fatalf("size_bytes = %v, want %d", progresses[1]["size_bytes"], len(payload))
		}
		gotClip, err := os.ReadFile(filepath.Join(clipsDir, "clip-1.mp4"))
		if err != nil || !bytes.Equal(gotClip, payload) {
			t.Fatalf("extracted clip file mismatch: err=%v len=%d", err, len(gotClip))
		}
	})

	t.Run("live_edge_triggers_auto_split", func(t *testing.T) {
		dvr, dvrDir, _, _ := newTestDVR(t, fakeFFmpeg)
		oldEnd := time.Now().Add(-5 * time.Minute).UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("old"), oldEnd)
		nowEnd := time.Now().UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-05-00.mkv", []byte("live"), nowEnd)

		var finalStatus string
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-live/claim":
				_ = json.NewEncoder(w).Encode(clipClaimResponse{
					ClipID:    "clip-live",
					StartTime: nowEnd.Add(-20 * time.Second),
					EndTime:   nowEnd,
				})
			case "/daemon/v1/clips/clip-live/progress":
				var p map[string]any
				_ = json.NewDecoder(r.Body).Decode(&p)
				finalStatus, _ = p["status"].(string)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		obsMock := newFakeOBS(obs.Status{
			Connected:         true,
			RecordingActive:   true,
			CurrentRecordPath: filepath.Join(dvrDir, "2026-12-22 10-05-00.mkv"),
		})
		// When SplitRecordFile runs, simulate OBS moving on to a new active path.
		obsMock.splitPath = filepath.Join(dvrDir, "2026-12-22 10-05-00.mkv")
		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, &splitAdvancingOBS{fakeOBS: obsMock, nextPath: filepath.Join(dvrDir, "2026-12-22 10-05-01.mkv")}, dvr, nil)

		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-live"})

		if obsMock.SplitCalls() != 1 {
			t.Fatalf("SplitCalls = %d, want 1 for live-edge clip", obsMock.SplitCalls())
		}
		if finalStatus != "ready" {
			t.Fatalf("finalStatus = %q, want ready", finalStatus)
		}
	})
}

type splitAdvancingOBS struct {
	*fakeOBS
	nextPath string
}

func (s *splitAdvancingOBS) SplitRecordFile(ctx context.Context) (string, error) {
	closed, err := s.fakeOBS.SplitRecordFile(ctx)
	if err == nil {
		st := s.fakeOBS.Status()
		st.CurrentRecordPath = s.nextPath
		s.fakeOBS.SetStatus(st)
	}
	return closed, err
}

func TestExecuteJobUploadsExtractedClipToYouTube(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		dvr, _, clipsDir, _ := newTestDVR(t, "")
		clipBytes := []byte("extracted-clip-mp4-data-for-youtube")
		if err := os.WriteFile(filepath.Join(clipsDir, "clip-yt-1.mp4"), clipBytes, 0o644); err != nil {
			t.Fatalf("write clip: %v", err)
		}

		var (
			mu             sync.Mutex
			initMeta       map[string]any
			uploadedBytes  []byte
			progressEvents []map[string]any
		)
		var ytSrv *httptest.Server
		ytSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/init":
				if r.Header.Get("Authorization") != "Bearer yt-access-tok" {
					t.Errorf("init auth = %q", r.Header.Get("Authorization"))
				}
				_ = json.NewDecoder(r.Body).Decode(&initMeta)
				w.Header().Set("Location", ytSrv.URL+"/upload/sess-1")
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPut && r.URL.Path == "/upload/sess-1":
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				uploadedBytes = body
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "yt-vid-999", "status": map[string]string{"privacyStatus": "private"}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer ytSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/jobs/job-1/claim":
				_ = json.NewEncoder(w).Encode(claimResponse{
					JobID:       "job-1",
					ClipID:      "clip-yt-1",
					Title:       "Arcade Set",
					Description: "My best run",
					Privacy:     "public",
					AccessToken: "yt-access-tok",
				})
			case "/daemon/v1/jobs/job-1/progress":
				var p map[string]any
				_ = json.NewDecoder(r.Body).Decode(&p)
				mu.Lock()
				progressEvents = append(progressEvents, p)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		ytUploader := &youtube.Uploader{
			HTTPClient:    ytSrv.Client(),
			UploadInitURL: ytSrv.URL + "/init",
			ChunkSize:     1024 * 1024,
		}
		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, ytUploader)

		d.executeJob(context.Background(), cloudstore.Job{ID: "job-1", DurationSec: 1200})

		mu.Lock()
		defer mu.Unlock()
		if !bytes.Equal(uploadedBytes, clipBytes) {
			t.Fatalf("youtube uploaded bytes = %q, want %q", uploadedBytes, clipBytes)
		}
		snippet := initMeta["snippet"].(map[string]any)
		if snippet["title"] != "Arcade Set" || snippet["description"] != "My best run" {
			t.Fatalf("unexpected YouTube snippet: %+v", snippet)
		}
		if got := initMeta["status"].(map[string]any)["privacyStatus"]; got != "public" {
			t.Fatalf("privacyStatus = %v, want public", got)
		}
		last := progressEvents[len(progressEvents)-1]
		if last["status"] != "done" || last["youtube_video_id"] != "yt-vid-999" {
			t.Fatalf("final job progress = %+v", last)
		}
		if last["youtube_privacy"] != "private" || last["status_detail"] != "Uploaded as private" {
			t.Fatalf("final job progress = %+v, want the privacy that YouTube set", last)
		}
		if int64(last["duration_sec"].(float64)) != 1200 {
			t.Fatalf("duration_sec = %v, want 1200 (no forced trim)", last["duration_sec"])
		}
	})

	t.Run("missing_clip_file", func(t *testing.T) {
		dvr, _, _, _ := newTestDVR(t, "")
		var last map[string]any
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/jobs/job-missing/claim":
				_ = json.NewEncoder(w).Encode(claimResponse{
					JobID:       "job-missing",
					ClipID:      "no-such-clip",
					Title:       "Missing",
					AccessToken: "yt-access-tok",
				})
			case "/daemon/v1/jobs/job-missing/progress":
				_ = json.NewDecoder(r.Body).Decode(&last)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)

		d.executeJob(context.Background(), cloudstore.Job{ID: "job-missing"})

		if last["status"] != "failed" || last["error_code"] != "missing_file" {
			t.Fatalf("progress = %+v, want failed/missing_file", last)
		}
		if last["error_message"] != "The extracted clip file is no longer on the cab PC." {
			t.Fatalf("error_message = %q", last["error_message"])
		}
	})
}

func TestPollOnceReportsOBSRecordingErrorWhenNotRecording(t *testing.T) {
	var (
		mu    sync.Mutex
		gotHB cloudstore.CabHeartbeat
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		var hb cloudstore.CabHeartbeat
		_ = json.NewDecoder(r.Body).Decode(&hb)
		mu.Lock()
		gotHB = hb
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"cab_id": "cab-1", "next_poll_sec": 10})
	}))
	defer apiSrv.Close()

	obsMock := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: false,
		Error:           "OBS StartRecord failed (code 500): disk full",
	})
	d := New(Config{
		ServerURL:  apiSrv.URL,
		CabToken:   "tok",
		HTTPClient: apiSrv.Client(),
	}, obsMock, nil, nil)

	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	mu.Lock()
	hb := gotHB
	mu.Unlock()
	if hb.RecordingActive || hb.RecordingError != "OBS StartRecord failed (code 500): disk full" {
		t.Fatalf("expected OBS error in heartbeat while not recording, got %+v", hb)
	}

	// Once recording resumes, obs.Error must no longer be surfaced.
	obsMock.SetStatus(obs.Status{
		Connected:       true,
		RecordingActive: true,
		Error:           "stale error",
	})
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce after recovery: %v", err)
	}
	mu.Lock()
	hb = gotHB
	mu.Unlock()
	if !hb.RecordingActive || hb.RecordingError != "" {
		t.Fatalf("expected empty RecordingError once recording is active, got %+v", hb)
	}
}

func TestSplitActiveChunkDoesNotMarkUnsupportedWhenNotRecording(t *testing.T) {
	obsMock := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: false,
	})
	obsMock.splitErr = errors.New("OBS recording is not active")

	d := New(Config{
		ServerURL: "https://example.invalid",
		CabToken:  "tok",
	}, obsMock, nil, nil)

	if _, err := d.splitActiveChunk(context.Background()); err == nil {
		t.Fatal("expected splitActiveChunk to return error when recording is inactive")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.splitSupported || d.recordingError != "" {
		t.Fatalf("expected splitSupported=true and empty recordingError when not recording, got splitSupported=%v err=%q", d.splitSupported, d.recordingError)
	}
}

// restartHarness is a fake server that records command reports, claims and restart steps in order.
type restartHarness struct {
	srv    *httptest.Server
	events chan string

	mu            sync.Mutex
	heartbeat     map[string]any
	details       map[string]string // last status_detail per "<cmd id> <status>"
	rejectRunning bool
	dropRunning   bool          // close the connection without answering the running report
	rejectDone    bool          // answer the done report with HTTP 500
	holdDone      chan struct{} // if non-nil, the done report is not answered until it is closed
}

func newRestartHarness(t *testing.T) *restartHarness {
	t.Helper()
	h := &restartHarness{
		events:    make(chan string, 64),
		heartbeat: map[string]any{},
		details:   map[string]string{},
	}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/daemon/v1/"), "/")
		switch {
		case r.URL.Path == "/daemon/v1/heartbeat":
			h.mu.Lock()
			defer h.mu.Unlock()
			_ = json.NewEncoder(w).Encode(h.heartbeat)
		case len(parts) == 3 && parts[0] == "commands" && parts[2] == "result":
			var report struct {
				Status       string `json:"status"`
				StatusDetail string `json:"status_detail"`
			}
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				t.Errorf("decode command report: %v", err)
			}
			h.mu.Lock()
			h.details[parts[1]+" "+report.Status] = report.StatusDetail
			reject := h.rejectRunning && report.Status == "running"
			drop := h.dropRunning && report.Status == "running"
			failDone := h.rejectDone && report.Status == "done"
			var hold chan struct{}
			if report.Status == "done" {
				hold = h.holdDone
			}
			h.mu.Unlock()
			if reject {
				w.WriteHeader(http.StatusConflict)
			}
			if failDone {
				w.WriteHeader(http.StatusInternalServerError)
			}
			h.events <- parts[1] + " " + report.Status
			if drop {
				panic(http.ErrAbortHandler)
			}
			if hold != nil {
				<-hold
			}
		case len(parts) == 3 && parts[2] == "claim":
			// Refusing the claim ends the clip or job without doing any work.
			w.WriteHeader(http.StatusConflict)
			h.events <- "claim " + parts[1]
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *restartHarness) newDaemon(cfg Config) *Daemon {
	cfg.ServerURL = h.srv.URL
	cfg.CabToken = "tok"
	cfg.HTTPClient = h.srv.Client()
	return New(cfg, newFakeOBS(obs.Status{}), nil, nil)
}

// serve sets the next heartbeat response. Commands are "<id>:<type>".
func (h *restartHarness) serve(desired string, withMedia bool, commands ...string) {
	pending := []cloudstore.Command{}
	for _, spec := range commands {
		id, kind, _ := strings.Cut(spec, ":")
		pending = append(pending, cloudstore.Command{ID: id, Type: kind})
	}
	heartbeat := map[string]any{"desired_version": desired, "pending_commands": pending}
	if withMedia {
		heartbeat["pending_clips"] = []cloudstore.Clip{{ID: "clip-1"}}
		heartbeat["pending_jobs"] = []cloudstore.Job{{ID: "job-1"}}
	}
	h.mu.Lock()
	h.heartbeat = heartbeat
	h.mu.Unlock()
}

func (h *restartHarness) detail(key string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.details[key]
}

func (h *restartHarness) expect(t *testing.T, want ...string) {
	t.Helper()
	for _, event := range want {
		select {
		case got := <-h.events:
			if got != event {
				t.Fatalf("event = %q, want %q", got, event)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for event %q", event)
		}
	}
}

// expectUnordered waits for events that come from concurrent goroutines.
func (h *restartHarness) expectUnordered(t *testing.T, want ...string) {
	t.Helper()
	remaining := map[string]bool{}
	for _, event := range want {
		remaining[event] = true
	}
	for len(remaining) > 0 {
		select {
		case got := <-h.events:
			if !remaining[got] {
				t.Fatalf("unexpected event %q, waiting for %v", got, remaining)
			}
			delete(remaining, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for events %v", remaining)
		}
	}
}

func pollOnce(t *testing.T, d *Daemon) {
	t.Helper()
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
}

// activeWork returns the counts of active commands, clips and jobs. Dispatch registers work
// synchronously, so right after PollOnce this shows everything that heartbeat started.
func activeWork(d *Daemon) [3]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return [3]int{len(d.activeCmds), len(d.activeClips), len(d.activeJobs)}
}

func waitIdle(t *testing.T, d *Daemon) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for activeWork(d) != [3]int{} {
		if time.Now().After(deadline) {
			t.Fatalf("daemon still busy: %v", activeWork(d))
		}
		time.Sleep(time.Millisecond)
	}
}

func isUpdating(d *Daemon) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.updating
}

func TestRestartReportsRunningThenDoneThenFinishesOnce(t *testing.T) {
	h := newRestartHarness(t)
	var finishes atomic.Int32
	d := h.newDaemon(Config{PrepareRestart: func() (func(), error) {
		h.events <- "prepare"
		return func() {
			finishes.Add(1)
			h.events <- "finish"
		}, nil
	}})

	h.serve("", false, "r1:restart")
	pollOnce(t, d)
	h.expect(t, "r1 running", "prepare", "r1 done", "finish")
	waitIdle(t, d)
	if detail := h.detail("r1 done"); !strings.Contains(detail, "Restart started") {
		t.Fatalf("done detail = %q", detail)
	}

	h.serve("", true, "r1:restart", "r2:restart", "s1:split_now")
	pollOnce(t, d)
	if work := activeWork(d); work != ([3]int{}) || !isUpdating(d) {
		t.Fatalf("after successful prepare: work=%v updating=%v, want no work and updating", work, isUpdating(d))
	}
	if finishes.Load() != 1 || len(h.events) != 0 {
		t.Fatalf("finishes=%d extra events=%d", finishes.Load(), len(h.events))
	}
}

func TestRestartFinishesWhenDoneReportFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		hang bool
	}{
		{name: "rejected"},
		{name: "hanging", hang: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRestartHarness(t)
			if tc.hang {
				release := make(chan struct{})
				h.holdDone = release
				// Registered after the harness, so it runs before the server waits for its handlers.
				t.Cleanup(func() { close(release) })
			} else {
				h.rejectDone = true
			}
			var finishes atomic.Int32
			d := h.newDaemon(Config{PrepareRestart: func() (func(), error) {
				return func() {
					finishes.Add(1)
					h.events <- "finish"
				}, nil
			}})

			h.serve("", false, "r1:restart")
			pollOnce(t, d)
			h.expect(t, "r1 running", "r1 done", "finish")
			waitIdle(t, d)
			if finishes.Load() != 1 || len(h.events) != 0 {
				t.Fatalf("finishes=%d extra events=%d", finishes.Load(), len(h.events))
			}
		})
	}
}

func TestPollOnceReportsUnsupportedCommandOnce(t *testing.T) {
	h := newRestartHarness(t)
	d := h.newDaemon(Config{})

	h.serve("", false, "x1:no_such_command")
	pollOnce(t, d)
	h.expect(t, "x1 failed")
	waitIdle(t, d)
	if isUpdating(d) || len(h.events) != 0 {
		t.Fatalf("updating=%v extra events=%d", isUpdating(d), len(h.events))
	}
}

func TestPollOnceIgnoresRestartThatIsAlreadyActive(t *testing.T) {
	h := newRestartHarness(t)
	d := h.newDaemon(Config{PrepareRestart: func() (func(), error) {
		t.Error("prepare must not be called")
		return nil, errors.New("unexpected prepare")
	}})
	d.activeCmds["r1"] = struct{}{}

	h.serve("", false, "r1:restart")
	pollOnce(t, d)
	// A duplicate dispatch would report from its own goroutine, so allow it time to arrive.
	select {
	case event := <-h.events:
		t.Fatalf("unexpected event %q", event)
	case <-time.After(200 * time.Millisecond):
	}
	if work := activeWork(d); work != ([3]int{1, 0, 0}) || isUpdating(d) {
		t.Fatalf("work=%v updating=%v, want only the existing restart and not updating", work, isUpdating(d))
	}
}

func TestRestartBlocksOtherWorkUntilPrepareFails(t *testing.T) {
	h := newRestartHarness(t)
	release := make(chan struct{})
	d := h.newDaemon(Config{PrepareRestart: func() (func(), error) {
		h.events <- "prepare"
		<-release
		return nil, errors.New("task not found")
	}})

	h.serve("", true, "r1:restart", "r2:restart", "s1:split_now")
	pollOnce(t, d)
	if work := activeWork(d); work != ([3]int{1, 0, 0}) {
		t.Fatalf("active work = %v, want only the restart", work)
	}
	h.expect(t, "r1 running", "prepare")

	h.serve("", true, "r1:restart", "r2:restart")
	pollOnce(t, d)
	if work := activeWork(d); work != ([3]int{1, 0, 0}) {
		t.Fatalf("second restart changed active work: %v", work)
	}

	close(release)
	h.expect(t, "r1 failed")
	waitIdle(t, d)
	if detail := h.detail("r1 failed"); !strings.Contains(detail, "task not found") {
		t.Fatalf("failed detail = %q", detail)
	}
	if isUpdating(d) || len(h.events) != 0 {
		t.Fatalf("updating=%v extra events=%d", isUpdating(d), len(h.events))
	}

	h.serve("", true)
	pollOnce(t, d)
	h.expectUnordered(t, "claim clip-1", "claim job-1")
	waitIdle(t, d)
}

func TestRestartThatCannotProceedLeavesDaemonRunning(t *testing.T) {
	workingPrepare := func() (func(), error) {
		return func() { t.Error("finish must not be called") }, nil
	}
	unreachablePrepare := func() (func(), error) {
		t.Error("prepare must not be called")
		return nil, errors.New("unexpected prepare")
	}
	cases := []struct {
		name          string
		rejectRunning bool
		dropRunning   bool
		prepare       func() (func(), error)
		busy          string
		events        []string
		wantDetail    string
	}{
		{name: "rejected running report", rejectRunning: true, prepare: workingPrepare, events: []string{"r1 running"}},
		{name: "connection dropped on running report", dropRunning: true, prepare: unreachablePrepare, events: []string{"r1 running"}},
		{
			name:       "prepare error",
			prepare:    func() (func(), error) { return nil, errors.New("no executable") },
			events:     []string{"r1 running", "r1 failed"},
			wantDetail: "no executable",
		},
		{name: "nil PrepareRestart", events: []string{"r1 failed"}, wantDetail: "cannot restart"},
		{name: "active command", prepare: workingPrepare, busy: "command", events: []string{"r1 failed"}, wantDetail: "active commands: 1, clips: 0, upload jobs: 0"},
		{name: "active clip", prepare: workingPrepare, busy: "clip", events: []string{"r1 failed"}, wantDetail: "active commands: 0, clips: 1, upload jobs: 0"},
		{name: "active job", prepare: workingPrepare, busy: "job", events: []string{"r1 failed"}, wantDetail: "active commands: 0, clips: 0, upload jobs: 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newRestartHarness(t)
			h.rejectRunning = tc.rejectRunning
			h.dropRunning = tc.dropRunning
			d := h.newDaemon(Config{PrepareRestart: tc.prepare})
			busy := map[string]map[string]struct{}{"command": d.activeCmds, "clip": d.activeClips, "job": d.activeJobs}[tc.busy]
			if busy != nil {
				busy["busy-1"] = struct{}{}
			}

			h.serve("", false, "r1:restart")
			pollOnce(t, d)
			h.expect(t, tc.events...)
			d.mu.Lock()
			delete(busy, "busy-1")
			d.mu.Unlock()
			waitIdle(t, d)

			if detail := h.detail("r1 failed"); !strings.Contains(detail, tc.wantDetail) {
				t.Fatalf("failed detail = %q, want %q", detail, tc.wantDetail)
			}
			if isUpdating(d) || len(h.events) != 0 {
				t.Fatalf("updating=%v extra events=%d", isUpdating(d), len(h.events))
			}
			h.serve("", true)
			pollOnce(t, d)
			h.expectUnordered(t, "claim clip-1", "claim job-1")
			waitIdle(t, d)
		})
	}
}

func TestRestartDispatchDuringVersionUpdate(t *testing.T) {
	prepareFails := func(h *restartHarness) func() (func(), error) {
		return func() (func(), error) {
			h.events <- "prepare"
			return nil, errors.New("not now")
		}
	}

	t.Run("failed update cooldown resumes clips, jobs, and commands", func(t *testing.T) {
		h := newRestartHarness(t)
		d := h.newDaemon(Config{
			DaemonVersion:  "v0.5.0",
			PrepareRestart: prepareFails(h),
			ApplyUpdate: func(context.Context, string, string) error {
				t.Error("update must not run during cooldown")
				return nil
			},
		})
		d.nextUpdateAttempt = time.Now().Add(time.Hour)

		h.serve("v0.6.0", true)
		pollOnce(t, d)
		h.expectUnordered(t, "claim clip-1", "claim job-1")
		waitIdle(t, d)
	})

	t.Run("restart command takes priority over same-heartbeat work during cooldown", func(t *testing.T) {
		h := newRestartHarness(t)
		d := h.newDaemon(Config{
			DaemonVersion:  "v0.5.0",
			PrepareRestart: prepareFails(h),
			ApplyUpdate: func(context.Context, string, string) error {
				t.Error("update must not run during cooldown")
				return nil
			},
		})
		d.nextUpdateAttempt = time.Now().Add(time.Hour)

		// split_now comes first: had it been dispatched before restart, the restart would be refused as busy.
		h.serve("v0.6.0", true, "s1:split_now", "r1:restart")
		pollOnce(t, d)
		if work := activeWork(d); work[1] != 0 || work[2] != 0 {
			t.Fatalf("clips and jobs dispatched during restart: %v", work)
		}
		h.expect(t, "r1 running", "prepare", "r1 failed")
		waitIdle(t, d)
		if len(h.events) != 0 {
			t.Fatalf("extra events = %d", len(h.events))
		}
	})

	t.Run("running update blocks everything", func(t *testing.T) {
		h := newRestartHarness(t)
		release := make(chan struct{})
		updated := make(chan struct{})
		d := h.newDaemon(Config{
			DaemonVersion:  "v0.5.0",
			PrepareRestart: prepareFails(h),
			ApplyUpdate: func(context.Context, string, string) error {
				<-release
				return nil
			},
			OnUpdated: func(string) { close(updated) },
		})

		h.serve("v0.6.0", true, "r1:restart", "s1:split_now")
		for range 2 {
			pollOnce(t, d)
			if work := activeWork(d); work != ([3]int{}) || !isUpdating(d) {
				t.Fatalf("during update: work=%v updating=%v", work, isUpdating(d))
			}
		}
		close(release)
		select {
		case <-updated:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the update to finish")
		}
		if len(h.events) != 0 {
			t.Fatalf("events during update = %d", len(h.events))
		}
	})
}

func TestHLSTailBackoff(t *testing.T) {
	var b hlsTailBackoff
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	if b.ready("", t0) {
		t.Fatal("empty activePath must not be ready")
	}
	if !b.ready("/obs/a.mkv", t0) {
		t.Fatal("initial activePath must be ready immediately")
	}

	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	now := t0
	for i, wantDelay := range want {
		got := b.recordError(now)
		if got != wantDelay {
			t.Fatalf("step %d: delay = %v, want %v", i, got, wantDelay)
		}
		if b.ready("/obs/a.mkv", now.Add(wantDelay-time.Millisecond)) {
			t.Fatalf("step %d: must not be ready before backoff elapses", i)
		}
		if !b.ready("/obs/a.mkv", now.Add(wantDelay)) {
			t.Fatalf("step %d: must be ready once backoff elapses", i)
		}
		now = now.Add(wantDelay)
	}

	// Path change resets backoff immediately.
	b.recordError(now)
	if !b.ready("/obs/b.mkv", now) {
		t.Fatal("changing activePath must reset backoff immediately")
	}
	if d := b.recordError(now); d != 2*time.Second {
		t.Fatalf("delay after path change = %v, want 2s", d)
	}

	// Clean success resets backoff.
	b.recordSuccess()
	if !b.ready("/obs/b.mkv", now) {
		t.Fatal("recordSuccess must make tailer immediately ready")
	}
	if d := b.recordError(now); d != 2*time.Second {
		t.Fatalf("delay after success = %v, want 2s", d)
	}
}

func TestPostDVRTimelineIncludesPlaylistMetadata(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := decodeJSONBody(r, &body); err != nil {
			t.Errorf("decode timeline: %v", err)
		}
		mu.Lock()
		payloads = append(payloads, body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, newFakeOBS(obs.Status{}), nil, nil)

	if err := d.postDVRTimeline(context.Background(), nil, nil, 42, 7, 3); err != nil {
		t.Fatalf("postDVRTimeline with metadata: %v", err)
	}
	if err := d.postDVRTimeline(context.Background(), nil, nil, 0, 0, 0); err != nil {
		t.Fatalf("postDVRTimeline with zeros: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("payloads = %d, want 2", len(payloads))
	}
	if got := payloads[0]["hls_media_sequence"]; got != float64(42) {
		t.Fatalf("hls_media_sequence = %v, want 42", got)
	}
	if got := payloads[0]["hls_discontinuity_sequence"]; got != float64(7) {
		t.Fatalf("hls_discontinuity_sequence = %v, want 7", got)
	}
	if got := payloads[0]["hls_playlist_epoch"]; got != float64(3) {
		t.Fatalf("hls_playlist_epoch = %v, want 3", got)
	}
	for _, key := range []string{"hls_media_sequence", "hls_discontinuity_sequence", "hls_playlist_epoch"} {
		if _, exists := payloads[1][key]; exists {
			t.Fatalf("expected %s omitted when zero, got %v", key, payloads[1][key])
		}
	}
}

func TestSyncDVRDecoupledFromBackfillAndThumbs(t *testing.T) {
	// Fake ffmpeg that records invocations and always exits 1.
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "ffmpeg-calls")
	fakeFFmpeg := writeFailingMarkerFFmpeg(t, dir, markerPath)

	dvr, dvrDir, _, _ := newTestDVR(t, fakeFFmpeg)
	writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("chunk1"), time.Now().Add(-10*time.Minute))

	var timelinePosted atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/daemon/v1/dvr/timeline" {
			timelinePosted.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)

	d.SyncDVR(context.Background())

	if timelinePosted.Load() != 1 {
		t.Fatalf("timelinePosted = %d, want 1", timelinePosted.Load())
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SyncDVR must not invoke ffmpeg for backfill or thumbs (marker err=%v)", err)
	}
	select {
	case <-d.bgWorkTrigger:
	default:
		t.Fatal("SyncDVR must signal bgWorkTrigger when sprites/waveforms are missing")
	}

	// Background pass with failing ffmpeg must not request an immediate retrigger or spam NotifyDVRChanged.
	if retrigger := d.runDVRBackfillAndThumbsOnce(context.Background()); retrigger {
		t.Fatal("runDVRBackfillAndThumbsOnce must return false when all attempts fail (no spin)")
	}
	select {
	case <-d.syncTrigger:
		t.Fatal("runDVRBackfillAndThumbsOnce must not notify DVR changed when nothing succeeded")
	default:
	}
}

func TestExecuteClipPreventsSilentTruncation(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16)
	fakeFFmpeg := writeFakeFFmpeg(t, payload)

	seedHLSSegments := func(t *testing.T, spritesDir string, segs []media.HLSSegment) {
		t.Helper()
		hlsDir := filepath.Join(filepath.Dir(spritesDir), "hls")
		if err := os.MkdirAll(hlsDir, 0o755); err != nil {
			t.Fatalf("mkdir hls: %v", err)
		}
		for _, seg := range segs {
			if err := os.WriteFile(filepath.Join(hlsDir, seg.InitFile), []byte("init"), 0o644); err != nil {
				t.Fatalf("write init: %v", err)
			}
			if err := os.WriteFile(filepath.Join(hlsDir, seg.MediaFile), []byte("seg"), 0o644); err != nil {
				t.Fatalf("write seg: %v", err)
			}
		}
		raw, err := json.Marshal(map[string]any{"segments": segs})
		if err != nil {
			t.Fatalf("marshal hls state: %v", err)
		}
		if err := os.WriteFile(filepath.Join(hlsDir, "hls-state.json"), raw, 0o644); err != nil {
			t.Fatalf("write hls-state.json: %v", err)
		}
	}

	t.Run("failed_split_no_hls_fails_without_truncating", func(t *testing.T) {
		dvr, dvrDir, clipsDir, _ := newTestDVR(t, fakeFFmpeg)
		finalizedEnd := time.Now().Add(-1 * time.Minute).UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("old"), finalizedEnd)
		clipEnd := finalizedEnd.Add(30 * time.Second)

		var finalProg map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-trunc/claim":
				_ = json.NewEncoder(w).Encode(clipClaimResponse{
					ClipID:    "clip-trunc",
					StartTime: finalizedEnd.Add(-20 * time.Second),
					EndTime:   clipEnd,
				})
			case "/daemon/v1/clips/clip-trunc/progress":
				_ = json.NewDecoder(r.Body).Decode(&finalProg)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		obsMock.splitErr = errors.New("split disabled")
		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			HTTPClient: srv.Client(),
		}, obsMock, dvr, nil)

		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-trunc"})

		if finalProg["status"] != "failed" {
			t.Fatalf("status = %v, want failed (progress=%+v)", finalProg["status"], finalProg)
		}
		if _, err := os.Stat(filepath.Join(clipsDir, "clip-trunc.mp4")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no truncated clip file written, stat err=%v", err)
		}
	})

	t.Run("split_disabled_short_hls_fails", func(t *testing.T) {
		dvr, dvrDir, clipsDir, spritesDir := newTestDVR(t, fakeFFmpeg)
		finalizedEnd := time.Now().Add(-1 * time.Minute).UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("old"), finalizedEnd)
		clipEnd := finalizedEnd.Add(30 * time.Second)
		seedHLSSegments(t, spritesDir, []media.HLSSegment{
			{
				ID:          "seg-g1-000000",
				Generation:  "g1",
				InitFile:    "init-g1.mp4",
				MediaFile:   "seg-g1-000000.m4s",
				StartTime:   finalizedEnd.Add(10 * time.Second),
				DurationSec: 4.0, // ends at finalizedEnd + 14s, short of clipEnd - 2s
			},
		})

		var finalProg map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-short-hls/claim":
				_ = json.NewEncoder(w).Encode(clipClaimResponse{
					ClipID:    "clip-short-hls",
					StartTime: finalizedEnd.Add(-10 * time.Second),
					EndTime:   clipEnd,
				})
			case "/daemon/v1/clips/clip-short-hls/progress":
				_ = json.NewDecoder(r.Body).Decode(&finalProg)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			HTTPClient: srv.Client(),
		}, obsMock, dvr, nil)
		d.mu.Lock()
		d.splitSupported = false
		d.mu.Unlock()

		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-short-hls"})

		if finalProg["status"] != "failed" {
			t.Fatalf("status = %v, want failed (progress=%+v)", finalProg["status"], finalProg)
		}
		if _, err := os.Stat(filepath.Join(clipsDir, "clip-short-hls.mp4")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no truncated clip file written, stat err=%v", err)
		}
	})

	t.Run("failed_split_with_covering_hls_succeeds", func(t *testing.T) {
		dvr, dvrDir, clipsDir, spritesDir := newTestDVR(t, fakeFFmpeg)
		finalizedEnd := time.Now().Add(-1 * time.Minute).UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("old"), finalizedEnd)
		clipEnd := finalizedEnd.Add(30 * time.Second)
		seedHLSSegments(t, spritesDir, []media.HLSSegment{
			{
				ID:          "seg-g1-000000",
				Generation:  "g1",
				InitFile:    "init-g1.mp4",
				MediaFile:   "seg-g1-000000.m4s",
				StartTime:   finalizedEnd.Add(-10 * time.Second),
				DurationSec: 40.0, // covers through clipEnd
			},
		})

		var finalProg map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-hls-ok/claim":
				_ = json.NewEncoder(w).Encode(clipClaimResponse{
					ClipID:    "clip-hls-ok",
					StartTime: finalizedEnd.Add(-5 * time.Second),
					EndTime:   clipEnd,
				})
			case "/daemon/v1/clips/clip-hls-ok/progress":
				_ = json.NewDecoder(r.Body).Decode(&finalProg)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		obsMock.splitErr = errors.New("split disabled")
		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			HTTPClient: srv.Client(),
		}, obsMock, dvr, nil)

		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-hls-ok"})

		if finalProg["status"] != "ready" {
			t.Fatalf("status = %v, want ready (progress=%+v)", finalProg["status"], finalProg)
		}
		gotClip, err := os.ReadFile(filepath.Join(clipsDir, "clip-hls-ok.mp4"))
		if err != nil || !bytes.Equal(gotClip, payload) {
			t.Fatalf("expected HLS-extracted clip payload, err=%v len=%d", err, len(gotClip))
		}
	})
}

func TestReportProgressWithRetry(t *testing.T) {
	t.Run("clip_retries_transient_502_503_then_succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/daemon/v1/clips/c1/progress" {
				http.NotFound(w, r)
				return
			}
			n := attempts.Add(1)
			switch n {
			case 1:
				w.WriteHeader(http.StatusBadGateway)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			HTTPClient: srv.Client(),
		}, nil, nil, nil)
		d.progressRetryBase = time.Millisecond

		err := d.reportClipProgressWithRetry(context.Background(), "c1", map[string]any{
			"status": cloudstore.ClipStatusReady,
		})
		if err != nil {
			t.Fatalf("expected success after retries, got %v", err)
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("job_retries_transient_502_503_429_then_succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/daemon/v1/jobs/j1/progress" {
				http.NotFound(w, r)
				return
			}
			switch attempts.Add(1) {
			case 1:
				w.WriteHeader(http.StatusBadGateway)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 3:
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			HTTPClient: srv.Client(),
		}, nil, nil, nil)
		d.progressRetryBase = time.Millisecond

		err := d.reportJobProgressWithRetry(context.Background(), "j1", map[string]any{
			"status": cloudstore.JobStatusDone,
		})
		if err != nil {
			t.Fatalf("expected success after retries, got %v", err)
		}
		if got := attempts.Load(); got != 4 {
			t.Fatalf("attempts = %d, want 4", got)
		}
	})

	t.Run("stops_immediately_on_non_retryable_4xx", func(t *testing.T) {
		for _, code := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict} {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(code)
			}))
			d := New(Config{
				ServerURL:  srv.URL,
				CabToken:   "tok",
				HTTPClient: srv.Client(),
			}, nil, nil, nil)
			d.progressRetryBase = time.Millisecond

			err := d.reportClipProgressWithRetry(context.Background(), "c1", map[string]any{
				"status": cloudstore.ClipStatusReady,
			})
			srv.Close()
			if err == nil {
				t.Fatalf("status %d: expected error", code)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("status %d: attempts = %d, want 1 (no retries on 4xx)", code, got)
			}
		}
	})

	t.Run("retries_exhaust_after_5_retries_and_honors_cancel", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			HTTPClient: srv.Client(),
		}, nil, nil, nil)
		d.progressRetryBase = time.Millisecond

		err := d.reportJobProgressWithRetry(context.Background(), "j1", map[string]any{
			"status": cloudstore.JobStatusFailed,
		})
		if err == nil {
			t.Fatal("expected error when all retries fail")
		}
		if got := attempts.Load(); got != maxProgressReportRetries+1 {
			t.Fatalf("attempts = %d, want %d (1 initial + %d retries)", got, maxProgressReportRetries+1, maxProgressReportRetries)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		attempts.Store(0)
		err = d.reportClipProgressWithRetry(ctx, "c1", map[string]any{
			"status": cloudstore.ClipStatusReady,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if attempts.Load() != 0 {
			t.Fatalf("expected 0 attempts on canceled context, got %d", attempts.Load())
		}
	})
}

func TestRecoverInflightWork(t *testing.T) {
	t.Run("requeues_clips_and_fails_jobs_then_clears_file", func(t *testing.T) {
		dataDir := t.TempDir()
		var (
			mu          sync.Mutex
			clipReports = map[string]map[string]any{}
			jobReports  = map[string]map[string]any{}
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode %s: %v", r.URL.Path, err)
			}
			mu.Lock()
			defer mu.Unlock()
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-a/progress":
				clipReports["clip-a"] = body
				w.WriteHeader(http.StatusOK)
			case "/daemon/v1/clips/clip-gone/progress":
				// 404 should still remove from inflight-work.json
				w.WriteHeader(http.StatusNotFound)
			case "/daemon/v1/jobs/job-a/progress":
				jobReports["job-a"] = body
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			DataDir:    dataDir,
			HTTPClient: srv.Client(),
		}, nil, nil, nil)
		d.progressRetryBase = time.Millisecond

		d.recordInflightClip("clip-a")
		d.recordInflightClip("clip-gone")
		d.recordInflightJob("job-a")

		d.recoverInflightWork(context.Background())

		mu.Lock()
		defer mu.Unlock()
		cr := clipReports["clip-a"]
		if cr["status"] != string(cloudstore.ClipStatusQueued) {
			t.Fatalf("clip-a recovery report = %+v, want status=queued", cr)
		}
		jr := jobReports["job-a"]
		if jr["status"] != string(cloudstore.JobStatusFailed) || jr["error_code"] != "daemon_restarted" {
			t.Fatalf("job-a recovery report = %+v, want failed/daemon_restarted", jr)
		}
		if _, err := os.Stat(filepath.Join(dataDir, inflightWorkFilename)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed once all items recovered, stat err=%v", inflightWorkFilename, err)
		}
	})

	t.Run("retains_id_when_retries_exhaust_on_503", func(t *testing.T) {
		dataDir := t.TempDir()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		d := New(Config{
			ServerURL:  srv.URL,
			CabToken:   "tok",
			DataDir:    dataDir,
			HTTPClient: srv.Client(),
		}, nil, nil, nil)
		d.progressRetryBase = time.Millisecond

		d.recordInflightClip("clip-stuck")
		d.recoverInflightWork(context.Background())

		raw, err := os.ReadFile(filepath.Join(dataDir, inflightWorkFilename))
		if err != nil {
			t.Fatalf("expected inflight file retained after 503s: %v", err)
		}
		var state inflightWorkState
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatalf("unmarshal inflight state: %v", err)
		}
		if len(state.Clips) != 1 || state.Clips[0] != "clip-stuck" {
			t.Fatalf("state = %+v, want clips=[clip-stuck]", state)
		}
	})
}

func TestHLSSegmentsCoverRange(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	seg := func(startOffsetSec, durSec float64) media.HLSSegment {
		return media.HLSSegment{
			StartTime:   t0.Add(time.Duration(startOffsetSec * float64(time.Second))),
			DurationSec: durSec,
		}
	}

	cases := []struct {
		name string
		segs []media.HLSSegment
		from time.Time
		to   time.Time
		tol  time.Duration
		want bool
	}{
		{
			name: "contiguous_unsorted",
			segs: []media.HLSSegment{seg(8, 4), seg(0, 4), seg(4, 4)},
			from: t0,
			to:   t0.Add(12 * time.Second),
			tol:  2 * time.Second,
			want: true,
		},
		{
			name: "within_start_and_end_tolerance",
			segs: []media.HLSSegment{seg(2, 4), seg(6, 4)},
			from: t0,
			to:   t0.Add(12 * time.Second),
			tol:  2 * time.Second,
			want: true,
		},
		{
			name: "missing_start",
			segs: []media.HLSSegment{seg(5, 4), seg(9, 4)},
			from: t0,
			to:   t0.Add(12 * time.Second),
			tol:  2 * time.Second,
			want: false,
		},
		{
			name: "missing_end",
			segs: []media.HLSSegment{seg(0, 4), seg(4, 4)},
			from: t0,
			to:   t0.Add(12 * time.Second),
			tol:  2 * time.Second,
			want: false,
		},
		{
			name: "internal_gap_1_5s_allowed",
			segs: []media.HLSSegment{seg(0, 4), {ID: "s5_5", Generation: "g1", StartTime: t0.Add(5500 * time.Millisecond), DurationSec: 4}},
			from: t0,
			to:   t0.Add(9500 * time.Millisecond),
			tol:  2 * time.Second,
			want: true,
		},
		{
			name: "internal_gap_over_1_5s_rejected",
			segs: []media.HLSSegment{seg(0, 4), {ID: "s5_6", Generation: "g1", StartTime: t0.Add(5600 * time.Millisecond), DurationSec: 4}},
			from: t0,
			to:   t0.Add(9600 * time.Millisecond),
			tol:  2 * time.Second,
			want: false,
		},
		{
			name: "nested_overlapping_segment_no_false_gap",
			segs: []media.HLSSegment{seg(0, 20), seg(4, 4), seg(20, 4)},
			from: t0,
			to:   t0.Add(24 * time.Second),
			tol:  2 * time.Second,
			want: true,
		},
		{
			name: "empty_segments",
			segs: nil,
			from: t0,
			to:   t0.Add(10 * time.Second),
			tol:  2 * time.Second,
			want: false,
		},
		{
			name: "inverted_range",
			segs: []media.HLSSegment{seg(0, 10)},
			from: t0.Add(10 * time.Second),
			to:   t0,
			tol:  2 * time.Second,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hlsSegmentsCoverRange(tc.segs, tc.from, tc.to, tc.tol); got != tc.want {
				t.Fatalf("hlsSegmentsCoverRange() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestValidateClipDuration(t *testing.T) {
	if err := validateClipDuration(1.0, 4.0); err != nil {
		t.Fatalf("short clip (<5s) should be skipped, got %v", err)
	}
	if err := validateClipDuration(97.5, 100.0); err != nil {
		t.Fatalf("within -3s should pass, got %v", err)
	}
	if err := validateClipDuration(96.9, 100.0); err == nil {
		t.Fatal("more than 3s short must fail")
	}
	if err := validateClipDuration(109.5, 100.0); err != nil {
		t.Fatalf("within +10s should pass, got %v", err)
	}
	if err := validateClipDuration(110.5, 100.0); err == nil {
		t.Fatal("more than 10s long must fail")
	}
}

func TestEnsureFinalizedForClipIgnoresReplayAndSplitsOnce(t *testing.T) {
	dvr, dvrDir, _, _ := newTestDVR(t, "")
	now := time.Now().UTC().Truncate(time.Second)
	// Finalized c1 covers [now-10m, now-5m]; Replay covers [now-15m, now-1m] (must be ignored).
	writeFakeChunk(t, dvrDir, "2026-12-29_16-20-00.mkv", []byte("c1"), now.Add(-5*time.Minute))
	writeFakeChunk(t, dvrDir, "Replay 2026-12-29 16-24-00.mkv", []byte("replay"), now.Add(-1*time.Minute))
	active := writeFakeChunk(t, dvrDir, "2026-12-29_16-25-00.mkv", []byte("active"), now)

	fakeOBS := newFakeOBS(obs.Status{
		Connected:         true,
		RecordingActive:   true,
		CurrentRecordPath: active,
	})
	d := New(Config{
		ServerURL: "http://example.invalid",
		CabToken:  "tok",
	}, fakeOBS, dvr, nil)
	d.splitSupported = true

	// Clip ends at now-2m (after c1, before Replay's mtime): must trigger exactly 1 split.
	_, _ = d.ensureFinalizedForClip(context.Background(), "clip-1", now.Add(-4*time.Minute), now.Add(-2*time.Minute), active, true)
	fakeOBS.mu.Lock()
	splits := fakeOBS.splitCalls
	fakeOBS.mu.Unlock()
	if splits != 1 {
		t.Fatalf("splitCalls = %d, want 1", splits)
	}
}

func TestForceTimelineSyncPreservedDuringInflightPOST(t *testing.T) {
	var d *Daemon
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/daemon/v1/dvr/timeline" {
			if r.Header.Get("X-Cab-Time") == "" {
				t.Errorf("missing X-Cab-Time header")
			}
			// Simulate a new settle sync being requested while this POST is in flight.
			d.mu.Lock()
			d.forceTimelineSync = true
			d.forceTimelineGen++
			d.mu.Unlock()
			close(entered)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	d = New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, nil, nil, nil)
	d.forceTimelineSync = true
	d.forceTimelineGen = 1

	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	chunks := []timelineChunkPayload{{
		ID: "c1", Filename: "2026-12-29_12-00-00.mkv", StartTime: t0, EndTime: t0.Add(time.Minute), DurationSec: 60,
	}}
	if err := d.postDVRTimeline(context.Background(), chunks, nil, 0, 0, 1); err != nil {
		t.Fatalf("postDVRTimeline: %v", err)
	}
	<-entered
	d.mu.Lock()
	stillForced := d.forceTimelineSync
	d.mu.Unlock()
	if !stillForced {
		t.Fatal("forceTimelineSync was cleared despite being re-raised during in-flight POST")
	}
}

func TestPostDVRTimelineSkipsUnchangedRetriesOnErrorAndResendsAfterBackstop(t *testing.T) {
	var (
		posts    atomic.Int32
		failNext atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/dvr/timeline" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		posts.Add(1)
		if failNext.Swap(false) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, nil, nil, nil)
	d.timelineResendBackstop = 50 * time.Millisecond

	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	chunks := []timelineChunkPayload{{
		ID: "c1", Filename: "c1.mkv", StartTime: t0, EndTime: t0.Add(time.Minute), DurationSec: 60,
	}}

	// Failure does not cache hash; next identical call retries.
	failNext.Store(true)
	if err := d.postDVRTimeline(context.Background(), chunks, nil, 0, 0, 1); err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	if err := d.postDVRTimeline(context.Background(), chunks, nil, 0, 0, 1); err != nil {
		t.Fatalf("retry postDVRTimeline: %v", err)
	}
	if got := posts.Load(); got != 2 {
		t.Fatalf("posts after failure+retry = %d, want 2", got)
	}

	// Identical payload within backstop is skipped.
	if err := d.postDVRTimeline(context.Background(), chunks, nil, 0, 0, 1); err != nil {
		t.Fatalf("unchanged postDVRTimeline: %v", err)
	}
	if got := posts.Load(); got != 2 {
		t.Fatalf("unchanged payload should skip POST, got %d", got)
	}

	// Changed payload sends immediately.
	chunks2 := append(chunks, timelineChunkPayload{
		ID: "c2", Filename: "c2.mkv", StartTime: t0.Add(time.Minute), EndTime: t0.Add(2 * time.Minute), DurationSec: 60,
	})
	if err := d.postDVRTimeline(context.Background(), chunks2, nil, 0, 0, 1); err != nil {
		t.Fatalf("changed postDVRTimeline: %v", err)
	}
	if got := posts.Load(); got != 3 {
		t.Fatalf("changed payload should POST immediately, got %d", got)
	}

	// Exceeding backstop resends unchanged payload.
	time.Sleep(65 * time.Millisecond)
	if err := d.postDVRTimeline(context.Background(), chunks2, nil, 0, 0, 1); err != nil {
		t.Fatalf("backstop postDVRTimeline: %v", err)
	}
	if got := posts.Load(); got != 4 {
		t.Fatalf("backstop expiry should resend POST, got %d", got)
	}
}

func TestExecuteClipRejectsOverFourHours(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	clip := cloudstore.Clip{
		ID:        "clip-too-long",
		StartTime: t0,
		EndTime:   t0.Add(cloudstore.MaxClipDuration + time.Second),
		Title:     "Too Long",
	}
	var gotStatus, gotErr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/clips/clip-too-long/claim":
			_ = json.NewEncoder(w).Encode(clip)
		case "/daemon/v1/clips/clip-too-long/progress":
			var body struct {
				Status       string `json:"status"`
				ErrorMessage string `json:"error_message"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotStatus = body.Status
			gotErr = body.ErrorMessage
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dvr, _, _, _ := newTestDVR(t, "")
	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, nil, dvr, nil)
	d.executeClip(context.Background(), clip)
	if gotStatus != string(cloudstore.ClipStatusFailed) || !strings.Contains(gotErr, "4-hour") {
		t.Fatalf("executeClip over 4h = (status=%q err=%q)", gotStatus, gotErr)
	}
}

type liveSplitOBS struct {
	mu         sync.Mutex
	status     obs.Status
	dvrDir     string
	newChunkAt time.Time
	splitCalls int
	onSplit    func()
}

func (o *liveSplitOBS) Status() obs.Status {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.status
}

func (o *liveSplitOBS) StartRecord(_ context.Context) error { return nil }

func (o *liveSplitOBS) SplitRecordFile(_ context.Context) (string, error) {
	o.mu.Lock()
	o.splitCalls++
	prev := o.status.CurrentRecordPath
	next := filepath.Join(o.dvrDir, "2026-12-22 10-05-00.mkv")
	_ = os.WriteFile(next, []byte("active"), 0o644)
	_ = os.Chtimes(next, o.newChunkAt.Add(10*time.Second), o.newChunkAt.Add(10*time.Second))
	if prev != "" {
		_ = os.Chtimes(prev, o.newChunkAt, o.newChunkAt)
	}
	o.status.CurrentRecordPath = next
	cb := o.onSplit
	o.mu.Unlock()
	if cb != nil {
		cb()
	}
	time.Sleep(50 * time.Millisecond)
	return prev, nil
}

func TestConcurrentLiveEdgeClipsSplitOnce(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16)
	fakeFFmpeg := writeFakeFFmpeg(t, payload)
	dvr, dvrDir, clipsDir, _ := newTestDVR(t, fakeFFmpeg)

	finalizedEnd := time.Now().Add(-2 * time.Minute).UTC().Truncate(time.Second)
	writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("old"), finalizedEnd)
	activeName := "2026-12-22 10-02-00.mkv"
	activePath := filepath.Join(dvrDir, activeName)
	clipEnd := finalizedEnd.Add(30 * time.Second)
	if err := os.WriteFile(activePath, []byte("active"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(activePath, clipEnd, clipEnd)

	var progMu sync.Mutex
	prog := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/clips/clip-a/claim":
			_ = json.NewEncoder(w).Encode(clipClaimResponse{ClipID: "clip-a", StartTime: finalizedEnd.Add(-10 * time.Second), EndTime: clipEnd})
		case "/daemon/v1/clips/clip-b/claim":
			_ = json.NewEncoder(w).Encode(clipClaimResponse{ClipID: "clip-b", StartTime: finalizedEnd.Add(-10 * time.Second), EndTime: clipEnd})
		case "/daemon/v1/clips/clip-a/progress", "/daemon/v1/clips/clip-b/progress":
			var body struct {
				Status string `json:"status"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/daemon/v1/clips/"), "/progress")
			progMu.Lock()
			prog[id] = body.Status
			progMu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	obsMock := &liveSplitOBS{
		status: obs.Status{
			Connected:         true,
			RecordingActive:   true,
			ProfileChecked:    true,
			SplitConfigOK:     true,
			CurrentRecordPath: activePath,
		},
		dvrDir:     dvrDir,
		newChunkAt: clipEnd,
	}
	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, obsMock, dvr, nil)
	obsMock.onSplit = d.NotifyRecordChunkClosed

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-a"})
	}()
	go func() {
		defer wg.Done()
		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-b"})
	}()
	wg.Wait()

	obsMock.mu.Lock()
	calls := obsMock.splitCalls
	obsMock.mu.Unlock()
	if calls != 1 {
		t.Fatalf("SplitRecordFile called %d times, want 1", calls)
	}
	for _, id := range []string{"clip-a", "clip-b"} {
		if got := prog[id]; got != string(cloudstore.ClipStatusReady) {
			t.Fatalf("%s status = %q, want ready", id, got)
		}
		if _, err := os.Stat(filepath.Join(clipsDir, id+".mp4")); err != nil {
			t.Fatalf("expected %s.mp4 ready: %v", id, err)
		}
	}
}

func TestSplitTimeoutWithVerifiedProfileDoesNotDisableSplitting(t *testing.T) {
	obsMock := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: true,
		ProfileChecked:  true,
		SplitConfigOK:   true,
	})
	obsMock.splitErr = fmt.Errorf("timed out waiting for OBS RecordFileChanged: %w", context.DeadlineExceeded)
	d := New(Config{ServerURL: "https://example.invalid", CabToken: "tok"}, obsMock, nil, nil)

	if _, err := d.splitActiveChunk(context.Background()); err == nil {
		t.Fatal("expected splitActiveChunk to return timeout error")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.splitSupported || d.recordingError != "" {
		t.Fatalf("expected splitSupported=true and empty recordingError on verified profile timeout, got splitSupported=%v err=%q", d.splitSupported, d.recordingError)
	}
}

func TestNotifyRecordChunkClosedResetsSplitTimerAndClearsError(t *testing.T) {
	obsMock := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: true,
	})
	d := New(Config{
		ServerURL:        "https://example.invalid",
		CabToken:         "tok",
		DVRChunkInterval: 5 * time.Minute,
	}, obsMock, nil, nil)

	old := time.Now().Add(-6 * time.Minute)
	d.mu.Lock()
	d.wasRecording = true
	d.lastSplitAt = old
	d.splitSupported = false
	d.recordingError = splitUnsupportedErrMsg
	d.mu.Unlock()

	d.NotifyRecordChunkClosed()

	d.mu.Lock()
	if !d.splitSupported || d.recordingError != "" || !d.lastSplitAt.After(old) {
		d.mu.Unlock()
		t.Fatalf("expected NotifyRecordChunkClosed while recording to clear error and bump lastSplitAt, got splitSupported=%v err=%q lastSplitAt=%v", d.splitSupported, d.recordingError, d.lastSplitAt)
	}
	d.mu.Unlock()

	d.checkAutoSplit(context.Background())
	if obsMock.SplitCalls() != 0 {
		t.Fatalf("checkAutoSplit should not double-split right after rollover, got %d calls", obsMock.SplitCalls())
	}

	// While not recording, NotifyRecordChunkClosed must not clear error or touch lastSplitAt.
	obsMock.SetStatus(obs.Status{Connected: true, RecordingActive: false})
	d.mu.Lock()
	d.lastSplitAt = old
	d.splitSupported = false
	d.recordingError = splitUnsupportedErrMsg
	d.mu.Unlock()

	d.NotifyRecordChunkClosed()

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.splitSupported || d.recordingError != splitUnsupportedErrMsg || !d.lastSplitAt.Equal(old) {
		t.Fatalf("expected NotifyRecordChunkClosed when stopped to leave split state alone, got splitSupported=%v err=%q lastSplitAt=%v", d.splitSupported, d.recordingError, d.lastSplitAt)
	}
}

func TestSongPreviewSavedAndUpgradedOnScoreAndWakesHeartbeat(t *testing.T) {
	dvr, _, _, spritesDir := newTestDVR(t, "")
	var timelineCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/dvr/timeline" {
			http.NotFound(w, r)
			return
		}
		timelineCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "has_pending_work": true})
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:  srv.URL,
		CabToken:   "tok",
		HTTPClient: srv.Client(),
	}, nil, dvr, nil)

	// Record a finished song without a score, save a ScreenResult preview, then upgrade with score.
	t0 := time.Now().UTC().Truncate(time.Second)
	d.annotations.RecordScreen(t0, gamedetect.ScreenStage)
	d.annotations.RecordScreen(t0.Add(2*time.Second), gamedetect.ScreenStage)
	d.annotations.RecordScreen(t0.Add(10*time.Second), gamedetect.ScreenStage)
	d.annotations.RecordScreen(t0.Add(15*time.Second), gamedetect.ScreenResult)
	start, end, _, _, ok := d.annotations.LatestSongSummary()
	if !ok {
		t.Fatal("expected LatestSongSummary ok=true")
	}

	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	d.maybeSaveSongPreview(gamedetect.ScreenResult, img)
	d.gameReads.Wait()
	previewPath := filepath.Join(spritesDir, media.SongPreviewFilename(start))
	info1, err := os.Stat(previewPath)
	if err != nil || info1.Size() == 0 {
		t.Fatalf("expected preview jpeg written at %s, err=%v", previewPath, err)
	}

	// Score arrives -> upgrades preview jpeg.
	d.annotations.RecordFrame(t0.Add(16*time.Second), gamedetect.DetectionResult{
		IsStageResult: true,
		Song: &gamedetect.DetectedSongResult{
			Title:   "Gargoyle",
			Players: []gamedetect.DetectedSongPlayer{{Side: 1, Chart: "S21", Score: 950000}},
		},
	})
	img2 := image.NewRGBA(image.Rect(0, 0, 640, 360))
	d.maybeSaveSongPreview(gamedetect.ScreenResult, img2)
	d.gameReads.Wait()
	info2, err := os.Stat(previewPath)
	if err != nil || info2.Size() == 0 {
		t.Fatalf("expected upgraded preview jpeg at %s, err=%v", previewPath, err)
	}

	// markSongActivity uses 2s songDetectSyncCooldown and schedules settle sync wakeups.
	d.markSongActivity(end)
	d.mu.Lock()
	d.lastAnnotationSync = end.Add(-3 * time.Second)
	d.mu.Unlock()
	d.flushAnnotationsIfDue(end)
	select {
	case <-d.syncTrigger:
	default:
		t.Fatal("expected song sync trigger after 2s cooldown")
	}

	// Settle sync forces posting even when payload hash is unchanged.
	if err := d.postDVRTimeline(context.Background(), nil, nil, 0, 0, 1); err != nil {
		t.Fatalf("first postDVRTimeline: %v", err)
	}
	select {
	case <-d.heartbeatWake:
	default:
		t.Fatal("expected has_pending_work=true to wake heartbeat")
	}
	d.flushAnnotationsIfDue(end.Add(fastSongSettleSyncOffset + time.Second))
	select {
	case <-d.syncTrigger:
	default:
		t.Fatal("expected fast settle sync trigger")
	}
	if err := d.postDVRTimeline(context.Background(), nil, nil, 0, 0, 1); err != nil {
		t.Fatalf("forced postDVRTimeline: %v", err)
	}
	if got := timelineCalls.Load(); got != 2 {
		t.Fatalf("expected forced settle sync to post unchanged payload, got %d posts", got)
	}
}
