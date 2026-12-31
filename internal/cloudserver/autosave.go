package cloudserver

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

const (
	autoSaveFastSettleDelay = 3 * time.Second
	autoSaveSettleDelay     = 20 * time.Second
	// autoSaveTailBuffer pads songs from daemons that do not pad the range themselves.
	autoSaveTailBuffer        = 5 * time.Second
	autoSaveFallbackChunkWait = 6 * time.Minute
	maxAutoSaveClipTitleRunes = 100
	// autoSaveWriteTimeout limits saving one clip, which does not stop when the cab hangs up.
	autoSaveWriteTimeout = 20 * time.Second
)

func isCompletePassedSong(song cloudstore.DVRSongAnnotation, players []cloudstore.DVRSongPlayer) bool {
	if song.Outcome != cloudstore.SongOutcomeFinished || song.ResultAt.IsZero() || strings.TrimSpace(song.Title) == "" || len(players) == 0 {
		return false
	}
	for _, p := range players {
		if strings.TrimSpace(p.Chart) == "" || p.Score <= 0 {
			return false
		}
	}
	return true
}

func autoSaveClaimID(cabID, userSub string, songStart time.Time) string {
	return crypto.HashToken(fmt.Sprintf("autosave:%s:%s:%d", cabID, userSub, songStart.UTC().Unix()))
}

// missedTagWindow is how long before a song a player's tag may have been read last, when it was
// missed on the result screen.
const missedTagWindow = time.Minute

func latestSideTagInWindow(annotations []cloudstore.DVRAnnotation, side int, minEnd, maxStart time.Time) string {
	var (
		bestEnd time.Time
		bestTag string
	)
	for _, ann := range annotations {
		if ann.Side != side || len(ann.RawTags) == 0 || ann.RawTags[0] == "" {
			continue
		}
		if ann.StartTime.After(maxStart) || ann.EndTime.Before(minEnd) {
			continue
		}
		if bestTag == "" || ann.EndTime.After(bestEnd) {
			bestEnd = ann.EndTime
			bestTag = ann.RawTags[0]
		}
	}
	return bestTag
}

func resolveAutoSaveSongPlayers(song cloudstore.DVRSongAnnotation, annotations []cloudstore.DVRAnnotation) []cloudstore.DVRSongPlayer {
	out := make([]cloudstore.DVRSongPlayer, len(song.Players), max(2, len(song.Players)))
	copy(out, song.Players)
	bySide := make(map[int]int, len(out))
	for i, p := range out {
		if p.Side == 1 || p.Side == 2 {
			bySide[p.Side] = i
		}
	}

	for _, side := range []int{1, 2} {
		if idx, exists := bySide[side]; exists {
			// Side present on Stage Result, but OCR missed the tag.
			if out[idx].RawTag == "" {
				out[idx].RawTag = latestSideTagInWindow(annotations, side, song.StartTime.Add(-missedTagWindow), song.EndTime)
			}
			continue
		}
		// Side absent from Stage Result: require an annotation spanning the song so a player who walked away earlier is not attributed.
		if tag := latestSideTagInWindow(annotations, side, song.SightedEnd(), song.StartTime.Add(15*time.Second)); tag != "" {
			out = append(out, cloudstore.DVRSongPlayer{
				RawTag: tag,
				Side:   side,
			})
		}
	}
	return out
}

// formatAutoSaveClipTitle returns a title such as "NOVA Gargoyle S21 946k AA+ RG". Keep it in
// sync with songClipTitle in web/src/lib/hub.ts.
func formatAutoSaveClipTitle(songTitle string, player cloudstore.DVRSongPlayer, fallbackPrefix string, clipStart time.Time, loc *time.Location) string {
	songTitle = strings.TrimSpace(songTitle)
	stats := strings.TrimSpace(strings.TrimSpace(player.Chart) + " " + gamedetect.FormatResultShort(player.Score, player.Plate))
	if songTitle == "" && stats == "" {
		return fmt.Sprintf("%s — %s", fallbackPrefix, clipStart.In(loc).Format("2006-01-02 3:04 PM"))
	}
	name, _, _ := strings.Cut(player.RawTag, "#")
	if name != "" {
		name += " "
	}
	if stats != "" {
		stats = " " + stats
	}
	// Shorten the song title rather than losing the result.
	room := maxAutoSaveClipTitleRunes - len([]rune(name+stats))
	if runes := []rune(songTitle); len(runes) > room {
		songTitle = strings.TrimSpace(string(runes[:max(0, room)]))
	}
	return strings.Join(strings.Fields(name+songTitle+stats), " ")
}

