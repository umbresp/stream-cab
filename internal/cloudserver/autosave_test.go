package cloudserver

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/logging"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

type autoSaveTestEnv struct {
	ts       *httptest.Server
	srv      *Server
	store    cloudstore.Store
	dbPath   string
	arcade   cloudstore.Arcade
	cab      cloudstore.Cab
	cabToken string
	ownerCl  *http.Client
	aliceCl  *http.Client
	diag     *Diagnostics
	logDir   string
}

// processAutoSaveSongs is for a cab whose clock is right.
func (s *Server) processAutoSaveSongs(ctx context.Context, cab cloudstore.Cab, tl cloudstore.CabTimeline, now time.Time) int {
	return s.processAutoSaveSongsAt(ctx, cab, tl, now, now)
}

func newAutoSaveTestEnv(t *testing.T) *autoSaveTestEnv {
	t.Helper()
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	key, err := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateKey: %v", err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	dbPath := filepath.Join(dir, "cloud.db")
	st, err := cloudstore.OpenSQLite(dbPath, box)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	ctx := context.Background()
	arcade := cloudstore.Arcade{
		Slug:        "club-piu",
		Name:        "Club PIU",
		OwnerSub:    "sub-owner-a",
		Timezone:    "America/Los_Angeles",
		TitlePrefix: "ClubPIU",
	}
	if err := st.CreateArcade(ctx, arcade); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	cabToken := "cab-tok-piu-1"
	cab := cloudstore.Cab{
		ID:              "piu-1",
		ArcadeSlug:      arcade.Slug,
		Name:            "PIU Cab 1",
		GameType:        "piu_phoenix_2",
		DaemonTokenHash: crypto.HashToken(cabToken),
		OBSConnected:    true,
		RecordingActive: true,
		LastSeenAt:      time.Now().UTC(),
	}
	if err := st.UpsertCab(ctx, cab); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}

	logDir := filepath.Join(dir, "logs")
	diag, err := OpenDiagnostics(DiagnosticsConfig{Dir: logDir, Version: "v1.2.3"})
	if err != nil {
		t.Fatalf("OpenDiagnostics: %v", err)
	}
	t.Cleanup(diag.Close)
	logger = slog.New(diag.Handler(logger.Handler()))
	srv := New(st, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
		Logger:        logger,
		CacheDir:      filepath.Join(dir, "cache"),
		Diagnostics:   diag,
	})
	srv.loadLogSettings(ctx)
	ts := httptest.NewServer(logging.HTTPMiddleware(logger, srv, srv.RecordHTTPError))
	t.Cleanup(ts.Close)

	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/admin")
	aliceCl, _ := loginClient(t, ts.URL, "alice", "return_to=/a/club-piu")

	return &autoSaveTestEnv{
		ts:       ts,
		srv:      srv,
		store:    st,
		dbPath:   dbPath,
		arcade:   arcade,
		cab:      cab,
		cabToken: cabToken,
		ownerCl:  ownerCl,
		aliceCl:  aliceCl,
		diag:     diag,
		logDir:   logDir,
	}
}

func (e *autoSaveTestEnv) postTimeline(t *testing.T, chunks []cloudstore.DVRChunkMeta, anns []cloudstore.DVRAnnotation, songs []cloudstore.DVRSongAnnotation) {
	t.Helper()
	_ = e.postTimelineReply(t, chunks, anns, songs)
}

func (e *autoSaveTestEnv) postTimelineReply(t *testing.T, chunks []cloudstore.DVRChunkMeta, anns []cloudstore.DVRAnnotation, songs []cloudstore.DVRSongAnnotation) map[string]any {
	t.Helper()
	cin := make([]daemonChunkInput, 0, len(chunks))
	for _, ch := range chunks {
		sf := ch.SpriteFile
		if sf == "" {
			sf = ch.ID + ".jpg"
		}
		cin = append(cin, daemonChunkInput{
			ID:          ch.ID,
			Filename:    ch.Filename,
			StartTime:   ch.StartTime,
			EndTime:     ch.EndTime,
			DurationSec: ch.DurationSec,
			SizeBytes:   ch.SizeBytes,
			SpriteFile:  sf,
			Live:        ch.Live,
		})
	}
	body, _ := json.Marshal(map[string]any{
		"chunks":      cin,
		"annotations": anns,
		"songs":       songs,
	})
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.cabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("postTimeline: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("postTimeline HTTP %d: %s", resp.StatusCode, string(msg))
	}
	var reply map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&reply)
	return reply
}

func (e *autoSaveTestEnv) execProfileSQL(t *testing.T, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("execProfileSQL: %v", err)
	}
}

func (e *autoSaveTestEnv) setLegacyProfileState(t *testing.T, userSub string, linkedAt map[string]time.Time, autoSave bool, enabledAt time.Time) {
	t.Helper()
	linkedJSON := ""
	if len(linkedAt) > 0 {
		b, err := json.Marshal(linkedAt)
		if err != nil {
			t.Fatalf("marshal linkedAt: %v", err)
		}
		linkedJSON = string(b)
	}
	autoInt := 0
	if autoSave {
		autoInt = 1
	}
	var enabledNano int64
	if !enabledAt.IsZero() {
		enabledNano = enabledAt.UTC().UnixNano()
	}
	e.execProfileSQL(t, `
UPDATE arcade_profiles SET game_tag_linked_at_json = ?, auto_save_sessions = ?, auto_save_enabled_at = ?
WHERE arcade_slug = ? AND user_sub = ?`,
		linkedJSON, autoInt, enabledNano, e.arcade.Slug, userSub)
}

func (e *autoSaveTestEnv) approvePlayer(t *testing.T, userSub, displayName, tag string, autoSave bool, linkedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := e.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
		ArcadeSlug:  e.arcade.Slug,
		UserSub:     userSub,
		DisplayName: displayName,
	}); err != nil {
		t.Fatalf("UpsertArcadeProfile %s: %v", userSub, err)
	}
	if tag != "" {
		if err := e.store.SetArcadeProfileGameTag(ctx, e.arcade.Slug, userSub, "piu_phoenix_2", tag); err != nil {
			t.Fatalf("SetArcadeProfileGameTag %s: %v", userSub, err)
		}
		if !linkedAt.IsZero() {
			e.setLegacyProfileState(t, userSub, map[string]time.Time{"piu_phoenix_2": linkedAt.UTC()}, autoSave, time.Time{})
		} else {
			e.setLegacyProfileState(t, userSub, nil, autoSave, time.Time{})
		}
	}
	setAccess(t, e.store, e.arcade.Slug, userSub, cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, AutoSave: true})
}

func (e *autoSaveTestEnv) putJSON(t *testing.T, cl *http.Client, path string, payload any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPut, e.ts.URL+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestAutoSaveEndToEndAndDeduplication(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-20*time.Minute))

	songStart := now.Add(-5 * time.Minute)
	songEnd := now.Add(-3 * time.Minute)
	chunks := []cloudstore.DVRChunkMeta{
		{ID: "chunk-1", Filename: "c1.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now.Add(-1 * time.Minute), DurationSec: 540},
	}
	songs := []cloudstore.DVRSongAnnotation{
		{
			StartTime: songStart,
			EndTime:   songEnd,
			Title:     "Gargoyle - FULL SONG -",
			Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S21", Score: 853600}},
		},
	}

	env.postTimeline(t, chunks, nil, songs)

	clips, err := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 20)
	if err != nil || len(clips) != 1 {
		t.Fatalf("expected 1 auto-saved clip, got (%+v, %v)", clips, err)
	}
	cl := clips[0]
	if !cl.AutoSaved || cl.Status != cloudstore.ClipStatusQueued {
		t.Fatalf("unexpected clip status/flag: %+v", cl)
	}
	wantTitle := "ALICE Gargoyle - FULL SONG - S21 853k A"
	if cl.Title != wantTitle {
		t.Fatalf("clip title = %q, want %q", cl.Title, wantTitle)
	}
	if !cl.StartTime.Equal(songStart) || !cl.EndTime.Equal(songEnd.Add(autoSaveTailBuffer)) {
		t.Fatalf("clip range = [%v, %v], want [%v, %v]", cl.StartTime, cl.EndTime, songStart, songEnd.Add(autoSaveTailBuffer))
	}
	if cl.ExpiresAt.Sub(cl.CreatedAt) < 23*time.Hour+59*time.Minute {
		t.Fatalf("clip expiry too short: created=%v expires=%v", cl.CreatedAt, cl.ExpiresAt)
	}

	// Re-posting the same timeline does not duplicate the clip.
	env.postTimeline(t, chunks, nil, songs)
	clips, _ = env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 20)
	if len(clips) != 1 {
		t.Fatalf("re-post created duplicate clips: %d", len(clips))
	}

	// Deleting the clip and re-posting the timeline must NOT re-create it.
	delReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/clips/"+cl.ID, nil)
	delResp, err := env.aliceCl.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE clip failed: status=%v err=%v", delResp.StatusCode, err)
	}
	_ = delResp.Body.Close()

	env.postTimeline(t, chunks, nil, songs)
	clips, _ = env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 20)
	if len(clips) != 0 {
		t.Fatalf("deleted auto-saved clip was unexpectedly re-created: %+v", clips)
	}
}

