package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/demo"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

// The demo answers API calls in the browser. These golden files let its tests check those answers
// against the real server: contract.json holds the shape of every real response, and state.json a
// sample of GET /demo/state. After an intended API change run:
//
//	go test ./internal/cloudserver -run TestDemo -update-demo
//
// and then update web/src/demo until "pnpm --dir web test" passes.
var updateDemo = flag.Bool("update-demo", false, "rewrite the demo golden files")

const demoGoldenDir = "../../web/src/demo/testdata"

func checkDemoGolden(t *testing.T, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join(demoGoldenDir, name)
	if *updateDemo {
		if err := os.MkdirAll(demoGoldenDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))) {
		t.Errorf("%s is out of date. If the API change is intended, run: go test ./internal/cloudserver -run TestDemo -update-demo\nThen make the demo in web/src/demo match (pnpm --dir web test).", path)
	}
}

func writeDemoBundle(t *testing.T) *demo.Bundle {
	t.Helper()
	dir := t.TempDir()
	m := demo.Manifest{
		Version: demo.ManifestVersion, ViewerTag: "NOVA#7410", GameType: "piu_phoenix_2", DetectionFile: "detection.json",
		Songs: []demo.Song{
			{
				StartMs: 10_000, EndMs: 100_000, TailSec: 5, Title: "Gargoyle",
				Players: []cloudstore.DVRSongPlayer{
					{RawTag: "NOVA#7410", Side: 1, Chart: "S21", Score: 946_000, Result: "passed", Plate: "ROUGH"},
					{RawTag: "RIVAL#1234", Side: 2, Chart: "S18", Score: 512_000, Result: "failed"},
				},
				Clip: &demo.Clip{VideoFile: "song-0.mp4", ThumbnailFile: "song-0.jpg", StartMs: 10_000, EndMs: 100_000, SizeBytes: 1234},
			},
			{StartMs: 130_000, EndMs: 150_000, Outcome: "ended_early", Title: "Winter"},
		},
		Annotations: []demo.Annotation{
			{StartMs: 5_000, EndMs: 150_000, Side: 1, RawTags: []string{"NOVA#7410"}},
			{StartMs: 5_000, EndMs: 100_000, Side: 2, RawTags: []string{"RIVAL#1234"}},
		},
	}
	names := []string{"detection.json", "song-0.mp4", "song-0.jpg"}
	for _, gen := range []string{"a", "b"} {
		ch := demo.Chunk{
			ID: "chunk-" + gen, Filename: gen + ".mkv", SizeBytes: 1_000_000, Generation: gen,
			SegmentsMs: slices.Repeat([]int{4000}, 30),
			SpriteFile: "sprite-" + gen + ".jpg", SpriteCols: 10, SpriteRows: 3, SpriteTileW: 240, SpriteTileH: 136,
			SpriteIntervalSec: 5, SpriteFrames: 24,
			WaveformPeaks: bytes.Repeat([]byte{128}, 24), WaveformIntervalMs: 5000,
		}
		names = append(names, demo.InitFile(gen), ch.SpriteFile)
		for i := range ch.SegmentsMs {
			names = append(names, demo.SegmentFile(gen, i))
		}
		m.Chunks = append(m.Chunks, ch)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data of "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, demo.ManifestName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := demo.Load(dir, "testrev")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDemoStateGolden(t *testing.T) {
	checkDemoGolden(t, "state.json", demoState(writeDemoBundle(t), time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), "v0.0.0-test"))
}

// failingStore panics on any use, to prove that the demo never touches stored data.
type failingStore struct{ cloudstore.Store }