// clipSong keeps what a player's upload titles can be made of.
func clipSong(songTitle string, player cloudstore.DVRSongPlayer) *cloudstore.ClipSong {
	name, _, _ := strings.Cut(player.RawTag, "#")
	return &cloudstore.ClipSong{
		Title:  strings.TrimSpace(songTitle),
		Player: strings.TrimSpace(name),
		Chart:  player.Chart,
		Score:  player.Score,
		Plate:  player.Plate,
	}
}

type autoSaveSongCandidate struct {
	song      cloudstore.DVRSongAnnotation
	players   []cloudstore.DVRSongPlayer
	clipStart time.Time
	clipEnd   time.Time
}

func (s *Server) isCabAutoSaveStamped(cabID string) bool {
	s.autoSaveStampMu.Lock()
	defer s.autoSaveStampMu.Unlock()
	return s.autoSaveStamped[cabID]
}

func (s *Server) markCabAutoSaveStamped(cabID string) {
	s.autoSaveStampMu.Lock()
	s.autoSaveStamped[cabID] = true
	s.autoSaveStampMu.Unlock()
}

func (s *Server) isAutoSaveClaimed(claimID string, now time.Time) bool {
	s.autoSaveClaimedMu.Lock()
	defer s.autoSaveClaimedMu.Unlock()
	exp, ok := s.autoSaveClaimed[claimID]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(s.autoSaveClaimed, claimID)
		return false
	}
	return true
}

func (s *Server) rememberAutoSaveClaim(claimID string, expiresAt, now time.Time) {
	s.autoSaveClaimedMu.Lock()
	defer s.autoSaveClaimedMu.Unlock()
	if s.autoSaveClaimed == nil {
		s.autoSaveClaimed = make(map[string]time.Time)
	}
	if len(s.autoSaveClaimed) >= 1000 {
		for k, exp := range s.autoSaveClaimed {
			if !now.Before(exp) {
				delete(s.autoSaveClaimed, k)
			}
		}
	}
	s.autoSaveClaimed[claimID] = expiresAt
}

// playerWithTag returns the player that a linked game tag belongs to, or nil.
func playerWithTag(players []cloudstore.DVRSongPlayer, tag string) *cloudstore.DVRSongPlayer {
	for i := range players {
		if players[i].RawTag != "" && gamedetect.TagsMatch(tag, players[i].RawTag) {
			return &players[i]
		}
	}
	return nil
}

// logUnmatchedPlayers records why nobody on a side of the cab gets this song.
func (s *Server) logUnmatchedPlayers(cab cloudstore.Cab, cand autoSaveSongCandidate, eligible, notAllowed []cloudstore.ArcadeProfile) {
	owner := func(profiles []cloudstore.ArcadeProfile, p cloudstore.DVRSongPlayer) string {
		for _, prof := range profiles {
			if gamedetect.TagsMatch(prof.GameTags[cab.GameType], p.RawTag) {
				return prof.UserSub
			}
		}
		return ""
	}
	for i := range cand.players {
		p := &cand.players[i]
		if p.RawTag == "" {
			s.logSkippedSong(cab, cand.song, "tag_not_read", "", p)
		} else if owner(eligible, *p) != "" {
			continue
		} else if sub := owner(notAllowed, *p); sub != "" {
			s.logSkippedSong(cab, cand.song, "no_permission", sub, p)
		} else {
			s.logSkippedSong(cab, cand.song, "tag_not_linked", "", p)
		}
	}
}

