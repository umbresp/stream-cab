package cloudserver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

var (
	superAdminInviteCodeRe = regexp.MustCompile(`^SA-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}$`)
	arcadeInviteCodeRe     = regexp.MustCompile(`^AR-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}$`)
	coAdminInviteCodeRe    = regexp.MustCompile(`^CO-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKLMNPQRSTUVWXYZ23456789]{4}$`)
)

func loginClient(t *testing.T, serverURL, code, query string) (*http.Client, *url.URL) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return loginWithExistingClient(t, cl, serverURL, code, query)
}

func loginWithExistingClient(t *testing.T, cl *http.Client, serverURL, code, query string) (*http.Client, *url.URL) {
	t.Helper()
	loginURL := serverURL + "/auth/google/login"
	if query != "" {
		loginURL += "?" + query
	}
	lr, err := cl.Get(loginURL)
	if err != nil {
		t.Fatalf("GET %s: %v", loginURL, err)
	}
	_ = lr.Body.Close()
	if lr.StatusCode != http.StatusFound {
		t.Fatalf("GET %s status = %d, want 302", loginURL, lr.StatusCode)
	}
	authLoc, err := lr.Location()
	if err != nil {
		t.Fatalf("login redirect location: %v", err)
	}
	cbURL := serverURL + "/auth/google/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(authLoc.Query().Get("state"))
	cb, err := cl.Get(cbURL)
	if err != nil {
		t.Fatalf("GET callback %s: %v", code, err)
	}
	_ = cb.Body.Close()
	if cb.StatusCode != http.StatusFound {
		t.Fatalf("callback %s status = %d, want 302", code, cb.StatusCode)
	}
	return cl, authLoc
}