func TestDemoRoutes(t *testing.T) {
	srv := New(failingStore{}, nil, Config{PublicBaseURL: "http://cloud.local", ServerVersion: "v1"})
	get := func(path string, header ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if len(header) == 2 {
			req.Header.Set(header[0], header[1])
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	if w := get("/demo/state"); w.Code != http.StatusNotFound {
		t.Fatalf("state while off = %d, want 404", w.Code)
	}
	if w := get("/"); strings.Contains(w.Body.String(), `"demo_available":true`) {
		t.Fatal("the homepage offers a demo that is off")
	}
	srv.EnableDemo(writeDemoBundle(t))
	if w := get("/"); !strings.Contains(w.Body.String(), `"demo_available":true`) {
		t.Fatal("the homepage does not offer the demo")
	}

	for path, mode := range map[string]string{"/a/demo": "player", "/arcade/demo": "player", "/admin/demo": "admin"} {
		w := get(path)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"demo":true`) || !strings.Contains(w.Body.String(), `"mode":"`+mode+`"`) {
			t.Errorf("%s = %d %s", path, w.Code, w.Body.String())
		}
	}
	for path, want := range map[string]string{"/a/test": "/a/demo", "/admin/test": "/admin/demo"} {
		if w := get(path); w.Code != http.StatusFound || w.Header().Get("Location") != want {
			t.Errorf("%s = %d %q, want a redirect to %s", path, w.Code, w.Header().Get("Location"), want)
		}
	}
	for _, slug := range []string{"demo", "test"} {
		if w := get("/api/directory/" + slug); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"slug":"demo"`) {
			t.Errorf("directory %s = %d %s", slug, w.Code, w.Body.String())
		}
	}

	var state struct {
		Feeds map[string]demoFeedView `json:"feeds"`
	}
	if err := json.Unmarshal(get("/demo/state").Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	for feed, v := range state.Feeds {
		w := get(v.HLSPlaylistURL)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "#EXTM3U") {
			t.Fatalf("feed %s playlist = %d", feed, w.Code)
		}
		files := 0
		for line := range strings.Lines(w.Body.String()) {
			line = strings.TrimSpace(line)
			if uri, ok := strings.CutPrefix(line, `#EXT-X-MAP:URI="`); ok {
				line = strings.TrimSuffix(uri, `"`)
			} else if strings.HasPrefix(line, "#") {
				continue
			}
			files++
			if f := get("/demo/hls/" + feed + "/" + line); f.Code != http.StatusOK {
				t.Fatalf("feed %s file %s = %d", feed, line, f.Code)
			}
		}
		if files < 100 {
			t.Fatalf("feed %s playlist lists %d files", feed, files)
		}
		if w := get(v.Chunks[0].SpriteURL); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("feed %s sprite = %d %s", feed, w.Code, w.Header().Get("Content-Type"))
		}
	}
	if w := get("/demo/files/song-0.mp4", "Range", "bytes=0-3"); w.Code != http.StatusPartialContent || w.Body.String() != "data" {
		t.Fatalf("clip range = %d %q", w.Code, w.Body.String())
	}
	for _, path := range []string{"/demo/files/manifest.json", "/demo/files/..%2Fmanifest.json", "/demo/hls/3/playlist.m3u8"} {
		if w := get(path); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, w.Code)
		}
	}
}

func TestDemoSlugsCannotBeClaimed(t *testing.T) {
	for _, slug := range []string{"demo", "Test "} {
		if _, err := validateNewSlug(slug); err == nil {
			t.Errorf("validateNewSlug(%q) succeeded", slug)
		}
		if _, err := cloudstore.ValidateSlug(slug); err != nil {
			t.Errorf("an existing arcade named %q can no longer be saved: %v", slug, err)
		}
	}
}

// jsonShape replaces values with their types. Keys that some items of a list lack end in "?".
func jsonShape(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = jsonShape(item)
		}
		return out
	case []any:
		if len(v) == 0 {
			return []any{}
		}
		merged := jsonShape(v[0])
		for _, item := range v[1:] {
			merged = mergeShapes(merged, jsonShape(item))
		}
		return []any{merged}
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	default:
		return "null"
	}
}

