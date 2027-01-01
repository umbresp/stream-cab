package cloudstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

func testBox(t *testing.T) *crypto.Box {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	return box
}

func openTestSQLite(t *testing.T) *SQLiteStore {
	t.Helper()
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"), testBox(t))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestNormalizeIDs(t *testing.T) {
	got := NormalizeIDs([]string{" sub-A ", "sub-a", "sub-A", "", "   ", "sub-B"})
	want := []string{"sub-A", "sub-a", "sub-B"}
	if len(got) != len(want) {
		t.Fatalf("NormalizeIDs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("NormalizeIDs[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestInviteCodes(t *testing.T) { onEachStore(t, testInviteCodes) }

func testInviteCodes(t *testing.T, st Store) {
	ctx := context.Background()

	now := storeNow()
	invCreate := InviteCode{
		Code:         "  ab12-cd34  ",
		Kind:         InviteArcadeCreate,
		Label:        "First Operator",
		CreatedBySub: "super-1",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}
	if err := st.CreateInviteCode(ctx, invCreate); err != nil {
		t.Fatalf("CreateInviteCode: %v", err)
	}
	if err := st.CreateInviteCode(ctx, InviteCode{Code: "AB12-CD34", Kind: InviteArcadeCreate}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateInviteCode = %v, want ErrAlreadyExists", err)
	}

	got, err := st.GetInviteCode(ctx, "ab12-cd34")
	if err != nil {
		t.Fatalf("GetInviteCode: %v", err)
	}
	if got.Code != "AB12-CD34" || got.Kind != InviteArcadeCreate {
		t.Fatalf("unexpected invite code: %+v", got)
	}

	// Wrong kind rejected.
	if _, err := st.RedeemInviteCode(ctx, "ab12-cd34", "sub-1", InviteArcadeCoAdmin, "my-arcade"); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("wrong kind redeem = %v, want ErrInviteInvalid", err)
	}

	// Concurrent redemption: strictly one succeeds.
	var wins, fails atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		sub := "sub-" + string(rune('a'+i))
		go func() {
			defer wg.Done()
			if _, err := st.RedeemInviteCode(ctx, "ab12-cd34", sub, InviteArcadeCreate, ""); err == nil {
				wins.Add(1)
			} else if errors.Is(err, ErrInviteInvalid) {
				fails.Add(1)
			} else {
				t.Errorf("unexpected redeem error: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || fails.Load() != 5 {
		t.Fatalf("concurrent redeem wins=%d fails=%d, want 1 and 5", wins.Load(), fails.Load())
	}

	// Double redeem rejected.
	if _, err := st.RedeemInviteCode(ctx, "AB12-CD34", "sub-late", InviteArcadeCreate, ""); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("double redeem = %v, want ErrInviteInvalid", err)
	}

	// Co-admin invite scoped to arcade slug.
	if err := st.CreateInviteCode(ctx, InviteCode{
		Code:       "COAD-1111",
		Kind:       InviteArcadeCoAdmin,
		ArcadeSlug: "Round1",
		CreatedAt:  now.Add(time.Second),
		ExpiresAt:  now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateInviteCode coadmin: %v", err)
	}
	if _, err := st.RedeemInviteCode(ctx, "coad-1111", "sub-co", InviteArcadeCoAdmin, "other-arcade"); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("wrong slug redeem = %v, want ErrInviteInvalid", err)
	}
	redeemed, err := st.RedeemInviteCode(ctx, "coad-1111", "sub-co", InviteArcadeCoAdmin, "round1")
	if err != nil || redeemed.RedeemedBySub != "sub-co" || redeemed.RedeemedAt.IsZero() {
		t.Fatalf("valid coadmin redeem = (%+v, %v)", redeemed, err)
	}

	// Expired invite rejected.
	if err := st.CreateInviteCode(ctx, InviteCode{
		Code:      "EXPD-0000",
		Kind:      InviteArcadeCreate,
		CreatedAt: now.Add(-2 * time.Hour),
		ExpiresAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateInviteCode expired: %v", err)
	}
	if _, err := st.RedeemInviteCode(ctx, "EXPD-0000", "sub-x", InviteArcadeCreate, ""); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("expired redeem = %v, want ErrInviteInvalid", err)
	}

	// Listing filters by kind and arcade slug.
	allCreate, err := st.ListInviteCodes(ctx, InviteArcadeCreate, "")
	if err != nil || len(allCreate) != 2 {
		t.Fatalf("ListInviteCodes(create) = (%d, %v), want 2", len(allCreate), err)
	}
	coList, err := st.ListInviteCodes(ctx, InviteArcadeCoAdmin, "ROUND1")
	if err != nil || len(coList) != 1 || coList[0].Code != "COAD-1111" {
		t.Fatalf("ListInviteCodes(coadmin, ROUND1) = (%+v, %v)", coList, err)
	}

	if err := st.DeleteInviteCode(ctx, "expd-0000"); err != nil {
		t.Fatalf("DeleteInviteCode: %v", err)
	}
	if err := st.DeleteInviteCode(ctx, "expd-0000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteInviteCode missing = %v, want ErrNotFound", err)
	}
}

func TestSuperAdmins(t *testing.T) { onEachStore(t, testSuperAdmins) }

func testSuperAdmins(t *testing.T, st Store) {
	ctx := context.Background()

	subs, err := st.ListSuperAdminSubs(ctx)
	if err != nil || subs == nil || len(subs) != 0 {
		t.Fatalf("initial ListSuperAdminSubs = (%#v, %v), want empty non-nil slice", subs, err)
	}

	if err := st.RemoveSuperAdmin(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveSuperAdmin missing = %v, want ErrNotFound", err)
	}
	if err := st.AddSuperAdmin(ctx, "  "); err == nil {
		t.Fatal("AddSuperAdmin empty succeeded, want error")
	}
	if err := st.AddSuperAdmin(ctx, " sub-a "); err != nil {
		t.Fatalf("AddSuperAdmin sub-a: %v", err)
	}
	if err := st.AddSuperAdmin(ctx, "sub-a"); err != nil {
		t.Fatalf("AddSuperAdmin sub-a duplicate: %v", err)
	}
	subs, err = st.ListSuperAdminSubs(ctx)
	if err != nil || len(subs) != 1 || subs[0] != "sub-a" {
		t.Fatalf("ListSuperAdminSubs after dedup = (%v, %v), want [sub-a]", subs, err)
	}

	if err := st.RemoveSuperAdmin(ctx, "sub-a"); !errors.Is(err, ErrLastSuperAdmin) {
		t.Fatalf("RemoveSuperAdmin last = %v, want ErrLastSuperAdmin", err)
	}
	if err := st.RemoveSuperAdmin(ctx, "sub-other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoveSuperAdmin unknown = %v, want ErrNotFound", err)
	}

	if err := st.AddSuperAdmin(ctx, "sub-b"); err != nil {
		t.Fatalf("AddSuperAdmin sub-b: %v", err)
	}
	if err := st.RemoveSuperAdmin(ctx, "sub-a"); err != nil {
		t.Fatalf("RemoveSuperAdmin sub-a with 2 admins: %v", err)
	}
	subs, err = st.ListSuperAdminSubs(ctx)
	if err != nil || len(subs) != 1 || subs[0] != "sub-b" {
		t.Fatalf("ListSuperAdminSubs after remove = (%v, %v), want [sub-b]", subs, err)
	}

	// InviteSuperAdmin create/list/redeem.
	now := storeNow()
	if err := st.CreateInviteCode(ctx, InviteCode{
		Code:         "SUPR-1234",
		Kind:         InviteSuperAdmin,
		Label:        "Co-owner",
		CreatedBySub: "sub-b",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateInviteCode super_admin: %v", err)
	}
	list, err := st.ListInviteCodes(ctx, InviteSuperAdmin, "")
	if err != nil || len(list) != 1 || list[0].Code != "SUPR-1234" {
		t.Fatalf("ListInviteCodes(super_admin) = (%+v, %v)", list, err)
	}
	redeemed, err := st.RedeemInviteCode(ctx, "supr-1234", "sub-c", InviteSuperAdmin, "")
	if err != nil || redeemed.RedeemedBySub != "sub-c" {
		t.Fatalf("RedeemInviteCode(super_admin) = (%+v, %v)", redeemed, err)
	}
}

func TestArcadesUsersAndSessions(t *testing.T) { onEachStore(t, testArcadesUsersAndSessions) }

func testArcadesUsersAndSessions(t *testing.T, st Store) {
	ctx := context.Background()

	a := Arcade{
		Slug:        "Round1-Burbank",
		Name:        "Round1 Burbank",
		OwnerSub:    "owner-sub",
		AdminSubs:   []string{"staff-sub", "staff-sub", "  "},
		Timezone:    "America/Los_Angeles",
		TitlePrefix: "R1B",
	}
	if err := st.CreateArcade(ctx, a); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	if err := st.CreateArcade(ctx, a); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate CreateArcade = %v, want ErrAlreadyExists", err)
	}
	if err := st.CreateArcade(ctx, Arcade{Slug: "admin", Name: "Reserved"}); err == nil {
		t.Fatal("CreateArcade with reserved slug succeeded, want error")
	}

	got, err := st.GetArcade(ctx, "round1-burbank")
	if err != nil {
		t.Fatalf("GetArcade: %v", err)
	}
	if !got.IsOwner("owner-sub", nil) || !got.IsOwner("super-sub", []string{"super-sub"}) || got.IsOwner("staff-sub", nil) {
		t.Fatalf("IsOwner unexpected for %+v", got)
	}
	if !got.CanAdmin("owner-sub", nil) || !got.CanAdmin("staff-sub", nil) || !got.CanAdmin("super-sub", []string{"super-sub"}) {
		t.Fatal("CanAdmin failed for authorized user")
	}
	if got.CanAdmin("nobody", nil) || got.CanAdmin("OWNER-SUB", nil) {
		t.Fatal("CanAdmin must be case-sensitive and deny unauthorized users")
	}

	got.Name = "Round1 Burbank Updated"
	if err := st.UpsertArcade(ctx, got); err != nil {
		t.Fatalf("UpsertArcade: %v", err)
	}
	if err := st.CreateArcade(ctx, Arcade{Slug: "dave-busters", Name: "Dave & Buster's", OwnerSub: "other-sub"}); err != nil {
		t.Fatalf("CreateArcade second: %v", err)
	}
	byAdmin, err := st.ListArcadesByAdminSub(ctx, "staff-sub")
	if err != nil || len(byAdmin) != 1 || byAdmin[0].Slug != "round1-burbank" {
		t.Fatalf("ListArcadesByAdminSub = (%+v, %v)", byAdmin, err)
	}
	byOwner, err := st.ListArcadesByAdminSub(ctx, "owner-sub")
	if err != nil || len(byOwner) != 1 || byOwner[0].Slug != "round1-burbank" {
		t.Fatalf("ListArcadesByAdminSub owner = (%+v, %v)", byOwner, err)
	}

	if err := st.DeleteArcade(ctx, "dave-busters"); err != nil {
		t.Fatalf("DeleteArcade: %v", err)
	}
	if err := st.DeleteArcade(ctx, "dave-busters"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteArcade missing = %v, want ErrNotFound", err)
	}

	// Users (encrypted tokens, zero PII) & sessions
	exp := storeNow().Add(time.Hour)
	if err := st.UpsertUser(ctx, User{
		GoogleSub:    "sub-1",
		RefreshToken: "refresh-secret",
		AccessToken:  "access-secret",
		TokenExpiry:  exp,
	}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	rawRefresh, rawAccess := rawUserTokens(t, st, "sub-1")
	if rawRefresh == "" || rawAccess == "" || strings.Contains(rawRefresh, "refresh-secret") || strings.Contains(rawAccess, "access-secret") {
		t.Fatalf("tokens stored in plaintext")
	}

	// UpsertUser with empty RefreshToken preserves existing RefreshToken.
	if err := st.UpsertUser(ctx, User{GoogleSub: "sub-1", AccessToken: "access-2", TokenExpiry: exp}); err != nil {
		t.Fatalf("UpsertUser preserve refresh: %v", err)
	}
	u, err := st.GetUser(ctx, "sub-1")
	if err != nil || u.RefreshToken != "refresh-secret" || u.AccessToken != "access-2" {
		t.Fatalf("GetUser unexpected: %+v, err=%v", u, err)
	}

	tok, err := st.CreateSession(ctx, "sub-1", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	su, err := st.GetUserBySession(ctx, tok, time.Hour)
	if err != nil || su.GoogleSub != "sub-1" {
		t.Fatalf("GetUserBySession = (%+v, %v)", su, err)
	}
	if err := st.DeleteSession(ctx, tok); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := st.GetUserBySession(ctx, tok, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetUserBySession after delete = %v, want ErrNotFound", err)
	}
}

func TestSQLiteHasNoLegacyTables(t *testing.T) {
	st := openTestSQLite(t)
	for _, legacy := range []string{"platform_config", "user_oauth_tokens", "replays"} {
		var name string
		err := st.db.QueryRowContext(context.Background(), `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, legacy).Scan(&name)
		if err == nil {
			t.Fatalf("legacy table %q unexpectedly exists", legacy)
		}
	}
}

// seedFullCab stores a cab with every settable and heartbeat field non-zero, so clobbering shows.
func seedFullCab(t *testing.T, st Store) Cab {
	t.Helper()
	ctx := context.Background()
	now := storeNow()
	if err := st.UpsertCab(ctx, Cab{
		ID:               "cab-1",
		ArcadeSlug:       "arcade-a",
		Name:             "Cab A1",
		GameType:         "piu_phoenix_2",
		OBSCaptureSource: "Capture Card",
		AutoSaveDisabled:  true,
		LowBitratePreview: true,
		DaemonTokenHash:   "hash-old",
		ActiveUntil:      now.Add(time.Minute),
		LastSplitAt:      now,
	}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-1", CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: true,
		OBSSources:      []string{"Capture Card"},
		SeenAt:          now,
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	cab, err := st.GetCab(ctx, "cab-1")
	if err != nil {
		t.Fatalf("GetCab: %v", err)
	}
	return cab
}

// assertCabChanged checks that the stored cab equals want apart from a newer updated_at.
func assertCabChanged(t *testing.T, st Store, want Cab) {
	t.Helper()
	got, err := st.GetCab(context.Background(), want.ID)
	if err != nil {
		t.Fatalf("GetCab: %v", err)
	}
	if !got.UpdatedAt.After(want.UpdatedAt) {
		t.Fatalf("UpdatedAt = %v, want after %v", got.UpdatedAt, want.UpdatedAt)
	}
	want.UpdatedAt = got.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cab = %+v, want %+v", got, want)
	}
}

func TestUpdateCabSettings(t *testing.T) { onEachStore(t, testUpdateCabSettings) }

func testUpdateCabSettings(t *testing.T, st Store) {
	tests := []struct {
		name     string
		settings CabSettings
		apply    func(*Cab)
	}{
		{"name", CabSettings{Name: new("Renamed")}, func(c *Cab) { c.Name = "Renamed" }},
		{"game type", CabSettings{GameType: new("other_game")}, func(c *Cab) { c.GameType = "other_game" }},
		{"capture source", CabSettings{OBSCaptureSource: new("Pad Cam")}, func(c *Cab) { c.OBSCaptureSource = "Pad Cam" }},
		{"empty name", CabSettings{Name: new("")}, func(c *Cab) { c.Name = "" }},
		{"empty game type", CabSettings{GameType: new("")}, func(c *Cab) { c.GameType = "" }},
		{"empty capture source", CabSettings{OBSCaptureSource: new("")}, func(c *Cab) { c.OBSCaptureSource = "" }},
		{"auto save disabled false", CabSettings{AutoSaveDisabled: new(false)}, func(c *Cab) { c.AutoSaveDisabled = false }},
		{"low bitrate preview false", CabSettings{LowBitratePreview: new(false)}, func(c *Cab) { c.LowBitratePreview = false }},
		{"setup game skipped true", CabSettings{SetupGameSkipped: new(true)}, func(c *Cab) { c.SetupGameSkipped = true }},
		{"nothing supplied", CabSettings{}, func(*Cab) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := seedFullCab(t, st)
			time.Sleep(5 * time.Millisecond)
			if err := st.UpdateCabSettings(context.Background(), want.ID, tt.settings); err != nil {
				t.Fatalf("UpdateCabSettings: %v", err)
			}
			tt.apply(&want)
			assertCabChanged(t, st, want)
		})
	}
}

func TestCabDiagnosticsAndPairingInvite(t *testing.T) { onEachStore(t, testCabDiagnosticsAndPairingInvite) }

func testCabDiagnosticsAndPairingInvite(t *testing.T, st Store) {
	ctx := context.Background()
	cab := seedFullCab(t, st)
	now := storeNow()
	report := &CabReport{
		SplitMinutes:       5,
		KeepRecording:      true,
		OBSState:           OBSStateWebSocketDisabled,
		OBSRunning:         true,
		OBSDetail:          "WebSocket is disabled",
		OBSRestartRequired: true,
		FFmpegAvailable:    true,
		WingetAvailable:    true,
	}
	if err := st.UpdateCabHeartbeat(ctx, cab.ID, CabHeartbeat{Report: report, SeenAt: now}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	got, err := st.GetCab(ctx, cab.ID)
	if err != nil {
		t.Fatalf("GetCab: %v", err)
	}
	if !reflect.DeepEqual(got.Report, report) {
		t.Fatalf("Report = %+v, want %+v", got.Report, report)
	}
}

func TestSetCabTokenHash(t *testing.T) { onEachStore(t, testSetCabTokenHash) }

func testSetCabTokenHash(t *testing.T, st Store) {
	ctx := context.Background()
	want := seedFullCab(t, st)
	time.Sleep(5 * time.Millisecond)

	if err := st.SetCabTokenHash(ctx, want.ID, "hash-new"); err != nil {
		t.Fatalf("SetCabTokenHash: %v", err)
	}
	if _, err := st.GetCabByTokenHash(ctx, "hash-old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetCabByTokenHash old = %v, want ErrNotFound", err)
	}
	got, err := st.GetCabByTokenHash(ctx, "hash-new")
	if err != nil || got.ID != want.ID {
		t.Fatalf("GetCabByTokenHash new = (%+v, %v), want %s", got, err, want.ID)
	}
	want.DaemonTokenHash = "hash-new"
	assertCabChanged(t, st, want)
}

func TestCabFieldWritesMissingCab(t *testing.T) { onEachStore(t, testCabFieldWritesMissingCab) }

func testCabFieldWritesMissingCab(t *testing.T, st Store) {
	ctx := context.Background()

	if err := st.UpdateCabSettings(ctx, "missing", CabSettings{Name: new("Ghost")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateCabSettings = %v, want ErrNotFound", err)
	}
	if err := st.SetCabTokenHash(ctx, "missing", "hash-ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetCabTokenHash = %v, want ErrNotFound", err)
	}
}

func TestCabsMembersAndTimeline(t *testing.T) { onEachStore(t, testCabsMembersAndTimeline) }

func testCabsMembersAndTimeline(t *testing.T, st Store) {
	ctx := context.Background()

	c1 := Cab{ID: "cab-1", ArcadeSlug: "arcade-a", Name: "Cab A1", DaemonTokenHash: "hash-1"}
	c2 := Cab{ID: "cab-2", ArcadeSlug: "arcade-b", Name: "Cab B1", DaemonTokenHash: "hash-2"}
	if err := st.UpsertCab(ctx, c1); err != nil {
		t.Fatalf("UpsertCab c1: %v", err)
	}
	if err := st.UpsertCab(ctx, c2); err != nil {
		t.Fatalf("UpsertCab c2: %v", err)
	}

	got1, err := st.GetCabByTokenHash(ctx, "hash-1")
	if err != nil || got1.ID != "cab-1" {
		t.Fatalf("GetCabByTokenHash = (%+v, %v), want cab-1", got1, err)
	}
	got2, err := st.GetCab(ctx, "cab-2")
	if err != nil || got2.ID != "cab-2" {
		t.Fatalf("GetCab cab-2 = (%+v, %v), want cab-2", got2, err)
	}
	if cabs, err := st.ListCabsByArcade(ctx, "arcade-a"); err != nil || len(cabs) != 1 || cabs[0].ID != "cab-1" {
		t.Fatalf("ListCabsByArcade = (%+v, %v), want cab-1", cabs, err)
	}

	now := storeNow()
	hb := CabHeartbeat{
		OBSConnected:      true,
		RecordingActive:   true,
		SplitSupported:    true,
		DVRRetentionHours: 6,
		DVRChunkCount:     12,
		DVRSpanSec:        3600.5,
		OBSVersion:        "31.0.0",
		DaemonVersion:     "0.6.0",
		SeenAt:            now,
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-1", hb); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	splitAt := now.Add(-10 * time.Second)
	if err := st.TouchCabSplit(ctx, "cab-1", splitAt); err != nil {
		t.Fatalf("TouchCabSplit: %v", err)
	}
	if err := st.TouchCabActivity(ctx, "cab-1", now.Add(time.Minute)); err != nil {
		t.Fatalf("TouchCabActivity: %v", err)
	}
	got1, err = st.GetCab(ctx, "cab-1")
	if err != nil {
		t.Fatalf("GetCab after heartbeat: %v", err)
	}
	if !got1.Online(now) || !got1.OBSConnected || !got1.RecordingActive || !got1.SplitSupported ||
		got1.DVRRetentionHours != 6 || got1.DVRChunkCount != 12 || got1.DVRSpanSec != 3600.5 ||
		got1.OBSVersion != "31.0.0" || got1.DaemonVersion != "0.6.0" || !got1.LastSplitAt.Equal(splitAt) {
		t.Fatalf("unexpected cab after heartbeat/split: %+v", got1)
	}

	// UpsertCab updates metadata without wiping live heartbeat fields.
	got1.Name = "Cab A1 Renamed"
	if err := st.UpsertCab(ctx, got1); err != nil {
		t.Fatalf("UpsertCab rename: %v", err)
	}
	got1, err = st.GetCab(ctx, "cab-1")
	if err != nil || got1.Name != "Cab A1 Renamed" || !got1.RecordingActive {
		t.Fatalf("UpsertCab disturbed heartbeat: %+v, err=%v", got1, err)
	}

	// Timeline upsert/get preserves SpriteFile internally while hiding it from JSON.
	tl := CabTimeline{
		CabID:      "cab-1",
		ArcadeSlug: "arcade-a",
		Chunks: []DVRChunkMeta{{
			ID:                 "chunk-1",
			Filename:           "2026-12-23.mkv",
			StartTime:          now.Add(-5 * time.Minute),
			EndTime:            now,
			DurationSec:        300,
			SizeBytes:          50_000_000,
			SpriteFile:         "chunk-1.jpg",
			SpriteCols:         10,
			SpriteRows:         6,
			SpriteTileW:        240,
			SpriteTileH:        136,
			SpriteIntervalSec:  5,
			SpriteFrames:       60,
			WaveformPeaks:      "AP8AgA==",
			WaveformIntervalMs: 500,
		}},
		HLSGenerations: []HLSGeneration{{
			ID:          "l1700000000000",
			StartTime:   now.Add(-5 * time.Minute),
			FirstSeq:    0,
			DurationsMs: []int{4000, 4000, 3960},
		}},
	}
	if err := st.UpsertCabTimeline(ctx, tl); err != nil {
		t.Fatalf("UpsertCabTimeline: %v", err)
	}
	gotTL, err := st.GetCabTimeline(ctx, "cab-1")
	if err != nil || len(gotTL.Chunks) != 1 || gotTL.Chunks[0].SpriteFile != "chunk-1.jpg" {
		t.Fatalf("GetCabTimeline = (%+v, %v)", gotTL, err)
	}
	if len(gotTL.HLSGenerations) != 1 || gotTL.HLSGenerations[0].ID != "l1700000000000" || len(gotTL.HLSGenerations[0].DurationsMs) != 3 {
		t.Fatalf("HLSGenerations round-trip mismatch: %+v", gotTL.HLSGenerations)
	}
	if gotTL.Chunks[0].WaveformPeaks != "AP8AgA==" || gotTL.Chunks[0].WaveformIntervalMs != 500 {
		t.Fatalf("waveform round-trip mismatch: %+v", gotTL.Chunks[0])
	}
	rawJSON, _ := json.Marshal(gotTL)
	if strings.Contains(string(rawJSON), "sprite_file") || strings.Contains(string(rawJSON), "chunk-1.jpg") {
		t.Fatalf("SpriteFile leaked into JSON: %s", rawJSON)
	}

	// DeleteCab cascade.
	if err := st.DeleteCab(ctx, "cab-1"); err != nil {
		t.Fatalf("DeleteCab: %v", err)
	}
	if _, err := st.GetCabTimeline(ctx, "cab-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected cascaded timeline delete, got %v", err)
	}
}

func TestClipsJobsAndCommands(t *testing.T) { onEachStore(t, testClipsJobsAndCommands) }

func testClipsJobsAndCommands(t *testing.T, st Store) {
	ctx := context.Background()

	base := storeNow().Add(-time.Hour)
	for _, c := range []Clip{
		{ID: "clip-1", ArcadeSlug: "arcade-a", CabID: "cab-1", CabName: "Cab 1", UserSub: "u1", Title: "Clip 1", StartTime: base, EndTime: base.Add(2 * time.Minute), DurationSec: 120, Status: ClipStatusQueued, CreatedAt: base, ExpiresAt: base.Add(24 * time.Hour)},
		{ID: "clip-2", ArcadeSlug: "arcade-b", CabID: "cab-2", UserSub: "u1", Title: "Clip B", Status: ClipStatusReady, CreatedAt: base.Add(time.Minute)},
		{ID: "clip-3", ArcadeSlug: "arcade-a", CabID: "cab-1", UserSub: "u1", Title: "Clip 3", Status: ClipStatusReady, CreatedAt: base.Add(2 * time.Minute)},
	} {
		if err := st.CreateClip(ctx, c); err != nil {
			t.Fatalf("CreateClip %s: %v", c.ID, err)
		}
	}

	pendingClips, err := st.ListPendingClipsByCab(ctx, "cab-1", 10)
	if err != nil || len(pendingClips) != 1 || pendingClips[0].ID != "clip-1" {
		t.Fatalf("ListPendingClipsByCab = (%+v, %v)", pendingClips, err)
	}
	clipsA, err := st.ListClipsByUserAndArcade(ctx, "u1", "arcade-a", 10)
	if err != nil || len(clipsA) != 2 || clipsA[0].ID != "clip-3" || clipsA[1].ID != "clip-1" {
		t.Fatalf("ListClipsByUserAndArcade = (%+v, %v)", clipsA, err)
	}
	c1 := pendingClips[0]
	c1.Status = ClipStatusReady
	c1.SizeBytes = 123456
	c1.BytesUploaded = 123456
	c1.StatusDetail = "Ready"
	if err := st.UpdateClip(ctx, c1); err != nil {
		t.Fatalf("UpdateClip: %v", err)
	}
	c1Got, err := st.GetClip(ctx, "clip-1")
	if err != nil || c1Got.Status != ClipStatusReady || c1Got.SizeBytes != 123456 {
		t.Fatalf("GetClip = (%+v, %v)", c1Got, err)
	}
	if err := st.DeleteClip(ctx, "clip-3"); err != nil {
		t.Fatalf("DeleteClip clip-3: %v", err)
	}
	if err := st.DeleteClip(ctx, "clip-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteClip missing = %v, want ErrNotFound", err)
	}
	if _, err := st.GetClip(ctx, "clip-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetClip deleted clip-3 = %v, want ErrNotFound", err)
	}

	// Jobs CRUD + pending + CanRetry.
	for _, j := range []Job{
		{ID: "job-1", ArcadeSlug: "arcade-a", CabID: "cab-1", ClipID: "clip-1", UserSub: "u1", Title: "A1", Description: "Best run", Privacy: VideoPrivate, Status: JobStatusQueued, CreatedAt: base},
		{ID: "job-2", ArcadeSlug: "arcade-b", CabID: "cab-2", ClipID: "clip-2", UserSub: "u1", Title: "B1", Status: JobStatusDone, CreatedAt: base.Add(time.Minute)},
		{ID: "job-3", ArcadeSlug: "arcade-a", CabID: "cab-1", ClipID: "clip-3", UserSub: "u1", Title: "A2", Status: JobStatusFailed, ErrorMessage: "boom", CreatedAt: base.Add(2 * time.Minute)},
	} {
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatalf("CreateJob %s: %v", j.ID, err)
		}
	}
	pendingJobs, err := st.ListPendingJobsByCab(ctx, "cab-1", 5)
	if err != nil || len(pendingJobs) != 1 || pendingJobs[0].ID != "job-1" {
		t.Fatalf("ListPendingJobsByCab = (%+v, %v)", pendingJobs, err)
	}
	pendingJobs[0].YouTubePrivacy = VideoPrivate
	if err := st.UpdateJob(ctx, pendingJobs[0]); err != nil {
		t.Fatal(err)
	}
	if j, err := st.GetJob(ctx, "job-1"); err != nil || j.Description != "Best run" || j.Privacy != VideoPrivate || j.YouTubePrivacy != VideoPrivate {
		t.Fatalf("GetJob = (%+v, %v), want the saved video settings", j, err)
	}
	jobsA, err := st.ListJobsByUserAndArcade(ctx, "u1", "arcade-a", 10)
	if err != nil || len(jobsA) != 2 || jobsA[0].ID != "job-3" || !jobsA[0].CanRetry || jobsA[1].CanRetry {
		t.Fatalf("ListJobsByUserAndArcade = (%+v, %v)", jobsA, err)
	}

	// Commands CRUD + expiry timeout (no SQLite deadlock).
	now := storeNow()
	if err := st.CreateCommand(ctx, Command{
		ID: "cmd-expired", ArcadeSlug: "arcade-a", CabID: "cab-1", Type: "split_file", RequestedBySub: "u1",
		Status: CommandPending, StatusDetail: "Queued", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatalf("CreateCommand expired: %v", err)
	}
	if err := st.CreateCommand(ctx, Command{
		ID: "cmd-live", ArcadeSlug: "arcade-a", CabID: "cab-1", Type: "split_file", RequestedBySub: "u1",
		Status: CommandPending, StatusDetail: "Queued", CreatedAt: now, ExpiresAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("CreateCommand live: %v", err)
	}
	pendingCmds, err := st.ListPendingCommandsByCab(ctx, "cab-1", now)
	if err != nil {
		t.Fatalf("ListPendingCommandsByCab: %v", err)
	}
	if len(pendingCmds) != 1 || pendingCmds[0].ID != "cmd-live" {
		t.Fatalf("ListPendingCommandsByCab = %+v, want [cmd-live]", pendingCmds)
	}
	expired, err := st.GetCommand(ctx, "cmd-expired")
	if err != nil {
		t.Fatalf("GetCommand expired: %v", err)
	}
	if expired.Status != CommandFailed || expired.ErrorMessage != "Timed out waiting for cab daemon" || expired.StatusDetail != "Timed out waiting for cab daemon" {
		t.Fatalf("expired command not properly timed out: %+v", expired)
	}
}

func TestArcadeProfiles(t *testing.T) { onEachStore(t, testArcadeProfiles) }

func testArcadeProfiles(t *testing.T, st Store) {
	ctx := context.Background()

	if _, err := st.GetArcadeProfile(ctx, "goog", "sub-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing GetArcadeProfile = %v, want ErrNotFound", err)
	}
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "GOOG", UserSub: "sub-1", DisplayName: "FirstName"}); err != nil {
		t.Fatalf("UpsertArcadeProfile create: %v", err)
	}
	got, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || got.ArcadeSlug != "goog" || got.DisplayName != "FirstName" || got.CreatedAt.IsZero() {
		t.Fatalf("GetArcadeProfile = (%+v, %v)", got, err)
	}
	createdAt := got.CreatedAt

	time.Sleep(5 * time.Millisecond)
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "goog", UserSub: "sub-1", DisplayName: "Renamed"}); err != nil {
		t.Fatalf("UpsertArcadeProfile update: %v", err)
	}
	updated, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || updated.DisplayName != "Renamed" || !updated.CreatedAt.Equal(createdAt) {
		t.Fatalf("GetArcadeProfile after update = (%+v, %v), want CreatedAt=%v", updated, err, createdAt)
	}

	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "goog", UserSub: "sub-2", DisplayName: "Alpha"}); err != nil {
		t.Fatalf("UpsertArcadeProfile sub-2: %v", err)
	}
	list, err := st.ListArcadeProfiles(ctx, "GOOG")
	if err != nil || len(list) != 2 || list[0].DisplayName != "Alpha" || list[1].DisplayName != "Renamed" {
		t.Fatalf("ListArcadeProfiles = (%+v, %v)", list, err)
	}

	// Per-arcade YouTube token storage preserves DisplayName & CreatedAt and isolates arcades.
	exp1 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "GOOG", "sub-1", "yt-acc-1", "yt-ref-1", exp1); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens goog: %v", err)
	}
	gotYT, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || gotYT.DisplayName != "Renamed" || !gotYT.CreatedAt.Equal(createdAt) || gotYT.YouTubeAccessToken != "yt-acc-1" || gotYT.YouTubeRefreshToken != "yt-ref-1" {
		t.Fatalf("GetArcadeProfile after YT update = (%+v, %v)", gotYT, err)
	}

	// Empty refresh token preserves existing refresh token.
	exp2 := exp1.Add(30 * time.Minute)
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "goog", "sub-1", "yt-acc-2", "", exp2); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens preserve refresh: %v", err)
	}
	gotYT2, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || gotYT2.YouTubeAccessToken != "yt-acc-2" || gotYT2.YouTubeRefreshToken != "yt-ref-1" {
		t.Fatalf("GetArcadeProfile after refresh = (%+v, %v)", gotYT2, err)
	}

	// Updating display name must NOT wipe stored YouTube tokens.
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "goog", UserSub: "sub-1", DisplayName: "RenamedAgain"}); err != nil {
		t.Fatalf("UpsertArcadeProfile rename with YT: %v", err)
	}
	gotRenamed, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || gotRenamed.DisplayName != "RenamedAgain" || gotRenamed.YouTubeAccessToken != "yt-acc-2" || gotRenamed.YouTubeRefreshToken != "yt-ref-1" {
		t.Fatalf("rename wiped YouTube tokens: (%+v, %v)", gotRenamed, err)
	}

	// Token on another arcade creates a profile independently and does not affect goog.
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "nyc", "sub-1", "nyc-acc", "nyc-ref", exp1); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens nyc: %v", err)
	}
	nycProf, err := st.GetArcadeProfile(ctx, "nyc", "sub-1")
	if err != nil || nycProf.YouTubeAccessToken != "nyc-acc" || nycProf.YouTubeRefreshToken != "nyc-ref" {
		t.Fatalf("nyc profile unexpected: (%+v, %v)", nycProf, err)
	}

	// Clear removes only goog's tokens, leaving DisplayName and nyc intact.
	if err := st.ClearArcadeProfileYouTubeTokens(ctx, "GOOG", "sub-1"); err != nil {
		t.Fatalf("ClearArcadeProfileYouTubeTokens goog: %v", err)
	}
	cleared, err := st.GetArcadeProfile(ctx, "goog", "sub-1")
	if err != nil || cleared.DisplayName != "RenamedAgain" || cleared.YouTubeAccessToken != "" || cleared.YouTubeRefreshToken != "" || !cleared.YouTubeTokenExpiry.IsZero() {
		t.Fatalf("cleared goog profile unexpected: (%+v, %v)", cleared, err)
	}
	nycStill, err := st.GetArcadeProfile(ctx, "nyc", "sub-1")
	if err != nil || nycStill.YouTubeRefreshToken != "nyc-ref" {
		t.Fatalf("clearing goog affected nyc: (%+v, %v)", nycStill, err)
	}
	if err := st.ClearArcadeProfileYouTubeTokens(ctx, "missing-arcade", "sub-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clear missing = %v, want ErrNotFound", err)
	}
}

func TestYouTubeDefaults(t *testing.T) { onEachStore(t, testYouTubeDefaults) }

func testYouTubeDefaults(t *testing.T, st Store) {
	ctx := context.Background()
	want := YouTubeDefaults{TitleTemplate: "{song} {chart}", Privacy: VideoPublic}
	save := func(d *YouTubeDefaults) error { *d = want; return nil }
	if _, err := st.UpdateArcadeProfileYouTubeDefaults(ctx, "arc", "u1", save); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update without a profile = %v, want ErrNotFound", err)
	}
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "arc", UserSub: "u1", DisplayName: "Alice"}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.UpdateArcadeProfileYouTubeDefaults(ctx, "ARC", "u1", save); err != nil || got != want {
		t.Fatalf("update = (%+v, %v), want %+v", got, err, want)
	}

	// They outlive a new name, a disconnect, and a change that fails.
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "arc", UserSub: "u1", DisplayName: "Al"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearArcadeProfileYouTubeTokens(ctx, "arc", "u1"); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refused")
	if _, err := st.UpdateArcadeProfileYouTubeDefaults(ctx, "arc", "u1", func(d *YouTubeDefaults) error {
		d.Privacy = VideoPrivate
		return refused
	}); !errors.Is(err, refused) {
		t.Fatalf("refused update = %v", err)
	}
	if p, err := st.GetArcadeProfile(ctx, "arc", "u1"); err != nil || p.YouTubeDefaults != want || p.DisplayName != "Al" {
		t.Fatalf("profile = (%+v, %v), want %+v", p, err, want)
	}
}

func TestLiveTimelineAndHLSGenerations(t *testing.T) { onEachStore(t, testLiveTimelineAndHLSGenerations) }

func testLiveTimelineAndHLSGenerations(t *testing.T, st Store) {
	ctx := context.Background()

	if err := st.UpsertCab(ctx, Cab{ID: "cab1", ArcadeSlug: "arc", Name: "Cab 1", DaemonTokenHash: "h1"}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertCabTimeline(ctx, CabTimeline{
		CabID:      "cab1",
		ArcadeSlug: "arc",
		Chunks: []DVRChunkMeta{
			{
				ID:          "c1",
				Filename:    "c1.mkv",
				StartTime:   now.Add(-time.Minute),
				EndTime:     now,
				DurationSec: 60,
				SpriteFile:  "c1.jpg",
				SpriteRev:   "rev1",
				Live:        true,
			},
		},
		HLSGenerations: []HLSGeneration{
			{
				ID:          "g1",
				StartTime:   now.Add(-time.Minute),
				FirstSeq:    2,
				DurationsMs: []int{4000, 4100},
			},
		},
		HLSMediaSequence:         42,
		HLSDiscontinuitySequence: 3,
		HLSPlaylistEpoch:         2,
		UpdatedAt:                now,
	}); err != nil {
		t.Fatalf("UpsertCabTimeline: %v", err)
	}
	tl, err := st.GetCabTimeline(ctx, "cab1")
	if err != nil || len(tl.Chunks) != 1 || len(tl.HLSGenerations) != 1 {
		t.Fatalf("GetCabTimeline = (%+v, %v)", tl, err)
	}
	if !tl.Chunks[0].Live || tl.Chunks[0].SpriteFile != "c1.jpg" || tl.Chunks[0].SpriteRev != "rev1" {
		t.Fatalf("live chunk metadata mismatch after SQLite round-trip: %+v", tl.Chunks[0])
	}
	if tl.HLSGenerations[0].FirstSeq != 2 || len(tl.HLSGenerations[0].DurationsMs) != 2 {
		t.Fatalf("HLSGenerations mismatch after SQLite round-trip: %+v", tl.HLSGenerations[0])
	}
	if tl.HLSMediaSequence != 42 || tl.HLSDiscontinuitySequence != 3 || tl.HLSPlaylistEpoch != 2 {
		t.Fatalf("HLS sequence fields mismatch after SQLite round-trip: media=%d disc=%d epoch=%d",
			tl.HLSMediaSequence, tl.HLSDiscontinuitySequence, tl.HLSPlaylistEpoch)
	}

	// Updating back to zero resets all three sequence fields cleanly.
	if err := st.UpsertCabTimeline(ctx, CabTimeline{
		CabID:      "cab1",
		ArcadeSlug: "arc",
		Chunks:     tl.Chunks,
		UpdatedAt:  now.Add(time.Second),
	}); err != nil {
		t.Fatalf("UpsertCabTimeline reset: %v", err)
	}
	tl, err = st.GetCabTimeline(ctx, "cab1")
	if err != nil {
		t.Fatalf("GetCabTimeline after reset: %v", err)
	}
	if tl.HLSMediaSequence != 0 || tl.HLSDiscontinuitySequence != 0 || tl.HLSPlaylistEpoch != 0 {
		t.Fatalf("expected zeroed HLS sequence fields after reset, got media=%d disc=%d epoch=%d",
			tl.HLSMediaSequence, tl.HLSDiscontinuitySequence, tl.HLSPlaylistEpoch)
	}

	// Guard Firestore struct tags used directly by FirestoreStore.Set / DataTo.
	rt := reflect.TypeOf(CabTimeline{})
	wantTags := map[string]string{
		"HLSMediaSequence":         "hls_media_sequence,omitempty",
		"HLSDiscontinuitySequence": "hls_discontinuity_sequence,omitempty",
		"HLSPlaylistEpoch":         "hls_playlist_epoch,omitempty",
	}
	for field, want := range wantTags {
		sf, ok := rt.FieldByName(field)
		if !ok {
			t.Fatalf("CabTimeline missing field %s", field)
		}
		if got := sf.Tag.Get("firestore"); got != want {
			t.Fatalf("CabTimeline.%s firestore tag = %q, want %q", field, got, want)
		}
	}
}

func TestGameTagsAndTimelineAnnotations(t *testing.T) { onEachStore(t, testGameTagsAndTimelineAnnotations) }

func testGameTagsAndTimelineAnnotations(t *testing.T, st Store) {
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{
		ArcadeSlug:  "piu-arc",
		UserSub:     "sub-1",
		DisplayName: "Alex",
	}); err != nil {
		t.Fatalf("UpsertArcadeProfile: %v", err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "piu-arc", "sub-1", "acc-1", "ref-1", now.Add(time.Hour)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens: %v", err)
	}
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", "SPARK#5258"); err != nil {
		t.Fatalf("SetArcadeProfileGameTag: %v", err)
	}
	// Display name and YouTube tokens must be preserved.
	prof, err := st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil {
		t.Fatalf("GetArcadeProfile: %v", err)
	}
	if prof.DisplayName != "Alex" || prof.YouTubeRefreshToken != "ref-1" || prof.GameTags["piu_phoenix_2"] != "SPARK#5258" {
		t.Fatalf("unexpected profile after SetArcadeProfileGameTag: %+v", prof)
	}

	// Clearing removes the tag without disturbing DisplayName.
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", ""); err != nil {
		t.Fatalf("SetArcadeProfileGameTag clear: %v", err)
	}
	prof2, err := st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil || prof2.DisplayName != "Alex" || prof2.GameTags["piu_phoenix_2"] != "" {
		t.Fatalf("unexpected profile after clear: %+v, err=%v", prof2, err)
	}

	// UpsertCab persists GameType & OBSCaptureSource; Heartbeat persists OBSSources without wiping them.
	if err := st.UpsertCab(ctx, Cab{
		ID:               "cab-piu",
		ArcadeSlug:       "piu-arc",
		Name:             "PIU Cab",
		GameType:         "piu_phoenix_2",
		OBSCaptureSource: "Capture Card",
		DaemonTokenHash:  "hash-piu",
	}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-piu", CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: true,
		OBSSources:      []string{"Capture Card", "Pad Cam"},
		SeenAt:          now,
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	cab, err := st.GetCab(ctx, "cab-piu")
	if err != nil || cab.GameType != "piu_phoenix_2" || cab.OBSCaptureSource != "Capture Card" || len(cab.OBSSources) != 2 {
		t.Fatalf("unexpected cab: %+v, err=%v", cab, err)
	}

	// Timeline annotations and songs round-trip.
	if err := st.UpsertCabTimeline(ctx, CabTimeline{
		CabID:      "cab-piu",
		ArcadeSlug: "piu-arc",
		Annotations: []DVRAnnotation{
			{StartTime: now.Add(-5 * time.Minute), EndTime: now, RawTags: []string{"SPARK#5258"}},
		},
		Songs: []DVRSongAnnotation{
			{
				StartTime: now.Add(-4 * time.Minute),
				EndTime:   now,
				Title:     "Gargoyle - FULL SONG -",
				Players: []DVRSongPlayer{
					{RawTag: "SPARK#5258", Side: 1, Chart: "S21", Score: 853216},
				},
			},
		},
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertCabTimeline: %v", err)
	}
	tl, err := st.GetCabTimeline(ctx, "cab-piu")
	if err != nil || len(tl.Annotations) != 1 || tl.Annotations[0].RawTags[0] != "SPARK#5258" {
		t.Fatalf("unexpected timeline annotations: %+v, err=%v", tl, err)
	}
	if len(tl.Songs) != 1 || tl.Songs[0].Title != "Gargoyle - FULL SONG -" || len(tl.Songs[0].Players) != 1 || tl.Songs[0].Players[0].Score != 853216 || tl.Songs[0].Players[0].Chart != "S21" {
		t.Fatalf("unexpected timeline songs: %+v", tl.Songs)
	}
}

func TestAutoSaveStorage(t *testing.T) { onEachStore(t, testAutoSaveStorage) }

func testAutoSaveStorage(t *testing.T, st Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	// SetArcadeProfileGameTag sets GameTagLinkedAt on create, preserves on re-save,
	// resets on change, removes on clear, and leaves other profile fields intact.
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{
		ArcadeSlug:  "piu-arc",
		UserSub:     "sub-1",
		DisplayName: "Alex",
	}); err != nil {
		t.Fatalf("UpsertArcadeProfile: %v", err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "piu-arc", "sub-1", "acc-1", "ref-1", now.Add(time.Hour)); err != nil {
		t.Fatalf("UpdateArcadeProfileYouTubeTokens: %v", err)
	}
	if err := st.SetArcadeProfileGameTag(ctx, "PIU-ARC", "sub-1", "piu_phoenix_2", "SPARK#5258"); err != nil {
		t.Fatalf("SetArcadeProfileGameTag: %v", err)
	}

	prof, err := st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil {
		t.Fatalf("GetArcadeProfile: %v", err)
	}
	linked1 := prof.GameTagLinkedAt["piu_phoenix_2"]
	if linked1.IsZero() {
		t.Fatalf("expected GameTagLinkedAt set on new tag, got %+v", prof)
	}
	if prof.DisplayName != "Alex" || prof.GameTags["piu_phoenix_2"] != "SPARK#5258" || prof.YouTubeRefreshToken != "ref-1" {
		t.Fatalf("SetArcadeProfileGameTag clobbered existing profile fields: %+v", prof)
	}

	list, err := st.ListArcadeProfiles(ctx, "piu-arc")
	if err != nil || len(list) != 1 || !list[0].GameTagLinkedAt["piu_phoenix_2"].Equal(linked1) {
		t.Fatalf("ListArcadeProfiles missing GameTagLinkedAt: (%+v, %v)", list, err)
	}

	// Re-saving the same tag preserves GameTagLinkedAt.
	time.Sleep(10 * time.Millisecond)
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", "SPARK#5258"); err != nil {
		t.Fatalf("SetArcadeProfileGameTag same tag: %v", err)
	}
	prof, err = st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil || !prof.GameTagLinkedAt["piu_phoenix_2"].Equal(linked1) {
		t.Fatalf("re-saving same tag changed GameTagLinkedAt: want %v got %+v (err=%v)", linked1, prof.GameTagLinkedAt, err)
	}

	// Changing the tag resets GameTagLinkedAt.
	time.Sleep(10 * time.Millisecond)
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", "NEW#9999"); err != nil {
		t.Fatalf("SetArcadeProfileGameTag change: %v", err)
	}
	prof, err = st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	linked2 := prof.GameTagLinkedAt["piu_phoenix_2"]
	if err != nil || !linked2.After(linked1) {
		t.Fatalf("changing tag did not advance GameTagLinkedAt: first=%v second=%v err=%v", linked1, linked2, err)
	}

	// Updating display name preserves GameTagLinkedAt.
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "piu-arc", UserSub: "sub-1", DisplayName: "Alex2"}); err != nil {
		t.Fatalf("UpsertArcadeProfile rename: %v", err)
	}
	prof, err = st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil || !prof.GameTagLinkedAt["piu_phoenix_2"].Equal(linked2) {
		t.Fatalf("rename wiped GameTagLinkedAt: (%+v, %v)", prof, err)
	}

	// Clearing the tag removes both the tag and its linked-at timestamp.
	if err := st.SetArcadeProfileGameTag(ctx, "piu-arc", "sub-1", "piu_phoenix_2", ""); err != nil {
		t.Fatalf("SetArcadeProfileGameTag clear: %v", err)
	}
	prof, err = st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil || prof.GameTags["piu_phoenix_2"] != "" || !prof.GameTagLinkedAt["piu_phoenix_2"].IsZero() {
		t.Fatalf("clearing tag left stale tag/linkedAt: %+v (err=%v)", prof, err)
	}

	// EnsureArcadeProfileGameTagLinkedAt returns ErrNotFound for missing profile.
	if _, err := st.EnsureArcadeProfileGameTagLinkedAt(ctx, "piu-arc", "missing-sub", "piu_phoenix_2", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("EnsureArcadeProfileGameTagLinkedAt missing = %v, want ErrNotFound", err)
	}

	// EnsureArcadeProfileGameTagLinkedAt stamps only when missing and preserves existing values.
	stampA := now.Add(-15 * time.Minute)
	stampB := now.Add(-5 * time.Minute)
	gotA, err := st.EnsureArcadeProfileGameTagLinkedAt(ctx, "PIU-ARC", "sub-1", "piu_phoenix_2", stampA)
	if err != nil || !gotA.Equal(stampA) {
		t.Fatalf("first EnsureArcadeProfileGameTagLinkedAt = (%v, %v), want %v", gotA, err, stampA)
	}
	gotB, err := st.EnsureArcadeProfileGameTagLinkedAt(ctx, "piu-arc", "sub-1", "piu_phoenix_2", stampB)
	if err != nil || !gotB.Equal(stampA) {
		t.Fatalf("second EnsureArcadeProfileGameTagLinkedAt = (%v, %v), want existing %v", gotB, err, stampA)
	}

	// Legacy auto_save_sessions / auto_save_enabled_at values remain readable.
	legacyAt := now.Add(-2 * time.Hour)
	setLegacyAutoSave(t, st, "piu-arc", "sub-1", legacyAt)
	prof, err = st.GetArcadeProfile(ctx, "piu-arc", "sub-1")
	if err != nil || !prof.AutoSaveSessions || !prof.AutoSaveEnabledAt.Equal(legacyAt) {
		t.Fatalf("legacy auto-save fields unreadable: (%+v, %v)", prof, err)
	}

	// Cab.AutoSaveDisabled and LowBitratePreview round-trip and preservation across heartbeats.
	if err := st.UpsertCab(ctx, Cab{
		ID:                "cab-optout",
		ArcadeSlug:        "piu-arc",
		Name:              "PIU 1",
		GameType:          "piu_phoenix_2",
		AutoSaveDisabled:  true,
		LowBitratePreview: true,
		DaemonTokenHash:   "hash-optout",
	}); err != nil {
		t.Fatalf("UpsertCab: %v", err)
	}
	if err := st.UpdateCabHeartbeat(ctx, "cab-optout", CabHeartbeat{OBSConnected: true, RecordingActive: true, SeenAt: now}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}
	cab, err := st.GetCab(ctx, "cab-optout")
	if err != nil || !cab.AutoSaveDisabled || !cab.LowBitratePreview || !cab.OBSConnected {
		t.Fatalf("unexpected cab after heartbeat: (%+v, %v)", cab, err)
	}

	// ListPendingClipsByCab prioritizes manual clips ahead of older auto-saved clips.
	for _, c := range []Clip{
		{ID: "auto-1", ArcadeSlug: "piu-arc", CabID: "cab-optout", UserSub: "sub-1", Title: "Auto 1", Status: ClipStatusQueued, AutoSaved: true, Result: PlayerFailed, Song: &ClipSong{Title: "Gargoyle", Chart: "S21", Score: 946_500}, CreatedAt: now.Add(-2 * time.Minute), ExpiresAt: now.Add(24 * time.Hour)},
		{ID: "manual-1", ArcadeSlug: "piu-arc", CabID: "cab-optout", UserSub: "sub-1", Title: "Manual 1", Status: ClipStatusQueued, AutoSaved: false, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(24 * time.Hour)},
		{ID: "auto-2", ArcadeSlug: "piu-arc", CabID: "cab-optout", UserSub: "sub-1", Title: "Auto 2", Status: ClipStatusQueued, AutoSaved: true, CreatedAt: now.Add(-3 * time.Minute), ExpiresAt: now.Add(24 * time.Hour)},
	} {
		if err := st.CreateClip(ctx, c); err != nil {
			t.Fatalf("CreateClip %s: %v", c.ID, err)
		}
	}
	pending, err := st.ListPendingClipsByCab(ctx, "cab-optout", 2)
	if err != nil || len(pending) != 2 {
		t.Fatalf("ListPendingClipsByCab = (%+v, %v)", pending, err)
	}
	if pending[0].ID != "manual-1" || pending[1].ID != "auto-2" || !pending[1].AutoSaved {
		t.Fatalf("unexpected pending clip priority order: %+v", pending)
	}

	testAutoSavedClips(t, st)

	// auto_saved is serialized in JSON output, and the result and song survive an update.
	gotClip, err := st.GetClip(ctx, "auto-1")
	if err != nil || gotClip.Result != PlayerFailed {
		t.Fatalf("GetClip auto-1 = (%+v, %v)", gotClip, err)
	}
	gotClip.Status, gotClip.Result = ClipStatusReady, PlayerPassed
	if err := st.UpdateClip(ctx, gotClip); err != nil {
		t.Fatalf("UpdateClip auto-1: %v", err)
	}
	if gotClip, err = st.GetClip(ctx, "auto-1"); err != nil || gotClip.Result != PlayerPassed || gotClip.Song == nil || *gotClip.Song != (ClipSong{Title: "Gargoyle", Chart: "S21", Score: 946_500}) {
		t.Fatalf("GetClip auto-1 after an update = (%+v, %v)", gotClip, err)
	}
	rawJSON, _ := json.Marshal(gotClip)
	if !strings.Contains(string(rawJSON), `"auto_saved":true`) {
		t.Fatalf("unexpected clip JSON: %s", rawJSON)
	}
}

func TestArcadeProfileAccess(t *testing.T) { onEachStore(t, testArcadeProfileAccess) }

func testArcadeProfileAccess(t *testing.T, st Store) {
	ctx := context.Background()
	approve := func(a *PlayerAccess) error {
		a.Status, a.AutoSave, a.LiveView = AccessApproved, true, false
		return nil
	}
	if _, err := st.UpdateArcadeProfileAccess(ctx, "arc", "u1", approve); !errors.Is(err, ErrNotFound) {
		t.Fatalf("access without a profile = %v, want ErrNotFound", err)
	}
	if err := st.CreateArcade(ctx, Arcade{Slug: "arc", Name: "Arc", OwnerSub: "owner"}); err != nil {
		t.Fatal(err)
	}
	profile := ArcadeProfile{ArcadeSlug: "arc", UserSub: "u1", DisplayName: "Alex"}
	if err := st.UpsertArcadeProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	requested := storeNow()
	if _, err := st.UpdateArcadeProfileAccess(ctx, "arc", "u1", func(a *PlayerAccess) error {
		*a = PlayerAccess{Status: AccessPending, RequestedAt: requested}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateArcadeProfileAccess(ctx, "ARC", "u1", approve); err != nil {
		t.Fatal(err)
	}
	// A failed update changes nothing, and neither does saving a name or a game tag.
	boom := errors.New("boom")
	if _, err := st.UpdateArcadeProfileAccess(ctx, "arc", "u1", func(a *PlayerAccess) error {
		a.Status = AccessBlocked
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("failed update = %v, want boom", err)
	}
	if err := st.UpsertArcadeProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if err := st.SetArcadeProfileGameTag(ctx, "arc", "u1", "piu_phoenix_2", "ALEX#1"); err != nil {
		t.Fatal(err)
	}
	want := PlayerAccess{Status: AccessApproved, AutoSave: true, RequestedAt: requested}
	got, err := st.GetArcadeProfile(ctx, "arc", "u1")
	if err != nil || got.Access != want {
		t.Fatalf("GetArcadeProfile access = (%+v, %v), want %+v", got.Access, err, want)
	}
	list, err := st.ListArcadeProfiles(ctx, "arc")
	if err != nil || len(list) != 1 || list[0].Access != want || list[0].GameTags["piu_phoenix_2"] != "ALEX#1" {
		t.Fatalf("ListArcadeProfiles = (%+v, %v)", list, err)
	}

	// A new arcade with the same slug must not inherit players.
	if err := st.DeleteArcade(ctx, "arc"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetArcadeProfile(ctx, "arc", "u1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("profile after deleting the arcade = %v, want ErrNotFound", err)
	}
}

func TestCascadeDeletesDeleteUserAndPurgeExpired(t *testing.T) { onEachStore(t, testCascadeDeletesDeleteUserAndPurgeExpired) }

func testCascadeDeletesDeleteUserAndPurgeExpired(t *testing.T, st Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	if err := st.UpsertUser(ctx, User{GoogleSub: "owner-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUser(ctx, User{GoogleSub: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSuperAdmin(ctx, "owner-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateArcade(ctx, Arcade{Slug: "arc-a", Name: "Arc A", OwnerSub: "owner-1", AdminSubs: []string{"user-1"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCab(ctx, Cab{ID: "cab-a", ArcadeSlug: "arc-a", Name: "Cab A", DaemonTokenHash: crypto.HashToken("tok-a")}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCabTimeline(ctx, CabTimeline{CabID: "cab-a", ArcadeSlug: "arc-a", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInviteCode(ctx, InviteCode{Code: "CO-OLD1-1111", Kind: InviteArcadeCoAdmin, ArcadeSlug: "arc-a", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateClip(ctx, Clip{ID: "clip-1", ArcadeSlug: "arc-a", CabID: "cab-a", UserSub: "user-1", Title: "C1", Status: ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, Job{ID: "job-1", ArcadeSlug: "arc-a", CabID: "cab-a", ClipID: "clip-1", UserSub: "user-1", Title: "J1", Status: JobStatusDone, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCommand(ctx, Command{ID: "cmd-1", ArcadeSlug: "arc-a", CabID: "cab-a", Type: "split_now", Status: CommandPending, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "arc-a", UserSub: "user-1", DisplayName: "U1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "arc-a", "user-1", "yt-a", "yt-r", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, "user-1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// ListArcadeProfilesByUser returns decrypted YouTube tokens.
	profs, err := st.ListArcadeProfilesByUser(ctx, "user-1")
	if err != nil || len(profs) != 1 || profs[0].YouTubeRefreshToken != "yt-r" {
		t.Fatalf("ListArcadeProfilesByUser = (%+v, %v)", profs, err)
	}

	// DeleteUser refuses owners and sole super-admins.
	if _, err := st.DeleteUser(ctx, "owner-1"); !errors.Is(err, ErrOwnsArcades) {
		t.Fatalf("DeleteUser owner = %v, want ErrOwnsArcades", err)
	}
	if err := st.UpsertUser(ctx, User{GoogleSub: "super-only"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveSuperAdmin(ctx, "owner-1"); err == nil {
		// Added another? Not yet, so owner-1 is sole super-admin.
		t.Fatal("expected ErrLastSuperAdmin")
	}
	if err := st.AddSuperAdmin(ctx, "super-only"); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveSuperAdmin(ctx, "owner-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteUser(ctx, "super-only"); !errors.Is(err, ErrLastSuperAdmin) {
		t.Fatalf("DeleteUser last super-admin = %v, want ErrLastSuperAdmin", err)
	}

	// DeleteUser removes user, session, clips (returned), jobs, profile, and co-admin membership.
	deletedClips, err := st.DeleteUser(ctx, "user-1")
	if err != nil || len(deletedClips) != 1 || deletedClips[0].ID != "clip-1" {
		t.Fatalf("DeleteUser user-1 = (%+v, %v)", deletedClips, err)
	}
	if _, err := st.GetUser(ctx, "user-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetUser after delete = %v, want ErrNotFound", err)
	}
	if _, err := st.GetUserBySession(ctx, tok, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session after DeleteUser = %v, want ErrNotFound", err)
	}
	if _, err := st.GetArcadeProfile(ctx, "arc-a", "user-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("profile after DeleteUser = %v, want ErrNotFound", err)
	}
	arc, err := st.GetArcade(ctx, "arc-a")
	if err != nil || containsID(arc.AdminSubs, "user-1") {
		t.Fatalf("arcade admin_subs after DeleteUser = %+v err=%v", arc.AdminSubs, err)
	}

	// DeleteArcade cascades invites, cabs, timelines, clips, jobs, and commands.
	if err := st.DeleteArcade(ctx, "arc-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetInviteCode(ctx, "CO-OLD1-1111"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invite after DeleteArcade = %v, want ErrNotFound", err)
	}
	if _, err := st.GetCab(ctx, "cab-a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cab after DeleteArcade = %v, want ErrNotFound", err)
	}
	if _, err := st.GetCommand(ctx, "cmd-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("command after DeleteArcade = %v, want ErrNotFound", err)
	}

	// DeleteCab cascades timeline, clips, jobs, commands.
	if err := st.CreateArcade(ctx, Arcade{Slug: "arc-b", Name: "Arc B", OwnerSub: "owner-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCab(ctx, Cab{ID: "cab-b", ArcadeSlug: "arc-b", Name: "Cab B", DaemonTokenHash: crypto.HashToken("tok-b")}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCabTimeline(ctx, CabTimeline{CabID: "cab-b", ArcadeSlug: "arc-b", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateClip(ctx, Clip{ID: "clip-b", ArcadeSlug: "arc-b", CabID: "cab-b", UserSub: "owner-1", Title: "CB", Status: ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, Job{ID: "job-b", ArcadeSlug: "arc-b", CabID: "cab-b", ClipID: "clip-b", UserSub: "owner-1", Title: "JB", Status: JobStatusDone, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCommand(ctx, Command{ID: "cmd-b", ArcadeSlug: "arc-b", CabID: "cab-b", Type: "split_now", Status: CommandPending, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteCab(ctx, "cab-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetClip(ctx, "clip-b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clip after DeleteCab = %v, want ErrNotFound", err)
	}
	if _, err := st.GetJob(ctx, "job-b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job after DeleteCab = %v, want ErrNotFound", err)
	}
	if _, err := st.GetCommand(ctx, "cmd-b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cmd after DeleteCab = %v, want ErrNotFound", err)
	}

	// PurgeExpired removes expired rows while keeping live rows and redeemed invites.
	if err := st.CreateClip(ctx, Clip{ID: "clip-exp", ArcadeSlug: "arc-b", CabID: "cab-b", UserSub: "owner-1", Title: "Old", Status: ClipStatusReady, CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateClip(ctx, Clip{ID: "clip-live", ArcadeSlug: "arc-b", CabID: "cab-b", UserSub: "owner-1", Title: "Live", Status: ClipStatusReady, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAutoSavedClip(ctx, Clip{ID: "clip-claimed", ArcadeSlug: "arc-b", CabID: "cab-b", UserSub: "owner-1", Title: "Claimed", ExpiresAt: now.Add(time.Hour)}, "claim-exp", now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInviteCode(ctx, InviteCode{Code: "CO-EXPD-0001", Kind: InviteArcadeCoAdmin, ArcadeSlug: "arc-b", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInviteCode(ctx, InviteCode{Code: "CO-USED-0002", Kind: InviteArcadeCoAdmin, ArcadeSlug: "arc-b", RedeemedBySub: "owner-1", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	n, err := st.PurgeExpired(ctx, now)
	if err != nil || n < 3 {
		t.Fatalf("PurgeExpired = (%d, %v), want >= 3", n, err)
	}
	if _, err := st.GetClip(ctx, "clip-exp"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired clip survived purge: %v", err)
	}
	if _, err := st.GetClip(ctx, "clip-live"); err != nil {
		t.Fatalf("live clip purged: %v", err)
	}
	if _, err := st.GetInviteCode(ctx, "CO-EXPD-0001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired unredeemed invite survived purge: %v", err)
	}
	if _, err := st.GetInviteCode(ctx, "CO-USED-0002"); err != nil {
		t.Fatalf("redeemed invite was purged: %v", err)
	}
}

func TestUpdateArcadeListActiveJobsAndRequeueStale(t *testing.T) { onEachStore(t, testUpdateArcadeListActiveJobsAndRequeueStale) }

func testUpdateArcadeListActiveJobsAndRequeueStale(t *testing.T, st Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	if _, err := st.UpdateArcade(ctx, "missing", func(a *Arcade) error {
		a.Name = "X"
		return nil
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateArcade missing = %v, want ErrNotFound", err)
	}
	if err := st.CreateArcade(ctx, Arcade{Slug: "arc", Name: "Arc", OwnerSub: "owner-1", AdminSubs: []string{"a1"}}); err != nil {
		t.Fatal(err)
	}
	updated, err := st.UpdateArcade(ctx, "arc", func(a *Arcade) error {
		a.AdminSubs = append(a.AdminSubs, "a2")
		a.TitlePrefix = "GOOG"
		return nil
	})
	if err != nil || len(updated.AdminSubs) != 2 || updated.TitlePrefix != "GOOG" {
		t.Fatalf("UpdateArcade = (%+v, %v)", updated, err)
	}
	if _, err := st.UpdateArcade(ctx, "arc", func(a *Arcade) error {
		a.Name = "ShouldRollback"
		return errors.New("abort")
	}); err == nil {
		t.Fatal("expected abort error")
	}
	gotArc, err := st.GetArcade(ctx, "arc")
	if err != nil || gotArc.Name != "Arc" {
		t.Fatalf("arcade after aborted update = (%+v, %v)", gotArc, err)
	}

	if err := st.CreateJob(ctx, Job{ID: "j-q", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c1", UserSub: "u1", Status: JobStatusQueued, CreatedAt: now.Add(-2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, Job{ID: "j-u", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c2", UserSub: "u1", Status: JobStatusUploading, CreatedAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, Job{ID: "j-d", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c3", UserSub: "u1", Status: JobStatusDone, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	active, err := st.ListActiveJobsByCab(ctx, "cab-1", 10)
	if err != nil || len(active) != 2 || active[0].ID != "j-q" || active[1].ID != "j-u" {
		t.Fatalf("ListActiveJobsByCab = (%+v, %v)", active, err)
	}

	// RequeueStaleExtractingClips resets only clips stuck in extracting past staleBefore.
	if err := st.CreateClip(ctx, Clip{ID: "c-stale", ArcadeSlug: "arc", CabID: "cab-1", UserSub: "u1", Status: ClipStatusExtracting, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateClip(ctx, Clip{ID: "c-fresh", ArcadeSlug: "arc", CabID: "cab-1", UserSub: "u1", Status: ClipStatusExtracting, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	setClipUpdatedAt(t, st, "c-stale", now.Add(-30*time.Minute))
	setClipUpdatedAt(t, st, "c-fresh", now.Add(-time.Minute))
	n, err := st.RequeueStaleExtractingClips(ctx, "cab-1", now.Add(-15*time.Minute), now)
	if err != nil || n != 1 {
		t.Fatalf("RequeueStaleExtractingClips = (%d, %v), want (1, nil)", n, err)
	}
	stale, _ := st.GetClip(ctx, "c-stale")
	fresh, _ := st.GetClip(ctx, "c-fresh")
	if stale.Status != ClipStatusQueued || fresh.Status != ClipStatusExtracting {
		t.Fatalf("statuses after requeue: stale=%s fresh=%s", stale.Status, fresh.Status)
	}
}

func TestPlayerAccessLiveViewLevelsAndRoundTrip(t *testing.T) { onEachStore(t, testPlayerAccessLiveViewLevelsAndRoundTrip) }

func testPlayerAccessLiveViewLevelsAndRoundTrip(t *testing.T, st Store) {
	cases := []struct {
		name   string
		access PlayerAccess
		want   LiveViewLevel
	}{
		{"unapproved_none", PlayerAccess{Status: AccessPending, LiveView: true, LiveViewLevel: LiveViewFull}, LiveViewNone},
		{"blocked_none", PlayerAccess{Status: AccessBlocked, LiveView: true}, LiveViewNone},
		{"legacy_false_upgrades_to_anonymized", PlayerAccess{Status: AccessApproved, LiveView: false}, LiveViewAnonymized},
		{"legacy_true_maps_to_full", PlayerAccess{Status: AccessApproved, LiveView: true}, LiveViewFull},
		{"explicit_none_stays_none", PlayerAccess{Status: AccessApproved, LiveView: false, LiveViewLevel: LiveViewNone}, LiveViewNone},
		{"explicit_names", PlayerAccess{Status: AccessApproved, LiveViewLevel: LiveViewNames}, LiveViewNames},
		{"explicit_full", PlayerAccess{Status: AccessApproved, LiveViewLevel: LiveViewFull}, LiveViewFull},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.access.EffectiveLiveViewLevel(); got != tc.want {
				t.Fatalf("EffectiveLiveViewLevel = %q, want %q", got, tc.want)
			}
		})
	}

	ctx := context.Background()
	if err := st.UpsertArcadeProfile(ctx, ArcadeProfile{ArcadeSlug: "arc", UserSub: "u1", DisplayName: "Alice"}); err != nil {
		t.Fatal(err)
	}
	for _, level := range []LiveViewLevel{LiveViewNone, LiveViewAnonymized, LiveViewNames, LiveViewFull} {
		updated, err := st.UpdateArcadeProfileAccess(ctx, "arc", "u1", func(a *PlayerAccess) error {
			a.Status = AccessApproved
			a.AutoSave = true
			a.SetLiveViewLevel(level)
			return nil
		})
		if err != nil {
			t.Fatalf("update %s: %v", level, err)
		}
		if updated.LiveViewLevel != level || updated.LiveView != (level == LiveViewFull) {
			t.Fatalf("after update %s: got %+v", level, updated)
		}
		prof, err := st.GetArcadeProfile(ctx, "arc", "u1")
		if err != nil {
			t.Fatalf("get %s: %v", level, err)
		}
		if prof.Access.EffectiveLiveViewLevel() != level || prof.Access.CanLiveView() != (level == LiveViewFull) || prof.Access.CanViewPlayTimeline() != (level != LiveViewNone) {
			t.Fatalf("round-trip %s: got %+v", level, prof.Access)
		}
	}
}

func TestPurgeExpiredJobs(t *testing.T) { onEachStore(t, testPurgeExpiredJobs) }

func testPurgeExpiredJobs(t *testing.T, st Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	seed := []Job{
		{ID: "done-exp", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c1", UserSub: "u1", Status: JobStatusDone, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-31 * 24 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
		{ID: "failed-exp", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c2", UserSub: "u1", Status: JobStatusFailed, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-31 * 24 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
		{ID: "done-live", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c3", UserSub: "u1", Status: JobStatusDone, CreatedAt: now.Add(-2 * 24 * time.Hour), UpdatedAt: now.Add(-2 * 24 * time.Hour), ExpiresAt: now.Add(28 * 24 * time.Hour)},
		{ID: "queued-old", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c4", UserSub: "u1", Status: JobStatusQueued, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-40 * 24 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
		{ID: "uploading-old", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c5", UserSub: "u1", Status: JobStatusUploading, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-40 * 24 * time.Hour)},
		{ID: "legacy-done-exp", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c6", UserSub: "u1", Status: JobStatusDone, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-31 * 24 * time.Hour)},
		{ID: "legacy-failed-exp", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c7", UserSub: "u1", Status: JobStatusFailed, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-31 * 24 * time.Hour)},
		{ID: "legacy-done-live", ArcadeSlug: "arc", CabID: "cab-1", ClipID: "c8", UserSub: "u1", Status: JobStatusDone, CreatedAt: now.Add(-10 * 24 * time.Hour), UpdatedAt: now.Add(-10 * 24 * time.Hour)},
	}
	for _, j := range seed {
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatalf("CreateJob(%s): %v", j.ID, err)
		}
	}

	n, err := st.PurgeExpired(ctx, now)
	if err != nil {
		t.Fatalf("PurgeExpired: %v", err)
	}
	if n != 4 {
		t.Fatalf("PurgeExpired deleted %d rows, want 4", n)
	}
	for _, id := range []string{"done-exp", "failed-exp", "legacy-done-exp", "legacy-failed-exp"} {
		if _, err := st.GetJob(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected %s purged, got err=%v", id, err)
		}
	}
	for _, id := range []string{"done-live", "queued-old", "uploading-old", "legacy-done-live"} {
		if _, err := st.GetJob(ctx, id); err != nil {
			t.Fatalf("expected %s kept, got err=%v", id, err)
		}
	}
}

// testAutoSavedClips checks that a clip and its claim are saved together or not at all.
func testAutoSavedClips(t *testing.T, st Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	hour := now.Add(time.Hour)
	clip := func(id string) Clip {
		return Clip{ID: id, ArcadeSlug: "arc-claims", CabID: "cab-claims", UserSub: "sub-claims", Title: id, AutoSaved: true, ExpiresAt: hour}
	}
	create := func(id, claim string, exp time.Time, want bool) {
		t.Helper()
		if got, err := st.CreateAutoSavedClip(ctx, clip(id), claim, exp); err != nil || got != want {
			t.Fatalf("CreateAutoSavedClip(%s, %s) = (%v, %v), want (%v, nil)", id, claim, got, err, want)
		}
		if _, err := st.GetClip(ctx, id); (err == nil) != want {
			t.Fatalf("GetClip(%s) = %v, want a clip: %v", id, err, want)
		}
	}
	claims := func(want ...string) {
		t.Helper()
		got, err := st.ListAutoSaveClaims(ctx, []string{"claim-1", "claim-2", "claim-old", "claim-none"})
		if err != nil || len(got) != len(want) {
			t.Fatalf("ListAutoSaveClaims = (%v, %v), want %v", got, err, want)
		}
		for _, id := range want {
			if !got[id] {
				t.Fatalf("ListAutoSaveClaims = %v, want %v", got, want)
			}
		}
	}

	claims()
	create("claimed-1", "claim-1", hour, true)
	create("claimed-2", "claim-1", hour, false) // The song was already saved, so there is no second clip.
	claims("claim-1")

	// The clip cannot be created, so the song is not marked as saved either.
	if got, err := st.CreateAutoSavedClip(ctx, clip("claimed-1"), "claim-2", hour); err == nil || got {
		t.Fatalf("CreateAutoSavedClip with a clip that exists = (%v, %v)", got, err)
	}
	claims("claim-1")
	create("claimed-3", "claim-2", hour, true)

	create("claimed-2", "claim-old", now.Add(-time.Hour), true)
	claims("claim-1", "claim-2")
	create("claimed-4", "claim-old", hour, true) // An expired claim can be used again.
	claims("claim-1", "claim-2", "claim-old")

	if got, err := st.ListAutoSaveClaims(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("ListAutoSaveClaims of nothing = (%v, %v)", got, err)
	}
	many := []string{"claim-1"}
	for i := range 1200 {
		many = append(many, fmt.Sprintf("claim-many-%d", i))
	}
	if got, err := st.ListAutoSaveClaims(ctx, append(many, "claim-2")); err != nil || len(got) != 2 {
		t.Fatalf("ListAutoSaveClaims of many = (%v, %v)", got, err)
	}
}

func TestUpdatesDoNotCreateMissingRecords(t *testing.T) {
	onEachStore(t, func(t *testing.T, st Store) {
		ctx := context.Background()
		if err := st.UpdateClip(ctx, Clip{ID: "missing"}); !errors.Is(err, ErrNotFound) {
			t.Errorf("UpdateClip = %v, want ErrNotFound", err)
		}
		if err := st.UpdateJob(ctx, Job{ID: "missing"}); !errors.Is(err, ErrNotFound) {
			t.Errorf("UpdateJob = %v, want ErrNotFound", err)
		}
		if err := st.UpdateCommand(ctx, Command{ID: "missing"}); !errors.Is(err, ErrNotFound) {
			t.Errorf("UpdateCommand = %v, want ErrNotFound", err)
		}
	})
}

func TestTimelineTimesAreUTC(t *testing.T) {
	onEachStore(t, func(t *testing.T, st Store) {
		ctx := context.Background()
		now := time.Now().In(time.FixedZone("UTC-8", -8*60*60)).Truncate(time.Millisecond)
		if err := st.UpsertCab(ctx, Cab{ID: "cab-1", ArcadeSlug: "arc", Name: "Cab", DaemonTokenHash: "h"}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertCabTimeline(ctx, CabTimeline{
			CabID:          "cab-1",
			ArcadeSlug:     "arc",
			HLSGenerations: []HLSGeneration{{ID: "g1", StartTime: now, FirstSeq: 1, DurationsMs: []int{4000}}},
			Annotations:    []DVRAnnotation{{StartTime: now, EndTime: now.Add(time.Minute), BasicMode: true}},
			Songs:          []DVRSongAnnotation{{StartTime: now, EndTime: now.Add(time.Minute), ResultAt: now.Add(55 * time.Second)}},
		}); err != nil {
			t.Fatal(err)
		}
		tl, err := st.GetCabTimeline(ctx, "cab-1")
		if err != nil {
			t.Fatal(err)
		}
		for name, got := range map[string]time.Time{
			"live view start":  tl.HLSGenerations[0].StartTime,
			"annotation start": tl.Annotations[0].StartTime,
			"result time":      tl.Songs[0].ResultAt,
		} {
			if got.Location() != time.UTC {
				t.Errorf("%s = %v, want UTC", name, got)
			}
		}
	})
}