func (s *Server) logSavedSong(cab cloudstore.Cab, clip cloudstore.Clip, cand autoSaveSongCandidate, matched cloudstore.DVRSongPlayer, profiles []cloudstore.ArcadeProfile) {
	if s.cfg.Diagnostics == nil {
		return
	}
	var names []string
	for _, p := range profiles {
		names = append(names, p.DisplayName, p.GameTags[cab.GameType])
	}
	for _, p := range cand.players {
		names = append(names, p.RawTag)
	}
	f := clipEventFields(clip)
	f["player"], f["side"], f["chart"] = s.playerLogID(cab.ArcadeSlug, clip.UserSub), sideCode(matched.Side), matched.Chart
	f["song"], f["outcome"] = events.SongTitle(cand.song.Title, names...), outcomeCode(cand.song.Outcome)
	f["song_start"], f["song_end"] = cand.song.StartTime, cand.song.EndTime
	s.logCab(cab, events.AutoSaved, f)
}

type timeSpan struct {
	start time.Time
	end   time.Time
}

func mergeRecordedSpans(chunks []cloudstore.DVRChunkMeta, hlsGens []cloudstore.HLSGeneration) []timeSpan {
	raw := make([]timeSpan, 0, len(chunks)+len(hlsGens))
	for _, ch := range chunks {
		cs := ch.StartTime.UTC()
		if cs.IsZero() {
			cs = ch.EndTime.UTC()
		}
		ce := ch.EndTime.UTC()
		if !cs.IsZero() && ce.After(cs) {
			raw = append(raw, timeSpan{start: cs, end: ce})
		}
	}
	for _, g := range hlsGens {
		if g.StartTime.IsZero() || len(g.DurationsMs) == 0 {
			continue
		}
		var totalMs int64
		for _, ms := range g.DurationsMs {
			if ms > 0 {
				totalMs += int64(ms)
			}
		}
		if totalMs > 0 {
			gs := g.StartTime.UTC()
			raw = append(raw, timeSpan{start: gs, end: gs.Add(time.Duration(totalMs) * time.Millisecond)})
		}
	}
	if len(raw) == 0 {
		return nil
	}
	sort.Slice(raw, func(i, j int) bool {
		if !raw[i].start.Equal(raw[j].start) {
			return raw[i].start.Before(raw[j].start)
		}
		return raw[i].end.Before(raw[j].end)
	})
	const mergeGap = 2 * time.Second
	merged := []timeSpan{raw[0]}
	for _, sp := range raw[1:] {
		last := &merged[len(merged)-1]
		if !sp.start.After(last.end.Add(mergeGap)) {
			if sp.end.After(last.end) {
				last.end = sp.end
			}
		} else {
			merged = append(merged, sp)
		}
	}
	return merged
}

func findCoveringSpan(spans []timeSpan, start, end time.Time, edgeTol time.Duration) (timeSpan, bool) {
	if !end.After(start) {
		return timeSpan{}, false
	}
	for _, sp := range spans {
		if !sp.start.After(start.Add(edgeTol)) && !sp.end.Before(end.Add(-edgeTol)) {
			return sp, true
		}
	}
	return timeSpan{}, false
}