func TestAutoSaveWaitForChunkRolloverSettleAndStopClamp(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-30*time.Minute))

	// 1. Unsettled incomplete song (ended 10s ago, no ResultAt) -> wait.
	recentIncomplete := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-2 * time.Minute),
		EndTime:   now.Add(-10 * time.Second),
		Title:     "Too Recent",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 950000}},
	}
	reply := env.postTimelineReply(t,
		[]cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now}},
		nil,
		[]cloudstore.DVRSongAnnotation{recentIncomplete},
	)
	if reply["has_pending_work"] != false {
		t.Fatalf("expected has_pending_work=false, got %v", reply["has_pending_work"])
	}
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("expected unsettled song to wait, got %+v", clips)
	}

	// 2. Complete passed song settled >= 3s ago and covered by a Live: true chunk -> queues immediately
	//    with has_pending_work=true and bumps ActiveUntil.
	liveSongStart := now.Add(-4 * time.Minute)
	liveSongEnd := now.Add(-5 * time.Second)
	liveChunks := []cloudstore.DVRChunkMeta{
		{ID: "c2", Filename: "c2.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: liveSongEnd.Add(-2 * time.Second)},
		{ID: "live-c3", Filename: "c3.mkv", StartTime: liveSongEnd.Add(-2 * time.Second), EndTime: now.Add(2 * time.Second), Live: true},
	}
	livePassed := cloudstore.DVRSongAnnotation{
		StartTime: liveSongStart,
		EndTime:   liveSongEnd,
		TailSec:   5,
		ResultAt:  liveSongEnd.Add(-8 * time.Second),
		Title:     "Fast Live Song",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S19", Score: 910000}},
	}
	reply = env.postTimelineReply(t, liveChunks, nil, []cloudstore.DVRSongAnnotation{livePassed})
	if reply["has_pending_work"] != true {
		t.Fatalf("expected has_pending_work=true for fast live auto-save, got %v", reply["has_pending_work"])
	}
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 || !clips[0].EndTime.Equal(liveSongEnd) {
		t.Fatalf("expected 1 fast live-edge clip ending at %v, got %+v", liveSongEnd, clips)
	}
	cabAfter, _ := env.store.GetCab(ctx, env.cab.ID)
	if !cabAfter.ActiveUntil.After(now) {
		t.Fatalf("expected ActiveUntil bumped past %v, got %v", now, cabAfter.ActiveUntil)
	}

	// 3. Failed song waits 20s (not 3s) so Play Result has time to correct levels.
	failSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-8 * time.Minute),
		EndTime:   now.Add(-10 * time.Second),
		TailSec:   5,
		Outcome:   cloudstore.SongOutcomeFailed,
		Title:     "Wait For Play Result",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "D14"}},
	}
	env.postTimeline(t, liveChunks, nil, []cloudstore.DVRSongAnnotation{failSong})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected failed song at 10s to wait for 20s settle, got %d clips", len(clips))
	}

	// 4. Song ending past latest recorded chunk waits while recording, and clamps once recording stops.
	stopSongEnd := now.Add(-2 * time.Minute)
	stopChunks := []cloudstore.DVRChunkMeta{
		{ID: "c4", Filename: "c4.mkv", StartTime: now.Add(-12 * time.Minute), EndTime: stopSongEnd.Add(2 * time.Second)},
	}
	stopSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-5 * time.Minute),
		EndTime:   stopSongEnd,
		Title:     "Stop Clamp Song",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S17", Score: 920000}},
	}
	env.postTimeline(t, stopChunks, nil, []cloudstore.DVRSongAnnotation{stopSong})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected uncovered song to wait while recording, got %d clips", len(clips))
	}
	if err := env.store.UpdateCabHeartbeat(ctx, env.cab.ID, cloudstore.CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: false,
		SeenAt:          now,
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	env.postTimeline(t, stopChunks, nil, []cloudstore.DVRSongAnnotation{stopSong})
	clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	if len(clips) != 2 {
		t.Fatalf("expected 2nd clamped clip after recording stopped, got %d", len(clips))
	}
	var clamped cloudstore.Clip
	for _, c := range clips {
		if strings.Contains(c.Title, "Stop Clamp Song") {
			clamped = c
		}
	}
	if !clamped.EndTime.Equal(stopSongEnd.Add(2 * time.Second)) {
		t.Fatalf("clamped EndTime = %v, want %v (clips=%+v)", clamped.EndTime, stopSongEnd.Add(2*time.Second), clips)
	}
}

