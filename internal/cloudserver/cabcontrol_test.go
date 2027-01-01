package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

func (e *autoSaveTestEnv) call(t *testing.T, cl *http.Client, method, path string, body any, out any) int {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(method, e.ts.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(path, "/daemon/") {
		req.Header.Set("Authorization", "Bearer "+e.cabToken)
	}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: %d %v", method, path, resp.StatusCode, err)
		}
	}
	return resp.StatusCode
}

func (e *autoSaveTestEnv) heartbeat(t *testing.T, storage *cloudstore.CabStorage) map[string]any {
	t.Helper()
	var reply map[string]any
	hb := cloudstore.CabHeartbeat{OBSConnected: true, RecordingActive: true, DVRRetentionHours: 6, Report: &cloudstore.CabReport{SplitMinutes: 5, KeepRecording: true, Storage: storage}}
	if code := e.call(t, http.DefaultClient, "POST", "/daemon/v1/heartbeat", hb, &reply); code != http.StatusOK {
		t.Fatalf("heartbeat = %d %v", code, reply)
	}
	return reply
}

const testCabAdmin = "/api/arcades/club-piu/admin/cabs/piu-1"

func roomyStorage() *cloudstore.CabStorage {
	const gb = 1 << 30
	return &cloudstore.CabStorage{
		SameDrive: true, RecordingsFreeBytes: 60 * gb, DataFreeBytes: 60 * gb, RecordingsTotalBytes: 500 * gb, DataTotalBytes: 500 * gb,
		RecordingsBytesPerHour: 3 * gb, PreviewBytesPerHour: 3 * gb, ClipBytesPerDay: 2 * gb,
	}
}