func newMockGoogleServer(t *testing.T) *httptest.Server {
	t.Helper()
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.FormValue("code")
			if code == "" {
				code = "refreshed"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + code,
				"refresh_token": "ref-" + code,
				"expires_in":    3600,
			})
		case "/userinfo":
			// Deliberately return PII fields to prove the server ignores/drops them completely.
			users := map[string]map[string]any{
				"Bearer tok-super":    {"sub": "sub-super", "email": "super-secret@example.com", "name": "Super Secret", "picture": "https://lh3.googleusercontent.com/super"},
				"Bearer tok-owner-a":  {"sub": "sub-owner-a", "email": "ownera-secret@example.com", "name": "Owner A", "picture": "https://lh3.googleusercontent.com/ownera"},
				"Bearer tok-alice":    {"sub": "sub-alice", "email": "alice-secret@example.com", "name": "Alice Secret", "picture": "https://lh3.googleusercontent.com/alice"},
				"Bearer tok-alice-yt": {"sub": "sub-alice", "email": "alice-secret@example.com", "name": "Alice Secret", "picture": "https://lh3.googleusercontent.com/alice"},
				"Bearer tok-bob":      {"sub": "sub-bob", "email": "bob-secret@example.com", "name": "Bob Secret", "picture": "https://lh3.googleusercontent.com/bob"},
				"Bearer tok-stranger": {"sub": "sub-stranger", "email": "stranger-secret@example.com", "name": "Stranger Secret", "picture": "https://lh3.googleusercontent.com/stranger"},
			}
			u, ok := users[r.Header.Get("Authorization")]
			if !ok {
				http.Error(w, "unknown token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(u)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockGoogle.Close)
	return mockGoogle
}

func assertNoPII(t *testing.T, label, payload string) {
	t.Helper()
	for _, needle := range []string{"secret@example.com", "Alice Secret", "Bob Secret", "Super Secret", "lh3.googleusercontent.com"} {
		if strings.Contains(payload, needle) {
			t.Fatalf("%s leaked PII %q: %s", label, needle, payload)
		}
	}
}

func TestZeroPIIAuthInvitesAndPrivateClips(t *testing.T) {
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "central-cid",
		ClientSecret: "central-csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	if err := st.AddSuperAdmin(context.Background(), "sub-super"); err != nil {
		t.Fatalf("AddSuperAdmin: %v", err)
	}
	cloudSrv := New(st, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
		Logger:        logger,
		CacheDir:      filepath.Join(dir, "cache"),
	})
	t.Cleanup(cloudSrv.CloseTunnels)
	ts := httptest.NewServer(cloudSrv)
	defer ts.Close()

	superCl, _ := loginClient(t, ts.URL, "super", "return_to=/admin")
	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/admin")
	aliceCl, aliceAuthURL := loginClient(t, ts.URL, "alice", "return_to=/club-arcade")
	bobCl, _ := loginClient(t, ts.URL, "bob", "return_to=/club-arcade")
	strangerCl, _ := loginClient(t, ts.URL, "stranger", "return_to=/club-arcade")

	// Default sign-in uses openid only without force consent.
	if got := aliceAuthURL.Query().Get("scope"); got != auth.ScopeSignIn {
		t.Fatalf("sign-in scope = %q, want %q", got, auth.ScopeSignIn)
	}
	if got := aliceAuthURL.Query().Get("prompt"); got != "select_account" {
		t.Fatalf("sign-in prompt = %q, want select_account", got)
	}

	// 1. Super-admin creates arcade_create invite.
	invResp, err := superCl.Post(ts.URL+"/api/platform/invites", "application/json", bytes.NewBufferString(`{"label":"Club Owner"}`))
	if err != nil || invResp.StatusCode != http.StatusCreated {
		t.Fatalf("create invite failed: status=%v err=%v", invResp.StatusCode, err)
	}
	var invOut struct {
		Invite cloudstore.InviteCode `json:"invite"`
	}
	_ = json.NewDecoder(invResp.Body).Decode(&invOut)
	_ = invResp.Body.Close()
	if !arcadeInviteCodeRe.MatchString(invOut.Invite.Code) {
		t.Fatalf("unexpected arcade invite code format: %q", invOut.Invite.Code)
	}

	// 2. Non-super cannot create arcade without or with bogus invite; valid invite redeems once.
	noInv, _ := ownerCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"name":"Club Arcade","slug":"club-arcade"}`))
	_ = noInv.Body.Close()
	if noInv.StatusCode != http.StatusForbidden {
		t.Fatalf("create arcade without invite = %d, want 403", noInv.StatusCode)
	}
	badInv, _ := ownerCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewBufferString(`{"invite_code":"AR-AAAA-BBBB","name":"Club Arcade","slug":"club-arcade"}`))
	_ = badInv.Body.Close()
	if badInv.StatusCode != http.StatusForbidden {
		t.Fatalf("create arcade with bad invite = %d, want 403", badInv.StatusCode)
	}

	arcBody, _ := json.Marshal(map[string]any{
		"invite_code":  invOut.Invite.Code,
		"name":         "Club Arcade",
		"slug":         "club-arcade",
		"timezone":     "America/Los_Angeles",
		"title_prefix": "Club Night",
	})
	arcResp, err := ownerCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewReader(arcBody))
	if err != nil || arcResp.StatusCode != http.StatusCreated {
		t.Fatalf("create arcade with valid invite = %d (err=%v), want 201", arcResp.StatusCode, err)
	}
	_ = arcResp.Body.Close()

	// Reusing invite code fails.
	reuseBody, _ := json.Marshal(map[string]any{
		"invite_code": invOut.Invite.Code,
		"name":        "Second Arc",
		"slug":        "second-arc",
	})
	reuseResp, _ := bobCl.Post(ts.URL+"/api/platform/arcades", "application/json", bytes.NewReader(reuseBody))
	_ = reuseResp.Body.Close()
	if reuseResp.StatusCode != http.StatusForbidden {
		t.Fatalf("reuse invite = %d, want 403", reuseResp.StatusCode)
	}

	// 3. Operator creates cab.
	cabResp, err := ownerCl.Post(ts.URL+"/api/arcades/club-arcade/admin/cabs", "application/json",
		bytes.NewBufferString(`{"id":"club-cab-1","name":"Club Cab #1"}`))
	if err != nil || cabResp.StatusCode != http.StatusCreated {
		t.Fatalf("create cab failed: status=%v err=%v", cabResp.StatusCode, err)
	}
	_ = cabResp.Body.Close()
	cabToken := pairTestPC(t, ts.URL, ownerCl, "club-arcade", "club-cab-1")

	// 4. Alice sees access status "none" and zero PII in /me.
	meResp, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/me")
	meRaw, _ := io.ReadAll(meResp.Body)
	_ = meResp.Body.Close()
	assertNoPII(t, "arcade/me", string(meRaw))
	var meData struct {
		User struct {
			Sub              string     `json:"sub"`
			YouTubeConnected bool       `json:"youtube_connected"`
			Access           accessView `json:"access"`
		} `json:"user"`
		Cabs []cabView `json:"cabs"`
	}
	_ = json.Unmarshal(meRaw, &meData)
	if meData.User.Sub != "sub-alice" || len(meData.Cabs) != 0 || meData.User.Access != (accessView{Status: "none", LiveViewLevel: "none"}) {
		t.Fatalf("unexpected arcade/me: %s", string(meRaw))
	}

	// Unjoined player cannot read timeline.
	tlUnauth, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	_ = tlUnauth.Body.Close()
	if tlUnauth.StatusCode != http.StatusForbidden {
		t.Fatalf("unjoined timeline = %d, want 403", tlUnauth.StatusCode)
	}

	// 5. Join validation: bad display name -> 400, valid display name -> pending.
	badName, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/join", "application/json",
		bytes.NewBufferString(`{"display_name":"   "}`))
	_ = badName.Body.Close()
	if badName.StatusCode != http.StatusBadRequest {
		t.Fatalf("blank display_name join = %d, want 400", badName.StatusCode)
	}
	longName := strings.Repeat("a", 41)
	tooLong, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/join", "application/json",
		bytes.NewBufferString(`{"display_name":"`+longName+`"}`))
	_ = tooLong.Body.Close()
	if tooLong.StatusCode != http.StatusBadRequest {
		t.Fatalf("41-rune display_name join = %d, want 400", tooLong.StatusCode)
	}

	joinOK, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Alice"}`))
	var joinOut struct {
		DisplayName string     `json:"display_name"`
		Access      accessView `json:"access"`
	}
	_ = json.NewDecoder(joinOK.Body).Decode(&joinOut)
	_ = joinOK.Body.Close()
	if joinOK.StatusCode != http.StatusOK || joinOut.Access != (accessView{Status: "pending", LiveViewLevel: "none"}) {
		t.Fatalf("valid join unexpected: %d %+v", joinOK.StatusCode, joinOut)
	}

	// Still blocked while pending.
	tlPending, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	_ = tlPending.Body.Close()
	if tlPending.StatusCode != http.StatusForbidden {
		t.Fatalf("pending timeline = %d, want 403", tlPending.StatusCode)
	}

	// Bob also joins.
	bobJoin, _ := bobCl.Post(ts.URL+"/api/arcades/club-arcade/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Bob"}`))
	_ = bobJoin.Body.Close()
	if bobJoin.StatusCode != http.StatusOK {
		t.Fatalf("bob join = %d, want 200", bobJoin.StatusCode)
	}

	// Admin approves Alice & Bob.
	for _, sub := range []string{"sub-alice", "sub-bob"} {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/club-arcade/admin/players/"+sub,
			bytes.NewBufferString(`{"status":"approved","live_view":true}`))
		resp, err := ownerCl.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("approve %s failed: status=%v err=%v", sub, resp.StatusCode, err)
		}
		_ = resp.Body.Close()
	}

	// Approved Alice can update display_name without PIN.
	renameResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Alice PIU"}`))
	var renameOut struct {
		DisplayName string     `json:"display_name"`
		Access      accessView `json:"access"`
	}
	_ = json.NewDecoder(renameResp.Body).Decode(&renameOut)
	_ = renameResp.Body.Close()
	if renameResp.StatusCode != http.StatusOK || renameOut.Access != (accessView{Status: "approved", AutoSave: true, LiveView: true, LiveViewLevel: "full"}) || renameOut.DisplayName != "Alice PIU" {
		t.Fatalf("approved rename unexpected: %d %+v", renameResp.StatusCode, renameOut)
	}

	// 6. Daemon heartbeat, sprite PUT, and DVR timeline sync.
	daemonDo := func(method, path string, body io.Reader, ct string) *http.Response {
		req, _ := http.NewRequest(method, ts.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+cabToken)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("daemon %s %s: %v", method, path, err)
		}
		return resp
	}

	hbResp := daemonDo(http.MethodPost, "/daemon/v1/heartbeat", bytes.NewBufferString(`{
		"obs_connected": true,
		"recording_active": true,
		"split_supported": true,
		"dvr_retention_hours": 6,
		"dvr_chunk_count": 1,
		"dvr_span_sec": 300,
		"obs_version": "30.2.3",
		"daemon_version": "v0.6.0-test"
	}`), "application/json")
	_ = hbResp.Body.Close()
	if hbResp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat = %d, want 200", hbResp.StatusCode)
	}

	// Start a tunnel client for club-cab-1 exposing local sprites and clips directories.
	cabSpritesDir := filepath.Join(dir, "cab-sprites")
	cabClipsDir := filepath.Join(dir, "cab-clips")
	if err := os.MkdirAll(cabSpritesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cabClipsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cabSpritesDir, "chunk123.jpg"), []byte("fake-jpeg-sprite"), 0o644); err != nil {
		t.Fatal(err)
	}
	tunClient := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: ts.URL,
		Token:     cabToken,
		Roots: map[string]tunnel.Root{
			tunnel.RootSprites: {Dir: func() string { return cabSpritesDir }},
			tunnel.RootClips:   {Dir: func() string { return cabClipsDir }},
		},
		Logger: slog.New(slog.DiscardHandler),
	})
	tunCtx, tunCancel := context.WithCancel(context.Background())
	tunDone := make(chan struct{})
	go func() { defer close(tunDone); tunClient.Run(tunCtx) }()
	t.Cleanup(func() { tunCancel(); <-tunDone })
	for deadline := time.Now().Add(10 * time.Second); !cloudSrv.tunnels.Connected("club-cab-1"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for cab tunnel in lifecycle test")
		}
	}

	// Path-traversal sprite_file rejected on timeline push.
	badTL := daemonDo(http.MethodPost, "/daemon/v1/dvr/timeline", bytes.NewBufferString(`{
		"chunks":[{"id":"chunk123","filename":"c.mkv","sprite_file":"../secret.jpg"}]
	}`), "application/json")
	_ = badTL.Body.Close()
	if badTL.StatusCode != http.StatusBadRequest {
		t.Fatalf("path-traversal timeline = %d, want 400", badTL.StatusCode)
	}

	now := time.Now().UTC().Truncate(time.Second)
	tlJSON, _ := json.Marshal(map[string]any{
		"chunks": []map[string]any{
			{
				"id":                  "chunk123",
				"filename":            "chunk123.mkv",
				"start_time":          now.Add(-5 * time.Minute).Format(time.RFC3339),
				"end_time":            now.Format(time.RFC3339),
				"duration_sec":        300,
				"size_bytes":          100000,
				"sprite_file":         "chunk123.jpg",
				"sprite_cols":         10,
				"sprite_rows":         6,
				"sprite_tile_w":       240,
				"sprite_tile_h":       136,
				"sprite_interval_sec": 5,
				"sprite_frames":       60,
			},
		},
	})
	tlPush := daemonDo(http.MethodPost, "/daemon/v1/dvr/timeline", bytes.NewReader(tlJSON), "application/json")
	_ = tlPush.Body.Close()
	if tlPush.StatusCode != http.StatusOK {
		t.Fatalf("timeline push = %d, want 200", tlPush.StatusCode)
	}

	// Alice reads timeline and fetches sprite over the cab tunnel.
	tlResp, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	var tlData struct {
		Cab    cabView        `json:"cab"`
		Chunks []dvrChunkView `json:"chunks"`
	}
	_ = json.NewDecoder(tlResp.Body).Decode(&tlData)
	_ = tlResp.Body.Close()
	if tlResp.StatusCode != http.StatusOK || len(tlData.Chunks) != 1 || tlData.Chunks[0].SpriteURL != "/api/arcades/club-arcade/cabs/club-cab-1/dvr/chunks/chunk123/sprite" {
		t.Fatalf("timeline GET unexpected: %d %+v", tlResp.StatusCode, tlData)
	}
	spGet, _ := aliceCl.Get(ts.URL + tlData.Chunks[0].SpriteURL)
	spBytes, _ := io.ReadAll(spGet.Body)
	_ = spGet.Body.Close()
	if spGet.StatusCode != http.StatusOK || string(spBytes) != "fake-jpeg-sprite" {
		t.Fatalf("sprite GET unexpected: %d %q", spGet.StatusCode, string(spBytes))
	}

	// 7. split_now command + 15s rate limit (429 with Retry-After).
	split1, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/dvr/split", "application/json", nil)
	splitRaw, _ := io.ReadAll(split1.Body)
	_ = split1.Body.Close()
	var splitOut struct {
		Command cloudstore.Command `json:"command"`
	}
	_ = json.Unmarshal(splitRaw, &splitOut)
	if split1.StatusCode != http.StatusAccepted || splitOut.Command.Type != "split_now" || splitOut.Command.RequestedBySub != "" {
		t.Fatalf("split1 unexpected: %d %s", split1.StatusCode, string(splitRaw))
	}
	if strings.Contains(string(splitRaw), "requested_by_sub") {
		t.Fatalf("split1 leaked requested_by_sub: %s", string(splitRaw))
	}
	storedSplit, err := st.GetCommand(context.Background(), splitOut.Command.ID)
	if err != nil || storedSplit.RequestedBySub != "sub-alice" {
		t.Fatalf("stored split command unexpected: %+v err=%v", storedSplit, err)
	}
	split2, _ := bobCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/dvr/split", "application/json", nil)
	var split2Body map[string]any
	_ = json.NewDecoder(split2.Body).Decode(&split2Body)
	_ = split2.Body.Close()
	if split2.StatusCode != http.StatusTooManyRequests || split2.Header.Get("Retry-After") == "" {
		t.Fatalf("split2 expected 429 + Retry-After, got %d hdr=%q body=%+v", split2.StatusCode, split2.Header.Get("Retry-After"), split2Body)
	}

	// Stranger cannot read command (403); Alice can (200).
	stCmd, _ := strangerCl.Get(ts.URL + "/api/arcades/club-arcade/commands/" + splitOut.Command.ID)
	_ = stCmd.Body.Close()
	if stCmd.StatusCode != http.StatusForbidden {
		t.Fatalf("stranger GET command = %d, want 403", stCmd.StatusCode)
	}
	alCmd, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/commands/" + splitOut.Command.ID)
	alCmdRaw, _ := io.ReadAll(alCmd.Body)
	_ = alCmd.Body.Close()
	if alCmd.StatusCode != http.StatusOK {
		t.Fatalf("alice GET command = %d, want 200", alCmd.StatusCode)
	}
	if strings.Contains(string(alCmdRaw), "requested_by_sub") || strings.Contains(string(alCmdRaw), "sub-alice") {
		t.Fatalf("GET command leaked requester sub: %s", string(alCmdRaw))
	}
	cmdRun := daemonDo(http.MethodPost, "/daemon/v1/commands/"+splitOut.Command.ID+"/result", bytes.NewBufferString(`{"status":"running"}`), "application/json")
	_ = cmdRun.Body.Close()
	if cmdRun.StatusCode != http.StatusOK {
		t.Fatalf("command running = %d, want 200", cmdRun.StatusCode)
	}
	cmdDone := daemonDo(http.MethodPost, "/daemon/v1/commands/"+splitOut.Command.ID, bytes.NewBufferString(`{"status":"done"}`), "application/json")
	_ = cmdDone.Body.Close()
	if cmdDone.StatusCode != http.StatusOK {
		t.Fatalf("command done alias = %d, want 200", cmdDone.StatusCode)
	}

	// 8. Private clip extraction (25 min — no max cap!), privacy enforcement, download disposition, and YouTube upload.
	tooShort, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/clips", "application/json", bytes.NewBufferString(`{
		"start_time":"`+now.Add(-500*time.Millisecond).Format(time.RFC3339Nano)+`",
		"end_time":"`+now.Format(time.RFC3339Nano)+`"
	}`))
	_ = tooShort.Body.Close()
	if tooShort.StatusCode != http.StatusBadRequest {
		t.Fatalf("sub-1s clip = %d, want 400", tooShort.StatusCode)
	}

	clipReqBody, _ := json.Marshal(map[string]any{
		"start_time": now.Add(-25 * time.Minute).Format(time.RFC3339),
		"end_time":   now.Format(time.RFC3339),
		"title":      "Long Session: Finals!",
	})
	clipResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/cabs/club-cab-1/clips", "application/json", bytes.NewReader(clipReqBody))
	var clipOut struct {
		Clip cloudstore.Clip `json:"clip"`
	}
	_ = json.NewDecoder(clipResp.Body).Decode(&clipOut)
	_ = clipResp.Body.Close()
	if clipResp.StatusCode != http.StatusAccepted || clipOut.Clip.DurationSec != 1500 || clipOut.Clip.Status != cloudstore.ClipStatusQueued {
		t.Fatalf("create clip unexpected: %d %+v", clipResp.StatusCode, clipOut)
	}

	// Daemon claims clip, writes local clip file on cab PC, and marks ready (zero cloud upload).
	claimResp := daemonDo(http.MethodPost, "/daemon/v1/clips/"+clipOut.Clip.ID+"/claim", nil, "application/json")
	var claimBody struct {
		ClipID string `json:"clip_id"`
		Title  string `json:"title"`
	}
	_ = json.NewDecoder(claimResp.Body).Decode(&claimBody)
	_ = claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK || claimBody.ClipID != clipOut.Clip.ID {
		t.Fatalf("claim clip unexpected: %d %+v", claimResp.StatusCode, claimBody)
	}
	if err := os.WriteFile(filepath.Join(cabClipsDir, clipOut.Clip.ID+".mp4"), []byte("private-mp4-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	okProgBody, _ := json.Marshal(map[string]any{
		"status":         "ready",
		"status_detail":  "Ready to preview & download",
		"size_bytes":     len("private-mp4-data"),
		"bytes_uploaded": len("private-mp4-data"),
		"duration_sec":   1500,
	})
	okProg := daemonDo(http.MethodPost, "/daemon/v1/clips/"+clipOut.Clip.ID+"/progress", bytes.NewReader(okProgBody), "application/json")
	_ = okProg.Body.Close()
	if okProg.StatusCode != http.StatusOK {
		t.Fatalf("clip progress ready = %d, want 200", okProg.StatusCode)
	}

	// Owner sees video_url & download_url; downloads work with Content-Disposition.
	aliceMeResp, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/me")
	var aliceMe struct {
		Clips []clipView `json:"clips"`
	}
	_ = json.NewDecoder(aliceMeResp.Body).Decode(&aliceMe)
	_ = aliceMeResp.Body.Close()
	if len(aliceMe.Clips) != 1 || aliceMe.Clips[0].DownloadURL != aliceMe.Clips[0].VideoURL+"?download=1" {
		t.Fatalf("alice clips unexpected: %+v", aliceMe.Clips)
	}

	vidGet, _ := aliceCl.Get(ts.URL + aliceMe.Clips[0].VideoURL)
	vidData, _ := io.ReadAll(vidGet.Body)
	_ = vidGet.Body.Close()
	if vidGet.StatusCode != http.StatusOK || string(vidData) != "private-mp4-data" {
		t.Fatalf("alice video GET = %d %q", vidGet.StatusCode, string(vidData))
	}
	dlGet, _ := aliceCl.Get(ts.URL + aliceMe.Clips[0].DownloadURL)
	_ = dlGet.Body.Close()
	cd := dlGet.Header.Get("Content-Disposition")
	if dlGet.StatusCode != http.StatusOK || cd != `attachment; filename="Long-Session-Finals.mp4"` {
		t.Fatalf("download disposition = %q (status=%d)", cd, dlGet.StatusCode)
	}

	// Bob (another approved member on the SAME cab!) CANNOT see or access Alice's private clip (404).
	bobMeResp, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/me")
	var bobMe struct {
		Clips []clipView `json:"clips"`
	}
	_ = json.NewDecoder(bobMeResp.Body).Decode(&bobMe)
	_ = bobMeResp.Body.Close()
	if len(bobMe.Clips) != 0 {
		t.Fatalf("bob saw alice's private clip: %+v", bobMe.Clips)
	}
	bobVid, _ := bobCl.Get(ts.URL + aliceMe.Clips[0].VideoURL)
	_ = bobVid.Body.Close()
	if bobVid.StatusCode != http.StatusNotFound {
		t.Fatalf("bob GET alice's clip video = %d, want 404", bobVid.StatusCode)
	}
	bobUp, _ := bobCl.Post(ts.URL+"/api/arcades/club-arcade/clips/"+clipOut.Clip.ID+"/upload", "application/json", nil)
	_ = bobUp.Body.Close()
	if bobUp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob upload alice's clip = %d, want 404", bobUp.StatusCode)
	}

	// Expired clip returns 404 and is omitted from /me.
	expired := cloudstore.Clip{
		ID:         "expired-clip-1",
		ArcadeSlug: "club-arcade",
		CabID:      "club-cab-1",
		UserSub:    "sub-alice",
		Title:      "Expired",
		Status:     cloudstore.ClipStatusReady,
		ExpiresAt:  now.Add(-time.Minute),
	}
	if err := st.CreateClip(context.Background(), expired); err != nil {
		t.Fatal(err)
	}
	expVid, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/clips/expired-clip-1/video")
	_ = expVid.Body.Close()
	if expVid.StatusCode != http.StatusNotFound {
		t.Fatalf("expired clip video = %d, want 404", expVid.StatusCode)
	}

	// Upload without YouTube scope returns 401 youtube_not_connected.
	noYT, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/clips/"+clipOut.Clip.ID+"/upload", "application/json", nil)
	var noYTBody map[string]any
	_ = json.NewDecoder(noYT.Body).Decode(&noYTBody)
	_ = noYT.Body.Close()
	if noYT.StatusCode != http.StatusUnauthorized || noYTBody["error_code"] != "youtube_not_connected" {
		t.Fatalf("upload without YT = %d %+v", noYT.StatusCode, noYTBody)
	}

	// Connect YouTube scope for club-arcade (decoupled from sign-in identity) and upload clip with custom title.
	_, ytAuthURL := loginWithExistingClient(t, aliceCl, ts.URL, "alice-yt", "arcade=club-arcade&scope=youtube&return_to=/club-arcade")
	if got := ytAuthURL.Query().Get("scope"); got != auth.ScopeYouTubeUploadOnly {
		t.Fatalf("youtube scope = %q, want %q", got, auth.ScopeYouTubeUploadOnly)
	}
	if got := ytAuthURL.Query().Get("prompt"); got != "consent select_account" {
		t.Fatalf("youtube prompt = %q, want 'consent select_account'", got)
	}

	upResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/clips/"+clipOut.Clip.ID+"/upload", "application/json",
		bytes.NewBufferString(`{"title":"Custom YT Title"}`))
	var upOut struct {
		Job cloudstore.Job `json:"job"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&upOut)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusAccepted || upOut.Job.Title != "Custom YT Title" || upOut.Job.ClipID != clipOut.Clip.ID {
		t.Fatalf("upload clip unexpected: %d %+v", upResp.StatusCode, upOut)
	}

	// Daemon claims job, reports progress, fails once, Alice retries, daemon completes.
	jClaim := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/claim", nil, "application/json")
	var jClaimBody struct {
		JobID       string `json:"job_id"`
		ClipID      string `json:"clip_id"`
		Title       string `json:"title"`
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(jClaim.Body).Decode(&jClaimBody)
	_ = jClaim.Body.Close()
	if jClaim.StatusCode != http.StatusOK || jClaimBody.ClipID != clipOut.Clip.ID || jClaimBody.AccessToken != "tok-alice-yt" {
		t.Fatalf("job claim unexpected: %d %+v", jClaim.StatusCode, jClaimBody)
	}
	jFail := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/fail", bytes.NewBufferString(`{"error_code":"network","error_message":"timeout"}`), "application/json")
	_ = jFail.Body.Close()
	if jFail.StatusCode != http.StatusOK {
		t.Fatalf("job fail = %d, want 200", jFail.StatusCode)
	}
	retryResp, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/jobs/"+upOut.Job.ID+"/retry", "application/json", nil)
	_ = retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusAccepted {
		t.Fatalf("job retry = %d, want 202", retryResp.StatusCode)
	}
	jClaim2 := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/claim", nil, "application/json")
	_ = jClaim2.Body.Close()
	jDone := daemonDo(http.MethodPost, "/daemon/v1/jobs/"+upOut.Job.ID+"/complete", bytes.NewBufferString(`{"youtube_video_id":"yt_clip_999","status_detail":"Uploaded!"}`), "application/json")
	_ = jDone.Body.Close()
	if jDone.StatusCode != http.StatusOK {
		t.Fatalf("job complete = %d, want 200", jDone.StatusCode)
	}

	// Admin blocks Alice -> immediately denied timeline and re-join.
	blkReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/club-arcade/admin/players/sub-alice",
		bytes.NewBufferString(`{"status":"blocked"}`))
	blkResp, _ := ownerCl.Do(blkReq)
	_ = blkResp.Body.Close()
	if blkResp.StatusCode != http.StatusOK {
		t.Fatalf("block alice = %d, want 200", blkResp.StatusCode)
	}
	blkTL, _ := aliceCl.Get(ts.URL + "/api/arcades/club-arcade/cabs/club-cab-1/dvr/timeline")
	_ = blkTL.Body.Close()
	if blkTL.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked timeline = %d, want 403", blkTL.StatusCode)
	}
	blkJoin, _ := aliceCl.Post(ts.URL+"/api/arcades/club-arcade/join", "application/json",
		bytes.NewBufferString(`{"display_name":"Alice Back"}`))
	_ = blkJoin.Body.Close()
	if blkJoin.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked rejoin = %d, want 403", blkJoin.StatusCode)
	}

	// An approved player is not an admin; promote/remove works at arcade level.
	playerOverview, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/admin/overview")
	_ = playerOverview.Body.Close()
	if playerOverview.StatusCode != http.StatusForbidden {
		t.Fatalf("player overview = %d, want 403", playerOverview.StatusCode)
	}

	// Promote Bob to Arcade Admin directly.
	addAdminResp, err := ownerCl.Post(ts.URL+"/api/arcades/club-arcade/admin/admins", "application/json",
		bytes.NewBufferString(`{"user_sub":"sub-bob"}`))
	if err != nil || addAdminResp.StatusCode != http.StatusOK {
		t.Fatalf("add arcade admin failed: status=%v err=%v", addAdminResp.StatusCode, err)
	}
	_ = addAdminResp.Body.Close()

	bobOverview, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/admin/overview")
	_ = bobOverview.Body.Close()
	if bobOverview.StatusCode != http.StatusOK {
		t.Fatalf("promoted arcade admin overview = %d, want 200", bobOverview.StatusCode)
	}

	// Owner cannot remove themselves.
	rmOwnerReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/club-arcade/admin/admins/sub-owner-a", nil)
	rmOwnerResp, _ := ownerCl.Do(rmOwnerReq)
	_ = rmOwnerResp.Body.Close()
	if rmOwnerResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("remove owner status = %d, want 400", rmOwnerResp.StatusCode)
	}

	// Remove Bob as Arcade Admin -> loses admin overview access immediately.
	rmBobReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/club-arcade/admin/admins/sub-bob", nil)
	rmBobResp, _ := ownerCl.Do(rmBobReq)
	_ = rmBobResp.Body.Close()
	if rmBobResp.StatusCode != http.StatusOK {
		t.Fatalf("remove arcade admin status = %d, want 200", rmBobResp.StatusCode)
	}
	bobOverviewAfter, _ := bobCl.Get(ts.URL + "/api/arcades/club-arcade/admin/overview")
	_ = bobOverviewAfter.Body.Close()
	if bobOverviewAfter.StatusCode != http.StatusForbidden {
		t.Fatalf("demoted admin overview = %d, want 403", bobOverviewAfter.StatusCode)
	}

	// Confirm zero Google PII leaked into structured logs.
	assertNoPII(t, "server logs", logBuf.String())
}