func TestAutoSaveAlwaysOnLinkLifecycleAndLazyStamp(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Linked player who never opted in, and previously opted-out player, both get clips.
	//    Unlinked player does not.
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", false, now.Add(-20*time.Minute))
	env.approvePlayer(t, "sub-optedout", "OptedOut", "OPTOUT#2222", false, now.Add(-20*time.Minute))
	env.approvePlayer(t, "sub-unlinked", "Unlinked", "", false, time.Time{})
	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-30 * time.Minute), EndTime: now.Add(time.Minute)}}
	song := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-5 * time.Minute),
		EndTime:   now.Add(-2 * time.Minute),
		Title:     "Always On",
		Players: []cloudstore.DVRSongPlayer{
			{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 950000},
			{RawTag: "OPTOUT#2222", Side: 2, Chart: "S18", Score: 940000},
		},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected never-opted-in linked player to get 1 clip, got %d", len(clips))
	}
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-optedout", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected opted-out linked player to get 1 clip, got %d", len(clips))
	}
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-unlinked", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("expected unlinked player to get 0 clips, got %d", len(clips))
	}

	// 2. Song ending before link is skipped; re-saving same tag preserves linkedAt;
	//    changing tag resets linkedAt; clearing tag stops saving.
	prof1, err := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if err != nil {
		t.Fatal(err)
	}
	origLink := prof1.GameTagLinkedAt["piu_phoenix_2"]
	preLinkSong := cloudstore.DVRSongAnnotation{
		StartTime: origLink.Add(-3 * time.Minute),
		EndTime:   origLink.Add(-1 * time.Minute),
		Title:     "Before Link",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S15", Score: 990000}},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{preLinkSong})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("pre-link song should not be saved: got %+v", clips)
	}

	time.Sleep(15 * time.Millisecond)
	if err := env.store.SetArcadeProfileGameTag(ctx, env.arcade.Slug, "sub-alice", "piu_phoenix_2", "ALICE#1234"); err != nil {
		t.Fatal(err)
	}
	profSame, _ := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if !profSame.GameTagLinkedAt["piu_phoenix_2"].Equal(origLink) {
		t.Fatalf("re-saving same tag changed linkedAt: want %v got %v", origLink, profSame.GameTagLinkedAt["piu_phoenix_2"])
	}

	time.Sleep(15 * time.Millisecond)
	if err := env.store.SetArcadeProfileGameTag(ctx, env.arcade.Slug, "sub-alice", "piu_phoenix_2", "ALICE#9999"); err != nil {
		t.Fatal(err)
	}
	profChanged, _ := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if !profChanged.GameTagLinkedAt["piu_phoenix_2"].After(origLink) {
		t.Fatalf("changing tag did not reset linkedAt: orig=%v new=%v", origLink, profChanged.GameTagLinkedAt["piu_phoenix_2"])
	}
	// Song ending before the new tag's linkedAt must be skipped.
	beforeChangeSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-10 * time.Minute),
		EndTime:   now.Add(-8 * time.Minute),
		Title:     "Before Tag Change",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#9999", Side: 1, Chart: "S17", Score: 920000}},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{beforeChangeSong})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("song before tag change should not be saved: got %+v", clips)
	}

	// Clearing tag removes linkedAt and stops saving.
	if err := env.store.SetArcadeProfileGameTag(ctx, env.arcade.Slug, "sub-alice", "piu_phoenix_2", ""); err != nil {
		t.Fatal(err)
	}
	profCleared, _ := env.store.GetArcadeProfile(ctx, env.arcade.Slug, "sub-alice")
	if profCleared.GameTags["piu_phoenix_2"] != "" || !profCleared.GameTagLinkedAt["piu_phoenix_2"].IsZero() {
		t.Fatalf("expected cleared tag and zero linkedAt, got %+v", profCleared)
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{{
		StartTime: now.Add(-4 * time.Minute),
		EndTime:   now.Add(-2 * time.Minute),
		Title:     "After Clear",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#9999", Side: 1, Chart: "S17", Score: 920000}},
	}})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("cleared tag must stop saving: got %+v", clips)
	}

	// 3. Lazy stamping on a fresh cab: stamps legacy links even when no song candidate has settled yet.
	stampEnv := newAutoSaveTestEnv(t)
	stampNow := time.Now().UTC().Truncate(time.Second)
	legacyEnabledAt := stampNow.Add(-15 * time.Minute)
	stampEnv.approvePlayer(t, "sub-legacy-on", "LegacyOn", "LEGON#1111", true, time.Time{})
	stampEnv.setLegacyProfileState(t, "sub-legacy-on", nil, true, legacyEnabledAt)
	stampEnv.approvePlayer(t, "sub-legacy-off", "LegacyOff", "LEGOFF#2222", false, time.Time{})
	stampEnv.setLegacyProfileState(t, "sub-legacy-off", nil, false, time.Time{})

	// First heartbeat has only an unsettled song (no candidates yet).
	stampChunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: stampNow.Add(-20 * time.Minute), EndTime: stampNow.Add(5 * time.Minute)}}
	inProgress := cloudstore.DVRSongAnnotation{
		StartTime: stampNow.Add(-2 * time.Minute),
		EndTime:   stampNow.Add(-10 * time.Second), // within settle delay -> 0 candidates
		Title:     "In Progress At Boot",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "LEGOFF#2222", Side: 1, Chart: "S19", Score: 930000}},
	}
	stampEnv.postTimeline(t, stampChunks, nil, []cloudstore.DVRSongAnnotation{inProgress})

	legOn, _ := stampEnv.store.GetArcadeProfile(ctx, stampEnv.arcade.Slug, "sub-legacy-on")
	if !legOn.GameTagLinkedAt["piu_phoenix_2"].Equal(legacyEnabledAt) {
		t.Fatalf("legacy opted-in link should inherit AutoSaveEnabledAt=%v, got %v", legacyEnabledAt, legOn.GameTagLinkedAt["piu_phoenix_2"])
	}
	legOff, _ := stampEnv.store.GetArcadeProfile(ctx, stampEnv.arcade.Slug, "sub-legacy-off")
	offStamped := legOff.GameTagLinkedAt["piu_phoenix_2"]
	if offStamped.IsZero() {
		t.Fatal("expected legacy non-opted-in link to be stamped even with 0 candidates")
	}

	// Song finishes shortly after the first heartbeat stamp and later settles -> MUST be saved.
	afterStamp := stampNow.Add(5 * time.Second)
	finishedSong := cloudstore.DVRSongAnnotation{
		StartTime: stampNow.Add(-2 * time.Minute),
		EndTime:   afterStamp,
		Title:     "Finished After Boot Stamp",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "LEGOFF#2222", Side: 1, Chart: "S19", Score: 930000}},
	}
	stampChunks[0].EndTime = afterStamp.Add(10 * time.Second)
	stampEnv.srv.processAutoSaveSongs(ctx, stampEnv.cab, cloudstore.CabTimeline{
		CabID:      stampEnv.cab.ID,
		ArcadeSlug: stampEnv.arcade.Slug,
		Chunks:     stampChunks,
		Songs:      []cloudstore.DVRSongAnnotation{finishedSong},
	}, afterStamp.Add(autoSaveSettleDelay+time.Second))
	if clips, _ := stampEnv.store.ListClipsByUserAndArcade(ctx, "sub-legacy-off", stampEnv.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected song finishing shortly after initial stamp to be saved, got %+v", clips)
	}
}

// The first song a cab ever reports after launch arrives already finished, so the link must
// have been stamped by an earlier, song-free timeline.
func TestAutoSaveStampsLegacyLinksBeforeFirstSong(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", false, time.Time{})

	env.srv.processAutoSaveSongs(ctx, env.cab, cloudstore.CabTimeline{CabID: env.cab.ID, ArcadeSlug: env.arcade.Slug}, now)

	songEnd := now.Add(3 * time.Minute)
	env.srv.processAutoSaveSongs(ctx, env.cab, cloudstore.CabTimeline{
		CabID:      env.cab.ID,
		ArcadeSlug: env.arcade.Slug,
		Chunks:     []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now, EndTime: songEnd.Add(time.Minute)}},
		Songs: []cloudstore.DVRSongAnnotation{{
			StartTime: now.Add(time.Minute),
			EndTime:   songEnd,
			Title:     "First Song",
			Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1}},
		}},
	}, songEnd.Add(2*time.Minute))
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected the first song after launch to be saved, got %+v", clips)
	}
}

func TestAutoSaveTwoPlayerCapAndFallbacks(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1111", true, now.Add(-1*time.Hour))
	env.approvePlayer(t, "sub-bob", "Bob", "BOB#2222", true, now.Add(-1*time.Hour))

	// 1. 2P song gives independent clips with each player's own chart and score.
	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-20 * time.Minute), EndTime: now}}
	song2P := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-10 * time.Minute),
		EndTime:   now.Add(-8 * time.Minute),
		Title:     "Dignity",
		Players: []cloudstore.DVRSongPlayer{
			{RawTag: "ALICE#1111", Side: 1, Chart: "S22", Score: 901200},
			{RawTag: "BOB#2222", Side: 2, Chart: "D20", Score: 988800},
		},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song2P})
	aliceClips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	bobClips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 10)
	if len(aliceClips) != 1 || aliceClips[0].Title != "ALICE Dignity S22 901k A+" {
		t.Fatalf("unexpected alice 2P clip: %+v", aliceClips)
	}
	if len(bobClips) != 1 || bobClips[0].Title != "BOB Dignity D20 988k SS+" {
		t.Fatalf("unexpected bob 2P clip: %+v", bobClips)
	}
	if aliceClips[0].ID == bobClips[0].ID {
		t.Fatal("2P clips must have distinct IDs")
	}

	// 2. Active 50-clip cap: fill Bob up to 50 active auto-clips plus 1 expired auto-clip.
	if err := env.store.CreateClip(ctx, cloudstore.Clip{
		ID: "bob-expired", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-bob",
		Title: "Expired", Status: cloudstore.ClipStatusReady, AutoSaved: true,
		CreatedAt: now.Add(-25 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed expired clip: %v", err)
	}
	for i := 0; i < 49; i++ {
		if err := env.store.CreateClip(ctx, cloudstore.Clip{
			ID: fmt.Sprintf("bob-cap-%d", i), ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-bob",
			Title: "Cap", Status: cloudstore.ClipStatusReady, AutoSaved: true,
			CreatedAt: now.Add(-time.Duration(i+1) * time.Minute), ExpiresAt: now.Add(20 * time.Hour),
		}); err != nil {
			t.Fatalf("seed cap clip %d: %v", i, err)
		}
	}
	cappedSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-6 * time.Minute),
		EndTime:   now.Add(-4 * time.Minute),
		Title:     "Over Cap",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "BOB#2222", Side: 2, Chart: "S18", Score: 920000}},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{cappedSong})
	bobAll, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 100)
	bobActive := 0
	for _, c := range bobAll {
		if c.AutoSaved && c.ExpiresAt.After(now) {
			bobActive++
		}
	}
	if bobActive != 50 {
		t.Fatalf("bob active auto-clips = %d, want capped at 50", bobActive)
	}
	// Deleting one active clip frees a slot for the next song.
	_ = env.store.DeleteClip(ctx, "bob-cap-0")
	afterDeleteSong := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-3 * time.Minute),
		EndTime:   now.Add(-90 * time.Second),
		Title:     "",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "BOB#2222", Side: 2}},
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{afterDeleteSong})
	bobAll, _ = env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 100)
	foundFallbackTitle := false
	for _, c := range bobAll {
		if c.StartTime.Equal(afterDeleteSong.StartTime) {
			foundFallbackTitle = true
			if c.Title == "" || len([]rune(c.Title)) < 10 || c.Title[:7] != "ClubPIU" {
				t.Fatalf("expected fallback title starting with ClubPIU, got %q", c.Title)
			}
		}
	}
	if !foundFallbackTitle {
		t.Fatal("expected slot freed by delete to allow new auto-saved clip")
	}
}