func (s *Server) processAutoSaveSongsAt(ctx context.Context, cab cloudstore.Cab, tl cloudstore.CabTimeline, serverNow, cabNow time.Time) int {
	if cab.GameType == "" || cab.AutoSaveDisabled {
		return 0
	}
	// Stamp legacy linked profiles once per process per cab even before any song is reported,
	// so the first song that ends after launch is not lost to a later stamp.
	needsStampPass := !s.isCabAutoSaveStamped(cab.ID)
	if !needsStampPass && (len(tl.Songs) == 0 || (len(tl.Chunks) == 0 && len(tl.HLSGenerations) == 0)) {
		return 0
	}
	now := serverNow.UTC()
	if cabNow.IsZero() {
		cabNow = now
	} else {
		cabNow = cabNow.UTC()
	}
	clockSkew := cabNow.Sub(now)

	spans := mergeRecordedSpans(tl.Chunks, tl.HLSGenerations)
	const spanEdgeTol = 2 * time.Second

	candidates := make([]autoSaveSongCandidate, 0, len(tl.Songs))
	if len(spans) > 0 {
		for _, song := range tl.Songs {
			if song.Outcome == cloudstore.SongOutcomeEndedEarly {
				s.logSkippedSong(cab, song, "song_ended_early", "", nil)
				continue
			}
			players := resolveAutoSaveSongPlayers(song, tl.Annotations)
			settle := autoSaveSettleDelay
			if isCompletePassedSong(song, players) {
				settle = autoSaveFastSettleDelay
			}
			songStart := song.StartTime
			songEnd := song.EndTime
			if cabNow.Sub(songEnd) < settle {
				continue
			}
			targetEnd := songEnd
			if song.TailSec == 0 {
				targetEnd = songEnd.Add(autoSaveTailBuffer)
			}
			var (
				clipEnd time.Time
				span    timeSpan
				ok      bool
			)
			if span, ok = findCoveringSpan(spans, songStart, targetEnd, spanEdgeTol); ok && !span.end.Before(targetEnd) {
				clipEnd = targetEnd
			} else if !cab.RecordingActive || cabNow.Sub(songEnd) >= autoSaveFallbackChunkWait {
				if span, ok = findCoveringSpan(spans, songStart, song.SightedEnd(), spanEdgeTol); ok {
					clipEnd = targetEnd
					if span.end.Before(clipEnd) {
						clipEnd = span.end
					}
				} else {
					s.logSkippedSong(cab, song, "footage_missing", "", nil)
					continue
				}
			} else {
				continue
			}
			clipStart := songStart
			if clipStart.Before(span.start) {
				clipStart = span.start
			}
			if clipEnd.Sub(clipStart) < time.Second {
				s.logSkippedSong(cab, song, "too_short", "", nil)
				continue
			}
			candidates = append(candidates, autoSaveSongCandidate{
				song:      song,
				players:   players,
				clipStart: clipStart,
				clipEnd:   clipEnd,
			})
		}
	}

	if len(candidates) == 0 && !needsStampPass {
		return 0
	}

	profiles, err := s.store.ListArcadeProfiles(ctx, cab.ArcadeSlug)
	if err != nil {
		s.cfg.Logger.Warn("ListArcadeProfiles failed during auto-save", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "err", err)
		return 0
	}
	linked := make([]cloudstore.ArcadeProfile, 0, len(profiles))
	hasMissingStamp := false
	for _, p := range profiles {
		if strings.TrimSpace(p.GameTags[cab.GameType]) == "" {
			continue
		}
		if p.GameTagLinkedAt[cab.GameType].IsZero() {
			hasMissingStamp = true
		}
		linked = append(linked, p)
	}
	if len(linked) == 0 {
		for _, cand := range candidates {
			s.logSkippedSong(cab, cand.song, "no_linked_players", "", nil)
		}
		if needsStampPass {
			s.markCabAutoSaveStamped(cab.ID)
		}
		return 0
	}
	if len(candidates) == 0 && !hasMissingStamp {
		s.markCabAutoSaveStamped(cab.ID)
		return 0
	}

	arcade, err := s.store.GetArcade(ctx, cab.ArcadeSlug)
	if err != nil {
		s.cfg.Logger.Warn("GetArcade failed during auto-save", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "err", err)
		return 0
	}
	superAdmins := s.superAdminSubs(ctx)
	eligible := make([]cloudstore.ArcadeProfile, 0, len(linked))
	var notAllowed []cloudstore.ArcadeProfile
	stampFailed := false
	for _, p := range linked {
		if !p.Access.CanAutoSave() && !arcade.CanAdmin(p.UserSub, superAdmins) {
			notAllowed = append(notAllowed, p)
			continue
		}
		if p.GameTagLinkedAt[cab.GameType].IsZero() {
			stampAt := now
			if p.AutoSaveSessions && !p.AutoSaveEnabledAt.IsZero() {
				stampAt = p.AutoSaveEnabledAt.UTC()
			}
			effective, err := s.store.EnsureArcadeProfileGameTagLinkedAt(ctx, cab.ArcadeSlug, p.UserSub, cab.GameType, stampAt)
			if err != nil {
				s.cfg.Logger.Warn("EnsureArcadeProfileGameTagLinkedAt failed", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "player", s.playerLogID(cab.ArcadeSlug, p.UserSub), "err", err)
				stampFailed = true
				continue
			}
			nextLinked := make(map[string]time.Time, len(p.GameTagLinkedAt)+1)
			for k, v := range p.GameTagLinkedAt {
				nextLinked[k] = v
			}
			nextLinked[cab.GameType] = effective.UTC()
			p.GameTagLinkedAt = nextLinked
		}
		eligible = append(eligible, p)
	}
	if needsStampPass && !stampFailed {
		s.markCabAutoSaveStamped(cab.ID)
	}
	if len(candidates) == 0 || ctx.Err() != nil { // Reading the super-admins may have failed if the cab hung up.
		return 0
	}
	if len(eligible) == 0 {
		for _, cand := range candidates {
			s.logUnmatchedPlayers(cab, cand, nil, notAllowed)
		}
		return 0
	}
	if st := cabStorage(cab); st != nil && st.AutoSavePaused {
		for _, cand := range candidates {
			s.logSkippedSong(cab, cand.song, "cab_low_space", "", nil)
		}
		return 0 // Songs that are still in the recording once there is space again get saved then.
	}

	type pendingAutoSave struct {
		cand    autoSaveSongCandidate
		matched cloudstore.DVRSongPlayer
		claimID string
	}
	pendingByUser := make(map[string][]pendingAutoSave)
	userOrder := make([]string, 0, len(eligible))
	var claimIDs []string

	for _, cand := range candidates {
		players := cand.players
		if len(players) == 0 {
			s.logSkippedSong(cab, cand.song, "no_players_read", "", nil)
			continue
		}
		s.logUnmatchedPlayers(cab, cand, eligible, notAllowed)
		songStart := cand.song.StartTime
		songEnd := cand.song.EndTime

		for _, prof := range eligible {
			matched := playerWithTag(players, prof.GameTags[cab.GameType])
			if matched == nil {
				continue
			}
			linkedAt := prof.GameTagLinkedAt[cab.GameType]
			if linkedAt.IsZero() || !songEnd.After(linkedAt.Add(clockSkew)) {
				s.logSkippedSong(cab, cand.song, "linked_after_song", prof.UserSub, matched)
				continue
			}
			claimID := autoSaveClaimID(cab.ID, prof.UserSub, songStart)
			if s.isAutoSaveClaimed(claimID, now) {
				continue
			}
			if _, seen := pendingByUser[prof.UserSub]; !seen {
				userOrder = append(userOrder, prof.UserSub)
			}
			pendingByUser[prof.UserSub] = append(pendingByUser[prof.UserSub], pendingAutoSave{
				cand:    cand,
				matched: *matched,
				claimID: claimID,
			})
			claimIDs = append(claimIDs, claimID)
		}
	}

	if len(claimIDs) == 0 {
		return 0
	}
	// After a restart these can be hundreds of songs that were saved long ago.
	claimed, err := s.store.ListAutoSaveClaims(ctx, claimIDs)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn("ListAutoSaveClaims failed", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "songs", len(claimIDs), "err", err)
		}
		return 0 // The cab sends its songs again.
	}
	claimExp := now.Add(max(cab.ClipRetention(), minClaimLifetime))
	for claimID := range claimed {
		s.rememberAutoSaveClaim(claimID, claimExp, now)
	}

	loc := s.arcadeLocation(arcade)
	prefix := s.arcadeTitlePrefix(arcade)
	created := 0

	for _, userSub := range userOrder {
		items := pendingByUser[userSub]
		func() {
			unlock := s.lockPlayerClipLimit(cab.ID, userSub)
			defer unlock()

			var shelf *clipShelf
			for _, item := range items {
				if s.isAutoSaveClaimed(item.claimID, now) {
					continue
				}
				if ctx.Err() != nil {
					return // The cab hung up. It sends the rest again.
				}
				if shelf == nil {
					var err error
					if shelf, err = s.loadClipShelf(ctx, userSub, cab, now); err != nil {
						if ctx.Err() == nil {
							s.cfg.Logger.Warn("Counting clips failed during auto-save", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "player", s.playerLogID(cab.ArcadeSlug, userSub), "err", err)
						}
						return
					}
				}
				var replaced *cloudstore.Clip
				if len(shelf.clips) >= cab.ClipLimit() {
					if replaced = shelf.oldestAutoSaved(); replaced == nil {
						// The song is saved later if the player makes room while it is still recorded.
						s.logSkippedSong(cab, item.cand.song, "clip_limit", userSub, &item.matched)
						continue
					}
				}

				clip := cloudstore.Clip{
					ID:           uuid.NewString(),
					ArcadeSlug:   cab.ArcadeSlug,
					CabID:        cab.ID,
					CabName:      cab.Name,
					UserSub:      userSub,
					Title:        formatAutoSaveClipTitle(item.cand.song.Title, item.matched, prefix, item.cand.clipStart, loc),
					StartTime:    item.cand.clipStart,
					EndTime:      item.cand.clipEnd,
					DurationSec:  item.cand.clipEnd.Sub(item.cand.clipStart).Seconds(),
					Status:       cloudstore.ClipStatusQueued,
					StatusDetail: "Auto-save queued — waiting for cab daemon…",
					AutoSaved:    true,
					Result:       item.cand.song.ResultFor(item.matched),
					Song:         clipSong(item.cand.song.Title, item.matched),
					CreatedAt:    now,
					UpdatedAt:    now,
					ExpiresAt:    now.Add(cab.ClipRetention()),
				}
				saved, err := s.storeAutoSavedClip(ctx, clip, item.claimID, claimExp, replaced)
				if err != nil {
					s.logSkippedSong(cab, item.cand.song, "store_error", userSub, &item.matched)
					s.cfg.Logger.Warn("CreateAutoSavedClip failed", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "clip_id", clip.ID, "err", err)
					continue
				}
				s.rememberAutoSaveClaim(item.claimID, claimExp, now)
				if !saved {
					continue
				}
				created++
				s.logSavedSong(cab, clip, item.cand, item.matched, profiles)
				shelf.replace(replaced, clip)
			}
		}()
	}
	if created > 0 {
		touchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoSaveWriteTimeout)
		defer cancel()
		if err := s.store.TouchCabActivity(touchCtx, cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
			s.cfg.Logger.Warn("TouchCabActivity failed after auto-save", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "err", err)
		}
	}
	return created
}

// storeAutoSavedClip creates a clip and then deletes the one that gives way to it, if any. It finishes
// even if the cab hangs up in the meantime. It returns false if the song was already saved.
func (s *Server) storeAutoSavedClip(ctx context.Context, clip cloudstore.Clip, claimID string, claimExp time.Time, replaced *cloudstore.Clip) (bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoSaveWriteTimeout)
	defer cancel()
	saved, err := s.store.CreateAutoSavedClip(ctx, clip, claimID, claimExp)
	if err != nil || !saved || replaced == nil {
		return saved, err
	}
	if err := s.deleteClip(ctx, *replaced, "replaced"); err != nil {
		s.cfg.Logger.Warn("Deleting the oldest auto-saved clip failed", "arcade", clip.ArcadeSlug, "cab_id", clip.CabID, "clip_id", replaced.ID, "err", err)
	}
	return true, nil
}