func TestPublicPagesLegalRoutesAndSecurityHeaders(t *testing.T) {
	dir := t.TempDir()
	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, _ := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	defer st.Close()

	_ = st.CreateArcade(context.Background(), cloudstore.Arcade{
		Slug:        "neon-arcade",
		Name:        "Neon Arcade",
		OwnerSub:    "sub-owner",
		Timezone:    "UTC",
		TitlePrefix: "Neon",
	})

	srv := New(st, auth.NewGoogleClient("cid", "csec", "http://cloud.local/auth/google/callback"), Config{
		PublicBaseURL: "http://cloud.local",
		ServerVersion: "v1.2.3",
		ReleaseRepo:   "kevinmost/stream-cab",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	noRedirect := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	for _, tc := range []struct {
		path     string
		wantText string
	}{
		{"/", `<script id="stream-cab-config" type="application/json">`},
		{"/admin", `<script id="stream-cab-config" type="application/json">`},
		{"/admin/", `<script id="stream-cab-config" type="application/json">`},
		{"/a/neon-arcade", `"mode":"player"`},
		{"/arcade/neon-arcade", `"mode":"player"`},
		{"/admin/neon-arcade", `"mode":"admin"`},
	} {
		resp, err := noRedirect.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, resp.StatusCode)
		}
		if !strings.Contains(string(body), tc.wantText) {
			t.Fatalf("GET %s body missing %q", tc.path, tc.wantText)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			resp.Header.Get("X-Frame-Options") != "DENY" ||
			resp.Header.Get("Referrer-Policy") != "no-referrer" ||
			resp.Header.Get("Cross-Origin-Opener-Policy") != "same-origin-allow-popups" ||
			!strings.Contains(resp.Header.Get("Permissions-Policy"), "camera=()") ||
			!strings.Contains(resp.Header.Get("Content-Security-Policy"), "form-action 'self'") {
			t.Fatalf("GET %s missing security headers: %+v", tc.path, resp.Header)
		}
	}

	for _, p := range []string{"/does-not-exist", "/admin/does-not-exist"} {
		resp, err := noRedirect.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", p, resp.StatusCode)
		}
	}

	for _, p := range []string{"/privacy", "/terms"} {
		resp, err := noRedirect.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, resp.StatusCode)
		}
	}

	fav, _ := noRedirect.Get(ts.URL + "/favicon.svg")
	_ = fav.Body.Close()
	if fav.StatusCode != http.StatusOK || !strings.Contains(fav.Header.Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("/favicon.svg status=%d ct=%q", fav.StatusCode, fav.Header.Get("Content-Type"))
	}
	ico, _ := noRedirect.Get(ts.URL + "/favicon.ico")
	_ = ico.Body.Close()
	if ico.StatusCode != http.StatusFound || ico.Header.Get("Location") != "/static/favicon.svg" {
		t.Fatalf("/favicon.ico status=%d loc=%q", ico.StatusCode, ico.Header.Get("Location"))
	}

	rob, _ := noRedirect.Get(ts.URL + "/robots.txt")
	robBody, _ := io.ReadAll(rob.Body)
	_ = rob.Body.Close()
	if rob.StatusCode != http.StatusOK || !strings.Contains(string(robBody), "Allow: /privacy") || !strings.Contains(string(robBody), "Disallow: /") {
		t.Fatalf("/robots.txt unexpected: %d %q", rob.StatusCode, string(robBody))
	}

	dirResp, _ := noRedirect.Get(ts.URL + "/api/directory/neon-arcade")
	var dirData map[string]any
	_ = json.NewDecoder(dirResp.Body).Decode(&dirData)
	_ = dirResp.Body.Close()
	if dirResp.StatusCode != http.StatusOK || dirData["slug"] != "neon-arcade" || dirData["name"] != "Neon Arcade" {
		t.Fatalf("/api/directory/neon-arcade = %d %+v", dirResp.StatusCode, dirData)
	}
	missDir, _ := noRedirect.Get(ts.URL + "/api/directory/unknown-arcade")
	_ = missDir.Body.Close()
	if missDir.StatusCode != http.StatusNotFound {
		t.Fatalf("/api/directory/unknown-arcade = %d, want 404", missDir.StatusCode)
	}
}