func TestResolveAutoSaveSongPlayersFallbacksAndWalkAwayGuard(t *testing.T) {
	base := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	song := cloudstore.DVRSongAnnotation{
		StartTime: base,
		EndTime:   base.Add(2 * time.Minute),
		Title:     "Solo",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "", Side: 1, Chart: "S20", Score: 950000}},
	}
	anns := []cloudstore.DVRAnnotation{
		// P1 tag was seen overlapping the song (missed on Stage Result) -> should fill P1.
		{StartTime: base.Add(-10 * time.Second), EndTime: base.Add(time.Minute), Side: 1, RawTags: []string{"ALICE#1111"}},
		// P2 played earlier and left 20s before song started -> MUST NOT be attributed to solo P1 song.
		{StartTime: base.Add(-5 * time.Minute), EndTime: base.Add(-20 * time.Second), Side: 2, RawTags: []string{"BOB#2222"}},
	}
	got := resolveAutoSaveSongPlayers(song, anns)
	if len(got) != 1 || got[0].Side != 1 || got[0].RawTag != "ALICE#1111" || got[0].Chart != "S20" {
		t.Fatalf("unexpected fallback resolution: %+v", got)
	}

	// Side 2 spanning the full song IS attributed even when missing from Stage Result.
	annsSpan := []cloudstore.DVRAnnotation{
		anns[0],
		{StartTime: base.Add(5 * time.Second), EndTime: base.Add(2*time.Minute + 5*time.Second), Side: 2, RawTags: []string{"BOB#2222"}},
	}
	got2 := resolveAutoSaveSongPlayers(song, annsSpan)
	if len(got2) != 2 || got2[1].Side != 2 || got2[1].RawTag != "BOB#2222" {
		t.Fatalf("expected spanning P2 fallback, got %+v", got2)
	}

	// Empty players array still enforces the spanning guard so walked-away players are not attributed to a guest's song.
	emptySong := cloudstore.DVRSongAnnotation{StartTime: base, EndTime: base.Add(2 * time.Minute), Title: "BlankPlayers"}
	if got3 := resolveAutoSaveSongPlayers(emptySong, anns); len(got3) != 0 {
		t.Fatalf("expected walked-away/partial players not to be attributed to empty-players song, got %+v", got3)
	}
	if got4 := resolveAutoSaveSongPlayers(emptySong, annsSpan); len(got4) != 1 || got4[0].Side != 2 || got4[0].RawTag != "BOB#2222" {
		t.Fatalf("expected spanning player to be attributed when players slice is empty, got %+v", got4)
	}
}

func TestAutoSaveAccessControlOptOutPriorityAndAPIs(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Alice is approved; Bob is pending (must be skipped).
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1111", true, now.Add(-30*time.Minute))
	if err := env.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: env.arcade.Slug, UserSub: "sub-bob", DisplayName: "Bob"}); err != nil {
		t.Fatal(err)
	}
	_ = env.store.SetArcadeProfileGameTag(ctx, env.arcade.Slug, "sub-bob", "piu_phoenix_2", "BOB#2222")
	env.setLegacyProfileState(t, "sub-bob", map[string]time.Time{"piu_phoenix_2": now.Add(-30 * time.Minute)}, true, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-bob", cloudstore.PlayerAccess{Status: cloudstore.AccessPending})

	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-15 * time.Minute), EndTime: now}}
	song := cloudstore.DVRSongAnnotation{
		StartTime: now.Add(-5 * time.Minute),
		EndTime:   now.Add(-3 * time.Minute),
		Title:     "AuthCheck",
		Players: []cloudstore.DVRSongPlayer{
			{RawTag: "ALICE#1111", Side: 1, Chart: "S17", Score: 900000},
			{RawTag: "BOB#2222", Side: 2, Chart: "S17", Score: 900000},
		},
	}

	// Admin opts cab out -> nobody gets a clip.
	code, _ := env.putJSON(t, env.ownerCl, "/api/arcades/"+env.arcade.Slug+"/admin/cabs/"+env.cab.ID, map[string]any{
		"auto_save_disabled": true,
	})
	if code != http.StatusOK {
		t.Fatalf("admin update cab opt-out status = %d", code)
	}
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("opted-out cab must not auto-save: %+v", clips)
	}

	// With the cab back on, Alice still gets nothing while her auto-save permission is off.
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})
	env.putJSON(t, env.ownerCl, "/api/arcades/"+env.arcade.Slug+"/admin/cabs/"+env.cab.ID, map[string]any{
		"auto_save_disabled": false,
	})
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("auto-saved without permission: %+v", clips)
	}
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, AutoSave: true})

	// Re-enable cab -> Alice gets clip, pending Bob does not.
	env.putJSON(t, env.ownerCl, "/api/arcades/"+env.arcade.Slug+"/admin/cabs/"+env.cab.ID, map[string]any{
		"auto_save_disabled": false,
	})
	env.postTimeline(t, chunks, nil, []cloudstore.DVRSongAnnotation{song})
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10); len(clips) != 1 {
		t.Fatalf("expected Alice clip after re-enabling cab, got %d", len(clips))
	}
	if clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-bob", env.arcade.Slug, 10); len(clips) != 0 {
		t.Fatalf("pending Bob must not receive auto-saved clip, got %+v", clips)
	}

	// Heartbeat returns manual clip ahead of older auto-saved clip.
	if err := env.store.CreateClip(ctx, cloudstore.Clip{
		ID: "manual-urgent", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-alice",
		Title: "Manual Urgent", Status: cloudstore.ClipStatusQueued, AutoSaved: false,
		CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	hbReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/heartbeat", bytes.NewBufferString(`{"obs_connected":true,"recording_active":true}`))
	hbReq.Header.Set("Authorization", "Bearer "+env.cabToken)
	hbReq.Header.Set("Content-Type", "application/json")
	hbResp, err := http.DefaultClient.Do(hbReq)
	if err != nil || hbResp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat failed: status=%v err=%v", hbResp.StatusCode, err)
	}
	var hb struct {
		PendingClips []cloudstore.Clip `json:"pending_clips"`
	}
	_ = json.NewDecoder(hbResp.Body).Decode(&hb)
	_ = hbResp.Body.Close()
	if len(hb.PendingClips) != 2 || hb.PendingClips[0].ID != "manual-urgent" || !hb.PendingClips[1].AutoSaved {
		t.Fatalf("expected manual clip before auto-saved in heartbeat: %+v", hb.PendingClips)
	}

	// Empty or auto_save_sessions-only profile PUT returns 400; display_name works; /me drops auto_save_sessions.
	badCode, _ := env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{})
	if badCode != http.StatusBadRequest {
		t.Fatalf("empty profile PUT status = %d, want 400", badCode)
	}
	optCode, _ := env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{"auto_save_sessions": false})
	if optCode != http.StatusBadRequest {
		t.Fatalf("auto_save_sessions-only profile PUT status = %d, want 400", optCode)
	}
	okCode, profRes := env.putJSON(t, env.aliceCl, "/api/arcades/"+env.arcade.Slug+"/profile", map[string]any{
		"display_name": "AliceUpdated",
	})
	if okCode != http.StatusOK || profRes["display_name"] != "AliceUpdated" {
		t.Fatalf("profile PUT = (%d, %+v)", okCode, profRes)
	}
	if _, hasOpt := profRes["auto_save_sessions"]; hasOpt {
		t.Fatalf("profile PUT response must not include auto_save_sessions: %+v", profRes)
	}

	meResp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me")
	if err != nil || meResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /me failed: %v", err)
	}
	defer meResp.Body.Close()
	var me struct {
		SupportedGames []struct {
			ID string `json:"id"`
		} `json:"supported_games"`
		User map[string]any `json:"user"`
	}
	if err := json.NewDecoder(meResp.Body).Decode(&me); err != nil {
		t.Fatalf("decode /me: %v", err)
	}
	if _, hasOpt := me.User["auto_save_sessions"]; hasOpt {
		t.Fatalf("/me user must not include auto_save_sessions: %+v", me.User)
	}
	tags, _ := me.User["game_tags"].(map[string]any)
	if tags["piu_phoenix_2"] != "ALICE#1111" || len(me.SupportedGames) == 0 {
		t.Fatalf("unexpected /me payload: %+v", me)
	}
}