func mergeShapes(a, b any) any {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		out := map[string]any{}
		for k, av := range am {
			base := strings.TrimSuffix(k, "?")
			if bv, ok := bm[base]; ok {
				out[k] = mergeShapes(av, bv)
			} else if bv, ok := bm[base+"?"]; ok {
				out[base+"?"] = mergeShapes(av, bv)
			} else {
				out[base+"?"] = av
			}
		}
		for k, bv := range bm {
			base := strings.TrimSuffix(k, "?")
			if _, ok := out[base]; ok {
				continue
			}
			if _, ok := out[base+"?"]; !ok {
				out[base+"?"] = bv
			}
		}
		return out
	}
	al, aok := a.([]any)
	bl, bok := b.([]any)
	if aok && bok {
		switch {
		case len(al) == 0:
			return bl
		case len(bl) == 0:
			return al
		}
		return []any{mergeShapes(al[0], bl[0])}
	}
	if fmt.Sprint(a) != fmt.Sprint(b) {
		return "mixed"
	}
	return a
}

func TestDemoContractGolden(t *testing.T) {
	diag, err := OpenDiagnostics(DiagnosticsConfig{Dir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(diag.Close)
	h := newAdminTestHarness(t, func(cfg *Config) { cfg.Diagnostics = diag })
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	const slug, game, sub = "club-arcade", "piu_phoenix_2", "sub-player-a"
	must(h.store.CreateArcade(ctx, cloudstore.Arcade{Slug: slug, Name: "Club", OwnerSub: "sub-operator", AdminSubs: []string{"sub-coadmin"}, Timezone: "UTC", TitlePrefix: "Club", CreatedAt: now, UpdatedAt: now}))
	for _, c := range []cloudstore.Cab{
		{
			ID: "full-cab", Name: "Full", GameType: game, OBSCaptureSource: "Game", OBSSources: []string{"Game"}, AutoSaveDisabled: true, LowBitratePreview: true,
			OBSConnected: true, RecordingActive: true, SplitSupported: true, RecordingError: "disk full", OBSVersion: "31", DaemonVersion: "v1", LastSeenAt: now,
			DaemonTokenHash: crypto.HashToken("demo-contract-token"),
		},
		{ID: "bare-cab", Name: "Bare", DaemonTokenHash: "hash-bare-cab"},
	} {
		c.ArcadeSlug, c.CreatedAt, c.UpdatedAt = slug, now, now
		must(h.store.UpsertCab(ctx, c))
	}
	must(h.store.UpdateCabHeartbeat(ctx, "full-cab", cloudstore.CabHeartbeat{
		OBSConnected: true, RecordingActive: true, SplitSupported: true, RecordingError: "disk full", DVRRetentionHours: 6, DVRChunkCount: 2, DVRSpanSec: 60,
		OBSVersion: "31", DaemonVersion: "v1", OBSSources: []string{"Game"}, SeenAt: now,
		Report: &cloudstore.CabReport{
			SplitMinutes: 5, KeepRecording: true, Storage: &cloudstore.CabStorage{},
			OBSChanges:         []cloudstore.OBSChange{{Label: "Recording Format", Current: "mp4", Desired: "mkv"}},
			OBSState:           cloudstore.OBSStateConnected,
			OBSRunning:         true,
			OBSDetail:          "Connected to OBS Studio.",
			OBSRestartRequired: true,
			FFmpegAvailable:    true,
			WingetAvailable:    true,
			EventLog:           true,
		},
	}))
	logDir := t.TempDir()
	must(os.WriteFile(filepath.Join(logDir, "daemon.log"), []byte("time=1 level=INFO msg=\"started\"\ntime=2 level=WARN msg=\"sample\"\n"), 0o644))
	tunnelCtx, cancelTunnel := context.WithCancel(context.Background())
	tc := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: h.server.URL,
		Token:     "demo-contract-token",
		Logger:    slog.New(slog.DiscardHandler),
		Roots: map[string]tunnel.Root{
			tunnel.RootLogs: {
				Dir: func() string { return logDir },
				Resolve: func(name string) string {
					if name == "daemon.log" {
						return "daemon.log"
					}
					return ""
				},
			},
		},
	})
	cloudSrv := h.server.Config.Handler.(*Server)
	cloudSrv.loadLogSettings(ctx)
	go tc.Run(tunnelCtx)
	t.Cleanup(func() {
		cancelTunnel()
		cloudSrv.CloseTunnels()
	})
	for deadline := time.Now().Add(5 * time.Second); !cloudSrv.tunnels.Connected("full-cab"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for full-cab tunnel to connect")
		}
	}
	for _, m := range []string{sub, "sub-coadmin"} {
		must(h.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: slug, UserSub: m, DisplayName: m}))
		setAccess(t, h.store, slug, m, fullAccess)
	}
	must(h.store.SetArcadeProfileGameTag(ctx, slug, sub, game, "NOVA#7410"))
	chunk := cloudstore.DVRChunkMeta{
		ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-2 * time.Minute), EndTime: now.Add(-time.Minute), DurationSec: 60, SizeBytes: 1,
		SpriteFile: "c1.jpg", SpriteRev: "1", Live: true, SpriteCols: 1, SpriteRows: 1, SpriteTileW: 1, SpriteTileH: 1, SpriteIntervalSec: 5, SpriteFrames: 1,
		WaveformPeaks: "AAAA", WaveformIntervalMs: 500,
	}
	bare := cloudstore.DVRChunkMeta{ID: "c0", Filename: "c0.mkv", StartTime: now.Add(-3 * time.Minute), EndTime: chunk.StartTime}
	heard := cloudstore.DVRChunkMeta{ID: "c-heard", Filename: "c-heard.mkv", StartTime: bare.StartTime, EndTime: bare.EndTime, WaveformPeaks: "AAAA", WaveformIntervalMs: 500}
	me := cloudstore.DVRSongPlayer{RawTag: "NOVA#7410", Side: 1, Chart: "S21", Score: 946_000, Result: "passed", Plate: "ROUGH"}
	must(h.store.UpsertCabTimeline(ctx, cloudstore.CabTimeline{
		CabID: "full-cab", ArcadeSlug: slug, UpdatedAt: now, Chunks: []cloudstore.DVRChunkMeta{heard, bare, chunk},
		HLSGenerations: []cloudstore.HLSGeneration{{ID: "g", StartTime: bare.StartTime, DurationsMs: []int{4000}}},
		Annotations: []cloudstore.DVRAnnotation{
			{StartTime: bare.StartTime, EndTime: bare.EndTime, Side: 1, RawTags: []string{"NOVA#7410"}},
			{StartTime: bare.StartTime, EndTime: bare.EndTime, RawTags: []string{"RIVAL#1234"}},
		},
		Songs: []cloudstore.DVRSongAnnotation{
			{StartTime: bare.StartTime, EndTime: bare.EndTime, Title: "Gargoyle", Outcome: "failed", Players: []cloudstore.DVRSongPlayer{me, {Chart: "S1"}}},
			{StartTime: bare.StartTime, EndTime: bare.EndTime, Title: "Winter"},
			{StartTime: bare.StartTime, EndTime: bare.EndTime, Title: "Gargoyle", Outcome: "ended_early"},
		},
	}))
	for _, c := range []cloudstore.Clip{
		{ID: "clip-ready", Status: cloudstore.ClipStatusReady, AutoSaved: true, Result: cloudstore.PlayerPassed},
		{ID: "clip-failed", Status: cloudstore.ClipStatusFailed, ErrorMessage: "ffmpeg failed"},
	} {
		c.ArcadeSlug, c.CabID, c.CabName, c.UserSub, c.Title = slug, "full-cab", "Full", sub, "Title"
		c.StartTime, c.EndTime, c.CreatedAt, c.UpdatedAt, c.ExpiresAt = bare.StartTime, bare.EndTime, now, now, now.Add(time.Hour)
		must(h.store.CreateClip(ctx, c))
	}
	must(h.store.CreateInviteCode(ctx, cloudstore.InviteCode{Code: "CO-AAAA-BBBB", Kind: cloudstore.InviteArcadeCoAdmin, ArcadeSlug: slug, Label: "Friend", CreatedBySub: "sub-operator", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}))

	contract := map[string]any{}
	call := func(cl *http.Client, name, method, path, body string) map[string]any {
		t.Helper()
		req, err := http.NewRequest(method, h.server.URL+path, strings.NewReader(body))
		must(err)
		resp, err := cl.Do(req)
		must(err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		must(err)
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, raw)
		}
		shape := jsonShape(data)
		// Calling again with less data shows which keys are optional.
		if prev, ok := contract[name].(map[string]any); ok {
			if prev["status"] != resp.StatusCode {
				t.Fatalf("%s: %d %s", name, resp.StatusCode, raw)
			}
			shape = mergeShapes(prev["body"], shape)
		}
		contract[name] = map[string]any{"status": resp.StatusCode, "body": shape}
		return data
	}
	arcade := "/api/arcades/" + slug
	cab := arcade + "/cabs/full-cab"
	admin := arcade + "/admin"
	adminCab := admin + "/cabs/full-cab"
	alice, owner, stranger := h.loginAs("player-a"), h.loginAs("operator"), h.loginAs("player-b")

	call(&http.Client{}, "getMe signed out", "GET", arcade+"/me", "")
	call(alice, "getMe", "GET", arcade+"/me", "")
	call(alice, "updateProfile", "PUT", arcade+"/profile", `{"display_name":"Alice"}`)
	call(stranger, "join", "POST", arcade+"/join", `{"display_name":"New"}`)
	call(owner, "getMe as admin", "GET", arcade+"/me", "")
	call(alice, "getTimeline", "GET", cab+"/dvr/timeline", "")
	call(owner, "getTimeline", "GET", arcade+"/cabs/bare-cab/dvr/timeline", "")
	call(alice, "getWaveforms", "GET", cab+"/dvr/waveforms", "")
	call(alice, "splitDVR", "POST", cab+"/dvr/split", "")
	call(alice, "extractClip", "POST", cab+"/clips", fmt.Sprintf(`{"start_time":%q,"end_time":%q,"title":"Mine"}`, bare.StartTime.Format(time.RFC3339), bare.EndTime.Format(time.RFC3339)))
	call(alice, "extractClip", "POST", cab+"/clips", fmt.Sprintf(`{"start_time":%q,"end_time":%q,"title":"Mine","result":"passed"}`, bare.StartTime.Format(time.RFC3339), bare.EndTime.Format(time.RFC3339)))
	call(alice, "uploadClip", "POST", arcade+"/clips/clip-ready/upload", "{}")
	call(alice, "deleteClip", "DELETE", arcade+"/clips/clip-failed", "")
	call(alice, "retryJob", "POST", arcade+"/jobs/none/retry", "")
	call(alice, "setJobArchived", "POST", arcade+"/jobs/none/archive", `{"archived":true}`)
	call(alice, "archiveAllJobs", "POST", arcade+"/jobs/archive-all", "")
	call(alice, "disconnectYouTube", "DELETE", arcade+"/youtube", "")
	call(alice, "updateYouTubeDefaults", "PUT", arcade+"/youtube-defaults", `{"privacy":"private"}`)
	call(alice, "createReport", "POST", arcade+"/reports", `{"problem":"cut_short","clip_id":"clip-ready","note":"Too short"}`)
	call(alice, "createReport", "POST", arcade+"/reports", fmt.Sprintf(`{"problem":"missing_clip","cab_id":"full-cab","time":%q}`, now.Format(time.RFC3339)))

	setAccess(t, h.store, slug, "sub-coadmin", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, RequestedAt: now})
	call(owner, "getAdminOverview", "GET", admin+"/overview", "")
	call(owner, "updateSettings", "PUT", admin+"/settings", `{"name":"Club","timezone":"UTC","title_prefix":"Club"}`)
	call(owner, "createCoAdminInvite", "POST", admin+"/coadmin-invites", `{"label":"Friend"}`)
	call(owner, "createCoAdminInvite", "POST", admin+"/coadmin-invites", "")
	call(owner, "deleteCoAdminInvite", "DELETE", admin+"/coadmin-invites/CO-AAAA-BBBB", "")
	call(owner, "addArcadeAdmin", "POST", admin+"/admins", `{"user_sub":"sub-player-a"}`)
	call(owner, "removeArcadeAdmin", "DELETE", admin+"/admins/sub-player-a", "")
	call(owner, "createCab", "POST", admin+"/cabs", `{"id":"new-cab","name":"New"}`)
	call(owner, "updateCab", "PUT", adminCab, `{"name":"Full"}`)
	call(owner, "updateCab", "PUT", admin+"/cabs/bare-cab", `{"name":"Bare","setup_game_skipped":true}`)
	command := call(owner, "testCabDetection", "POST", adminCab+"/test-detection", "")["command"].(map[string]any)
	id := command["id"].(string)
	call(owner, "getCommand", "GET", arcade+"/commands/"+id, "")
	stored, err := h.store.GetCommand(ctx, id)
	must(err)
	stored.Status, stored.StatusDetail, stored.ResultJSON = cloudstore.CommandDone, "Detected", `{"tags":[]}`
	must(h.store.UpdateCommand(ctx, stored))
	call(owner, "getCommand", "GET", arcade+"/commands/"+id, "")
	call(owner, "restartCab", "POST", adminCab+"/restart", "")
	call(owner, "updateCabStorage", "PUT", adminCab+"/storage", `{"live_retention_hours":6,"clip_retention_days":1,"max_clips_per_user":50}`)
	call(owner, "updateCabRecording", "PUT", adminCab+"/recording", `{"keep_recording":true}`)
	call(owner, "updateCabLogUpload", "PUT", adminCab+"/log-upload", `{"on":true}`)
	call(owner, "sendCabLogs", "POST", adminCab+"/send-logs", "")
	call(owner, "configureOBS", "POST", adminCab+"/configure-obs", "")
	resp, err := http.Post(h.server.URL+"/daemon/v1/pair/start", "application/json", nil)
	must(err)
	var started struct{ Code string }
	must(json.NewDecoder(resp.Body).Decode(&started))
	must(resp.Body.Close())
	call(owner, "pairCab", "POST", adminCab+"/pair", `{"code":"`+started.Code+`"}`)
	call(owner, "launchOBS", "POST", adminCab+"/obs/launch", "")
	call(owner, "restartOBS", "POST", adminCab+"/obs/restart", "")
	call(owner, "installFFmpeg", "POST", adminCab+"/install-ffmpeg", "")
	call(owner, "getCabLogs", "GET", adminCab+"/logs", "")
	call(owner, "setMemberGameTag", "PUT", admin+"/game-tags", `{"user_sub":"sub-player-a","game_type":"piu_phoenix_2","tag":"NOVA#7410"}`)
	call(owner, "updatePlayer", "PUT", admin+"/players/sub-player-a", `{"live_view_level":"full"}`)
	call(owner, "updatePlayer", "PUT", admin+"/players/sub-player-b", `{"status":"approved"}`)
	call(owner, "removePlayer", "DELETE", admin+"/players/sub-player-a", "")
	call(owner, "rotateCabToken", "POST", adminCab+"/rotate-token", "")
	call(owner, "deleteCab", "DELETE", adminCab, "")
	call(owner, "logout", "POST", "/auth/logout", "")
	checkDemoGolden(t, "contract.json", contract)
}