func TestPerArcadeDecoupledYouTubeOAuth(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	var (
		mu           sync.Mutex
		userinfoHits int
	)
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.FormValue("code")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + code,
				"refresh_token": "ref-" + code,
				"expires_in":    3600,
			})
		case "/userinfo":
			mu.Lock()
			userinfoHits++
			mu.Unlock()
			users := map[string]map[string]any{
				"Bearer tok-alice": {"sub": "sub-alice"},
			}
			u, ok := users[r.Header.Get("Authorization")]
			if !ok {
				http.Error(w, "unexpected userinfo call for "+r.Header.Get("Authorization"), http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(u)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	srv := New(st, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	for _, slug := range []string{"arcade-a", "arcade-b"} {
		if err := st.CreateArcade(ctx, cloudstore.Arcade{Slug: slug, Name: slug, OwnerSub: "sub-alice", Timezone: "UTC"}); err != nil {
			t.Fatal(err)
		}
		tokHash := crypto.HashToken("tok-" + slug)
		if err := st.UpsertCab(ctx, cloudstore.Cab{ID: "cab-" + slug, ArcadeSlug: slug, Name: "Cab " + slug, DaemonTokenHash: tokHash}); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if err := st.CreateClip(ctx, cloudstore.Clip{
			ID:         "clip-" + slug,
			ArcadeSlug: slug,
			CabID:      "cab-" + slug,
			CabName:    "Cab " + slug,
			UserSub:    "sub-alice",
			Title:      "Clip " + slug,
			Status:     cloudstore.ClipStatusReady,
			SizeBytes:  1024,
			CreatedAt:  now,
			UpdatedAt:  now,
			ExpiresAt:  now.Add(24 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Unauthenticated scope=youtube redirects with auth_error=signin_required.
	unauthJar, _ := cookiejar.New(nil)
	unauthCl := &http.Client{
		Jar: unauthJar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	unauthResp, err := unauthCl.Get(ts.URL + "/auth/google/login?arcade=arcade-a&scope=youtube&return_to=/arcade-a")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusFound || !strings.Contains(unauthResp.Header.Get("Location"), "auth_error=signin_required") {
		t.Fatalf("unauth youtube login = (%d, %q), want 302 signin_required", unauthResp.StatusCode, unauthResp.Header.Get("Location"))
	}

	// Sign in as Alice (1 userinfo hit).
	aliceCl, _ := loginClient(t, ts.URL, "alice", "return_to=/arcade-a")
	mu.Lock()
	hitsAfterSignIn := userinfoHits
	mu.Unlock()
	if hitsAfterSignIn != 1 {
		t.Fatalf("userinfoHits after sign-in = %d, want 1", hitsAfterSignIn)
	}

	getMe := func(slug string) (sub string, ytConnected bool, displayName string) {
		t.Helper()
		resp, err := aliceCl.Get(ts.URL + "/api/arcades/" + slug + "/me")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			User struct {
				Sub              string `json:"sub"`
				DisplayName      string `json:"display_name"`
				YouTubeConnected bool   `json:"youtube_connected"`
			} `json:"user"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return body.User.Sub, body.User.YouTubeConnected, body.User.DisplayName
	}

	// Connect Brand Account A to arcade-a without calling userinfo or changing session sub.
	_, authURLA := loginWithExistingClient(t, aliceCl, ts.URL, "brand-a", "arcade=arcade-a&scope=youtube&return_to=/arcade-a")
	if got := authURLA.Query().Get("scope"); got != auth.ScopeYouTubeUploadOnly {
		t.Fatalf("arcade-a scope = %q, want %q", got, auth.ScopeYouTubeUploadOnly)
	}
	mu.Lock()
	hitsAfterBrandA := userinfoHits
	mu.Unlock()
	if hitsAfterBrandA != 1 {
		t.Fatalf("userinfoHits after brand-a link = %d, want 1 (must not call userinfo)", hitsAfterBrandA)
	}

	subA, connA, _ := getMe("arcade-a")
	if subA != "sub-alice" || !connA {
		t.Fatalf("arcade-a me = (sub=%q, yt=%v), want (sub-alice, true)", subA, connA)
	}
	subB, connB, _ := getMe("arcade-b")
	if subB != "sub-alice" || connB {
		t.Fatalf("arcade-b me = (sub=%q, yt=%v), want (sub-alice, false)", subB, connB)
	}

	// Uploading on arcade-b fails with 401 youtube_not_connected.
	upBUnconn, _ := aliceCl.Post(ts.URL+"/api/arcades/arcade-b/clips/clip-arcade-b/upload", "application/json", bytes.NewBufferString(`{}`))
	var errB map[string]any
	_ = json.NewDecoder(upBUnconn.Body).Decode(&errB)
	_ = upBUnconn.Body.Close()
	if upBUnconn.StatusCode != http.StatusUnauthorized || errB["error_code"] != "youtube_not_connected" {
		t.Fatalf("arcade-b upload before connect = (%d, %+v)", upBUnconn.StatusCode, errB)
	}

	// Connect Brand Account B to arcade-b.
	_, _ = loginWithExistingClient(t, aliceCl, ts.URL, "brand-b", "arcade=arcade-b&scope=youtube&return_to=/arcade-b")
	mu.Lock()
	hitsAfterBrandB := userinfoHits
	mu.Unlock()
	if hitsAfterBrandB != 1 {
		t.Fatalf("userinfoHits after brand-b link = %d, want 1", hitsAfterBrandB)
	}

	// Updating display name on arcade-a must preserve arcade-a YouTube connection.
	profReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/arcade-a/profile", bytes.NewBufferString(`{"display_name":"AliceBrand"}`))
	profResp, err := aliceCl.Do(profReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = profResp.Body.Close()
	if profResp.StatusCode != http.StatusOK {
		t.Fatalf("update profile = %d, want 200", profResp.StatusCode)
	}
	_, connAAfterRename, nameA := getMe("arcade-a")
	if !connAAfterRename || nameA != "AliceBrand" {
		t.Fatalf("arcade-a after rename = (yt=%v, name=%q), want (true, AliceBrand)", connAAfterRename, nameA)
	}

	// Queue uploads on both arcades and verify each daemon claims its arcade's own token.
	queueAndClaim := func(slug string) string {
		t.Helper()
		resp, err := aliceCl.Post(ts.URL+"/api/arcades/"+slug+"/clips/clip-"+slug+"/upload", "application/json", bytes.NewBufferString(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		var up struct {
			Job cloudstore.Job `json:"job"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&up)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("upload %s = %d", slug, resp.StatusCode)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/jobs/"+up.Job.ID+"/claim", nil)
		req.Header.Set("Authorization", "Bearer tok-"+slug)
		claimResp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer claimResp.Body.Close()
		var claim struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.NewDecoder(claimResp.Body).Decode(&claim)
		if claimResp.StatusCode != http.StatusOK {
			t.Fatalf("claim %s = %d", slug, claimResp.StatusCode)
		}
		return claim.AccessToken
	}

	if got := queueAndClaim("arcade-a"); got != "tok-brand-a" {
		t.Fatalf("arcade-a claimed token = %q, want tok-brand-a", got)
	}
	if got := queueAndClaim("arcade-b"); got != "tok-brand-b" {
		t.Fatalf("arcade-b claimed token = %q, want tok-brand-b", got)
	}

	// Disconnect arcade-a only; arcade-b stays connected.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/arcade-a/youtube", nil)
	delResp, err := aliceCl.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("disconnect arcade-a = %d, want 200", delResp.StatusCode)
	}
	if _, connA2, nameA2 := getMe("arcade-a"); connA2 || nameA2 != "AliceBrand" {
		t.Fatalf("arcade-a after disconnect = (yt=%v, name=%q), want (false, AliceBrand)", connA2, nameA2)
	}
	if _, connB2, _ := getMe("arcade-b"); !connB2 {
		t.Fatalf("arcade-b should remain connected after disconnecting arcade-a")
	}
}

func TestLegalPagesInjectContactEmail(t *testing.T) {
	extractConfig := func(t *testing.T, tsURL, path string) map[string]any {
		t.Helper()
		resp, err := http.Get(tsURL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
		const marker = `<script id="stream-cab-config" type="application/json">`
		s := string(body)
		idx := strings.Index(s, marker)
		if idx < 0 {
			t.Fatalf("GET %s missing stream-cab-config script tag", path)
		}
		rest := s[idx+len(marker):]
		end := strings.Index(rest, `</script>`)
		if end < 0 {
			t.Fatalf("GET %s unterminated stream-cab-config script tag", path)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(rest[:end]), &cfg); err != nil {
			t.Fatalf("GET %s invalid JSON config: %v", path, err)
		}
		return cfg
	}

	for _, tc := range []struct {
		name string
		val  string
		want string
	}{
		{name: "configured", val: "  support@example.test  ", want: "support@example.test"},
		{name: "unset", val: "", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			box, err := crypto.NewBox(make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			st, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			srv := New(st, nil, Config{
				PublicBaseURL: "https://example.test",
				ContactEmail:  tc.val,
			})
			ts := httptest.NewServer(srv)
			defer ts.Close()

			for _, path := range []string{"/privacy", "/terms"} {
				cfg := extractConfig(t, ts.URL, path)
				got, ok := cfg["contact_email"].(string)
				if !ok || got != tc.want {
					t.Fatalf("GET %s contact_email = %#v, want %q", path, cfg["contact_email"], tc.want)
				}
			}
		})
	}
}

func TestDeleteClip(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(st, nil, Config{PublicBaseURL: "https://example.test"})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{Slug: "arc", Name: "Arc", OwnerSub: "alice"}); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"alice", "bob"} {
		if err := st.UpsertUser(ctx, cloudstore.User{GoogleSub: sub}); err != nil {
			t.Fatal(err)
		}
	}
	aliceTok, err := st.CreateSession(ctx, "alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bobTok, err := st.CreateSession(ctx, "bob", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	if err := st.CreateClip(ctx, cloudstore.Clip{
		ID:         "clip-del-1",
		ArcadeSlug: "arc",
		CabID:      "cab-1",
		UserSub:    "alice",
		Title:      "Alice Clip",
		Status:     cloudstore.ClipStatusReady,
		CreatedAt:  now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	doDelete := func(tok string) int {
		req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/arcades/arc/clips/clip-del-1", nil)
		if tok != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := doDelete(""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated DELETE status = %d, want 401", code)
	}
	if code := doDelete(bobTok); code != http.StatusNotFound {
		t.Fatalf("other user DELETE status = %d, want 404", code)
	}
	if code := doDelete(aliceTok); code != http.StatusOK {
		t.Fatalf("owner DELETE status = %d, want 200", code)
	}
	if _, err := st.GetClip(ctx, "clip-del-1"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Fatalf("clip still exists after DELETE: err = %v", err)
	}
	if code := doDelete(aliceTok); code != http.StatusNotFound {
		t.Fatalf("second DELETE status = %d, want 404", code)
	}
}

func TestSecurityHeadersAndSecurityTxt(t *testing.T) {
	tmp := t.TempDir()
	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// SecureCookies=true enables HSTS; ContactEmail populates security.txt.
	srv := New(st, nil, Config{
		PublicBaseURL: "https://example.test",
		SecureCookies: true,
		ContactEmail:  "sec@example.test",
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/.well-known/security.txt")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("security.txt status = %d, want 200", resp.StatusCode)
	}
	if hsts := resp.Header.Get("Strict-Transport-Security"); !strings.Contains(hsts, "max-age=31536000") {
		t.Fatalf("Strict-Transport-Security = %q, want max-age=31536000", hsts)
	}
	txt := string(body)
	for _, want := range []string{
		"Contact: mailto:sec@example.test",
		"Canonical: https://example.test/.well-known/security.txt",
		"Expires: ",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("security.txt missing %q:\n%s", want, txt)
		}
	}

	// SecureCookies=false omits HSTS for local HTTP dev.
	httpSrv := New(st, nil, Config{PublicBaseURL: "http://localhost:8080", SecureCookies: false})
	hts := httptest.NewServer(httpSrv)
	defer hts.Close()
	hresp, err := http.Get(hts.URL + "/robots.txt")
	if err != nil {
		t.Fatal(err)
	}
	rbody, _ := io.ReadAll(hresp.Body)
	_ = hresp.Body.Close()
	if hsts := hresp.Header.Get("Strict-Transport-Security"); hsts != "" {
		t.Fatalf("expected no HSTS on HTTP, got %q", hsts)
	}
	if !strings.Contains(string(rbody), "Allow: /.well-known/security.txt") {
		t.Fatalf("robots.txt missing security.txt Allow line: %q", string(rbody))
	}
}

func TestArchiveUploadJobs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}
	srv := New(st, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "arch-arc",
		Name:     "Archive Arcade",
		OwnerSub: "sub-owner-a",
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	seedJobs := []cloudstore.Job{
		{ID: "job-done-1", ArcadeSlug: "arch-arc", CabID: "cab-1", ClipID: "clip-1", UserSub: "sub-owner-a", Title: "Song 1", Status: cloudstore.JobStatusDone, YouTubeVideoID: "vid1", CreatedAt: now},
		{ID: "job-done-2", ArcadeSlug: "arch-arc", CabID: "cab-1", ClipID: "clip-2", UserSub: "sub-owner-a", Title: "Song 2", Status: cloudstore.JobStatusDone, YouTubeVideoID: "vid2", CreatedAt: now.Add(time.Second)},
		{ID: "job-uploading", ArcadeSlug: "arch-arc", CabID: "cab-1", ClipID: "clip-3", UserSub: "sub-owner-a", Title: "Song 3", Status: cloudstore.JobStatusUploading, CreatedAt: now.Add(2 * time.Second)},
	}
	for _, j := range seedJobs {
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/arch-arc")

	// 1. Archiving an in-progress job is rejected with 400.
	resp, err := ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/job-uploading/archive", "application/json", strings.NewReader(`{"archived":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("archive uploading job status = %d, want 400", resp.StatusCode)
	}

	// 2. Archiving and unarchiving a completed job works.
	resp, err = ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/job-done-1/archive", "application/json", strings.NewReader(`{"archived":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var oneOut struct {
		Job cloudstore.Job `json:"job"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&oneOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !oneOut.Job.Archived {
		t.Fatalf("archive job-done-1 = (%d, archived=%v), want (200, true)", resp.StatusCode, oneOut.Job.Archived)
	}

	resp, err = ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/job-done-1/archive", "application/json", strings.NewReader(`{"archived":false}`))
	if err != nil {
		t.Fatal(err)
	}
	var unarchOut struct {
		Job cloudstore.Job `json:"job"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&unarchOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || unarchOut.Job.Archived {
		t.Fatalf("unarchive job-done-1 = (%d, archived=%v), want (200, false)", resp.StatusCode, unarchOut.Job.Archived)
	}

	// 3. Archive-all arblaze both done jobs and leaves the uploading job active.
	resp, err = ownerCl.Post(ts.URL+"/api/arcades/arch-arc/jobs/archive-all", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var allOut struct {
		ArchivedCount int `json:"archived_count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&allOut); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || allOut.ArchivedCount != 2 {
		t.Fatalf("archive-all = (%d, count=%d), want (200, 2)", resp.StatusCode, allOut.ArchivedCount)
	}

	j1, _ := st.GetJob(ctx, "job-done-1")
	j2, _ := st.GetJob(ctx, "job-done-2")
	j3, _ := st.GetJob(ctx, "job-uploading")
	if !j1.Archived || !j2.Archived || j3.Archived {
		t.Fatalf("unexpected archived flags: done1=%v done2=%v uploading=%v", j1.Archived, j2.Archived, j3.Archived)
	}
}

func TestArcadeRouteAliases(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "alias-arc",
		Name:     "Alias Arcade",
		OwnerSub: "sub-owner-a",
	}); err != nil {
		t.Fatal(err)
	}

	srv := New(st, nil, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if !cloudstore.IsReservedSlug("arcade") || !cloudstore.IsReservedSlug("a") {
		t.Fatal("expected both 'a' and 'arcade' to be reserved slugs")
	}

	var firstBody string
	for _, path := range []string{"/a/alias-arc", "/a/alias-arc/", "/arcade/alias-arc", "/arcade/alias-arc/"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
		if !strings.Contains(string(b), `"slug":"alias-arc"`) {
			t.Fatalf("GET %s missing arcade config slug", path)
		}
		if firstBody == "" {
			firstBody = string(b)
		} else if string(b) != firstBody {
			t.Fatalf("GET %s body differed from /a/alias-arc", path)
		}
	}

	// Root /{slug} is no longer matched as an arcade, freeing top-level paths.
	for _, path := range []string{"/alias-arc", "/a/missing-arc", "/arcade/missing-arc"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestGameDetectionAdminAndTimelineAnnotations(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}
	srv := New(st, googleClient, Config{
		PublicBaseURL: "http://cloud.local",
		SessionTTL:    24 * time.Hour,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:     "piu-arc",
		Name:     "PIU Arcade",
		OwnerSub: "sub-owner-a",
	}); err != nil {
		t.Fatal(err)
	}
	const daemonTok = "piu-daemon-tok"
	if err := st.UpsertCab(ctx, cloudstore.Cab{
		ID:              "cab-piu",
		ArcadeSlug:      "piu-arc",
		Name:            "Phoenix Cab",
		DaemonTokenHash: crypto.HashToken(daemonTok),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
		ArcadeSlug:  "piu-arc",
		UserSub:     "sub-alice",
		DisplayName: "Alice",
	}); err != nil {
		t.Fatal(err)
	}
	setAccess(t, st, "piu-arc", "sub-alice", fullAccess)

	ownerCl, _ := loginClient(t, ts.URL, "owner-a", "return_to=/a/piu-arc")
	aliceCl, _ := loginClient(t, ts.URL, "alice", "return_to=/a/piu-arc")

	// 1. Admin configures game_type & obs_capture_source on cab.
	updReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/piu-arc/admin/cabs/cab-piu",
		strings.NewReader(`{"name":"Phoenix Cab","game_type":"piu_phoenix_2","obs_capture_source":"Capture Card"}`))
	updReq.Header.Set("Content-Type", "application/json")
	updResp, err := ownerCl.Do(updReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = updResp.Body.Close()
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT cab game config status = %d, want 200", updResp.StatusCode)
	}

	// 2. Non-admin cannot set game tags (prevents spoofing another player's AMPass).
	spoofReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/piu-arc/admin/game-tags",
		strings.NewReader(`{"user_sub":"sub-alice","game_type":"piu_phoenix_2","tag":"SPARK#5258"}`))
	spoofReq.Header.Set("Content-Type", "application/json")
	spoofResp, err := aliceCl.Do(spoofReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = spoofResp.Body.Close()
	if spoofResp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin PUT game-tags status = %d, want 403", spoofResp.StatusCode)
	}

	// 3. Daemon heartbeat returns configured game_type & obs_capture_source.
	hbReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/heartbeat",
		strings.NewReader(`{"obs_connected":true,"recording_active":true,"obs_sources":["Capture Card","Pad Cam"]}`))
	hbReq.Header.Set("Authorization", "Bearer "+daemonTok)
	hbReq.Header.Set("Content-Type", "application/json")
	hbResp, err := http.DefaultClient.Do(hbReq)
	if err != nil {
		t.Fatal(err)
	}
	var hbOut struct {
		GameType         string `json:"game_type"`
		OBSCaptureSource string `json:"obs_capture_source"`
	}
	if err := json.NewDecoder(hbResp.Body).Decode(&hbOut); err != nil {
		t.Fatal(err)
	}
	_ = hbResp.Body.Close()
	if hbResp.StatusCode != http.StatusOK || hbOut.GameType != "piu_phoenix_2" || hbOut.OBSCaptureSource != "Capture Card" {
		t.Fatalf("heartbeat unexpected: (%d, %+v)", hbResp.StatusCode, hbOut)
	}

	// 4. Daemon uploads timeline with an unmapped raw AMPass annotation.
	now := time.Now().UTC().Truncate(time.Second)
	tlBody, _ := json.Marshal(map[string]any{
		"chunks": []map[string]any{},
		"annotations": []map[string]any{
			{
				"start_time": now.Add(-6 * time.Minute),
				"end_time":   now,
				"side":       1,
				"raw_tags":   []string{"spark #5258"},
			},
			{
				"start_time": now.Add(-20 * time.Minute),
				"end_time":   now.Add(-10 * time.Minute),
				"raw_tags":   nil,
				"basic_mode": true,
			},
		},
		"songs": []map[string]any{
			{
				"start_time": now.Add(-3 * time.Minute),
				"end_time":   now,
				"title":      "Gargoyle - FULL SONG -",
				"players": []map[string]any{
					{"raw_tag": "spark #5258", "side": 1, "chart": "S21", "score": 853216},
				},
			},
		},
	})
	tlReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(tlBody))
	tlReq.Header.Set("Authorization", "Bearer "+daemonTok)
	tlReq.Header.Set("Content-Type", "application/json")
	tlResp, err := http.DefaultClient.Do(tlReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = tlResp.Body.Close()
	if tlResp.StatusCode != http.StatusOK {
		t.Fatalf("POST timeline status = %d, want 200", tlResp.StatusCode)
	}

	// 5. Admin overview surfaces SPARK#5258 as a recent unmapped tag.
	ovResp, err := ownerCl.Get(ts.URL + "/api/arcades/piu-arc/admin/overview")
	if err != nil {
		t.Fatal(err)
	}
	var ovOut struct {
		RecentUnmappedTags []struct {
			Tag string `json:"tag"`
		} `json:"recent_unmapped_tags"`
	}
	if err := json.NewDecoder(ovResp.Body).Decode(&ovOut); err != nil {
		t.Fatal(err)
	}
	_ = ovResp.Body.Close()
	if len(ovOut.RecentUnmappedTags) != 1 || ovOut.RecentUnmappedTags[0].Tag != "SPARK#5258" {
		t.Fatalf("expected unmapped tag SPARK#5258, got %+v", ovOut.RecentUnmappedTags)
	}

	// 6. Admin maps SPARK#5258 -> Alice.
	mapReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/arcades/piu-arc/admin/game-tags",
		strings.NewReader(`{"user_sub":"sub-alice","game_type":"piu_phoenix_2","tag":"spark #5258"}`))
	mapReq.Header.Set("Content-Type", "application/json")
	mapResp, err := ownerCl.Do(mapReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = mapResp.Body.Close()
	if mapResp.StatusCode != http.StatusOK {
		t.Fatalf("admin PUT game-tags status = %d, want 200", mapResp.StatusCode)
	}

	// 7. Alice fetches timeline and retroactively sees her display name with is_me=true on players and songs.
	getTLResp, err := aliceCl.Get(ts.URL + "/api/arcades/piu-arc/cabs/cab-piu/dvr/timeline")
	if err != nil {
		t.Fatal(err)
	}
	var getTLOut struct {
		Annotations []struct {
			Side      int  `json:"side"`
			BasicMode bool `json:"basic_mode"`
			Players   []struct {
				Label  string `json:"label"`
				Mapped bool   `json:"mapped"`
				IsMe   bool   `json:"is_me"`
			} `json:"players"`
		} `json:"annotations"`
		Songs []struct {
			Title   string `json:"title"`
			Players []struct {
				Label  string `json:"label"`
				Chart  string `json:"chart"`
				Score  int    `json:"score"`
				Mapped bool   `json:"mapped"`
				IsMe   bool   `json:"is_me"`
			} `json:"players"`
		} `json:"songs"`
	}
	if err := json.NewDecoder(getTLResp.Body).Decode(&getTLOut); err != nil {
		t.Fatal(err)
	}
	_ = getTLResp.Body.Close()
	if len(getTLOut.Annotations) != 2 || getTLOut.Annotations[0].Side != 1 || len(getTLOut.Annotations[0].Players) != 1 {
		t.Fatalf("unexpected annotations: %+v", getTLOut.Annotations)
	}
	if a := getTLOut.Annotations[1]; !a.BasicMode || a.Side != 0 || a.Players == nil || len(a.Players) != 0 {
		t.Fatalf("unexpected Basic Mode annotation: %+v", a)
	}
	p := getTLOut.Annotations[0].Players[0]
	if p.Label != "Alice" || !p.Mapped || !p.IsMe {
		t.Fatalf("expected resolved player {Alice, mapped=true, is_me=true}, got %+v", p)
	}
	if len(getTLOut.Songs) != 1 || getTLOut.Songs[0].Title != "Gargoyle - FULL SONG -" || len(getTLOut.Songs[0].Players) != 1 {
		t.Fatalf("unexpected songs: %+v", getTLOut.Songs)
	}
	sp := getTLOut.Songs[0].Players[0]
	if sp.Label != "Alice" || !sp.Mapped || !sp.IsMe || sp.Chart != "S21" || sp.Score != 853216 {
		t.Fatalf("unexpected resolved song player: %+v", sp)
	}
}

func TestHLSPlaylistSequencingEpochAndNoEndlist(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	ts := httptest.NewServer(e.srv)
	t.Cleanup(ts.Close)

	postTL := func(payload map[string]any) {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+e.cabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST timeline status = %d, want 200", resp.StatusCode)
		}
	}

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// 1. Legacy daemon payload (no sequence/epoch fields) uses 0 (never firstStart.Unix()/4).
	postTL(map[string]any{
		"chunks": []map[string]any{},
		"hls_generations": []cloudstore.HLSGeneration{
			{ID: "g1", StartTime: t0, FirstSeq: 0, DurationsMs: []int{4000, 4000}},
		},
	})
	tlResp, err := e.ownerCl.Get(ts.URL + "/api/arcades/club-piu/cabs/piu-1/dvr/timeline")
	if err != nil {
		t.Fatal(err)
	}
	var tlOut struct {
		HLSPlaylistURL string `json:"hls_playlist_url"`
	}
	if err := json.NewDecoder(tlResp.Body).Decode(&tlOut); err != nil {
		t.Fatal(err)
	}
	_ = tlResp.Body.Close()
	if tlOut.HLSPlaylistURL != "/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8" {
		t.Fatalf("legacy hls_playlist_url = %q, want no ?e= query", tlOut.HLSPlaylistURL)
	}
	plResp, err := e.ownerCl.Get(ts.URL + tlOut.HLSPlaylistURL)
	if err != nil {
		t.Fatal(err)
	}
	plBytes, _ := io.ReadAll(plResp.Body)
	_ = plResp.Body.Close()
	pl := string(plBytes)
	if !strings.Contains(pl, "#EXT-X-MEDIA-SEQUENCE:0\n") || !strings.Contains(pl, "#EXT-X-DISCONTINUITY-SEQUENCE:0\n") {
		t.Fatalf("legacy playlist missing zero sequences:\n%s", pl)
	}
	if strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Fatalf("rolling playlist must never emit #EXT-X-ENDLIST even when offline:\n%s", pl)
	}

	// 2. Modern daemon payload with sequence, discontinuity sequence, and epoch.
	postTL(map[string]any{
		"chunks": []map[string]any{},
		"hls_generations": []cloudstore.HLSGeneration{
			{ID: "g2", StartTime: t0, FirstSeq: 5, DurationsMs: []int{4000, 4000}},
			{ID: "g3", StartTime: t0.Add(10 * time.Second), FirstSeq: 0, DurationsMs: []int{4000}},
		},
		"hls_media_sequence":         int64(123),
		"hls_discontinuity_sequence": int64(4),
		"hls_playlist_epoch":         int64(2),
	})

	tlResp2, err := e.ownerCl.Get(ts.URL + "/api/arcades/club-piu/cabs/piu-1/dvr/timeline")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(tlResp2.Body).Decode(&tlOut); err != nil {
		t.Fatal(err)
	}
	_ = tlResp2.Body.Close()
	if tlOut.HLSPlaylistURL != "/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8?e=2" {
		t.Fatalf("epoch hls_playlist_url = %q, want ?e=2", tlOut.HLSPlaylistURL)
	}

	// Force cab offline and not recording; playlist must still omit #EXT-X-ENDLIST.
	if err := e.store.UpdateCabHeartbeat(t.Context(), e.cab.ID, cloudstore.CabHeartbeat{
		OBSConnected:    false,
		RecordingActive: false,
		SeenAt:          time.Now().UTC().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	plResp2, err := e.ownerCl.Get(ts.URL + tlOut.HLSPlaylistURL)
	if err != nil {
		t.Fatal(err)
	}
	plBytes2, _ := io.ReadAll(plResp2.Body)
	_ = plResp2.Body.Close()
	pl2 := string(plBytes2)
	if plResp2.StatusCode != http.StatusOK {
		t.Fatalf("playlist status = %d, want 200", plResp2.StatusCode)
	}
	if !strings.Contains(pl2, "#EXT-X-MEDIA-SEQUENCE:123\n") {
		t.Fatalf("playlist missing exact media sequence:\n%s", pl2)
	}
	if !strings.Contains(pl2, "#EXT-X-DISCONTINUITY-SEQUENCE:4\n") {
		t.Fatalf("playlist missing exact discontinuity sequence:\n%s", pl2)
	}
	if strings.Contains(pl2, "#EXT-X-ENDLIST") {
		t.Fatalf("offline cab rolling playlist must not emit #EXT-X-ENDLIST:\n%s", pl2)
	}
}

func TestCapHLSGenerationsKeepsNewest(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Under cap: untouched.
	in := []cloudstore.HLSGeneration{
		{ID: "a", StartTime: t0, FirstSeq: 0, DurationsMs: []int{4000, 4000}},
	}
	kept, dSegs, dDiscs := capHLSGenerations(in, 5)
	if len(kept) != 1 || dSegs != 0 || dDiscs != 0 {
		t.Fatalf("under cap = (%+v, %d, %d), want untouched", kept, dSegs, dDiscs)
	}

	// Partial drop within first generation: FirstSeq and StartTime advance, droppedDiscs == 0.
	in = []cloudstore.HLSGeneration{
		{ID: "a", StartTime: t0, FirstSeq: 10, DurationsMs: []int{1000, 2000, 3000, 4000}},
		{ID: "b", StartTime: t0.Add(10 * time.Second), FirstSeq: 0, DurationsMs: []int{4000}},
	}
	kept, dSegs, dDiscs = capHLSGenerations(in, 3)
	if dSegs != 2 || dDiscs != 0 || len(kept) != 2 {
		t.Fatalf("partial drop = (len=%d, segs=%d, discs=%d), want (2, 2, 0)", len(kept), dSegs, dDiscs)
	}
	if kept[0].FirstSeq != 12 || len(kept[0].DurationsMs) != 2 || !kept[0].StartTime.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("partial trimmed gen = %+v", kept[0])
	}

	// Exact drop of first generation: droppedDiscs == 1.
	in = []cloudstore.HLSGeneration{
		{ID: "a", StartTime: t0, FirstSeq: 0, DurationsMs: []int{4000, 4000}},
		{ID: "b", StartTime: t0.Add(10 * time.Second), FirstSeq: 3, DurationsMs: []int{4000, 4000}},
	}
	kept, dSegs, dDiscs = capHLSGenerations(in, 2)
	if dSegs != 2 || dDiscs != 1 || len(kept) != 1 || kept[0].ID != "b" || kept[0].FirstSeq != 3 {
		t.Fatalf("exact gen drop = (%+v, segs=%d, discs=%d), want only gen b", kept, dSegs, dDiscs)
	}

	// Handler end-to-end: > maxTimelineHLSSegments drops oldest and advances sequence counters.
	e := newAutoSaveTestEnv(t)
	ts := httptest.NewServer(e.srv)
	t.Cleanup(ts.Close)

	oldDurs := make([]int, 5)
	for i := range oldDurs {
		oldDurs[i] = 4000
	}
	newDurs := make([]int, maxTimelineHLSSegments)
	for i := range newDurs {
		newDurs[i] = 4000
	}
	body, _ := json.Marshal(map[string]any{
		"chunks": []map[string]any{},
		"hls_generations": []cloudstore.HLSGeneration{
			{ID: "old-gen", StartTime: t0, FirstSeq: 0, DurationsMs: oldDurs},
			{ID: "new-gen", StartTime: t0.Add(30 * time.Second), FirstSeq: 7, DurationsMs: newDurs},
		},
		"hls_media_sequence":         int64(10),
		"hls_discontinuity_sequence": int64(1),
		"hls_playlist_epoch":         int64(3),
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.cabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST timeline status = %d, want 200", resp.StatusCode)
	}

	tl, err := e.store.GetCabTimeline(t.Context(), e.cab.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.HLSGenerations) != 1 || tl.HLSGenerations[0].ID != "new-gen" || len(tl.HLSGenerations[0].DurationsMs) != maxTimelineHLSSegments {
		t.Fatalf("expected only newest gen with %d segments, got %d gens", maxTimelineHLSSegments, len(tl.HLSGenerations))
	}
	if tl.HLSMediaSequence != 15 || tl.HLSDiscontinuitySequence != 2 || tl.HLSPlaylistEpoch != 3 {
		t.Fatalf("capped sequence fields = (media=%d, disc=%d, epoch=%d), want (15, 2, 3)",
			tl.HLSMediaSequence, tl.HLSDiscontinuitySequence, tl.HLSPlaylistEpoch)
	}
}

type countingTimelineStore struct {
	cloudstore.Store
	gets atomic.Int64
}

func (s *countingTimelineStore) GetCabTimeline(ctx context.Context, cabID string) (cloudstore.CabTimeline, error) {
	s.gets.Add(1)
	return s.Store.GetCabTimeline(ctx, cabID)
}

func TestTimelineCacheTTLAndInvalidation(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	counting := &countingTimelineStore{Store: e.store}
	e.srv.store = counting
	ts := httptest.NewServer(e.srv)
	t.Cleanup(ts.Close)

	postTL := func(epoch int64, mediaSeq int64) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"chunks": []map[string]any{},
			"hls_generations": []cloudstore.HLSGeneration{
				{ID: "g1", StartTime: time.Now().UTC(), FirstSeq: 0, DurationsMs: []int{4000}},
			},
			"hls_media_sequence": mediaSeq,
			"hls_playlist_epoch": epoch,
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+e.cabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST timeline status = %d, want 200", resp.StatusCode)
		}
	}

	postTL(1, 10)
	counting.gets.Store(0)

	// Repeated playlist, HLS file (404 on tunnel miss is fine), and sprite calls share 1 store read.
	for _, path := range []string{
		"/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8",
		"/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8",
		"/api/arcades/club-piu/cabs/piu-1/dvr/hls/files/unknown.m4s",
		"/api/arcades/club-piu/cabs/piu-1/dvr/chunks/missing/sprite",
	} {
		resp, err := e.ownerCl.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	if got := counting.gets.Load(); got != 1 {
		t.Fatalf("GetCabTimeline calls = %d, want 1 (cached within TTL)", got)
	}

	// Daemon timeline upload invalidates cache immediately.
	postTL(2, 25)
	resp, err := e.ownerCl.Get(ts.URL + "/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	plBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if got := counting.gets.Load(); got != 2 {
		t.Fatalf("GetCabTimeline calls after invalidation = %d, want 2", got)
	}
	if !strings.Contains(string(plBytes), "#EXT-X-MEDIA-SEQUENCE:25\n") {
		t.Fatalf("expected updated sequence 25 after invalidation, got:\n%s", string(plBytes))
	}

	// Expiry triggers a fresh store read.
	e.srv.timelineTTL = 25 * time.Millisecond
	e.srv.invalidateCabTimelineCache(e.cab.ID)
	r1, _ := e.ownerCl.Get(ts.URL + "/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8")
	_ = r1.Body.Close()
	time.Sleep(40 * time.Millisecond)
	r2, _ := e.ownerCl.Get(ts.URL + "/api/arcades/club-piu/cabs/piu-1/dvr/hls/playlist.m3u8")
	_ = r2.Body.Close()
	if got := counting.gets.Load(); got != 4 {
		t.Fatalf("GetCabTimeline calls after TTL expiry = %d, want 4", got)
	}
}

type staleJobUpdatedAtStore struct {
	cloudstore.Store
	mu        sync.Mutex
	overrides map[string]time.Time
}

func (s *staleJobUpdatedAtStore) GetJob(ctx context.Context, jobID string) (cloudstore.Job, error) {
	j, err := s.Store.GetJob(ctx, jobID)
	if err != nil {
		return j, err
	}
	s.mu.Lock()
	ts, ok := s.overrides[jobID]
	s.mu.Unlock()
	if ok {
		j.UpdatedAt = ts
	}
	return j, nil
}

func TestClipAndJobRecovery(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	baseStore, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer baseStore.Close()

	st := &staleJobUpdatedAtStore{
		Store:     baseStore,
		overrides: map[string]time.Time{},
	}

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	srv := New(st, googleClient, Config{PublicBaseURL: "https://example.test", ActiveWindow: time.Minute})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	daemonTok := "daemon-tok-recovery"
	now := time.Now().UTC()
	if err := st.CreateArcade(ctx, cloudstore.Arcade{Slug: "arc", Name: "Arc", OwnerSub: "sub-owner-a"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(ctx, cloudstore.User{GoogleSub: "sub-owner-a"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCab(ctx, cloudstore.Cab{
		ID:              "cab-1",
		ArcadeSlug:      "arc",
		Name:            "Cab 1",
		DaemonTokenHash: crypto.HashToken(daemonTok),
		LastSeenAt:      now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
		ArcadeSlug:  "arc",
		UserSub:     "sub-owner-a",
		DisplayName: "Owner A",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "arc", "sub-owner-a", "tok-yt", "ref-yt", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ownerTok, err := st.CreateSession(ctx, "sub-owner-a", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []cloudstore.Clip{
		{ID: "clip-extracting", ArcadeSlug: "arc", CabID: "cab-1", UserSub: "sub-owner-a", Title: "Extracting", Status: cloudstore.ClipStatusExtracting, BytesUploaded: 42, ErrorMessage: "old", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
		{ID: "clip-ready", ArcadeSlug: "arc", CabID: "cab-1", UserSub: "sub-owner-a", Title: "Ready", Status: cloudstore.ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
		{ID: "clip-failed", ArcadeSlug: "arc", CabID: "cab-1", UserSub: "sub-owner-a", Title: "Failed", Status: cloudstore.ClipStatusFailed, ErrorMessage: "boom", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	} {
		if err := st.CreateClip(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	postDaemon := func(path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+daemonTok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Daemon can requeue a stranded extracting clip back to queued.
	if code := postDaemon("/daemon/v1/clips/clip-extracting/progress", `{"status":"queued","status_detail":"Requeued after cab daemon restart."}`); code != http.StatusOK {
		t.Fatalf("requeue extracting clip status = %d, want 200", code)
	}
	requeued, err := st.GetClip(ctx, "clip-extracting")
	if err != nil {
		t.Fatal(err)
	}
	if requeued.Status != cloudstore.ClipStatusQueued || requeued.BytesUploaded != 0 || requeued.ErrorMessage != "" {
		t.Fatalf("requeued clip = %+v, want status=queued bytes_uploaded=0 error_message=\"\"", requeued)
	}

	// Daemon cannot requeue already ready or failed clips.
	for _, id := range []string{"clip-ready", "clip-failed"} {
		if code := postDaemon("/daemon/v1/clips/"+id+"/progress", `{"status":"queued"}`); code != http.StatusConflict {
			t.Fatalf("requeue %s status = %d, want 409", id, code)
		}
	}

	// Daemon job progress accepts uploading -> failed with daemon_restarted error code.
	for _, j := range []cloudstore.Job{
		{ID: "job-restart", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "clip-ready", UserSub: "sub-owner-a", Title: "Restart", Status: cloudstore.JobStatusUploading, BytesUploaded: 100, CreatedAt: now},
		{ID: "job-fresh-up", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "clip-ready", UserSub: "sub-owner-a", Title: "Fresh", Status: cloudstore.JobStatusUploading, BytesUploaded: 100, CreatedAt: now},
		{ID: "job-stale-up", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "clip-ready", UserSub: "sub-owner-a", Title: "Stale", Status: cloudstore.JobStatusUploading, BytesUploaded: 500, ErrorCode: "old", ErrorMessage: "old", CreatedAt: now.Add(-20 * time.Minute)},
	} {
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	if code := postDaemon("/daemon/v1/jobs/job-restart/progress", `{"status":"failed","error_code":"daemon_restarted","error_message":"Cab restarted during upload."}`); code != http.StatusOK {
		t.Fatalf("job uploading->failed status = %d, want 200", code)
	}
	failedJob, err := st.GetJob(ctx, "job-restart")
	if err != nil {
		t.Fatal(err)
	}
	if failedJob.Status != cloudstore.JobStatusFailed || failedJob.ErrorCode != "daemon_restarted" || !failedJob.CanRetry {
		t.Fatalf("failed job = %+v, want status=failed error_code=daemon_restarted can_retry=true", failedJob)
	}

	postRetry := func(jobID string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/arcades/arc/jobs/"+jobID+"/retry", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: ownerTok})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Fresh uploading job cannot be retried.
	if code := postRetry("job-fresh-up"); code != http.StatusBadRequest {
		t.Fatalf("retry fresh uploading job status = %d, want 400", code)
	}

	// Stale uploading job (>15m since UpdatedAt) can be retried.
	st.mu.Lock()
	st.overrides["job-stale-up"] = now.Add(-16 * time.Minute)
	st.mu.Unlock()
	if code := postRetry("job-stale-up"); code != http.StatusAccepted {
		t.Fatalf("retry stale uploading job status = %d, want 202", code)
	}
	st.mu.Lock()
	delete(st.overrides, "job-stale-up")
	st.mu.Unlock()
	retried, err := st.GetJob(ctx, "job-stale-up")
	if err != nil {
		t.Fatal(err)
	}
	if retried.Status != cloudstore.JobStatusQueued || retried.BytesUploaded != 0 || retried.ErrorCode != "" || retried.ErrorMessage != "" {
		t.Fatalf("retried stale job = %+v, want queued with cleared progress/errors", retried)
	}
}

func TestClipAndUploadTitleValidation(t *testing.T) {
	if _, err := validateClipTitle("   "); err == nil {
		t.Fatal("expected empty title to fail")
	}
	if _, err := validateClipTitle("bad <title"); err == nil {
		t.Fatal("expected '<' title to fail")
	}
	if _, err := validateClipTitle("bad title>"); err == nil {
		t.Fatal("expected '>' title to fail")
	}
	if _, err := validateClipTitle(strings.Repeat("a", 101)); err == nil {
		t.Fatal("expected 101-char ASCII title to fail")
	}
	if _, err := validateClipTitle(strings.Repeat("♪", 101)); err == nil {
		t.Fatal("expected 101-rune title to fail")
	}
	if got, err := validateClipTitle(" " + strings.Repeat("♪", 100) + " "); err != nil || len([]rune(got)) != 100 {
		t.Fatalf("validateClipTitle(100 runes) = (%q, %v), want 100 runes and nil err", got, err)
	}

	ctx := context.Background()
	tmp := t.TempDir()
	mockGoogle := newMockGoogleServer(t)

	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(tmp, "test.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	srv := New(st, googleClient, Config{PublicBaseURL: "https://example.test", ActiveWindow: time.Minute})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	now := time.Now().UTC()
	if err := st.CreateArcade(ctx, cloudstore.Arcade{Slug: "arc", Name: "Arc", OwnerSub: "sub-owner-a"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(ctx, cloudstore.User{GoogleSub: "sub-owner-a"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCab(ctx, cloudstore.Cab{ID: "cab-1", ArcadeSlug: "arc", Name: "Cab 1", LastSeenAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: "arc", UserSub: "sub-owner-a", DisplayName: "Owner A"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "arc", "sub-owner-a", "tok-yt", "ref-yt", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ownerTok, err := st.CreateSession(ctx, "sub-owner-a", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []cloudstore.Clip{
		{ID: "clip-ok", ArcadeSlug: "arc", CabID: "cab-1", UserSub: "sub-owner-a", Title: "Valid Title", Status: cloudstore.ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
		{ID: "clip-angle", ArcadeSlug: "arc", CabID: "cab-1", UserSub: "sub-owner-a", Title: "Bad <Title>", Status: cloudstore.ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	} {
		if err := st.CreateClip(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	postJSON := func(path string, payload map[string]any) int {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: ownerTok})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	startStr := now.Add(-2 * time.Minute).Format(time.RFC3339)
	endStr := now.Add(-time.Minute).Format(time.RFC3339)
	for _, tc := range []struct {
		name  string
		title string
		want  int
	}{
		{"lt", "A < B", http.StatusBadRequest},
		{"gt", "A > B", http.StatusBadRequest},
		{"101 ascii", strings.Repeat("x", 101), http.StatusBadRequest},
		{"101 runes", strings.Repeat("♪", 101), http.StatusBadRequest},
		{"100 runes", strings.Repeat("♪", 100), http.StatusAccepted},
	} {
		if code := postJSON("/api/arcades/arc/cabs/cab-1/clips", map[string]any{
			"start_time": startStr,
			"end_time":   endStr,
			"title":      tc.title,
		}); code != tc.want {
			t.Fatalf("create clip %s: status = %d, want %d", tc.name, code, tc.want)
		}
	}

	for _, tc := range []struct {
		name   string
		clipID string
		title  string
		want   int
	}{
		{"override lt", "clip-ok", "Bad < Title", http.StatusBadRequest},
		{"override gt", "clip-ok", "Bad > Title", http.StatusBadRequest},
		{"override 101 runes", "clip-ok", strings.Repeat("♪", 101), http.StatusBadRequest},
		{"stored angle", "clip-angle", "", http.StatusBadRequest},
		{"override 100 runes", "clip-ok", strings.Repeat("♪", 100), http.StatusAccepted},
	} {
		if code := postJSON("/api/arcades/arc/clips/"+tc.clipID+"/upload", map[string]any{
			"title": tc.title,
		}); code != tc.want {
			t.Fatalf("upload clip %s: status = %d, want %d", tc.name, code, tc.want)
		}
	}
}

func TestUploadVideoSettings(t *testing.T) {
	ctx := context.Background()
	mockGoogle := newMockGoogleServer(t)
	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(t.TempDir(), "test.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := New(st, &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}, Config{PublicBaseURL: "https://example.test", ActiveWindow: time.Minute})

	now := time.Now().UTC()
	const player, cabToken = "sub-owner-a", "cab-token"
	for _, err := range []error{
		st.CreateArcade(ctx, cloudstore.Arcade{Slug: "arc", Name: "Arc", OwnerSub: player}),
		st.UpsertUser(ctx, cloudstore.User{GoogleSub: player}),
		st.UpsertCab(ctx, cloudstore.Cab{ID: "cab-1", ArcadeSlug: "arc", Name: "Cab 1", DaemonTokenHash: crypto.HashToken(cabToken), LastSeenAt: now}),
		st.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: "arc", UserSub: player, DisplayName: "Owner A"}),
		st.UpdateArcadeProfileYouTubeTokens(ctx, "arc", player, "tok-yt", "ref-yt", now.Add(time.Hour)),
		st.CreateClip(ctx, cloudstore.Clip{ID: "clip-1", ArcadeSlug: "arc", CabID: "cab-1", UserSub: player, Title: "Clip", Status: cloudstore.ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	session, err := st.CreateSession(ctx, player, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// post sends body and decodes the reply into out, if there is one.
	post := func(path, body string, daemon bool, out any) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if daemon {
			req.Header.Set("Authorization", "Bearer "+cabToken)
		} else {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatalf("%s: %v in %s", path, err, rec.Body)
			}
		}
		return rec.Code
	}
	upload := func(body string) cloudstore.Job {
		t.Helper()
		var out struct {
			Job cloudstore.Job `json:"job"`
		}
		if code := post("/api/arcades/arc/clips/clip-1/upload", body, false, &out); code != http.StatusAccepted {
			t.Fatalf("upload %s = %d, want 202", body, code)
		}
		return out.Job
	}
	type claimReply struct {
		Description string `json:"description"`
		Privacy     string `json:"privacy"`
	}

	for name, body := range map[string]string{
		"unknown privacy":  `{"privacy":"secret"}`,
		"angle bracket":    `{"description":"a < b"}`,
		"long description": `{"description":"` + strings.Repeat("♪", 1667) + `"}`, // 5001 bytes
	} {
		if code := post("/api/arcades/arc/clips/clip-1/upload", body, false, nil); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", name, code)
		}
	}

	t.Run("a page that sends no settings gets the defaults", func(t *testing.T) {
		job := upload(`{"title":"Clip"}`)
		var got claimReply
		if code := post("/daemon/v1/jobs/"+job.ID+"/claim", "", true, &got); code != http.StatusOK {
			t.Fatalf("claim = %d, want 200", code)
		}
		if want := (claimReply{cloudstore.DefaultVideoDescription, "unlisted"}); got != want {
			t.Fatalf("claim = %+v, want %+v", got, want)
		}
	})

	t.Run("saved defaults", func(t *testing.T) {
		defaults := func() cloudstore.YouTubeDefaults {
			t.Helper()
			var me struct {
				User struct {
					YouTubeDefaults cloudstore.YouTubeDefaults `json:"youtube_defaults"`
				} `json:"user"`
			}
			req := httptest.NewRequest(http.MethodGet, "/api/arcades/arc/me", nil)
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
				t.Fatal(err)
			}
			return me.User.YouTubeDefaults
		}
		for _, tc := range []struct {
			body string
			code int
			want cloudstore.YouTubeDefaults
		}{
			{`{}`, http.StatusOK, cloudstore.YouTubeDefaults{Description: cloudstore.DefaultVideoDescription, Privacy: "unlisted"}},
			{`{"privacy":"private"}`, http.StatusOK, cloudstore.YouTubeDefaults{Description: cloudstore.DefaultVideoDescription, Privacy: "private"}},
			{`{"description":"","title_template":" {song} "}`, http.StatusOK, cloudstore.YouTubeDefaults{TitleTemplate: "{song}", Privacy: "private"}},
			{`{"description":"New","privacy":"secret"}`, http.StatusBadRequest, cloudstore.YouTubeDefaults{TitleTemplate: "{song}", Privacy: "private"}},
			{`{"title_template":"<{song}>"}`, http.StatusBadRequest, cloudstore.YouTubeDefaults{TitleTemplate: "{song}", Privacy: "private"}},
		} {
			req := httptest.NewRequest(http.MethodPut, "/api/arcades/arc/youtube-defaults", strings.NewReader(tc.body))
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if got := defaults(); rec.Code != tc.code || got != tc.want {
				t.Fatalf("%s = %d and %+v, want %d and %+v", tc.body, rec.Code, got, tc.code, tc.want)
			}
		}
	})

	t.Run("the cab gets what the player chose, including no description", func(t *testing.T) {
		job := upload(`{"description":"","privacy":"private"}`)
		var got claimReply
		if code := post("/daemon/v1/jobs/"+job.ID+"/claim", "", true, &got); code != http.StatusOK {
			t.Fatalf("claim = %d, want 200", code)
		}
		if want := (claimReply{"", "private"}); got != want {
			t.Fatalf("claim = %+v, want %+v", got, want)
		}
	})

	t.Run("saves the privacy that YouTube set", func(t *testing.T) {
		job := upload(`{"description":"Best run","privacy":"public"}`)
		if code := post("/daemon/v1/jobs/"+job.ID+"/complete", `{"youtube_video_id":"yt-1","youtube_privacy":"private"}`, true, nil); code != http.StatusOK {
			t.Fatalf("complete = %d, want 200", code)
		}
		done, err := st.GetJob(ctx, job.ID)
		if err != nil || done.Privacy != cloudstore.VideoPublic || done.YouTubePrivacy != cloudstore.VideoPrivate {
			t.Fatalf("job = (%+v, %v), want public as chosen and private as set", done, err)
		}
	})
}

func TestTimelineOmitsPlayerUserSub(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "ALICE#1111", true, now.Add(-1*time.Hour))
	env.approvePlayer(t, "sub-bob", "Bob", "BOB#2222", true, now.Add(-1*time.Hour))
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})

	env.postTimeline(t,
		[]cloudstore.DVRChunkMeta{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now}},
		[]cloudstore.DVRAnnotation{
			{StartTime: now.Add(-5 * time.Minute), EndTime: now.Add(-3 * time.Minute), Side: 1, RawTags: []string{"ALICE#1111"}},
			{StartTime: now.Add(-5 * time.Minute), EndTime: now.Add(-3 * time.Minute), Side: 2, RawTags: []string{"BOB#2222"}},
		},
		[]cloudstore.DVRSongAnnotation{{
			StartTime: now.Add(-5 * time.Minute),
			EndTime:   now.Add(-3 * time.Minute),
			Title:     "Privacy Check",
			Players: []cloudstore.DVRSongPlayer{
				{RawTag: "ALICE#1111", Side: 1, Chart: "S18", Score: 950000},
				{RawTag: "BOB#2222", Side: 2, Chart: "S19", Score: 940000},
			},
		}},
	)

	resp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/cabs/" + env.cab.ID + "/dvr/timeline")
	if err != nil {
		t.Fatalf("GET timeline: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline status = %d: %s", resp.StatusCode, string(raw))
	}
	body := string(raw)
	for _, forbidden := range []string{"user_sub", "sub-alice", "sub-bob"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("timeline response leaked %q: %s", forbidden, body)
		}
	}
	if !strings.Contains(body, `"is_me":true`) || !strings.Contains(body, `"is_me":false`) {
		t.Fatalf("expected is_me flags in timeline response: %s", body)
	}
}

type cancelingTimelineStore struct {
	cloudstore.Store
}

func (s cancelingTimelineStore) GetCabTimeline(ctx context.Context, cabID string) (cloudstore.CabTimeline, error) {
	return cloudstore.CabTimeline{}, context.Canceled
}

func TestTimelineCanceledRequestDoesNotLogError(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	env.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})
	var logBuf bytes.Buffer
	env.srv.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	env.srv.store = cancelingTimelineStore{Store: env.store}

	resp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/cabs/" + env.cab.ID + "/dvr/timeline")
	if err != nil {
		t.Fatalf("GET timeline: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusInternalServerError {
		t.Fatalf("canceled timeline request returned 500, want non-500")
	}
	if strings.Contains(logBuf.String(), `"level":"ERROR"`) {
		t.Fatalf("canceled timeline request logged ERROR: %s", logBuf.String())
	}
}

func TestDaemonTimelineAcceptsGzipAndRawJSONAndHasViewers(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	env.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})

	now := time.Now().UTC().Truncate(time.Second)
	rawBody, _ := json.Marshal(map[string]any{
		"chunks": []daemonChunkInput{{
			ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-5 * time.Minute), EndTime: now, DurationSec: 300,
		}},
	})

	// 1. Uncompressed JSON still accepted.
	reqRaw, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(rawBody))
	reqRaw.Header.Set("Authorization", "Bearer "+env.cabToken)
	reqRaw.Header.Set("Content-Type", "application/json")
	respRaw, err := http.DefaultClient.Do(reqRaw)
	if err != nil {
		t.Fatalf("raw timeline POST: %v", err)
	}
	_ = respRaw.Body.Close()
	if respRaw.StatusCode != http.StatusOK {
		t.Fatalf("raw timeline POST status = %d, want 200", respRaw.StatusCode)
	}

	// 2. Gzip JSON accepted.
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write(rawBody)
	_ = gz.Close()
	reqGZ, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(gzBuf.Bytes()))
	reqGZ.Header.Set("Authorization", "Bearer "+env.cabToken)
	reqGZ.Header.Set("Content-Type", "application/json")
	reqGZ.Header.Set("Content-Encoding", "gzip")
	respGZ, err := http.DefaultClient.Do(reqGZ)
	if err != nil {
		t.Fatalf("gzip timeline POST: %v", err)
	}
	_ = respGZ.Body.Close()
	if respGZ.StatusCode != http.StatusOK {
		t.Fatalf("gzip timeline POST status = %d, want 200", respGZ.StatusCode)
	}

	// 3. Corrupt gzip rejected with 400.
	reqBad, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewBufferString("not-gzip"))
	reqBad.Header.Set("Authorization", "Bearer "+env.cabToken)
	reqBad.Header.Set("Content-Type", "application/json")
	reqBad.Header.Set("Content-Encoding", "gzip")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatalf("corrupt gzip timeline POST: %v", err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("corrupt gzip timeline POST status = %d, want 400", respBad.StatusCode)
	}

	// 4. Heartbeat reports has_viewers=false when idle, then true after viewer loads timeline.
	checkHasViewers := func() bool {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/heartbeat", bytes.NewBufferString(`{}`))
		req.Header.Set("Authorization", "Bearer "+env.cabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
		defer resp.Body.Close()
		var out struct {
			HasViewers bool `json:"has_viewers"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode heartbeat: %v", err)
		}
		return out.HasViewers
	}
	if checkHasViewers() {
		t.Fatal("expected has_viewers=false before any viewer opened timeline")
	}
	tlResp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/cabs/" + env.cab.ID + "/dvr/timeline")
	if err != nil {
		t.Fatalf("GET timeline: %v", err)
	}
	_ = tlResp.Body.Close()
	if !checkHasViewers() {
		t.Fatal("expected has_viewers=true after viewer opened timeline")
	}
}

type phase4SpyStore struct {
	cloudstore.Store
	mu                 sync.Mutex
	getCabTimeline     int
	listArcadeProfiles int
	listClipsByUser    int
	listJobsByUser     int
}

func (s *phase4SpyStore) GetCabTimeline(ctx context.Context, cabID string) (cloudstore.CabTimeline, error) {
	s.mu.Lock()
	s.getCabTimeline++
	s.mu.Unlock()
	return s.Store.GetCabTimeline(ctx, cabID)
}

func (s *phase4SpyStore) ListArcadeProfiles(ctx context.Context, arcadeSlug string) ([]cloudstore.ArcadeProfile, error) {
	s.mu.Lock()
	s.listArcadeProfiles++
	s.mu.Unlock()
	return s.Store.ListArcadeProfiles(ctx, arcadeSlug)
}

func (s *phase4SpyStore) ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]cloudstore.Clip, error) {
	s.mu.Lock()
	s.listClipsByUser++
	s.mu.Unlock()
	return s.Store.ListClipsByUserAndArcade(ctx, userSub, arcadeSlug, limit)
}

func (s *phase4SpyStore) ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]cloudstore.Job, error) {
	s.mu.Lock()
	s.listJobsByUser++
	s.mu.Unlock()
	return s.Store.ListJobsByUserAndArcade(ctx, userSub, arcadeSlug, limit)
}

// The timeline is asked for every 15 seconds, so it must not carry the sound of the whole recording.
func TestTimelineLeavesOutSoundOfFinishedChunks(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	env.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})
	now := time.Now().UTC().Truncate(time.Second)
	if err := env.store.UpsertCabTimeline(t.Context(), cloudstore.CabTimeline{
		CabID: env.cab.ID, ArcadeSlug: env.arcade.Slug, UpdatedAt: now,
		Chunks: []cloudstore.DVRChunkMeta{
			{ID: "done", Filename: "done.mkv", StartTime: now.Add(-10 * time.Minute), EndTime: now.Add(-5 * time.Minute), WaveformPeaks: "DONE", WaveformIntervalMs: 500},
			{ID: "silent", Filename: "silent.mkv", StartTime: now.Add(-5 * time.Minute), EndTime: now.Add(-time.Minute)},
			{ID: "live", Filename: "live.mkv", StartTime: now.Add(-time.Minute), EndTime: now, Live: true, WaveformPeaks: "LIVE", WaveformIntervalMs: 500},
		},
	}); err != nil {
		t.Fatalf("UpsertCabTimeline: %v", err)
	}
	get := func(path string, out any) {
		t.Helper()
		resp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/cabs/" + env.cab.ID + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}

	var tl struct{ Chunks []cloudstore.DVRChunkMeta }
	get("/dvr/timeline", &tl)
	if len(tl.Chunks) != 3 || tl.Chunks[0].WaveformPeaks != "" || tl.Chunks[0].WaveformIntervalMs != 500 || tl.Chunks[2].WaveformPeaks != "LIVE" {
		t.Fatalf("timeline chunks = %+v, want sound only for the live one", tl.Chunks)
	}
	var sound struct{ Waveforms []dvrWaveformView }
	get("/dvr/waveforms", &sound)
	if want := []dvrWaveformView{{ChunkID: "done", Peaks: "DONE"}}; !slices.Equal(sound.Waveforms, want) {
		t.Fatalf("waveforms = %+v, want %+v", sound.Waveforms, want)
	}
}