func TestAutoSaveSongOutcomesAndPaddedRanges(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-30*time.Minute))

	players := []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S21"}}
	failedEnd := now.Add(-8 * time.Minute)
	unnamedEnd := now.Add(-2 * time.Minute)
	songs := []cloudstore.DVRSongAnnotation{
		{StartTime: failedEnd.Add(-time.Minute), EndTime: failedEnd, TailSec: 5, ResultAt: failedEnd.Add(-20 * time.Second), Outcome: cloudstore.SongOutcomeFailed, Title: "Halcyon", Players: players},
		{StartTime: now.Add(-6 * time.Minute), EndTime: now.Add(-5 * time.Minute), Outcome: cloudstore.SongOutcomeEndedEarly, Title: "Reset", Players: players},
		// No title or players, and recording stopped inside the padding.
		{StartTime: unnamedEnd.Add(-time.Minute), EndTime: unnamedEnd, TailSec: 5, Outcome: cloudstore.SongOutcomeFailed},
	}
	anns := []cloudstore.DVRAnnotation{{StartTime: now.Add(-4 * time.Minute), EndTime: unnamedEnd.Add(-5 * time.Second), Side: 1, RawTags: []string{"ALICE#1234"}}}
	chunkEnd := unnamedEnd.Add(-3 * time.Second)
	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-15 * time.Minute), EndTime: chunkEnd}}
	if err := env.store.UpdateCabHeartbeat(ctx, env.cab.ID, cloudstore.CabHeartbeat{OBSConnected: true, SeenAt: now}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	env.postTimeline(t, chunks, anns, songs)

	tl, err := env.store.GetCabTimeline(ctx, env.cab.ID)
	if err != nil || len(tl.Songs) != 3 || tl.Songs[1].Outcome != cloudstore.SongOutcomeEndedEarly || tl.Songs[0].TailSec != 5 {
		t.Fatalf("stored songs = %+v, err %v", tl.Songs, err)
	}
	clips, err := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	if err != nil || len(clips) != 2 {
		t.Fatalf("expected clips for the 2 failed songs only, got (%+v, %v)", clips, err)
	}
	for _, cl := range clips {
		req := httptest.NewRequest(http.MethodPost, "/daemon/v1/clips/"+cl.ID+"/claim", nil)
		req.Header.Set("Authorization", "Bearer "+env.cabToken)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		var claim struct {
			ThumbnailAt time.Time `json:"thumbnail_at"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &claim); err != nil {
			t.Fatalf("claim: %v (%s)", err, rec.Body)
		}
		wantThumb := unnamedEnd.Add(-6 * time.Second)
		if cl.Title == "ALICE Halcyon S21" {
			wantThumb = failedEnd.Add(-19 * time.Second)
		}
		if !claim.ThumbnailAt.Equal(wantThumb) {
			t.Fatalf("thumbnail of %q at %v, want %v", cl.Title, claim.ThumbnailAt, wantThumb)
		}
		if cl.Title == "ALICE Halcyon S21" {
			if !cl.EndTime.Equal(failedEnd) {
				t.Fatalf("padded song was padded again: end %v, want %v", cl.EndTime, failedEnd)
			}
		} else if !cl.EndTime.Equal(chunkEnd) {
			t.Fatalf("unexpected unnamed clip: %+v", cl)
		}
	}
}

// A clip keeps whether the player passed. Only a plate makes it a pass, so a score is not enough.
func TestAutoSaveKeepsTheResult(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1111", true, now.Add(-time.Hour))
	env.approvePlayer(t, "sub-bob", "Bob", "BOB#2222", true, now.Add(-time.Hour))

	song := func(minutesAgo int, title, outcome string, players ...cloudstore.DVRSongPlayer) cloudstore.DVRSongAnnotation {
		end := now.Add(-time.Duration(minutesAgo) * time.Minute)
		return cloudstore.DVRSongAnnotation{StartTime: end.Add(-2 * time.Minute), EndTime: end, Title: title, Outcome: outcome, Players: players}
	}
	alice := func(score int, result, plate string) cloudstore.DVRSongPlayer {
		return cloudstore.DVRSongPlayer{RawTag: "ALICE#1111", Side: 1, Chart: "D22", Score: score, Result: result, Plate: plate}
	}
	env.postTimeline(t,
		[]cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-30 * time.Minute), EndTime: now}},
		nil,
		[]cloudstore.DVRSongAnnotation{
			song(20, "Fail Screen", cloudstore.SongOutcomeFailed, alice(0, "", "")),
			song(16, "Versus", cloudstore.SongOutcomeFinished, alice(971_000, cloudstore.PlayerPassed, "TALENTED"),
				cloudstore.DVRSongPlayer{RawTag: "BOB#2222", Side: 2, Chart: "S21", Score: 333_000, Result: cloudstore.PlayerFailed}),
			song(12, "Unread Plate", cloudstore.SongOutcomeFinished, alice(987_000, cloudstore.PlayerPassed, "")),
			song(8, "Score Only", cloudstore.SongOutcomeFinished, alice(950_000, "", "")),
		},
	)
	results := func(sub string) map[string]string {
		clips, err := env.store.ListClipsByUserAndArcade(ctx, sub, env.arcade.Slug, 10)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, c := range clips {
			out[c.Title] = c.Result
			if name, _, _ := strings.Cut(c.Title, " "); c.Song == nil || c.Song.Player != name || c.Song.Chart == "" || !strings.Contains(c.Title, c.Song.Title) {
				t.Errorf("song of %q = %+v", c.Title, c.Song)
			}
		}
		return out
	}
	if got, want := results("sub-alice"), map[string]string{
		"ALICE Fail Screen D22":           cloudstore.PlayerFailed,
		"ALICE Versus D22 971k S TG":      cloudstore.PlayerPassed,
		"ALICE Unread Plate D22 987k SS+": cloudstore.PlayerPassed,
		"ALICE Score Only D22 950k AAA":   cloudstore.PlayerUnknown,
	}; !maps.Equal(got, want) {
		t.Errorf("Alice's clips = %q, want %q", got, want)
	}
	if got, want := results("sub-bob"), map[string]string{"BOB Versus S21 333k F": cloudstore.PlayerFailed}; !maps.Equal(got, want) {
		t.Errorf("Bob's clips = %q, want %q", got, want)
	}
}

func TestFormatAutoSaveClipTitle(t *testing.T) {
	nova := cloudstore.DVRSongPlayer{RawTag: "NOVA#7410", Chart: "S21", Score: 946612, Plate: "ROUGH"}
	bob := cloudstore.DVRSongPlayer{RawTag: "BOB#2222", Chart: "S21", Score: 333792}
	perfect := cloudstore.DVRSongPlayer{RawTag: "NOVA#7410", Chart: "D9", Score: 1_000_000, Plate: "PERFECT"}
	for _, tc := range []struct {
		song   string
		player cloudstore.DVRSongPlayer
		want   string
	}{
		{"Gargoyle", nova, "NOVA Gargoyle S21 946k AA+ RG"},
		{"Gargoyle", bob, "BOB Gargoyle S21 333k F"},
		{"Gargoyle", perfect, "NOVA Gargoyle D9 PG"},
		{"", nova, "NOVA S21 946k AA+ RG"},
		{strings.Repeat("x", 120), nova, "NOVA " + strings.Repeat("x", 79) + " S21 946k AA+ RG"},
	} {
		if got := formatAutoSaveClipTitle(tc.song, tc.player, "Cab", time.Time{}, time.UTC); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

type countingClaimStore struct {
	cloudstore.Store
	claimCalls atomic.Int64
	onList     func(userSub, arcadeSlug string)
}

func (s *countingClaimStore) ListAutoSaveClaims(ctx context.Context, claimIDs []string) (map[string]bool, error) {
	s.claimCalls.Add(1)
	return s.Store.ListAutoSaveClaims(ctx, claimIDs)
}

func (s *countingClaimStore) ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]cloudstore.Clip, error) {
	if s.onList != nil {
		s.onList(userSub, arcadeSlug)
	}
	return s.Store.ListClipsByUserAndArcade(ctx, userSub, arcadeSlug, limit)
}

func TestAutoSaveSkipsAlreadyClaimedSongsInMemoryAndAfterRestart(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	cs := &countingClaimStore{Store: env.store}
	env.srv.store = cs

	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-20*time.Minute))
	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now}}
	songs := []cloudstore.DVRSongAnnotation{{
		StartTime: now.Add(-5 * time.Minute),
		EndTime:   now.Add(-3 * time.Minute),
		Title:     "Cached Song",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 950000}},
	}}

	env.postTimeline(t, chunks, nil, songs)
	if got := cs.claimCalls.Load(); got != 1 {
		t.Fatalf("after 1st post, claimCalls = %d, want 1", got)
	}
	env.postTimeline(t, chunks, nil, songs)
	env.postTimeline(t, chunks, nil, songs)
	if got := cs.claimCalls.Load(); got != 1 {
		t.Fatalf("after repeated posts, claimCalls = %d, want 1", got)
	}

	// Simulate server restart: fresh Server on same store hits claim store once, then caches !claimed.
	restarted := New(cs, env.srv.google, env.srv.cfg)
	ts2 := httptest.NewServer(restarted)
	t.Cleanup(ts2.Close)
	env2 := *env
	env2.srv = restarted
	env2.ts = ts2

	env2.postTimeline(t, chunks, nil, songs)
	if got := cs.claimCalls.Load(); got != 2 {
		t.Fatalf("after 1st post post-restart, claimCalls = %d, want 2", got)
	}
	env2.postTimeline(t, chunks, nil, songs)
	if got := cs.claimCalls.Load(); got != 2 {
		t.Fatalf("after 2nd post post-restart, claimCalls = %d, want 2", got)
	}
}

// flakyClipStore runs hooks around saving a clip.
type flakyClipStore struct {
	cloudstore.Store
	before, after func(call int) error
	calls         int
}

func (s *flakyClipStore) CreateAutoSavedClip(ctx context.Context, c cloudstore.Clip, claimID string, claimExp time.Time) (bool, error) {
	s.calls++
	if s.before != nil {
		if err := s.before(s.calls); err != nil {
			return false, err
		}
	}
	saved, err := s.Store.CreateAutoSavedClip(ctx, c, claimID, claimExp)
	if s.after != nil && err == nil {
		err = s.after(s.calls)
	}
	return saved, err
}

func TestAutoSaveLosesNoSongWhenItIsCutOff(t *testing.T) {
	broken := errors.New("the database is away")
	for name, tc := range map[string]struct {
		hooks       func(s *flakyClipStore, hangUp func())
		first, next int // clips saved while things go wrong, and after that
		storeErrors int
	}{
		"the cab hangs up before a clip is saved": {
			hooks: func(s *flakyClipStore, hangUp func()) {
				s.before = func(int) error { hangUp(); return nil }
			},
			first: 1, next: 2,
		},
		"the cab hangs up while a clip is saved": {
			hooks: func(s *flakyClipStore, hangUp func()) {
				s.after = func(call int) error {
					if call == 2 {
						hangUp()
					}
					return nil
				}
			},
			first: 2, next: 1,
		},
		"the database fails once": {
			hooks: func(s *flakyClipStore, _ func()) {
				s.before = func(call int) error {
					if call == 2 {
						return broken
					}
					return nil
				}
			},
			first: 2, next: 1, storeErrors: 1,
		},
		"the database saves a clip but its reply gets lost": {
			hooks: func(s *flakyClipStore, _ func()) {
				s.after = func(call int) error {
					if call == 1 {
						return broken
					}
					return nil
				}
			},
			first: 2, next: 0, storeErrors: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newAutoSaveTestEnv(t)
			now := time.Now().UTC().Truncate(time.Second)
			env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-time.Hour))
			tl := cloudstore.CabTimeline{CabID: env.cab.ID, ArcadeSlug: env.arcade.Slug,
				Chunks: []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-30 * time.Minute), EndTime: now}}}
			for i := range 3 {
				start := now.Add(time.Duration(-20+4*i) * time.Minute)
				tl.Songs = append(tl.Songs, cloudstore.DVRSongAnnotation{StartTime: start, EndTime: start.Add(2 * time.Minute), Title: fmt.Sprintf("Song %d", i),
					Players: []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 950000}}})
			}
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			real := env.srv.store
			flaky := &flakyClipStore{Store: real}
			tc.hooks(flaky, hangUp)
			env.srv.store = flaky
			if got := env.srv.processAutoSaveSongs(ctx, env.cab, tl, now); got != tc.first {
				t.Errorf("saved %d clips while things went wrong, want %d", got, tc.first)
			}

			// The cab sends its songs again, also to a server that has restarted.
			env.srv.store = real
			clear(env.srv.autoSaveClaimed)
			if got := env.srv.processAutoSaveSongs(context.Background(), env.cab, tl, now); got != tc.next {
				t.Errorf("saved %d clips afterwards, want %d", got, tc.next)
			}
			clips, err := env.store.ListClipsByUserAndArcade(context.Background(), "sub-alice", env.arcade.Slug, 10)
			titles := map[string]bool{}
			for _, c := range clips {
				titles[c.Title] = true
			}
			if err != nil || len(clips) != 3 || len(titles) != 3 {
				t.Errorf("the player has %d clips of %d songs, want 3 of 3 (%v)", len(clips), len(titles), err)
			}
			skipped := 0
			for _, ev := range env.cabEvents(t) {
				if ev.Kind == events.AutoSaveSkipped && ev.Fields["reason"] == "store_error" {
					skipped++
				}
			}
			if skipped != tc.storeErrors {
				t.Errorf("%d songs were logged as not saved because of the database, want %d", skipped, tc.storeErrors)
			}
		})
	}
}

func TestAutoSaveMakesRoomEvenIfTheCabHangsUp(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-time.Hour))
	if err := env.store.UpdateCabSettings(ctx, env.cab.ID, cloudstore.CabSettings{MaxClipsPerUser: new(1)}); err != nil {
		t.Fatal(err)
	}
	cab, err := env.store.GetCab(ctx, env.cab.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.CreateClip(ctx, cloudstore.Clip{ID: "old", ArcadeSlug: env.arcade.Slug, CabID: cab.ID, UserSub: "sub-alice", Title: "Old",
		Status: cloudstore.ClipStatusReady, AutoSaved: true, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	cut, hangUp := context.WithCancel(ctx)
	defer hangUp()
	env.srv.store = &flakyClipStore{Store: env.srv.store, after: func(int) error { hangUp(); return nil }}
	env.srv.processAutoSaveSongs(cut, cab, cloudstore.CabTimeline{CabID: cab.ID, ArcadeSlug: env.arcade.Slug,
		Chunks: []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now}},
		Songs: []cloudstore.DVRSongAnnotation{{StartTime: now.Add(-5 * time.Minute), EndTime: now.Add(-3 * time.Minute), Title: "New",
			Players: []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 950000}}}}}, now)
	clips, err := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	if err != nil || len(clips) != 1 || clips[0].ID == "old" {
		t.Errorf("clips = %+v, %v", clips, err)
	}
}

func TestAutoSaveRetriesWhenFullManualShelfFreesSlot(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-20*time.Minute))
	maxTwo := 2
	if err := env.store.UpdateCabSettings(ctx, env.cab.ID, cloudstore.CabSettings{MaxClipsPerUser: &maxTwo}); err != nil {
		t.Fatalf("UpdateCabSettings: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := env.store.CreateClip(ctx, cloudstore.Clip{
			ID: fmt.Sprintf("manual-%d", i), ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-alice",
			Title: "Manual", Status: cloudstore.ClipStatusReady, AutoSaved: false,
			CreatedAt: now.Add(-time.Duration(i+1) * time.Minute), ExpiresAt: now.Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("seed manual clip %d: %v", i, err)
		}
	}

	chunks := []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-15 * time.Minute), EndTime: now}}
	songs := []cloudstore.DVRSongAnnotation{{
		StartTime: now.Add(-6 * time.Minute),
		EndTime:   now.Add(-4 * time.Minute),
		Title:     "Retry Me",
		Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S19", Score: 920000}},
	}}

	env.postTimeline(t, chunks, nil, songs)
	clips, _ := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	if len(clips) != 2 {
		t.Fatalf("expected 0 auto-saved clips when full of manual clips, got %d", len(clips))
	}

	if err := env.store.DeleteClip(ctx, "manual-0"); err != nil {
		t.Fatalf("DeleteClip: %v", err)
	}
	env.postTimeline(t, chunks, nil, songs)
	clips, _ = env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 10)
	foundAuto := false
	for _, cl := range clips {
		if cl.AutoSaved && strings.Contains(cl.Title, "Retry Me") {
			foundAuto = true
		}
	}
	if !foundAuto {
		t.Fatalf("expected song to be auto-saved after freeing a manual clip slot, got %+v", clips)
	}
}

func TestAutoSavePerPlayerLockDoesNotBlockOtherPlayers(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-20*time.Minute))
	bobCl, _ := loginClient(t, env.ts.URL, "bob", "return_to=/a/club-piu")
	env.approvePlayer(t, "sub-bob", "Bob", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-bob", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})

	aliceEntered := make(chan struct{})
	releaseAlice := make(chan struct{})
	cs := &countingClaimStore{
		Store: env.store,
		onList: func(userSub, _ string) {
			if userSub == "sub-alice" {
				select {
				case <-aliceEntered:
				default:
					close(aliceEntered)
				}
				<-releaseAlice
			}
		},
	}
	env.srv.store = cs

	tl := cloudstore.CabTimeline{
		CabID:      env.cab.ID,
		ArcadeSlug: env.arcade.Slug,
		Chunks:     []cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-15 * time.Minute), EndTime: now}},
		Songs: []cloudstore.DVRSongAnnotation{{
			StartTime: now.Add(-6 * time.Minute),
			EndTime:   now.Add(-4 * time.Minute),
			Title:     "Blocking Song",
			Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 900000}},
		}},
	}
	autoDone := make(chan struct{})
	go func() {
		defer close(autoDone)
		env.srv.processAutoSaveSongs(ctx, env.cab, tl, now)
	}()

	select {
	case <-aliceEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Alice auto-save to enter loadClipShelf")
	}

	bobBody, _ := json.Marshal(map[string]any{
		"start_time": now.Add(-2 * time.Minute).Format(time.RFC3339),
		"end_time":   now.Add(-1 * time.Minute).Format(time.RFC3339),
		"title":      "Bob Manual",
	})
	bobDone := make(chan int, 1)
	go func() {
		resp, err := bobCl.Post(env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/cabs/"+env.cab.ID+"/clips", "application/json", bytes.NewReader(bobBody))
		if err != nil {
			bobDone <- 0
			return
		}
		_ = resp.Body.Close()
		bobDone <- resp.StatusCode
	}()

	select {
	case status := <-bobDone:
		if status != http.StatusAccepted {
			t.Fatalf("Bob create clip status = %d, want 202", status)
		}
	case <-time.After(2 * time.Second):
		close(releaseAlice)
		<-autoDone
		t.Fatal("Bob manual clip creation blocked behind Alice auto-save")
	}

	close(releaseAlice)
	<-autoDone
}

func TestActiveAutoSaveClipServesPreviewThumbnail(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-30*time.Minute))
	bobCl, _ := loginClient(t, env.ts.URL, "bob", "return_to=/a/club-piu")
	env.approvePlayer(t, "sub-bob", "Bob", "", false, time.Time{})

	songStart := now.Add(-3 * time.Minute)
	autoClip := cloudstore.Clip{
		ID:         "auto-queued-1",
		ArcadeSlug: env.arcade.Slug,
		CabID:      env.cab.ID,
		CabName:    env.cab.Name,
		UserSub:    "sub-alice",
		Title:      "ALICE Gargoyle S21",
		StartTime:  songStart,
		EndTime:    songStart.Add(2 * time.Minute),
		Status:     cloudstore.ClipStatusQueued,
		AutoSaved:  true,
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
	}
	manualClip := cloudstore.Clip{
		ID:         "manual-queued-1",
		ArcadeSlug: env.arcade.Slug,
		CabID:      env.cab.ID,
		CabName:    env.cab.Name,
		UserSub:    "sub-alice",
		Title:      "Manual Queued",
		StartTime:  songStart,
		EndTime:    songStart.Add(time.Minute),
		Status:     cloudstore.ClipStatusQueued,
		AutoSaved:  false,
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
	}
	for _, cl := range []cloudstore.Clip{autoClip, manualClip} {
		if err := env.store.CreateClip(ctx, cl); err != nil {
			t.Fatal(err)
		}
	}

	// /me exposes ?preview=1 thumbnail URL for active auto-saved clip only.
	resp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me")
	if err != nil {
		t.Fatal(err)
	}
	var me struct {
		Clips []clipView `json:"clips"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&me)
	_ = resp.Body.Close()
	thumbs := map[string]string{}
	for _, cl := range me.Clips {
		thumbs[cl.ID] = cl.ThumbnailURL
	}
	wantSuffix := "/api/arcades/" + env.arcade.Slug + "/clips/auto-queued-1/thumbnail?preview=1"
	if thumbs["auto-queued-1"] != wantSuffix {
		t.Fatalf("auto clip thumbnail_url = %q, want %q", thumbs["auto-queued-1"], wantSuffix)
	}
	if thumbs["manual-queued-1"] != "" {
		t.Fatalf("manual queued clip should omit thumbnail_url, got %q", thumbs["manual-queued-1"])
	}

	// Attach a fake cab tunnel serving sprites/song-preview-<unix>.jpg.
	spritesDir := t.TempDir()
	previewBytes := []byte("fake-jpeg-preview")
	previewName := fmt.Sprintf("song-preview-%d.jpg", songStart.UTC().Unix())
	if err := os.WriteFile(filepath.Join(spritesDir, previewName), previewBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	tCtx, cancelT := context.WithCancel(context.Background())
	tc := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: env.ts.URL,
		Token:     env.cabToken,
		Logger:    slog.New(slog.DiscardHandler),
		Roots: map[string]tunnel.Root{
			tunnel.RootSprites: {Dir: func() string { return spritesDir }},
		},
	})
	go tc.Run(tCtx)
	t.Cleanup(func() {
		cancelT()
		env.srv.CloseTunnels()
	})
	for deadline := time.Now().Add(5 * time.Second); !env.srv.tunnels.Connected(env.cab.ID); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for tunnel")
		}
	}

	// Owner gets 200 with no-cache header.
	thumbResp, err := env.aliceCl.Get(env.ts.URL + wantSuffix)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(thumbResp.Body)
	_ = thumbResp.Body.Close()
	if thumbResp.StatusCode != http.StatusOK || !bytes.Equal(gotBytes, previewBytes) {
		t.Fatalf("owner preview = (%d %q), want (200 %q)", thumbResp.StatusCode, string(gotBytes), string(previewBytes))
	}
	if cc := thumbResp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Fatalf("expected no-cache on preview thumbnail, got %q", cc)
	}

	// Other user cannot read Alice's preview thumbnail.
	bobResp, err := bobCl.Get(env.ts.URL + wantSuffix)
	if err != nil {
		t.Fatal(err)
	}
	_ = bobResp.Body.Close()
	if bobResp.StatusCode != http.StatusNotFound && bobResp.StatusCode != http.StatusForbidden {
		t.Fatalf("other user preview = %d, want 404/403", bobResp.StatusCode)
	}
}