func TestCabStorageSettings(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	if hb := e.heartbeat(t, roomyStorage()); hb["live_retention_hours"] != 0.0 || hb["keep_recording"] != nil {
		t.Fatalf("a cab without admin settings must keep its own: %v", hb)
	}
	put := func(cl *http.Client, live, days, clips int) int {
		return e.call(t, cl, "PUT", testCabAdmin+"/storage", map[string]int{"live_retention_hours": live, "clip_retention_days": days, "max_clips_per_user": clips}, nil)
	}
	for _, tc := range []struct{ live, days, clips, want int }{
		{0, 1, 50, 400}, {25, 1, 50, 400}, {6, 31, 50, 400}, {6, 1, 9, 400}, {6, 1, 501, 400},
		{8, 1, 50, 200}, // 48 + 2 GB fits in 60 - 10
		{8, 2, 50, 400},
		{9, 1, 50, 400},
	} {
		if got := put(e.ownerCl, tc.live, tc.days, tc.clips); got != tc.want {
			t.Errorf("save %+v = %d", tc, got)
		}
	}
	if got := put(e.aliceCl, 6, 1, 50); got != http.StatusForbidden {
		t.Errorf("a player saved storage settings: %d", got)
	}
	if hb := e.heartbeat(t, roomyStorage()); hb["live_retention_hours"] != 8.0 {
		t.Fatalf("heartbeat = %v", hb)
	}

	full := roomyStorage()
	full.RecordingsFreeBytes, full.DataFreeBytes = 0, 0
	e.heartbeat(t, full)
	if got := put(e.ownerCl, 7, 1, 50); got != http.StatusOK {
		t.Errorf("a full cab refused a shorter time: %d", got)
	}

	if code := e.call(t, e.ownerCl, "PUT", testCabAdmin+"/recording", map[string]any{"keep_recording": false, "split_minutes": 10}, nil); code != http.StatusOK {
		t.Fatalf("recording = %d", code)
	}
	if hb := e.heartbeat(t, full); hb["keep_recording"] != false || hb["split_minutes"] != 10.0 {
		t.Fatalf("heartbeat = %v", hb)
	}

	if err := e.store.UpdateCabHeartbeat(context.Background(), "piu-1", cloudstore.CabHeartbeat{SeenAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := put(e.ownerCl, 6, 1, 50); got != http.StatusServiceUnavailable {
		t.Errorf("an offline cab accepted settings: %d", got)
	}
	if code := e.call(t, e.ownerCl, "POST", testCabAdmin+"/configure-obs", nil, nil); code != http.StatusServiceUnavailable {
		t.Errorf("an offline cab accepted OBS settings: %d", code)
	}
}

func (e *autoSaveTestEnv) seedClips(t *testing.T, n int, auto bool, prefix string) {
	t.Helper()
	now := time.Now().UTC()
	for i := range n {
		if err := e.store.CreateClip(context.Background(), cloudstore.Clip{
			ID: fmt.Sprintf("%s-%02d", prefix, i), ArcadeSlug: "club-piu", CabID: "piu-1", UserSub: "sub-alice", Title: fmt.Sprintf("%s %d", prefix, i),
			Status: cloudstore.ClipStatusReady, AutoSaved: auto, CreatedAt: now.Add(time.Duration(i-n) * time.Minute), ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *autoSaveTestEnv) clipExists(t *testing.T, id string) bool {
	t.Helper()
	_, err := e.store.GetClip(context.Background(), id)
	return err == nil
}

func TestManualClipAtLimitAsksBeforeReplacing(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	ctx := context.Background()
	if err := e.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: "club-piu", UserSub: "sub-alice", DisplayName: "Alice"}); err != nil {
		t.Fatal(err)
	}
	setAccess(t, e.store, "club-piu", "sub-alice", fullAccess)
	e.seedClips(t, 10, false, "mine")
	e.seedClips(t, 40, true, "auto")
	// The oldest auto-saved clip is being uploaded to YouTube, so the next one gives way.
	if err := e.store.CreateJob(ctx, cloudstore.Job{ID: "j", ArcadeSlug: "club-piu", CabID: "piu-1", ClipID: "auto-00", UserSub: "sub-alice", Status: cloudstore.JobStatusUploading, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	type reply struct {
		Code    string `json:"error_code"`
		Replace struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"replace"`
		Clip cloudstore.Clip `json:"clip"`
	}
	create := func(replace string) (int, reply) {
		var out reply
		now := time.Now().UTC()
		code := e.call(t, e.aliceCl, "POST", "/api/arcades/club-piu/cabs/piu-1/clips", map[string]any{
			"start_time": now.Add(-time.Minute), "end_time": now, "title": "New", "replace_clip_id": replace,
		}, &out)
		return code, out
	}
	for _, replace := range []string{"", "auto-05", "mine-00"} {
		code, out := create(replace)
		if code != http.StatusConflict || out.Code != "clip_limit_replace" || out.Replace.ID != "auto-01" || out.Replace.Title != "auto 1" {
			t.Fatalf("replace %q = %d %+v", replace, code, out)
		}
	}
	if !e.clipExists(t, "auto-01") {
		t.Fatal("a clip was deleted before the player agreed")
	}
	if code, out := create("auto-01"); code != http.StatusAccepted || out.Clip.AutoSaved {
		t.Fatalf("agreed = %d %+v", code, out)
	}
	if e.clipExists(t, "auto-01") || !e.clipExists(t, "auto-00") || !e.clipExists(t, "mine-00") {
		t.Fatal("the wrong clip was replaced")
	}
	if ids := fmt.Sprint(e.heartbeat(t, nil)["delete_clip_ids"]); ids != "[auto-01]" {
		t.Fatalf("delete_clip_ids = %s", ids)
	}
	if ids := fmt.Sprint(e.heartbeat(t, nil)["delete_clip_ids"]); ids != "[]" {
		t.Fatalf("delete_clip_ids again = %s", ids)
	}

	for i := range 40 {
		if e.clipExists(t, fmt.Sprintf("auto-%02d", i)) {
			_ = e.store.DeleteClip(ctx, fmt.Sprintf("auto-%02d", i))
		}
	}
	e.seedClips(t, 39, false, "more")
	if code, out := create(""); code != http.StatusConflict || out.Code != "clip_limit" {
		t.Fatalf("only manual clips = %d %+v", code, out)
	}
}

func TestManualClipKeepsTheResultOfItsSong(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	ctx := context.Background()
	if err := e.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: "club-piu", UserSub: "sub-alice", DisplayName: "Alice"}); err != nil {
		t.Fatal(err)
	}
	setAccess(t, e.store, "club-piu", "sub-alice", fullAccess)
	for sent, want := range map[string]string{"passed": "passed", "failed": "failed", "unknown": "unknown", "": "", "<b>": ""} {
		now := time.Now().UTC()
		var out struct {
			Clip cloudstore.Clip `json:"clip"`
		}
		code := e.call(t, e.aliceCl, "POST", "/api/arcades/club-piu/cabs/piu-1/clips", map[string]any{
			"start_time": now.Add(-time.Minute), "end_time": now, "title": "Song", "result": sent,
		}, &out)
		if code != http.StatusAccepted || out.Clip.Result != want {
			t.Errorf("result %q = %d %+v", sent, code, out)
		}
	}
	for _, tc := range []struct {
		sent any
		want *cloudstore.ClipSong
	}{
		{map[string]any{"title": "Gargoyle", "chart": "S21"}, &cloudstore.ClipSong{Title: "Gargoyle", Chart: "S21"}},
		{map[string]any{"title": strings.Repeat("x", 121)}, nil},
		{nil, nil},
	} {
		now := time.Now().UTC()
		var out struct {
			Clip cloudstore.Clip `json:"clip"`
		}
		code := e.call(t, e.aliceCl, "POST", "/api/arcades/club-piu/cabs/piu-1/clips", map[string]any{
			"start_time": now.Add(-time.Minute), "end_time": now, "title": "Song", "song": tc.sent,
		}, &out)
		if got := out.Clip.Song; code != http.StatusAccepted || (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("song %v = %d %+v, want %+v", tc.sent, code, got, tc.want)
		}
	}
}

func TestAutoSaveReplacesOldestAutoSavedClip(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	ctx := context.Background()
	const game, tag = "piu_phoenix_2", "ALICE#1234"
	if err := e.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: "club-piu", UserSub: "sub-alice", DisplayName: "Alice"}); err != nil {
		t.Fatal(err)
	}
	setAccess(t, e.store, "club-piu", "sub-alice", fullAccess)
	if err := e.store.SetArcadeProfileGameTag(ctx, "club-piu", "sub-alice", game, tag); err != nil {
		t.Fatal(err)
	}
	if err := e.store.UpdateCabSettings(ctx, "piu-1", cloudstore.CabSettings{MaxClipsPerUser: new(10), ClipRetentionDays: new(7)}); err != nil {
		t.Fatal(err)
	}
	e.seedClips(t, 8, false, "mine")
	e.seedClips(t, 2, true, "auto")

	now := time.Now().UTC()
	song := func(n int) cloudstore.DVRSongAnnotation {
		start := now.Add(time.Duration(n) * time.Hour)
		return cloudstore.DVRSongAnnotation{StartTime: start, EndTime: start.Add(2 * time.Minute), Title: fmt.Sprintf("Song %d", n), Players: []cloudstore.DVRSongPlayer{{RawTag: tag, Side: 1}}}
	}
	cab, err := e.store.GetCab(ctx, "piu-1")
	if err != nil {
		t.Fatal(err)
	}
	save := func(cab cloudstore.Cab, songs ...cloudstore.DVRSongAnnotation) {
		tl := cloudstore.CabTimeline{CabID: "piu-1", Chunks: []cloudstore.DVRChunkMeta{{ID: "c", StartTime: now.Add(-time.Hour), EndTime: now.Add(10 * time.Hour)}}, Songs: songs}
		e.srv.processAutoSaveSongs(ctx, cab, tl, now.Add(9*time.Hour))
	}
	titles := func() string {
		var out []string
		all, err := e.store.ListClipsByUserAndArcade(ctx, "sub-alice", "club-piu", 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range all {
			if c.AutoSaved {
				out = append(out, c.ID[:4])
			}
		}
		return fmt.Sprint(len(all), len(out))
	}

	paused := cab
	paused.Report = &cloudstore.CabReport{Storage: &cloudstore.CabStorage{AutoSavePaused: true}}
	save(paused, song(1))
	if got := titles(); got != "10 2" {
		t.Fatalf("saved while paused: %s", got)
	}
	// Clips were seeded to expire in an hour, so look at the shelf from now, not from when it runs.
	for _, id := range []string{"mine-00", "mine-01", "mine-02", "mine-03", "mine-04", "mine-05", "mine-06", "mine-07", "auto-00", "auto-01"} {
		c, err := e.store.GetClip(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		c.ExpiresAt = now.Add(48 * time.Hour)
		if err := e.store.UpdateClip(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	save(cab, song(1))
	if got := titles(); got != "10 2" || e.clipExists(t, "auto-00") || !e.clipExists(t, "auto-01") {
		t.Fatalf("after one song: %s", got)
	}
	save(cab, song(1), song(2))
	if got := titles(); got != "10 2" || e.clipExists(t, "auto-01") {
		t.Fatalf("after two songs: %s", got)
	}
	// Both auto-saved clips are still being made, so there is nothing to replace, and song 3 waits.
	save(cab, song(3))
	if got := titles(); got != "10 2" {
		t.Fatalf("after three songs: %s", got)
	}
	if err := e.store.DeleteClip(ctx, "mine-00"); err != nil {
		t.Fatal(err)
	}
	save(cab, song(3))
	if got := titles(); got != "10 3" {
		t.Fatalf("song 3 was not saved once there was room: %s", got)
	}
	all, _ := e.store.ListClipsByUserAndArcade(ctx, "sub-alice", "club-piu", 100)
	for _, c := range all {
		if c.AutoSaved && !c.ExpiresAt.Equal(now.Add(9*time.Hour+7*24*time.Hour)) {
			t.Errorf("clip expires at %s", c.ExpiresAt)
		}
	}
}

func TestDaemonReconcileClips(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for id, c := range map[string]cloudstore.Clip{
		"live":      {CabID: "piu-1", ExpiresAt: now.Add(time.Hour)},
		"expired":   {CabID: "piu-1", ExpiresAt: now.Add(-time.Hour)},
		"uploading": {CabID: "piu-1", ExpiresAt: now.Add(-time.Hour)},
		"elsewhere": {CabID: "other", ExpiresAt: now.Add(time.Hour)},
	} {
		c.ID, c.ArcadeSlug, c.UserSub, c.Title, c.Status = id, "club-piu", "sub-alice", id, cloudstore.ClipStatusReady
		if err := e.store.CreateClip(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.store.CreateJob(ctx, cloudstore.Job{ID: "j", ArcadeSlug: "club-piu", CabID: "piu-1", ClipID: "uploading", UserSub: "sub-alice", Status: cloudstore.JobStatusQueued, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	key := clipPreviewCacheKey("piu-1", "expired")
	f, _, err := e.srv.cache.OpenOrFetch(ctx, key, func(context.Context) (*tunnel.File, error) {
		return &tunnel.File{ReadCloser: io.NopCloser(strings.NewReader("jpg")), Length: 3, Size: 3}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if e.srv.cache.TotalBytes() != 3 {
		t.Fatal("the preview was not cached")
	}
	var out struct {
		Delete []string `json:"delete"`
	}
	code := e.call(t, http.DefaultClient, "POST", "/daemon/v1/clips/reconcile", map[string]any{"clip_ids": []string{"live", "expired", "uploading", "elsewhere", "gone", "../x"}}, &out)
	if code != http.StatusOK || fmt.Sprint(out.Delete) != "[expired elsewhere gone]" {
		t.Fatalf("reconcile = %d %v", code, out.Delete)
	}
	if n := e.srv.cache.TotalBytes(); n != 0 {
		t.Fatalf("the expired clip's preview is still cached (%d bytes)", n)
	}
}

func TestPairingCodesRotationAndRemoteCommands(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	ctx := context.Background()

	if code := e.call(t, e.ownerCl, "POST", "/api/arcades/club-piu/admin/cabs", map[string]string{"id": "pair-cab", "name": "Pair Cab"}, nil); code != http.StatusCreated {
		t.Fatalf("createCab = %d", code)
	}
	type started struct {
		Code   string `json:"code"`
		Secret string `json:"secret"`
	}
	start := func() started {
		t.Helper()
		var pc started
		if code := e.call(t, http.DefaultClient, "POST", "/daemon/v1/pair/start", struct{}{}, &pc); code != http.StatusOK || len(pc.Code) != 9 || pc.Secret == "" {
			t.Fatalf("pair/start = %d %+v", code, pc)
		}
		return pc
	}
	type paired struct {
		CabID    string `json:"cab_id"`
		CabToken string `json:"cab_token"`
	}
	finish := func(secret string, out *paired) int {
		t.Helper()
		return e.call(t, http.DefaultClient, "POST", "/daemon/v1/pair/finish", map[string]string{"secret": secret}, out)
	}
	enter := func(cl *http.Client, cabPath, code string) int {
		t.Helper()
		return e.call(t, cl, "POST", cabPath+"/pair", map[string]string{"code": code}, nil)
	}

	// A PC waits until an admin of the arcade enters its code.
	pc := start()
	if code := finish(pc.Secret, &paired{}); code != http.StatusAccepted {
		t.Fatalf("finish before the code is entered = %d, want 202", code)
	}
	if code := enter(http.DefaultClient, testCabAdmin, pc.Code); code == http.StatusOK {
		t.Fatal("a signed-out visitor entered a code")
	}
	if code := enter(e.ownerCl, testCabAdmin, "WRON-GONE"); code != http.StatusBadRequest {
		t.Fatalf("wrong code = %d, want 400", code)
	}
	e.heartbeat(t, roomyStorage()) // The cab's current PC keeps working.

	// Typed in lower case without the hyphen.
	if code := enter(e.ownerCl, testCabAdmin, strings.ToLower(strings.Replace(pc.Code, "-", "", 1))); code != http.StatusOK {
		t.Fatalf("enter code = %d", code)
	}
	if code := enter(e.ownerCl, "/api/arcades/club-piu/admin/cabs/pair-cab", pc.Code); code != http.StatusBadRequest {
		t.Fatalf("entering a used code = %d, want 400", code)
	}
	e.heartbeat(t, roomyStorage()) // Until the new PC collects its token.

	var got paired
	if code := finish(pc.Secret, &got); code != http.StatusOK || got.CabID != "piu-1" || got.CabToken == "" {
		t.Fatalf("finish = %d %+v", code, got)
	}
	if code := finish(pc.Secret, &paired{}); code != http.StatusGone {
		t.Fatalf("second finish = %d, want 410", code)
	}
	if code := e.call(t, http.DefaultClient, "POST", "/daemon/v1/heartbeat", cloudstore.CabHeartbeat{}, nil); code != http.StatusUnauthorized {
		t.Fatalf("old token after pairing = %d, want 401", code)
	}
	e.cabToken = got.CabToken
	e.heartbeat(t, roomyStorage())

	// Rotating the token takes the cab offline until a PC pairs again.
	if code := e.call(t, e.ownerCl, "POST", testCabAdmin+"/rotate-token", nil, nil); code != http.StatusOK {
		t.Fatalf("rotate-token = %d", code)
	}
	if code := e.call(t, http.DefaultClient, "POST", "/daemon/v1/heartbeat", cloudstore.CabHeartbeat{}, nil); code != http.StatusUnauthorized {
		t.Fatalf("old token after rotate = %d, want 401", code)
	}
	pc = start()
	if code := enter(e.ownerCl, testCabAdmin, pc.Code); code != http.StatusOK {
		t.Fatalf("enter code after rotate = %d", code)
	}
	if code := finish(pc.Secret, &got); code != http.StatusOK {
		t.Fatalf("finish after rotate = %d", code)
	}
	e.cabToken = got.CabToken
	e.heartbeat(t, roomyStorage())

	// Setup game skip & clear on selecting a game.
	if code := e.call(t, e.ownerCl, "PUT", testCabAdmin, map[string]any{"game_type": "", "setup_game_skipped": true}, nil); code != http.StatusOK {
		t.Fatalf("skip game = %d", code)
	}
	if c, _ := e.store.GetCab(ctx, "piu-1"); !c.SetupGameSkipped {
		t.Fatal("expected SetupGameSkipped=true")
	}
	if code := e.call(t, e.ownerCl, "PUT", testCabAdmin, map[string]any{"game_type": "piu_phoenix_2"}, nil); code != http.StatusOK {
		t.Fatalf("set game = %d", code)
	}
	if c, _ := e.store.GetCab(ctx, "piu-1"); c.SetupGameSkipped {
		t.Fatal("expected selecting a game to clear SetupGameSkipped")
	}

	// Queue and deduplicate launch_obs, restart_obs, install_ffmpeg.
	for _, ep := range []struct{ path, typ string }{
		{"/obs/launch", launchOBSCommandType},
		{"/obs/restart", restartOBSCommandType},
		{"/install-ffmpeg", installFFmpegCommandType},
	} {
		var r1, r2 struct {
			Command struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"command"`
		}
		if code := e.call(t, e.ownerCl, "POST", testCabAdmin+ep.path, nil, &r1); code != http.StatusAccepted || r1.Command.Type != ep.typ {
			t.Fatalf("%s first = %d %+v", ep.path, code, r1)
		}
		if code := e.call(t, e.ownerCl, "POST", testCabAdmin+ep.path, nil, &r2); code != http.StatusAccepted || r2.Command.ID != r1.Command.ID {
			t.Fatalf("%s dedup = %d %+v vs %+v", ep.path, code, r2, r1)
		}
	}

	// Player is forbidden from logs.
	if code := e.call(t, e.aliceCl, "GET", testCabAdmin+"/logs", nil, nil); code != http.StatusForbidden {
		t.Fatalf("player logs = %d, want 403", code)
	}

	// Redaction check.
	redacted := redactDaemonLog("time=1 level=INFO Authorization: Bearer secretTok123 cab_token=abc obs_ws_password=\"pw!\" code=CB-1234-5678")
	for _, leak := range []string{"secretTok123", "abc", "pw!", "CB-1234-5678"} {
		if strings.Contains(redacted, leak) {
			t.Fatalf("redactDaemonLog leaked %q in %q", leak, redacted)
		}
	}
}