func TestTimelineETagCachingAndSingleProfileRead(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	env.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})

	spy := &phase4SpyStore{Store: env.store}
	env.srv.store = spy
	env.srv.timelineTTL = 5 * time.Second

	now := time.Now().UTC().Truncate(time.Second)
	uploadTimeline := func(chunks []daemonChunkInput, songs []cloudstore.DVRSongAnnotation) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"chunks": chunks,
			"hls_generations": []cloudstore.HLSGeneration{{
				ID: "g1", StartTime: now.Add(-5 * time.Minute), FirstSeq: 0, DurationsMs: []int{4000, 4000},
			}},
			"annotations": []cloudstore.DVRAnnotation{{
				StartTime: now.Add(-2 * time.Minute), EndTime: now.Add(-1 * time.Minute), Side: 1, RawTags: []string{"ALPHA#0001"},
			}},
			"songs": songs,
		})
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/dvr/timeline", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+env.cabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("upload timeline: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("upload timeline status = %d", resp.StatusCode)
		}
	}

	baseChunks := []daemonChunkInput{{ID: "c1", Filename: "c1.mkv", StartTime: now.Add(-5 * time.Minute), EndTime: now, DurationSec: 300}}
	baseSongs := []cloudstore.DVRSongAnnotation{{StartTime: now.Add(-2 * time.Minute), EndTime: now.Add(-1 * time.Minute), Title: "Song A"}}
	uploadTimeline(baseChunks, baseSongs)

	// Reset counters after upload (auto-save inspects profiles during upload).
	spy.mu.Lock()
	spy.listArcadeProfiles = 0
	spy.getCabTimeline = 0
	spy.mu.Unlock()

	tlURL := env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/cabs/" + env.cab.ID + "/dvr/timeline"
	resp1, err := env.aliceCl.Get(tlURL)
	if err != nil {
		t.Fatalf("GET timeline 1: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline 1 status = %d", resp1.StatusCode)
	}
	etag1 := resp1.Header.Get("ETag")
	if !strings.HasPrefix(etag1, `W/"`) {
		t.Fatalf("expected weak ETag, got %q", etag1)
	}
	if spy.listArcadeProfiles != 1 {
		t.Fatalf("listArcadeProfiles = %d, want 1", spy.listArcadeProfiles)
	}
	if spy.getCabTimeline != 1 {
		t.Fatalf("getCabTimeline = %d, want 1", spy.getCabTimeline)
	}

	// Second request hits timeline cache and returns 304 on matching If-None-Match.
	// A heartbeat updating only LastSeenAt must not bust the ETag.
	if err := env.store.UpdateCabHeartbeat(context.Background(), env.cab.ID, cloudstore.CabHeartbeat{
		OBSConnected: true, RecordingActive: true, SeenAt: now.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	req2, _ := http.NewRequest(http.MethodGet, tlURL, nil)
	req2.Header.Set("If-None-Match", etag1)
	resp2, err := env.aliceCl.Do(req2)
	if err != nil {
		t.Fatalf("GET timeline 2: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotModified {
		t.Fatalf("GET timeline 2 status = %d, want 304", resp2.StatusCode)
	}
	if spy.getCabTimeline != 1 {
		t.Fatalf("expected cached timeline hit, got %d reads", spy.getCabTimeline)
	}

	// Playlist cache returns identical body and updates after a new timeline upload.
	plURL := env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/cabs/" + env.cab.ID + "/dvr/hls/playlist.m3u8"
	pl1, err := env.aliceCl.Get(plURL)
	if err != nil {
		t.Fatalf("GET playlist 1: %v", err)
	}
	plBody1, _ := io.ReadAll(pl1.Body)
	_ = pl1.Body.Close()
	if pl1.StatusCode != http.StatusOK || !strings.Contains(string(plBody1), "#EXTM3U") {
		t.Fatalf("playlist 1 status=%d body=%q", pl1.StatusCode, string(plBody1))
	}

	// Adding a song invalidates both timeline ETag and HLS playlist cache.
	uploadTimeline(
		append(baseChunks, daemonChunkInput{ID: "c2", Filename: "c2.mkv", StartTime: now, EndTime: now.Add(time.Minute), DurationSec: 60}),
		append(baseSongs, cloudstore.DVRSongAnnotation{StartTime: now, EndTime: now.Add(time.Minute), Title: "Song B"}),
	)
	req3, _ := http.NewRequest(http.MethodGet, tlURL, nil)
	req3.Header.Set("If-None-Match", etag1)
	resp3, err := env.aliceCl.Do(req3)
	if err != nil {
		t.Fatalf("GET timeline 3: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline 3 status = %d, want 200 after update", resp3.StatusCode)
	}
	if etag3 := resp3.Header.Get("ETag"); etag3 == "" || etag3 == etag1 {
		t.Fatalf("expected new ETag after update, got %q (old %q)", etag3, etag1)
	}
}

func TestArcadeMeSkipsClipsAndJobsForPendingUsers(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	if err := env.store.UpsertArcadeProfile(context.Background(), cloudstore.ArcadeProfile{
		ArcadeSlug: env.arcade.Slug, UserSub: "sub-alice", DisplayName: "Alice",
	}); err != nil {
		t.Fatalf("UpsertArcadeProfile: %v", err)
	}
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessPending})

	spy := &phase4SpyStore{Store: env.store}
	env.srv.store = spy

	resp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me")
	if err != nil {
		t.Fatalf("GET /me: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /me status = %d", resp.StatusCode)
	}
	var out struct {
		Clips []json.RawMessage `json:"clips"`
		Jobs  []json.RawMessage `json:"jobs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode /me: %v", err)
	}
	if len(out.Clips) != 0 || len(out.Jobs) != 0 {
		t.Fatalf("expected empty clips/jobs for pending user, got clips=%d jobs=%d", len(out.Clips), len(out.Jobs))
	}
	if spy.listClipsByUser != 0 || spy.listJobsByUser != 0 {
		t.Fatalf("pending /me should not query clips/jobs, got clips=%d jobs=%d", spy.listClipsByUser, spy.listJobsByUser)
	}
}

func TestServerWithCachedStoreSecurityInvalidation(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	env.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})

	cs := cloudstore.NewCachedStore(env.store, cloudstore.CacheConfig{DisableBackgroundFlush: true})
	env.srv.store = cs
	t.Cleanup(func() { _ = cs.Flush(context.Background()) })

	tlURL := env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/cabs/" + env.cab.ID + "/dvr/timeline"
	resp, err := env.aliceCl.Get(tlURL)
	if err != nil {
		t.Fatalf("GET timeline allowed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed timeline status = %d, want 200", resp.StatusCode)
	}

	// Block player through CachedStore and confirm immediate denial.
	if _, err := cs.UpdateArcadeProfileAccess(context.Background(), env.arcade.Slug, "sub-alice", func(a *cloudstore.PlayerAccess) error {
		a.Status = cloudstore.AccessBlocked
		a.LiveView = false
		return nil
	}); err != nil {
		t.Fatalf("block player: %v", err)
	}
	resp2, err := env.aliceCl.Get(tlURL)
	if err != nil {
		t.Fatalf("GET timeline blocked: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked timeline status = %d, want 403", resp2.StatusCode)
	}

	// Logout immediately invalidates session cache.
	meURL := env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me"
	logoutReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/auth/logout", nil)
	logoutResp, err := env.aliceCl.Do(logoutReq)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	_ = logoutResp.Body.Close()
	meResp, err := env.aliceCl.Get(meURL)
	if err != nil {
		t.Fatalf("GET /me after logout: %v", err)
	}
	defer meResp.Body.Close()
	var me struct {
		Authenticated bool `json:"authenticated"`
	}
	if err := json.NewDecoder(meResp.Body).Decode(&me); err != nil {
		t.Fatalf("decode /me: %v", err)
	}
	if me.Authenticated {
		t.Fatal("expected authenticated=false immediately after logout")
	}
}

func TestPhase5PrivacyAccessAndLimits(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Wire /revoke tracking on a mock Google client.
	var (
		revokedMu sync.Mutex
		revoked   []string
	)
	revokeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		revokedMu.Lock()
		revoked = append(revoked, r.FormValue("token"))
		revokedMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer revokeSrv.Close()
	env.srv.google.RevokeURL = revokeSrv.URL
	env.srv.google.HTTPClient = revokeSrv.Client()

	// 1. 4-hour max clip length enforced on POST /clips.
	env.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved, LiveView: true})
	tooLongBody, _ := json.Marshal(map[string]string{
		"start_time": now.Add(-5 * time.Hour).Format(time.RFC3339),
		"end_time":   now.Format(time.RFC3339),
		"title":      "Too Long",
	})
	tooLongResp, err := env.aliceCl.Post(env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/cabs/"+env.cab.ID+"/clips", "application/json", bytes.NewReader(tooLongBody))
	if err != nil {
		t.Fatalf("POST too-long clip: %v", err)
	}
	_ = tooLongResp.Body.Close()
	if tooLongResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("too-long clip status = %d, want 400", tooLongResp.StatusCode)
	}

	// 2. Non-split commands are admin-only via GET /commands/{id}.
	for _, cmd := range []cloudstore.Command{
		{ID: "cmd-split", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, Type: "split_now", RequestedBySub: "sub-alice", Status: cloudstore.CommandDone, CreatedAt: now, ExpiresAt: now.Add(time.Minute)},
		{ID: "cmd-test", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, Type: "test_detection", RequestedBySub: "sub-owner-a", Status: cloudstore.CommandDone, CreatedAt: now, ExpiresAt: now.Add(time.Minute)},
	} {
		if err := env.store.CreateCommand(ctx, cmd); err != nil {
			t.Fatalf("CreateCommand %s: %v", cmd.ID, err)
		}
	}
	splitResp, _ := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/commands/cmd-split")
	_ = splitResp.Body.Close()
	if splitResp.StatusCode != http.StatusOK {
		t.Fatalf("alice GET split_now = %d, want 200", splitResp.StatusCode)
	}
	testResp, _ := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/commands/cmd-test")
	_ = testResp.Body.Close()
	if testResp.StatusCode != http.StatusForbidden {
		t.Fatalf("alice GET test_detection = %d, want 403", testResp.StatusCode)
	}

	// 3. Co-admin cannot manage admins or co-admin invites (owner only).
	env.arcade.AdminSubs = []string{"sub-alice"}
	if err := env.store.UpsertArcade(ctx, env.arcade); err != nil {
		t.Fatalf("promote alice: %v", err)
	}
	ownerInv := cloudstore.InviteCode{Code: "CO-OWN1-1234", Kind: cloudstore.InviteArcadeCoAdmin, ArcadeSlug: env.arcade.Slug, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := env.store.CreateInviteCode(ctx, ownerInv); err != nil {
		t.Fatalf("CreateInviteCode: %v", err)
	}
	addResp, _ := env.aliceCl.Post(env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/admin/admins", "application/json", strings.NewReader(`{"user_sub":"sub-bob"}`))
	_ = addResp.Body.Close()
	if addResp.StatusCode != http.StatusForbidden {
		t.Fatalf("co-admin add admin = %d, want 403", addResp.StatusCode)
	}
	rmReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/admin/admins/sub-bob", nil)
	rmResp, _ := env.aliceCl.Do(rmReq)
	_ = rmResp.Body.Close()
	if rmResp.StatusCode != http.StatusForbidden {
		t.Fatalf("co-admin remove admin = %d, want 403", rmResp.StatusCode)
	}
	invResp, _ := env.aliceCl.Post(env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/admin/coadmin-invites", "application/json", strings.NewReader(`{"label":"Nope"}`))
	_ = invResp.Body.Close()
	if invResp.StatusCode != http.StatusForbidden {
		t.Fatalf("co-admin create invite = %d, want 403", invResp.StatusCode)
	}
	delInvReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/admin/coadmin-invites/CO-OWN1-1234", nil)
	delInvResp, _ := env.aliceCl.Do(delInvReq)
	_ = delInvResp.Body.Close()
	if delInvResp.StatusCode != http.StatusForbidden {
		t.Fatalf("co-admin delete invite = %d, want 403", delInvResp.StatusCode)
	}
	ovResp, _ := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/admin/overview")
	var ov struct {
		CoAdminInvites []json.RawMessage `json:"coadmin_invites"`
	}
	_ = json.NewDecoder(ovResp.Body).Decode(&ov)
	_ = ovResp.Body.Close()
	if len(ov.CoAdminInvites) != 0 {
		t.Fatalf("co-admin overview leaked %d invites", len(ov.CoAdminInvites))
	}

	// Demote Alice so we can test blocked access and account deletion.
	env.arcade.AdminSubs = nil
	if err := env.store.UpsertArcade(ctx, env.arcade); err != nil {
		t.Fatalf("demote alice: %v", err)
	}

	// 4. Blocked player cannot read /me cabs/clips or operate on old clips/jobs.
	clip := cloudstore.Clip{ID: "clip-old", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, UserSub: "sub-alice", Title: "Old", Status: cloudstore.ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	job := cloudstore.Job{ID: "job-old", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, ClipID: "clip-old", UserSub: "sub-alice", Title: "Old", Status: cloudstore.JobStatusFailed, CreatedAt: now}
	if err := env.store.CreateClip(ctx, clip); err != nil {
		t.Fatal(err)
	}
	if err := env.store.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessBlocked})

	meBlockedResp, _ := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me")
	var meBlocked struct {
		Cabs  []json.RawMessage `json:"cabs"`
		Clips []json.RawMessage `json:"clips"`
		Jobs  []json.RawMessage `json:"jobs"`
	}
	_ = json.NewDecoder(meBlockedResp.Body).Decode(&meBlocked)
	_ = meBlockedResp.Body.Close()
	if len(meBlocked.Cabs) != 0 || len(meBlocked.Clips) != 0 || len(meBlocked.Jobs) != 0 {
		t.Fatalf("blocked /me returned data: cabs=%d clips=%d jobs=%d", len(meBlocked.Cabs), len(meBlocked.Clips), len(meBlocked.Jobs))
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/clips/clip-old/video"},
		{http.MethodGet, "/clips/clip-old/thumbnail"},
		{http.MethodDelete, "/clips/clip-old"},
		{http.MethodPost, "/clips/clip-old/upload"},
		{http.MethodPost, "/jobs/job-old/retry"},
		{http.MethodPost, "/jobs/job-old/archive"},
		{http.MethodPost, "/jobs/archive-all"},
	} {
		req, _ := http.NewRequest(tc.method, env.ts.URL+"/api/arcades/"+env.arcade.Slug+tc.path, nil)
		resp, err := env.aliceCl.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("blocked %s %s = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 5. YouTube disconnect revokes token before clearing.
	if err := env.store.UpdateArcadeProfileYouTubeTokens(ctx, env.arcade.Slug, "sub-alice", "yt-acc-1", "yt-ref-1", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	discReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/arcades/"+env.arcade.Slug+"/youtube", nil)
	discResp, _ := env.aliceCl.Do(discReq)
	_ = discResp.Body.Close()
	if discResp.StatusCode != http.StatusOK {
		t.Fatalf("disconnect youtube = %d, want 200", discResp.StatusCode)
	}
	revokedMu.Lock()
	gotRevoked := append([]string(nil), revoked...)
	revokedMu.Unlock()
	if len(gotRevoked) != 1 || gotRevoked[0] != "yt-ref-1" {
		t.Fatalf("revoked tokens on disconnect = %v, want [yt-ref-1]", gotRevoked)
	}

	// 6. DELETE /api/account revokes token, deletes data, queues cab clip delete, clears session.
	if err := env.store.UpdateArcadeProfileYouTubeTokens(ctx, env.arcade.Slug, "sub-alice", "yt-acc-2", "yt-ref-2", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	delReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/account", nil)
	delResp, _ := env.aliceCl.Do(delReq)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/account = %d, want 200", delResp.StatusCode)
	}
	revokedMu.Lock()
	gotRevoked = append([]string(nil), revoked...)
	revokedMu.Unlock()
	if len(gotRevoked) != 2 || gotRevoked[1] != "yt-ref-2" {
		t.Fatalf("revoked tokens after account delete = %v, want [yt-ref-1 yt-ref-2]", gotRevoked)
	}
	if _, err := env.store.GetUser(ctx, "sub-alice"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Fatalf("expected user deleted, got %v", err)
	}
	if ids := env.srv.takeClipDeletes(env.cab.ID); len(ids) != 1 || ids[0] != "clip-old" {
		t.Fatalf("queued clip deletes after account delete = %v, want [clip-old]", ids)
	}
	meAfterResp, _ := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me")
	var meAfter struct {
		Authenticated bool `json:"authenticated"`
	}
	_ = json.NewDecoder(meAfterResp.Body).Decode(&meAfter)
	_ = meAfterResp.Body.Close()
	if meAfter.Authenticated {
		t.Fatal("expected unauthenticated after DELETE /api/account")
	}
}

func TestPhase6CSRFHeartbeatSanitizeReconcileAndRateLimits(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()

	// 1. CSRF blocks cross-origin state-changing requests on non-daemon routes, allows /daemon/.
	crossReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/platform/redeem-invite", strings.NewReader(`{}`))
	crossReq.Header.Set("Origin", "https://evil.example")
	crossReq.Header.Set("Content-Type", "application/json")
	crossResp, err := env.aliceCl.Do(crossReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST /api = %d, want 403", crossResp.StatusCode)
	}

	hbCrossReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/heartbeat", strings.NewReader(`{"obs_connected":true}`))
	hbCrossReq.Header.Set("Origin", "https://evil.example")
	hbCrossReq.Header.Set("Authorization", "Bearer "+env.cabToken)
	hbCrossResp, err := http.DefaultClient.Do(hbCrossReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = hbCrossResp.Body.Close()
	if hbCrossResp.StatusCode != http.StatusOK {
		t.Fatalf("cross-origin POST /daemon/v1/heartbeat = %d, want 200", hbCrossResp.StatusCode)
	}

	// 2. Malformed heartbeat returns 400 and preserves existing cab state.
	beforeCab, err := env.store.GetCab(ctx, env.cab.ID)
	if err != nil {
		t.Fatal(err)
	}
	badHBReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/heartbeat", strings.NewReader(`{not-json`))
	badHBReq.Header.Set("Authorization", "Bearer "+env.cabToken)
	badHBResp, err := http.DefaultClient.Do(badHBReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badHBResp.Body.Close()
	if badHBResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed heartbeat = %d, want 400", badHBResp.StatusCode)
	}
	afterCab, _ := env.store.GetCab(ctx, env.cab.ID)
	if afterCab.OBSConnected != beforeCab.OBSConnected {
		t.Fatalf("malformed heartbeat mutated OBSConnected: %v -> %v", beforeCab.OBSConnected, afterCab.OBSConnected)
	}

	// 3. test_detection ResultJSON sanitizes unsafe image data URLs.
	now := time.Now().UTC()
	if err := env.store.CreateCommand(ctx, cloudstore.Command{
		ID:         "cmd-det",
		ArcadeSlug: env.arcade.Slug,
		CabID:      env.cab.ID,
		Type:       "test_detection",
		Status:     cloudstore.CommandPending,
		CreatedAt:  now,
		ExpiresAt:  now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	detPayload := `{"status":"done","result_json":"{\"frame_data_url\":\"data:image/svg+xml;base64,PHN2Zz4=\",\"regions\":[{\"key\":\"a\",\"image_data_url\":\"data:image/png;base64,QUJD\"},{\"key\":\"b\",\"image_data_url\":\"javascript:alert(1)\"}]}"}`
	detReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/commands/cmd-det/result", strings.NewReader(detPayload))
	detReq.Header.Set("Authorization", "Bearer "+env.cabToken)
	detResp, err := http.DefaultClient.Do(detReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = detResp.Body.Close()
	if detResp.StatusCode != http.StatusOK {
		t.Fatalf("command result = %d, want 200", detResp.StatusCode)
	}
	gotCmd, err := env.store.GetCommand(ctx, "cmd-det")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotCmd.ResultJSON, "svg+xml") || strings.Contains(gotCmd.ResultJSON, "javascript:") {
		t.Fatalf("unsafe data URL survived sanitization: %s", gotCmd.ResultJSON)
	}
	if !strings.Contains(gotCmd.ResultJSON, "data:image/png;base64,QUJD") {
		t.Fatalf("safe PNG data URL stripped: %s", gotCmd.ResultJSON)
	}

	// 4. Reconcile keeps clips referenced by uploading (not only queued) jobs.
	if err := env.store.CreateJob(ctx, cloudstore.Job{
		ID:         "job-uploading",
		ArcadeSlug: env.arcade.Slug,
		CabID:      env.cab.ID,
		ClipID:     "clipuploading1",
		UserSub:    "sub-alice",
		Title:      "Uploading",
		Status:     cloudstore.JobStatusUploading,
		CreatedAt:  now,
	}); err != nil {
		t.Fatal(err)
	}
	recReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/clips/reconcile", strings.NewReader(`{"clip_ids":["clipuploading1","cliporphan1"]}`))
	recReq.Header.Set("Authorization", "Bearer "+env.cabToken)
	recResp, err := http.DefaultClient.Do(recReq)
	if err != nil {
		t.Fatal(err)
	}
	var recBody struct {
		Delete []string `json:"delete"`
	}
	_ = json.NewDecoder(recResp.Body).Decode(&recBody)
	_ = recResp.Body.Close()
	if recResp.StatusCode != http.StatusOK {
		t.Fatalf("reconcile = %d, want 200", recResp.StatusCode)
	}
	if slices.Contains(recBody.Delete, "clipuploading1") || !slices.Contains(recBody.Delete, "cliporphan1") {
		t.Fatalf("reconcile delete = %v, want [cliporphan1] (keeping clipuploading1)", recBody.Delete)
	}

	// 5. Rate limiter returns 429 on repeated bad daemon tokens.
	got429 := false
	for range 20 {
		r, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/daemon/v1/heartbeat", strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer wrong-token")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected 429 after repeated bad daemon tokens")
	}
}

func TestJobRetentionExpiryAndFiltering(t *testing.T) {
	env := newAutoSaveTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	env.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})
	setAccess(t, env.store, env.arcade.Slug, "sub-alice", cloudstore.PlayerAccess{Status: cloudstore.AccessApproved})
	if err := env.store.UpdateArcadeProfileYouTubeTokens(ctx, env.arcade.Slug, "sub-alice", "yt-acc", "yt-ref", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	postDaemon := func(path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+env.cabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	postAlice := func(path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := env.aliceCl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// 1. Daemon complete and fail set ExpiresAt ~30 days out; retry clears ExpiresAt.
	for _, j := range []cloudstore.Job{
		{ID: "job-done", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, ClipID: "c1", UserSub: "sub-alice", Title: "Done", Status: cloudstore.JobStatusUploading, CreatedAt: now},
		{ID: "job-fail", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, ClipID: "c2", UserSub: "sub-alice", Title: "Fail", Status: cloudstore.JobStatusUploading, CreatedAt: now},
		{ID: "job-legacy-done", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, ClipID: "c3", UserSub: "sub-alice", Title: "Legacy", Status: cloudstore.JobStatusDone, CreatedAt: now.Add(-12 * 24 * time.Hour), UpdatedAt: now.Add(-10 * 24 * time.Hour)},
		{ID: "job-exp-explicit", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, ClipID: "c4", UserSub: "sub-alice", Title: "ExpExplicit", Status: cloudstore.JobStatusFailed, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-31 * 24 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
		{ID: "job-exp-legacy", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, ClipID: "c5", UserSub: "sub-alice", Title: "ExpLegacy", Status: cloudstore.JobStatusDone, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-31 * 24 * time.Hour)},
		{ID: "job-queued-old", ArcadeSlug: env.arcade.Slug, CabID: env.cab.ID, ClipID: "c6", UserSub: "sub-alice", Title: "QueuedOld", Status: cloudstore.JobStatusQueued, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-40 * 24 * time.Hour)},
	} {
		if err := env.store.CreateJob(ctx, j); err != nil {
			t.Fatalf("CreateJob(%s): %v", j.ID, err)
		}
	}

	if code := postDaemon("/daemon/v1/jobs/job-done/complete", `{"youtube_video_id":"vid1"}`); code != http.StatusOK {
		t.Fatalf("complete job-done = %d, want 200", code)
	}
	doneJob, err := env.store.GetJob(ctx, "job-done")
	if err != nil {
		t.Fatal(err)
	}
	if delta := doneJob.ExpiresAt.Sub(now); delta < cloudstore.JobRetention-time.Minute || delta > cloudstore.JobRetention+time.Minute {
		t.Fatalf("job-done ExpiresAt delta = %v, want ~%v", delta, cloudstore.JobRetention)
	}

	if code := postDaemon("/daemon/v1/jobs/job-fail/fail", `{"error_code":"network","error_message":"timeout"}`); code != http.StatusOK {
		t.Fatalf("fail job-fail = %d, want 200", code)
	}
	failJob, err := env.store.GetJob(ctx, "job-fail")
	if err != nil {
		t.Fatal(err)
	}
	if delta := failJob.ExpiresAt.Sub(now); delta < cloudstore.JobRetention-time.Minute || delta > cloudstore.JobRetention+time.Minute {
		t.Fatalf("job-fail ExpiresAt delta = %v, want ~%v", delta, cloudstore.JobRetention)
	}

	if code := postAlice("/api/arcades/"+env.arcade.Slug+"/jobs/job-fail/retry", `{}`); code != http.StatusAccepted {
		t.Fatalf("retry job-fail = %d, want 202", code)
	}
	retried, err := env.store.GetJob(ctx, "job-fail")
	if err != nil {
		t.Fatal(err)
	}
	if retried.Status != cloudstore.JobStatusQueued || !retried.ExpiresAt.IsZero() {
		t.Fatalf("retried job = %+v, want queued with zero ExpiresAt", retried)
	}

	// 2. Archiving a legacy done job preserves UpdatedAt + 30d instead of resetting to now + 30d.
	if code := postAlice("/api/arcades/"+env.arcade.Slug+"/jobs/job-legacy-done/archive", `{"archived":true}`); code != http.StatusOK {
		t.Fatalf("archive job-legacy-done = %d, want 200", code)
	}
	legacyArchived, err := env.store.GetJob(ctx, "job-legacy-done")
	if err != nil {
		t.Fatal(err)
	}
	wantLegacyExp := now.Add(20 * 24 * time.Hour)
	if !legacyArchived.Archived || legacyArchived.ExpiresAt.Sub(wantLegacyExp).Abs() > time.Minute {
		t.Fatalf("legacy archived job ExpiresAt = %v (archived=%v), want ~%v", legacyArchived.ExpiresAt, legacyArchived.Archived, wantLegacyExp)
	}

	// 3. /me omits expired jobs (explicit and legacy) while keeping unexpired and active jobs.
	meResp, err := env.aliceCl.Get(env.ts.URL + "/api/arcades/" + env.arcade.Slug + "/me")
	if err != nil {
		t.Fatal(err)
	}
	var meBody struct {
		Jobs []cloudstore.Job `json:"jobs"`
	}
	_ = json.NewDecoder(meResp.Body).Decode(&meBody)
	_ = meResp.Body.Close()
	if meResp.StatusCode != http.StatusOK {
		t.Fatalf("/me = %d, want 200", meResp.StatusCode)
	}
	gotIDs := make(map[string]bool, len(meBody.Jobs))
	for _, j := range meBody.Jobs {
		gotIDs[j.ID] = true
	}
	for _, want := range []string{"job-done", "job-fail", "job-legacy-done", "job-queued-old"} {
		if !gotIDs[want] {
			t.Fatalf("/me missing %s; got %v", want, gotIDs)
		}
	}
	for _, hidden := range []string{"job-exp-explicit", "job-exp-legacy"} {
		if gotIDs[hidden] {
			t.Fatalf("/me leaked expired job %s; got %v", hidden, gotIDs)
		}
	}

	// 4. Retry and archive return 404 on expired jobs.
	if code := postAlice("/api/arcades/"+env.arcade.Slug+"/jobs/job-exp-explicit/retry", `{}`); code != http.StatusNotFound {
		t.Fatalf("retry expired job = %d, want 404", code)
	}
	if code := postAlice("/api/arcades/"+env.arcade.Slug+"/jobs/job-exp-legacy/archive", `{"archived":true}`); code != http.StatusNotFound {
		t.Fatalf("archive expired legacy job = %d, want 404", code)
	}
}