func TestAutoSaveClockSkew(t *testing.T) {
	for _, skew := range []time.Duration{0, 43500 * time.Millisecond, -43500 * time.Millisecond} {
		t.Run(skew.String(), func(t *testing.T) {
			env := newAutoSaveTestEnv(t)
			ctx := context.Background()
			serverNow := time.Now().UTC().Truncate(time.Second)
			linkedAt := serverNow.Add(-10 * time.Minute)
			env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, linkedAt)

			cabNow := serverNow.Add(skew)
			postTL := func(songStart, songEnd time.Time, title string) int {
				body, _ := json.Marshal(map[string]any{
					"chunks": []map[string]any{{
						"id":           "c1",
						"filename":     "2026-12-29_16-00-00.mkv",
						"start_time":   cabNow.Add(-20 * time.Minute).Format(time.RFC3339Nano),
						"end_time":     cabNow.Format(time.RFC3339Nano),
						"duration_sec": 1200,
					}},
					"songs": []map[string]any{{
						"start_time": songStart.Format(time.RFC3339Nano),
						"end_time":   songEnd.Format(time.RFC3339Nano),
						"result_at":  songEnd.Format(time.RFC3339Nano),
						"outcome":    "finished",
						"title":      title,
						"players":    []map[string]any{{"raw_tag": "ALICE#1234", "side": 1, "chart": "S18", "score": 950000}},
					}},
				})
				req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+env.cabToken)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Cab-Time", cabNow.Format(time.RFC3339Nano))
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("timeline HTTP %d", resp.StatusCode)
				}
				clips, err := env.store.ListClipsByUserAndArcade(ctx, "sub-alice", env.arcade.Slug, 20)
				if err != nil {
					t.Fatal(err)
				}
				return len(clips)
			}

			// Song ended 5s before linkedAt (in cab time): must NOT auto-save.
			preEnd := linkedAt.Add(skew).Add(-5 * time.Second)
			if got := postTL(preEnd.Add(-2*time.Minute), preEnd, "BeforeLink"); got != 0 {
				t.Fatalf("skew=%v: song before link created %d clips, want 0", skew, got)
			}
			// Song ended 1s before cabNow (less than 3s fast settle): must NOT auto-save yet.
			freshEnd := cabNow.Add(-1 * time.Second)
			if got := postTL(freshEnd.Add(-2*time.Minute), freshEnd, "TooFresh"); got != 0 {
				t.Fatalf("skew=%v: song within settle window created %d clips, want 0", skew, got)
			}
			// Song ended 10s before cabNow and well after linkedAt: MUST auto-save.
			readyEnd := cabNow.Add(-10 * time.Second)
			if got := postTL(readyEnd.Add(-2*time.Minute), readyEnd, "AfterLink"); got != 1 {
				t.Fatalf("skew=%v: eligible song created %d clips, want 1", skew, got)
			}
		})
	}
}

func TestAutoSaveRequiresFullRangeCoverage(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-30*time.Minute))

	songStart := now.Add(-5 * time.Minute)
	songEnd := now.Add(-3 * time.Minute)

	// Chunks have a 30s interior hole inside the song, even though the second chunk ends after songEnd.
	tl := cloudstore.CabTimeline{
		CabID:      env.cab.ID,
		ArcadeSlug: env.arcade.Slug,
		Chunks: []cloudstore.DVRChunkMeta{
			{ID: "c1", Filename: "2026-12-29_16-00-00.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: songStart.Add(30 * time.Second)},
			{ID: "c2", Filename: "2026-12-29_16-04-00.mkv", StartTime: songStart.Add(60 * time.Second), EndTime: now},
		},
		Songs: []cloudstore.DVRSongAnnotation{{
			StartTime: songStart,
			EndTime:   songEnd,
			ResultAt:  songEnd,
			Outcome:   cloudstore.SongOutcomeFinished,
			Title:     "Hole Song",
			Players:   []cloudstore.DVRSongPlayer{{RawTag: "ALICE#1234", Side: 1, Chart: "S18", Score: 900000}},
		}},
	}
	if created := env.srv.processAutoSaveSongs(ctx, env.cab, tl, now); created != 0 {
		t.Fatalf("created = %d, want 0 when chunks have a 30s interior hole", created)
	}

	// Filling the hole enables auto-save immediately.
	tl.Chunks = append(tl.Chunks, cloudstore.DVRChunkMeta{
		ID: "c-mid", Filename: "2026-12-29_16-03-00.mkv", StartTime: songStart.Add(30 * time.Second), EndTime: songStart.Add(60 * time.Second),
	})
	if created := env.srv.processAutoSaveSongs(ctx, env.cab, tl, now); created != 1 {
		t.Fatalf("created = %d, want 1 once hole is covered", created)
	}
}

func TestActiveAutoSaveClampedClipPreviewLookup(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1234", true, now.Add(-30*time.Minute))

	songStart := now.Add(-4 * time.Minute)
	songEnd := now.Add(-2 * time.Minute)
	clampedStart := songStart.Add(12 * time.Second)
	if err := env.store.UpsertCabTimeline(ctx, cloudstore.CabTimeline{
		CabID:      env.cab.ID,
		ArcadeSlug: env.arcade.Slug,
		Songs: []cloudstore.DVRSongAnnotation{{
			StartTime: songStart,
			EndTime:   songEnd,
			Title:     "Clamped Song",
		}},
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.CreateClip(ctx, cloudstore.Clip{
		ID:         "auto-clamped-1",
		ArcadeSlug: env.arcade.Slug,
		CabID:      env.cab.ID,
		CabName:    env.cab.Name,
		UserSub:    "sub-alice",
		Title:      "Clamped",
		StartTime:  clampedStart,
		EndTime:    songEnd.Add(3 * time.Second),
		Status:     cloudstore.ClipStatusQueued,
		AutoSaved:  true,
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	spritesDir := t.TempDir()
	wantBytes := []byte("preview-at-song-start")
	if err := os.WriteFile(filepath.Join(spritesDir, fmt.Sprintf("song-preview-%d.jpg", songStart.UTC().Unix())), wantBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	tCtx, cancelT := context.WithCancel(context.Background())
	tc := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: env.ts.URL,
		Token:     env.cabToken,
		Logger:    slog.New(slog.DiscardHandler),
		Roots: map[string]tunnel.Root{
			tunnel.RootSprites: {Dir: func() string { return spritesDir }},
		},
	})
	go tc.Run(tCtx)
	t.Cleanup(func() {
		cancelT()
		env.srv.CloseTunnels()
	})
	for deadline := time.Now().Add(5 * time.Second); !env.srv.tunnels.Connected(env.cab.ID); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for tunnel")
		}
	}

	resp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/clips/auto-clamped-1/thumbnail?preview=1")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, wantBytes) {
		t.Fatalf("clamped preview = (%d %q), want (200 %q)", resp.StatusCode, string(got), string(wantBytes))
	}
}
