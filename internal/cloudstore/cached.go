package cloudstore

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

var _ Store = (*CachedStore)(nil)

const (
	defaultCacheTTL             = 5 * time.Minute
	defaultNegativeCacheTTL     = 15 * time.Second
	defaultSessionCacheTTL      = 2 * time.Minute
	defaultFlushInterval        = 5 * time.Minute
	flushCheckInterval          = 30 * time.Second
	defaultRequeueInterval      = 5 * time.Minute
	defaultCacheMaxEntries      = 4096
	minSessionCacheTTLThreshold = 5 * time.Second
)

// CacheConfig configures the single-process write-through cache wrapping a Store.
type CacheConfig struct {
	TTL        time.Duration
	SessionTTL time.Duration
	// FlushInterval is how often each cab's routine updates (heartbeat, viewer activity, and
	// timeline) are saved. Reads always see the latest update. If the server dies without closing
	// the store, it loses at most this much, and the cab sends its whole state again within a minute.
	FlushInterval          time.Duration
	MaxEntries             int
	Now                    func() time.Time
	Logger                 *slog.Logger
	DisableBackgroundFlush bool
}

type cachedValue[T any] struct {
	val       T
	found     bool
	expiresAt time.Time
}

type cachedSession struct {
	userSub   string
	expiresAt time.Time
}

type cachedList[T any] struct {
	items     []T
	limit     int
	expiresAt time.Time
}

type cabOverlay struct {
	hasHB          bool
	hb             CabHeartbeat
	hasActiveUntil bool
	activeUntil    time.Time
	hasLastSplitAt bool
	lastSplitAt    time.Time
}

type dirtyHeartbeat struct {
	hb       CabHeartbeat
	seq      uint64
	resetGen uint64
}

type dirtyActivity struct {
	activeUntil time.Time
	seq         uint64
	resetGen    uint64
}

type dirtyTimeline struct {
	tl       CabTimeline
	seq      uint64
	resetGen uint64
}

type flushedHeartbeat struct {
	hb CabHeartbeat
	at time.Time
}

// CachedStore wraps a Store with bounded in-memory TTL caches and throttled
// write-through flushing for high-frequency cab heartbeats, viewer activity,
// and live-edge timeline updates. It is safe for single-process deployments.
type CachedStore struct {
	inner  Store
	cfg    CacheConfig
	now    func() time.Time
	logger *slog.Logger

	stopOnce  sync.Once
	stopCh    chan struct{}
	bgDone    chan struct{}
	bgStarted bool

	mu sync.Mutex

	superAdmins    cachedValue[[]string]
	superAdminsGen uint64

	users    map[string]cachedValue[User]
	usersGen uint64

	sessions    map[string]cachedSession
	sessionsGen uint64

	arcades    map[string]cachedValue[Arcade]
	arcadesGen uint64

	profiles       map[string]cachedValue[ArcadeProfile]
	profilesGen    uint64
	arcadeProfiles map[string]cachedValue[[]ArcadeProfile]
	arcadeProfGen  uint64

	cabs           map[string]cachedValue[Cab]
	cabByToken     map[string]string
	cabsByArcade   map[string]cachedValue[[]Cab]
	cabsGen        uint64
	cabOverlays    map[string]cabOverlay
	cabResetGen    map[string]uint64
	globalResetGen uint64
	nextWriteSeq   uint64
	lastFlushedHB  map[string]flushedHeartbeat
	dirtyHB        map[string]dirtyHeartbeat
	lastFlushedAc  map[string]time.Time
	dirtyAc        map[string]dirtyActivity

	timelines       map[string]cachedValue[CabTimeline]
	timelinesGen    uint64
	lastFlushedTL   map[string]time.Time
	dirtyTL         map[string]dirtyTimeline
	timelineResetGn map[string]uint64
	timelineSeq     map[string]uint64

	clipsByUserArcade map[string]cachedList[Clip]
	clipsGen          uint64
	pendingClips      map[string]cachedList[Clip]
	pendingClipsGen   uint64
	lastRequeueAt     map[string]time.Time

	jobsByUserArcade map[string]cachedList[Job]
	jobsGen          uint64
	pendingJobs      map[string]cachedList[Job]
	pendingJobsGen   uint64

	pendingCmds    map[string]cachedValue[[]Command]
	pendingCmdsGen uint64
}

// NewCachedStore wraps inner with an in-memory write-through cache.
func NewCachedStore(inner Store, cfg CacheConfig) *CachedStore {
	if cfg.TTL <= 0 {
		cfg.TTL = defaultCacheTTL
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = defaultSessionCacheTTL
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = defaultCacheMaxEntries
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	c := &CachedStore{
		inner:             inner,
		cfg:               cfg,
		now:               cfg.Now,
		logger:            cfg.Logger,
		stopCh:            make(chan struct{}),
		bgDone:            make(chan struct{}),
		users:             make(map[string]cachedValue[User]),
		sessions:          make(map[string]cachedSession),
		arcades:           make(map[string]cachedValue[Arcade]),
		profiles:          make(map[string]cachedValue[ArcadeProfile]),
		arcadeProfiles:    make(map[string]cachedValue[[]ArcadeProfile]),
		cabs:              make(map[string]cachedValue[Cab]),
		cabByToken:        make(map[string]string),
		cabsByArcade:      make(map[string]cachedValue[[]Cab]),
		cabOverlays:       make(map[string]cabOverlay),
		cabResetGen:       make(map[string]uint64),
		lastFlushedHB:     make(map[string]flushedHeartbeat),
		dirtyHB:           make(map[string]dirtyHeartbeat),
		lastFlushedAc:     make(map[string]time.Time),
		dirtyAc:           make(map[string]dirtyActivity),
		timelines:         make(map[string]cachedValue[CabTimeline]),
		lastFlushedTL:     make(map[string]time.Time),
		dirtyTL:           make(map[string]dirtyTimeline),
		timelineResetGn:   make(map[string]uint64),
		timelineSeq:       make(map[string]uint64),
		clipsByUserArcade: make(map[string]cachedList[Clip]),
		pendingClips:      make(map[string]cachedList[Clip]),
		lastRequeueAt:     make(map[string]time.Time),
		jobsByUserArcade:  make(map[string]cachedList[Job]),
		pendingJobs:       make(map[string]cachedList[Job]),
		pendingCmds:       make(map[string]cachedValue[[]Command]),
	}

	if !cfg.DisableBackgroundFlush {
		c.bgStarted = true
		go c.backgroundFlushLoop(max(min(cfg.FlushInterval, flushCheckInterval), time.Second))
	}
	return c
}

func (c *CachedStore) backgroundFlushLoop(interval time.Duration) {
	defer close(c.bgDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := c.flush(ctx, true); err != nil {
				c.logger.Warn("CachedStore background flush failed", "err", err)
			}
			cancel()
		}
	}
}

// Flush writes all pending dirty heartbeats, viewer activity updates, and timelines to the backing store.
func (c *CachedStore) Flush(ctx context.Context) error {
	return c.flush(ctx, false)
}

// flush writes the pending updates. With onlyDue, it leaves out those that were saved less than
// FlushInterval ago, so that it only writes for cabs that have gone quiet: the others save
// themselves with their next update.
func (c *CachedStore) flush(ctx context.Context, onlyDue bool) error {
	now := c.now().UTC()
	due := func(savedAt time.Time) bool { return !onlyDue || c.flushDue(savedAt, now) }
	c.mu.Lock()
	hbs := make(map[string]dirtyHeartbeat, len(c.dirtyHB))
	for id, d := range c.dirtyHB {
		if due(c.lastFlushedHB[id].at) {
			hbs[id] = dirtyHeartbeat{hb: cloneCabHeartbeat(d.hb), seq: d.seq, resetGen: d.resetGen}
		}
	}
	acs := make(map[string]dirtyActivity, len(c.dirtyAc))
	for id, d := range c.dirtyAc {
		if due(c.lastFlushedAc[id]) {
			acs[id] = d
		}
	}
	tls := make(map[string]dirtyTimeline, len(c.dirtyTL))
	for id, d := range c.dirtyTL {
		if due(c.lastFlushedTL[id]) {
			tls[id] = dirtyTimeline{tl: cloneCabTimeline(d.tl), seq: d.seq, resetGen: d.resetGen}
		}
	}
	c.mu.Unlock()

	var firstErr error
	recordErr := func(err error) {
		if err != nil && !errors.Is(err, ErrNotFound) && firstErr == nil {
			firstErr = err
		}
	}

	for cabID, d := range hbs {
		err := c.inner.UpdateCabHeartbeat(ctx, cabID, cloneCabHeartbeat(d.hb))
		if err != nil && !errors.Is(err, ErrNotFound) {
			recordErr(err)
			continue
		}
		c.mu.Lock()
		if c.cabResetGen[cabID] == d.resetGen {
			if err == nil {
				c.lastFlushedHB[cabID] = flushedHeartbeat{hb: cloneCabHeartbeat(d.hb), at: now}
			}
			if cur, ok := c.dirtyHB[cabID]; ok && cur.seq == d.seq {
				delete(c.dirtyHB, cabID)
			}
		}
		c.mu.Unlock()
	}

	for cabID, d := range acs {
		err := c.inner.TouchCabActivity(ctx, cabID, d.activeUntil)
		if err != nil && !errors.Is(err, ErrNotFound) {
			recordErr(err)
			continue
		}
		c.mu.Lock()
		if c.cabResetGen[cabID] == d.resetGen {
			if err == nil {
				c.lastFlushedAc[cabID] = now
			}
			if cur, ok := c.dirtyAc[cabID]; ok && cur.seq == d.seq {
				delete(c.dirtyAc, cabID)
			}
		}
		c.mu.Unlock()
	}

	for cabID, d := range tls {
		err := c.inner.UpsertCabTimeline(ctx, cloneCabTimeline(d.tl))
		if err != nil && !errors.Is(err, ErrNotFound) {
			recordErr(err)
			continue
		}
		c.mu.Lock()
		if c.timelineResetGenLocked(cabID) == d.resetGen {
			if err == nil {
				c.lastFlushedTL[cabID] = now
			}
			if cur, ok := c.dirtyTL[cabID]; ok && cur.seq == d.seq {
				delete(c.dirtyTL, cabID)
			}
		}
		c.mu.Unlock()
	}

	return firstErr
}

func (c *CachedStore) flushDue(savedAt, now time.Time) bool {
	return now.Sub(savedAt) >= c.cfg.FlushInterval
}

func (c *CachedStore) timelineResetGenLocked(cabID string) uint64 {
	return c.timelineResetGn[cabID] + c.globalResetGen
}

func (c *CachedStore) Close() error {
	c.stopOnce.Do(func() {
		close(c.stopCh)
	})
	if c.bgStarted {
		<-c.bgDone
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := c.Flush(flushCtx); err != nil {
		c.logger.Warn("CachedStore shutdown flush failed", "err", err)
	}
	cancel()
	return c.inner.Close()
}

// --- Platform super-admins ---

func (c *CachedStore) ListSuperAdminSubs(ctx context.Context) ([]string, error) {
	now := c.now()
	c.mu.Lock()
	if c.superAdmins.found && now.Before(c.superAdmins.expiresAt) {
		out := slices.Clone(c.superAdmins.val)
		c.mu.Unlock()
		return out, nil
	}
	gen := c.superAdminsGen
	c.mu.Unlock()

	subs, err := c.inner.ListSuperAdminSubs(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.superAdminsGen == gen {
		c.superAdmins = cachedValue[[]string]{
			val:       slices.Clone(subs),
			found:     true,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	return slices.Clone(subs), nil
}

func (c *CachedStore) AddSuperAdmin(ctx context.Context, userSub string) error {
	err := c.inner.AddSuperAdmin(ctx, userSub)
	if err == nil {
		c.mu.Lock()
		c.superAdmins = cachedValue[[]string]{}
		c.superAdminsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) RemoveSuperAdmin(ctx context.Context, userSub string) error {
	err := c.inner.RemoveSuperAdmin(ctx, userSub)
	if err == nil {
		c.mu.Lock()
		c.superAdmins = cachedValue[[]string]{}
		c.superAdminsGen++
		c.mu.Unlock()
	}
	return err
}

// --- Invite codes (pass-through) ---

func (c *CachedStore) CreateInviteCode(ctx context.Context, inv InviteCode) error {
	return c.inner.CreateInviteCode(ctx, inv)
}

func (c *CachedStore) GetInviteCode(ctx context.Context, code string) (InviteCode, error) {
	return c.inner.GetInviteCode(ctx, code)
}

func (c *CachedStore) ListInviteCodes(ctx context.Context, kind InviteKind, arcadeSlug string) ([]InviteCode, error) {
	return c.inner.ListInviteCodes(ctx, kind, arcadeSlug)
}

func (c *CachedStore) RedeemInviteCode(ctx context.Context, code, userSub string, expectedKind InviteKind, expectedSlug string) (InviteCode, error) {
	return c.inner.RedeemInviteCode(ctx, code, userSub, expectedKind, expectedSlug)
}

func (c *CachedStore) DeleteInviteCode(ctx context.Context, code string) error {
	return c.inner.DeleteInviteCode(ctx, code)
}

// --- Arcades ---

func (c *CachedStore) CreateArcade(ctx context.Context, a Arcade) error {
	err := c.inner.CreateArcade(ctx, a)
	if err == nil {
		slug := strings.ToLower(strings.TrimSpace(a.Slug))
		c.mu.Lock()
		delete(c.arcades, slug)
		c.arcadesGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) UpsertArcade(ctx context.Context, a Arcade) error {
	err := c.inner.UpsertArcade(ctx, a)
	if err == nil {
		slug := strings.ToLower(strings.TrimSpace(a.Slug))
		c.mu.Lock()
		delete(c.arcades, slug)
		c.arcadesGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) UpdateArcade(ctx context.Context, slug string, update func(*Arcade) error) (Arcade, error) {
	updated, err := c.inner.UpdateArcade(ctx, slug, update)
	if err == nil {
		key := strings.ToLower(strings.TrimSpace(slug))
		c.mu.Lock()
		delete(c.arcades, key)
		c.arcadesGen++
		c.mu.Unlock()
	}
	return updated, err
}

func (c *CachedStore) GetArcade(ctx context.Context, slug string) (Arcade, error) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return Arcade{}, ErrNotFound
	}
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.arcades[key]; ok && now.Before(ent.expiresAt) {
		found := ent.found
		a := cloneArcade(ent.val)
		c.mu.Unlock()
		if !found {
			return Arcade{}, ErrNotFound
		}
		return a, nil
	}
	gen := c.arcadesGen
	c.mu.Unlock()

	a, err := c.inner.GetArcade(ctx, slug)
	if errors.Is(err, ErrNotFound) {
		c.mu.Lock()
		if c.arcadesGen == gen {
			trimExpiredMap(c.arcades, c.cfg.MaxEntries, c.now(), func(v cachedValue[Arcade]) time.Time { return v.expiresAt })
			c.arcades[key] = cachedValue[Arcade]{found: false, expiresAt: c.now().Add(defaultNegativeCacheTTL)}
		}
		c.mu.Unlock()
		return Arcade{}, ErrNotFound
	}
	if err != nil {
		return Arcade{}, err
	}
	c.mu.Lock()
	if c.arcadesGen == gen {
		trimExpiredMap(c.arcades, c.cfg.MaxEntries, c.now(), func(v cachedValue[Arcade]) time.Time { return v.expiresAt })
		c.arcades[key] = cachedValue[Arcade]{val: cloneArcade(a), found: true, expiresAt: c.now().Add(c.cfg.TTL)}
	}
	c.mu.Unlock()
	return cloneArcade(a), nil
}

func (c *CachedStore) ListArcades(ctx context.Context) ([]Arcade, error) {
	return c.inner.ListArcades(ctx)
}

func (c *CachedStore) ListArcadesByAdminSub(ctx context.Context, userSub string) ([]Arcade, error) {
	return c.inner.ListArcadesByAdminSub(ctx, userSub)
}

func (c *CachedStore) DeleteArcade(ctx context.Context, slug string) error {
	err := c.inner.DeleteArcade(ctx, slug)
	if err != nil {
		return err
	}
	key := strings.ToLower(strings.TrimSpace(slug))
	prefix := key + "\x00"
	c.mu.Lock()
	delete(c.arcades, key)
	c.arcadesGen++
	delete(c.arcadeProfiles, key)
	c.arcadeProfGen++
	for k := range c.profiles {
		if strings.HasPrefix(k, prefix) {
			delete(c.profiles, k)
		}
	}
	c.profilesGen++
	clear(c.cabs)
	clear(c.cabByToken)
	clear(c.cabsByArcade)
	clear(c.cabOverlays)
	clear(c.lastFlushedHB)
	clear(c.dirtyHB)
	clear(c.lastFlushedAc)
	clear(c.dirtyAc)
	for id := range c.cabResetGen {
		c.cabResetGen[id]++
	}
	c.cabsGen++
	clear(c.timelines)
	clear(c.lastFlushedTL)
	clear(c.dirtyTL)
	for id := range c.timelineResetGn {
		c.timelineResetGn[id]++
	}
	c.globalResetGen++
	c.timelinesGen++
	clear(c.clipsByUserArcade)
	c.clipsGen++
	clear(c.pendingClips)
	c.pendingClipsGen++
	clear(c.jobsByUserArcade)
	c.jobsGen++
	clear(c.pendingJobs)
	c.pendingJobsGen++
	clear(c.pendingCmds)
	c.pendingCmdsGen++
	c.mu.Unlock()
	return nil
}

// --- Arcade profiles ---

func profileCacheKey(arcadeSlug, userSub string) string {
	return strings.ToLower(strings.TrimSpace(arcadeSlug)) + "\x00" + strings.TrimSpace(userSub)
}

func (c *CachedStore) invalidateArcadeProfileLocked(arcadeSlug, userSub string) {
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	delete(c.profiles, profileCacheKey(slug, userSub))
	c.profilesGen++
	delete(c.arcadeProfiles, slug)
	c.arcadeProfGen++
}

func (c *CachedStore) UpsertArcadeProfile(ctx context.Context, p ArcadeProfile) error {
	err := c.inner.UpsertArcadeProfile(ctx, p)
	if err == nil {
		c.mu.Lock()
		c.invalidateArcadeProfileLocked(p.ArcadeSlug, p.UserSub)
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) GetArcadeProfile(ctx context.Context, arcadeSlug, userSub string) (ArcadeProfile, error) {
	key := profileCacheKey(arcadeSlug, userSub)
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.profiles[key]; ok && now.Before(ent.expiresAt) {
		found := ent.found
		p := cloneArcadeProfile(ent.val)
		c.mu.Unlock()
		if !found {
			return ArcadeProfile{}, ErrNotFound
		}
		return p, nil
	}
	gen := c.profilesGen
	c.mu.Unlock()

	p, err := c.inner.GetArcadeProfile(ctx, arcadeSlug, userSub)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return ArcadeProfile{}, err
	}
	c.mu.Lock()
	if c.profilesGen == gen {
		trimExpiredMap(c.profiles, c.cfg.MaxEntries, c.now(), func(v cachedValue[ArcadeProfile]) time.Time { return v.expiresAt })
		c.profiles[key] = cachedValue[ArcadeProfile]{
			val:       cloneArcadeProfile(p),
			found:     err == nil,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	if err != nil {
		return ArcadeProfile{}, err
	}
	return cloneArcadeProfile(p), nil
}

func (c *CachedStore) UpdateArcadeProfileAccess(ctx context.Context, arcadeSlug, userSub string, update func(*PlayerAccess) error) (PlayerAccess, error) {
	access, err := c.inner.UpdateArcadeProfileAccess(ctx, arcadeSlug, userSub, update)
	if err == nil {
		c.mu.Lock()
		c.invalidateArcadeProfileLocked(arcadeSlug, userSub)
		c.mu.Unlock()
	}
	return access, err
}

func (c *CachedStore) UpdateArcadeProfileYouTubeDefaults(ctx context.Context, arcadeSlug, userSub string, update func(*YouTubeDefaults) error) (YouTubeDefaults, error) {
	d, err := c.inner.UpdateArcadeProfileYouTubeDefaults(ctx, arcadeSlug, userSub, update)
	if err == nil {
		c.mu.Lock()
		c.invalidateArcadeProfileLocked(arcadeSlug, userSub)
		c.mu.Unlock()
	}
	return d, err
}

// ListArcadeProfiles caches the arcade profile slice separately from GetArcadeProfile
// because FirestoreStore.ListArcadeProfiles leaves YouTube OAuth tokens undecrypted.
func (c *CachedStore) ListArcadeProfiles(ctx context.Context, arcadeSlug string) ([]ArcadeProfile, error) {
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	if slug == "" {
		return []ArcadeProfile{}, nil
	}
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.arcadeProfiles[slug]; ok && now.Before(ent.expiresAt) {
		out := cloneArcadeProfiles(ent.val)
		c.mu.Unlock()
		return out, nil
	}
	gen := c.arcadeProfGen
	c.mu.Unlock()

	list, err := c.inner.ListArcadeProfiles(ctx, arcadeSlug)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.arcadeProfGen == gen {
		trimExpiredMap(c.arcadeProfiles, c.cfg.MaxEntries, c.now(), func(v cachedValue[[]ArcadeProfile]) time.Time { return v.expiresAt })
		c.arcadeProfiles[slug] = cachedValue[[]ArcadeProfile]{
			val:       cloneArcadeProfiles(list),
			found:     true,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	return cloneArcadeProfiles(list), nil
}

func (c *CachedStore) ListArcadeProfilesByUser(ctx context.Context, userSub string) ([]ArcadeProfile, error) {
	return c.inner.ListArcadeProfilesByUser(ctx, userSub)
}

func (c *CachedStore) SetArcadeProfileGameTag(ctx context.Context, arcadeSlug, userSub, gameType, tag string) error {
	err := c.inner.SetArcadeProfileGameTag(ctx, arcadeSlug, userSub, gameType, tag)
	if err == nil {
		c.mu.Lock()
		c.invalidateArcadeProfileLocked(arcadeSlug, userSub)
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) EnsureArcadeProfileGameTagLinkedAt(ctx context.Context, arcadeSlug, userSub, gameType string, at time.Time) (time.Time, error) {
	effective, err := c.inner.EnsureArcadeProfileGameTagLinkedAt(ctx, arcadeSlug, userSub, gameType, at)
	if err == nil {
		c.mu.Lock()
		c.invalidateArcadeProfileLocked(arcadeSlug, userSub)
		c.mu.Unlock()
	}
	return effective, err
}

func (c *CachedStore) UpdateArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub, accessToken, refreshToken string, expiry time.Time) error {
	err := c.inner.UpdateArcadeProfileYouTubeTokens(ctx, arcadeSlug, userSub, accessToken, refreshToken, expiry)
	if err == nil {
		c.mu.Lock()
		c.invalidateArcadeProfileLocked(arcadeSlug, userSub)
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) ClearArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub string) error {
	err := c.inner.ClearArcadeProfileYouTubeTokens(ctx, arcadeSlug, userSub)
	if err == nil {
		c.mu.Lock()
		c.invalidateArcadeProfileLocked(arcadeSlug, userSub)
		c.mu.Unlock()
	}
	return err
}

// --- Users & sessions ---

func (c *CachedStore) UpsertUser(ctx context.Context, u User) error {
	err := c.inner.UpsertUser(ctx, u)
	if err == nil {
		c.mu.Lock()
		delete(c.users, u.GoogleSub)
		c.usersGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) GetUser(ctx context.Context, googleSub string) (User, error) {
	if strings.TrimSpace(googleSub) == "" {
		return User{}, ErrNotFound
	}
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.users[googleSub]; ok && now.Before(ent.expiresAt) {
		u := ent.val
		c.mu.Unlock()
		return u, nil
	}
	gen := c.usersGen
	c.mu.Unlock()

	u, err := c.inner.GetUser(ctx, googleSub)
	if err != nil {
		return User{}, err
	}
	c.mu.Lock()
	if c.usersGen == gen {
		trimExpiredMap(c.users, c.cfg.MaxEntries, c.now(), func(v cachedValue[User]) time.Time { return v.expiresAt })
		c.users[googleSub] = cachedValue[User]{val: u, found: true, expiresAt: c.now().Add(c.cfg.TTL)}
	}
	c.mu.Unlock()
	return u, nil
}

func (c *CachedStore) sessionCacheDuration(ttl time.Duration) time.Duration {
	if ttl < minSessionCacheTTLThreshold {
		return 0
	}
	d := min(c.cfg.SessionTTL, ttl/4)
	if d <= 0 {
		return 0
	}
	return d
}

func (c *CachedStore) CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error) {
	rawToken, err := c.inner.CreateSession(ctx, userSub, ttl)
	if err != nil {
		return "", err
	}
	if dur := c.sessionCacheDuration(ttl); dur > 0 {
		hash := crypto.HashToken(rawToken)
		c.mu.Lock()
		trimExpiredMap(c.sessions, c.cfg.MaxEntries, c.now(), func(v cachedSession) time.Time { return v.expiresAt })
		c.sessions[hash] = cachedSession{userSub: userSub, expiresAt: c.now().Add(dur)}
		c.mu.Unlock()
	}
	return rawToken, nil
}

func (c *CachedStore) GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error) {
	if rawToken == "" {
		return User{}, ErrNotFound
	}
	dur := c.sessionCacheDuration(ttl)
	hash := crypto.HashToken(rawToken)
	var gen uint64
	if dur > 0 {
		now := c.now()
		c.mu.Lock()
		if ent, ok := c.sessions[hash]; ok && now.Before(ent.expiresAt) {
			userSub := ent.userSub
			c.mu.Unlock()
			u, err := c.GetUser(ctx, userSub)
			if errors.Is(err, ErrNotFound) {
				c.mu.Lock()
				delete(c.sessions, hash)
				c.sessionsGen++
				c.mu.Unlock()
			}
			return u, err
		}
		gen = c.sessionsGen
		c.mu.Unlock()
	}

	u, err := c.inner.GetUserBySession(ctx, rawToken, ttl)
	if err != nil {
		return User{}, err
	}
	if dur > 0 {
		now := c.now()
		c.mu.Lock()
		if c.sessionsGen == gen {
			trimExpiredMap(c.sessions, c.cfg.MaxEntries, now, func(v cachedSession) time.Time { return v.expiresAt })
			c.sessions[hash] = cachedSession{userSub: u.GoogleSub, expiresAt: now.Add(dur)}
		}
		trimExpiredMap(c.users, c.cfg.MaxEntries, now, func(v cachedValue[User]) time.Time { return v.expiresAt })
		c.users[u.GoogleSub] = cachedValue[User]{val: u, found: true, expiresAt: now.Add(c.cfg.TTL)}
		c.mu.Unlock()
	}
	return u, nil
}

func (c *CachedStore) DeleteSession(ctx context.Context, rawToken string) error {
	if rawToken != "" {
		hash := crypto.HashToken(rawToken)
		c.mu.Lock()
		delete(c.sessions, hash)
		c.sessionsGen++
		c.mu.Unlock()
	}
	return c.inner.DeleteSession(ctx, rawToken)
}

func (c *CachedStore) DeleteUser(ctx context.Context, userSub string) ([]Clip, error) {
	clips, err := c.inner.DeleteUser(ctx, userSub)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(userSub)
	c.mu.Lock()
	delete(c.users, trimmed)
	c.usersGen++
	for hash, ent := range c.sessions {
		if ent.userSub == trimmed {
			delete(c.sessions, hash)
		}
	}
	c.sessionsGen++
	clear(c.profiles)
	c.profilesGen++
	clear(c.arcadeProfiles)
	c.arcadeProfGen++
	clear(c.arcades)
	c.arcadesGen++
	c.superAdmins = cachedValue[[]string]{}
	c.superAdminsGen++
	clear(c.clipsByUserArcade)
	c.clipsGen++
	clear(c.pendingClips)
	c.pendingClipsGen++
	clear(c.jobsByUserArcade)
	c.jobsGen++
	clear(c.pendingJobs)
	c.pendingJobsGen++
	c.mu.Unlock()
	return clips, nil
}

func (c *CachedStore) PurgeExpired(ctx context.Context, now time.Time) (int64, error) {
	n, err := c.inner.PurgeExpired(ctx, now)
	if n > 0 {
		c.mu.Lock()
		clear(c.clipsByUserArcade)
		c.clipsGen++
		clear(c.pendingClips)
		c.pendingClipsGen++
		clear(c.jobsByUserArcade)
		c.jobsGen++
		clear(c.pendingCmds)
		c.pendingCmdsGen++
		c.mu.Unlock()
	}
	return n, err
}

// --- Cabs ---

func (c *CachedStore) removeCabTokenMappingsLocked(cabID string) {
	for tok, id := range c.cabByToken {
		if id == cabID {
			delete(c.cabByToken, tok)
		}
	}
}

func (c *CachedStore) applyCabOverlayLocked(cab Cab) Cab {
	out := cloneCab(cab)
	ov, ok := c.cabOverlays[out.ID]
	if !ok {
		return out
	}
	if ov.hasHB {
		out.OBSConnected = ov.hb.OBSConnected
		out.RecordingActive = ov.hb.RecordingActive
		out.SplitSupported = ov.hb.SplitSupported
		out.RecordingError = ov.hb.RecordingError
		out.DVRRetentionHours = ov.hb.DVRRetentionHours
		out.DVRChunkCount = ov.hb.DVRChunkCount
		out.DVRSpanSec = ov.hb.DVRSpanSec
		out.OBSVersion = ov.hb.OBSVersion
		out.DaemonVersion = ov.hb.DaemonVersion
		out.OBSSources = slices.Clone(ov.hb.OBSSources)
		out.Report = cloneCabReport(ov.hb.Report)
		out.LastSeenAt = ov.hb.SeenAt
	}
	if ov.hasActiveUntil && ov.activeUntil.After(out.ActiveUntil) {
		out.ActiveUntil = ov.activeUntil
	}
	if ov.hasLastSplitAt && ov.lastSplitAt.After(out.LastSplitAt) {
		out.LastSplitAt = ov.lastSplitAt
	}
	return out
}

func (c *CachedStore) UpsertCab(ctx context.Context, cab Cab) error {
	err := c.inner.UpsertCab(ctx, cab)
	if err == nil {
		c.mu.Lock()
		delete(c.cabs, cab.ID)
		c.removeCabTokenMappingsLocked(cab.ID)
		clear(c.cabsByArcade)
		delete(c.cabOverlays, cab.ID)
		delete(c.lastFlushedHB, cab.ID)
		delete(c.dirtyHB, cab.ID)
		delete(c.lastFlushedAc, cab.ID)
		delete(c.dirtyAc, cab.ID)
		c.cabResetGen[cab.ID]++
		c.cabsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) UpdateCabSettings(ctx context.Context, cabID string, settings CabSettings) error {
	err := c.inner.UpdateCabSettings(ctx, cabID, settings)
	if err == nil {
		c.mu.Lock()
		delete(c.cabs, cabID)
		clear(c.cabsByArcade)
		c.cabsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) SetCabTokenHash(ctx context.Context, cabID, hash string) error {
	err := c.inner.SetCabTokenHash(ctx, cabID, hash)
	if err == nil {
		c.mu.Lock()
		delete(c.cabs, cabID)
		c.removeCabTokenMappingsLocked(cabID)
		clear(c.cabsByArcade)
		c.cabsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) GetCab(ctx context.Context, cabID string) (Cab, error) {
	if strings.TrimSpace(cabID) == "" {
		return Cab{}, ErrNotFound
	}
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.cabs[cabID]; ok && now.Before(ent.expiresAt) {
		cab := c.applyCabOverlayLocked(ent.val)
		c.mu.Unlock()
		return cab, nil
	}
	gen := c.cabsGen
	c.mu.Unlock()

	cab, err := c.inner.GetCab(ctx, cabID)
	if err != nil {
		return Cab{}, err
	}
	c.mu.Lock()
	if c.cabsGen == gen {
		trimExpiredMap(c.cabs, c.cfg.MaxEntries, c.now(), func(v cachedValue[Cab]) time.Time { return v.expiresAt })
		c.cabs[cab.ID] = cachedValue[Cab]{val: cloneCab(cab), found: true, expiresAt: c.now().Add(c.cfg.TTL)}
		if cab.DaemonTokenHash != "" {
			if len(c.cabByToken) >= c.cfg.MaxEntries {
				clear(c.cabByToken)
			}
			c.cabByToken[cab.DaemonTokenHash] = cab.ID
		}
	}
	out := c.applyCabOverlayLocked(cab)
	c.mu.Unlock()
	return out, nil
}

func (c *CachedStore) GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error) {
	if tokenHash == "" {
		return Cab{}, ErrNotFound
	}
	c.mu.Lock()
	cabID, ok := c.cabByToken[tokenHash]
	gen := c.cabsGen
	c.mu.Unlock()

	if ok {
		cab, err := c.GetCab(ctx, cabID)
		if err == nil && cab.DaemonTokenHash == tokenHash {
			return cab, nil
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Cab{}, err
		}
		c.mu.Lock()
		if c.cabByToken[tokenHash] == cabID {
			delete(c.cabByToken, tokenHash)
		}
		c.mu.Unlock()
	}

	cab, err := c.inner.GetCabByTokenHash(ctx, tokenHash)
	if err != nil {
		return Cab{}, err
	}
	c.mu.Lock()
	if c.cabsGen == gen {
		trimExpiredMap(c.cabs, c.cfg.MaxEntries, c.now(), func(v cachedValue[Cab]) time.Time { return v.expiresAt })
		c.cabs[cab.ID] = cachedValue[Cab]{val: cloneCab(cab), found: true, expiresAt: c.now().Add(c.cfg.TTL)}
		if len(c.cabByToken) >= c.cfg.MaxEntries {
			clear(c.cabByToken)
		}
		c.cabByToken[tokenHash] = cab.ID
	}
	out := c.applyCabOverlayLocked(cab)
	c.mu.Unlock()
	return out, nil
}

func (c *CachedStore) ListCabsByArcade(ctx context.Context, arcadeSlug string) ([]Cab, error) {
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.cabsByArcade[arcadeSlug]; ok && now.Before(ent.expiresAt) {
		out := make([]Cab, len(ent.val))
		for i, cab := range ent.val {
			out[i] = c.applyCabOverlayLocked(cab)
		}
		c.mu.Unlock()
		return out, nil
	}
	gen := c.cabsGen
	c.mu.Unlock()

	list, err := c.inner.ListCabsByArcade(ctx, arcadeSlug)
	if err != nil {
		return nil, err
	}
	out := make([]Cab, len(list))
	c.mu.Lock()
	if c.cabsGen == gen {
		cloned := make([]Cab, len(list))
		for i, cab := range list {
			cloned[i] = cloneCab(cab)
		}
		trimExpiredMap(c.cabsByArcade, c.cfg.MaxEntries, c.now(), func(v cachedValue[[]Cab]) time.Time { return v.expiresAt })
		c.cabsByArcade[arcadeSlug] = cachedValue[[]Cab]{val: cloned, found: true, expiresAt: c.now().Add(c.cfg.TTL)}
	}
	for i, cab := range list {
		out[i] = c.applyCabOverlayLocked(cab)
	}
	c.mu.Unlock()
	return out, nil
}

func (c *CachedStore) DeleteCab(ctx context.Context, cabID string) error {
	err := c.inner.DeleteCab(ctx, cabID)
	if err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.cabs, cabID)
	c.removeCabTokenMappingsLocked(cabID)
	clear(c.cabsByArcade)
	delete(c.cabOverlays, cabID)
	delete(c.lastFlushedHB, cabID)
	delete(c.dirtyHB, cabID)
	delete(c.lastFlushedAc, cabID)
	delete(c.dirtyAc, cabID)
	c.cabResetGen[cabID]++
	c.cabsGen++
	delete(c.timelines, cabID)
	delete(c.lastFlushedTL, cabID)
	delete(c.dirtyTL, cabID)
	c.timelineResetGn[cabID]++
	c.timelinesGen++
	delete(c.pendingClips, cabID)
	c.pendingClipsGen++
	delete(c.pendingJobs, cabID)
	c.pendingJobsGen++
	delete(c.pendingCmds, cabID)
	c.pendingCmdsGen++
	clear(c.clipsByUserArcade)
	c.clipsGen++
	clear(c.jobsByUserArcade)
	c.jobsGen++
	c.mu.Unlock()
	return nil
}

func (c *CachedStore) UpdateCabHeartbeat(ctx context.Context, cabID string, hb CabHeartbeat) error {
	now := c.now().UTC()
	hb = cloneCabHeartbeat(hb)
	if hb.SeenAt.IsZero() {
		hb.SeenAt = now
	} else {
		hb.SeenAt = hb.SeenAt.UTC()
	}

	c.mu.Lock()
	prev, hasPrev := c.lastFlushedHB[cabID]
	resetGen := c.cabResetGen[cabID]
	flushNow := !hasPrev || c.flushDue(prev.at, now) || cabHeartbeatMeaningfullyChanged(prev.hb, hb)
	if !flushNow {
		c.nextWriteSeq++
		ov := c.cabOverlays[cabID]
		ov.hasHB = true
		ov.hb = cloneCabHeartbeat(hb)
		c.cabOverlays[cabID] = ov
		c.dirtyHB[cabID] = dirtyHeartbeat{hb: cloneCabHeartbeat(hb), seq: c.nextWriteSeq, resetGen: resetGen}
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	if err := c.inner.UpdateCabHeartbeat(ctx, cabID, cloneCabHeartbeat(hb)); err != nil {
		return err
	}
	c.mu.Lock()
	if c.cabResetGen[cabID] == resetGen {
		ov := c.cabOverlays[cabID]
		if !ov.hasHB || !hb.SeenAt.Before(ov.hb.SeenAt) {
			ov.hasHB = true
			ov.hb = cloneCabHeartbeat(hb)
			c.cabOverlays[cabID] = ov
			delete(c.dirtyHB, cabID)
		}
		c.lastFlushedHB[cabID] = flushedHeartbeat{hb: cloneCabHeartbeat(hb), at: now}
	}
	c.mu.Unlock()
	return nil
}

func (c *CachedStore) TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error {
	now := c.now().UTC()
	until := activeUntil.UTC()

	c.mu.Lock()
	_, knownCab := c.cabs[cabID]
	_, knownOverlay := c.cabOverlays[cabID]
	savedAt, saved := c.lastFlushedAc[cabID]
	resetGen := c.cabResetGen[cabID]
	flushNow := (!knownCab && !knownOverlay) || !saved || c.flushDue(savedAt, now)
	if !flushNow {
		c.nextWriteSeq++
		ov := c.cabOverlays[cabID]
		if !ov.hasActiveUntil || until.After(ov.activeUntil) {
			ov.hasActiveUntil = true
			ov.activeUntil = until
			c.cabOverlays[cabID] = ov
		}
		existingDirty := c.dirtyAc[cabID]
		dirtyUntil := until
		if existingDirty.activeUntil.After(dirtyUntil) {
			dirtyUntil = existingDirty.activeUntil
		}
		c.dirtyAc[cabID] = dirtyActivity{activeUntil: dirtyUntil, seq: c.nextWriteSeq, resetGen: resetGen}
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	if err := c.inner.TouchCabActivity(ctx, cabID, until); err != nil {
		return err
	}
	c.mu.Lock()
	if c.cabResetGen[cabID] == resetGen {
		ov := c.cabOverlays[cabID]
		if !ov.hasActiveUntil || until.After(ov.activeUntil) {
			ov.hasActiveUntil = true
			ov.activeUntil = until
			c.cabOverlays[cabID] = ov
		}
		c.lastFlushedAc[cabID] = now
		if cur, ok := c.dirtyAc[cabID]; ok && !cur.activeUntil.After(until) {
			delete(c.dirtyAc, cabID)
		}
	}
	c.mu.Unlock()
	return nil
}

func (c *CachedStore) TouchCabSplit(ctx context.Context, cabID string, splitAt time.Time) error {
	t := splitAt.UTC()
	if err := c.inner.TouchCabSplit(ctx, cabID, t); err != nil {
		return err
	}
	c.mu.Lock()
	ov := c.cabOverlays[cabID]
	if !ov.hasLastSplitAt || t.After(ov.lastSplitAt) {
		ov.hasLastSplitAt = true
		ov.lastSplitAt = t
		c.cabOverlays[cabID] = ov
	}
	delete(c.cabs, cabID)
	clear(c.cabsByArcade)
	c.cabsGen++
	c.mu.Unlock()
	return nil
}

// --- Cab timelines ---

func (c *CachedStore) UpsertCabTimeline(ctx context.Context, tl CabTimeline) error {
	now := c.now().UTC()
	tl = cloneCabTimeline(tl)
	tl.CabID = strings.TrimSpace(tl.CabID)
	if tl.CabID == "" {
		return c.inner.UpsertCabTimeline(ctx, tl)
	}
	for i := range tl.Chunks {
		if !tl.Chunks[i].StartTime.IsZero() {
			tl.Chunks[i].StartTime = tl.Chunks[i].StartTime.UTC()
		}
		if !tl.Chunks[i].EndTime.IsZero() {
			tl.Chunks[i].EndTime = tl.Chunks[i].EndTime.UTC()
		}
	}
	if tl.UpdatedAt.IsZero() {
		tl.UpdatedAt = now
	} else {
		tl.UpdatedAt = tl.UpdatedAt.UTC()
	}

	c.mu.Lock()
	savedAt, saved := c.lastFlushedTL[tl.CabID]
	resetGen := c.timelineResetGenLocked(tl.CabID)
	c.nextWriteSeq++
	writeSeq := c.nextWriteSeq
	flushNow := !saved || c.flushDue(savedAt, now)
	if !flushNow {
		c.timelines[tl.CabID] = cachedValue[CabTimeline]{
			val:       cloneCabTimeline(tl),
			found:     true,
			expiresAt: now.Add(c.cfg.TTL),
		}
		c.dirtyTL[tl.CabID] = dirtyTimeline{
			tl:       cloneCabTimeline(tl),
			seq:      writeSeq,
			resetGen: resetGen,
		}
		c.timelineSeq[tl.CabID] = writeSeq
		c.timelinesGen++
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	if err := c.inner.UpsertCabTimeline(ctx, cloneCabTimeline(tl)); err != nil {
		return err
	}
	c.mu.Lock()
	if c.timelineResetGenLocked(tl.CabID) == resetGen {
		c.lastFlushedTL[tl.CabID] = now
		if c.timelineSeq[tl.CabID] < writeSeq {
			c.timelines[tl.CabID] = cachedValue[CabTimeline]{
				val:       cloneCabTimeline(tl),
				found:     true,
				expiresAt: now.Add(c.cfg.TTL),
			}
			c.timelineSeq[tl.CabID] = writeSeq
			c.timelinesGen++
			if cur, ok := c.dirtyTL[tl.CabID]; ok && cur.seq <= writeSeq {
				delete(c.dirtyTL, tl.CabID)
			}
		}
	}
	c.mu.Unlock()
	return nil
}

func (c *CachedStore) GetCabTimeline(ctx context.Context, cabID string) (CabTimeline, error) {
	key := strings.TrimSpace(cabID)
	if key == "" {
		return CabTimeline{}, ErrNotFound
	}
	now := c.now()
	c.mu.Lock()
	// An unsaved timeline is newer than the database, even after its cache entry has expired.
	if d, ok := c.dirtyTL[key]; ok {
		tl := cloneCabTimeline(d.tl)
		c.mu.Unlock()
		return tl, nil
	}
	if ent, ok := c.timelines[key]; ok && now.Before(ent.expiresAt) {
		found := ent.found
		tl := cloneCabTimeline(ent.val)
		c.mu.Unlock()
		if !found {
			return CabTimeline{}, ErrNotFound
		}
		return tl, nil
	}
	gen := c.timelinesGen
	c.mu.Unlock()

	tl, err := c.inner.GetCabTimeline(ctx, key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return CabTimeline{}, err
	}
	c.mu.Lock()
	if c.timelinesGen == gen {
		trimExpiredMap(c.timelines, c.cfg.MaxEntries, c.now(), func(v cachedValue[CabTimeline]) time.Time { return v.expiresAt })
		c.timelines[key] = cachedValue[CabTimeline]{
			val:       cloneCabTimeline(tl),
			found:     err == nil,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	if err != nil {
		return CabTimeline{}, err
	}
	return cloneCabTimeline(tl), nil
}

// --- Private clips ---

func userArcadeKey(userSub, arcadeSlug string) string {
	return userSub + "\x00" + arcadeSlug
}

func (c *CachedStore) CreateClip(ctx context.Context, cl Clip) error {
	err := c.inner.CreateClip(ctx, cl)
	if err == nil {
		c.forgetClipLists(cl)
	}
	return err
}

func (c *CachedStore) forgetClipLists(cl Clip) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.clipsByUserArcade, userArcadeKey(cl.UserSub, cl.ArcadeSlug))
	c.clipsGen++
	delete(c.pendingClips, cl.CabID)
	c.pendingClipsGen++
}

func (c *CachedStore) UpdateClip(ctx context.Context, cl Clip) error {
	err := c.inner.UpdateClip(ctx, cl)
	if err == nil {
		c.mu.Lock()
		delete(c.clipsByUserArcade, userArcadeKey(cl.UserSub, cl.ArcadeSlug))
		c.clipsGen++
		delete(c.pendingClips, cl.CabID)
		c.pendingClipsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) GetClip(ctx context.Context, clipID string) (Clip, error) {
	return c.inner.GetClip(ctx, clipID)
}

func (c *CachedStore) DeleteClip(ctx context.Context, clipID string) error {
	err := c.inner.DeleteClip(ctx, clipID)
	if err == nil {
		c.mu.Lock()
		clear(c.clipsByUserArcade)
		c.clipsGen++
		clear(c.pendingClips)
		c.pendingClipsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Clip, error) {
	effLimit := limit
	if effLimit <= 0 {
		effLimit = 25
	}
	key := userArcadeKey(userSub, arcadeSlug)
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.clipsByUserArcade[key]; ok && now.Before(ent.expiresAt) && (ent.limit >= effLimit || len(ent.items) < ent.limit) {
		out := cloneClips(ent.items)
		c.mu.Unlock()
		if len(out) > effLimit {
			out = out[:effLimit]
		}
		return out, nil
	}
	gen := c.clipsGen
	c.mu.Unlock()

	list, err := c.inner.ListClipsByUserAndArcade(ctx, userSub, arcadeSlug, limit)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.clipsGen == gen {
		trimExpiredMap(c.clipsByUserArcade, c.cfg.MaxEntries, c.now(), func(v cachedList[Clip]) time.Time { return v.expiresAt })
		c.clipsByUserArcade[key] = cachedList[Clip]{
			items:     cloneClips(list),
			limit:     effLimit,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	return cloneClips(list), nil
}

func (c *CachedStore) ListPendingClipsByCab(ctx context.Context, cabID string, limit int) ([]Clip, error) {
	effLimit := limit
	if effLimit <= 0 {
		effLimit = 5
	}
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.pendingClips[cabID]; ok && now.Before(ent.expiresAt) && (ent.limit >= effLimit || len(ent.items) < ent.limit) {
		out := cloneClips(ent.items)
		c.mu.Unlock()
		if len(out) > effLimit {
			out = out[:effLimit]
		}
		return out, nil
	}
	gen := c.pendingClipsGen
	c.mu.Unlock()

	list, err := c.inner.ListPendingClipsByCab(ctx, cabID, limit)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.pendingClipsGen == gen {
		trimExpiredMap(c.pendingClips, c.cfg.MaxEntries, c.now(), func(v cachedList[Clip]) time.Time { return v.expiresAt })
		c.pendingClips[cabID] = cachedList[Clip]{
			items:     cloneClips(list),
			limit:     effLimit,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	return cloneClips(list), nil
}

func (c *CachedStore) RequeueStaleExtractingClips(ctx context.Context, cabID string, staleBefore, now time.Time) (int, error) {
	cur := c.now()
	c.mu.Lock()
	if last, ok := c.lastRequeueAt[cabID]; ok && cur.Sub(last) < defaultRequeueInterval {
		c.mu.Unlock()
		return 0, nil
	}
	if len(c.lastRequeueAt) >= c.cfg.MaxEntries {
		clear(c.lastRequeueAt)
	}
	c.lastRequeueAt[cabID] = cur
	c.mu.Unlock()

	n, err := c.inner.RequeueStaleExtractingClips(ctx, cabID, staleBefore, now)
	if err != nil {
		c.mu.Lock()
		delete(c.lastRequeueAt, cabID)
		c.mu.Unlock()
		return 0, err
	}
	if n > 0 {
		c.mu.Lock()
		delete(c.pendingClips, cabID)
		c.pendingClipsGen++
		clear(c.clipsByUserArcade)
		c.clipsGen++
		c.mu.Unlock()
	}
	return n, nil
}

// --- Auto-save claims (pass-through) ---

func (c *CachedStore) ListAutoSaveClaims(ctx context.Context, claimIDs []string) (map[string]bool, error) {
	return c.inner.ListAutoSaveClaims(ctx, claimIDs)
}

func (c *CachedStore) CreateAutoSavedClip(ctx context.Context, cl Clip, claimID string, claimExpiresAt time.Time) (bool, error) {
	created, err := c.inner.CreateAutoSavedClip(ctx, cl, claimID, claimExpiresAt)
	if created || err != nil { // The clip can exist although the reply got lost.
		c.forgetClipLists(cl)
	}
	return created, err
}

// --- YouTube upload jobs ---

func (c *CachedStore) CreateJob(ctx context.Context, j Job) error {
	err := c.inner.CreateJob(ctx, j)
	if err == nil {
		c.mu.Lock()
		delete(c.jobsByUserArcade, userArcadeKey(j.UserSub, j.ArcadeSlug))
		c.jobsGen++
		delete(c.pendingJobs, j.CabID)
		c.pendingJobsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) UpdateJob(ctx context.Context, j Job) error {
	err := c.inner.UpdateJob(ctx, j)
	if err == nil {
		c.mu.Lock()
		delete(c.jobsByUserArcade, userArcadeKey(j.UserSub, j.ArcadeSlug))
		c.jobsGen++
		delete(c.pendingJobs, j.CabID)
		c.pendingJobsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) GetJob(ctx context.Context, jobID string) (Job, error) {
	return c.inner.GetJob(ctx, jobID)
}

func (c *CachedStore) ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error) {
	effLimit := limit
	if effLimit <= 0 {
		effLimit = 25
	}
	key := userArcadeKey(userSub, arcadeSlug)
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.jobsByUserArcade[key]; ok && now.Before(ent.expiresAt) && (ent.limit >= effLimit || len(ent.items) < ent.limit) {
		out := slices.Clone(ent.items)
		c.mu.Unlock()
		if len(out) > effLimit {
			out = out[:effLimit]
		}
		return out, nil
	}
	gen := c.jobsGen
	c.mu.Unlock()

	list, err := c.inner.ListJobsByUserAndArcade(ctx, userSub, arcadeSlug, limit)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.jobsGen == gen {
		trimExpiredMap(c.jobsByUserArcade, c.cfg.MaxEntries, c.now(), func(v cachedList[Job]) time.Time { return v.expiresAt })
		c.jobsByUserArcade[key] = cachedList[Job]{
			items:     slices.Clone(list),
			limit:     effLimit,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	return slices.Clone(list), nil
}

func (c *CachedStore) ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error) {
	effLimit := limit
	if effLimit <= 0 {
		effLimit = 5
	}
	now := c.now()
	c.mu.Lock()
	if ent, ok := c.pendingJobs[cabID]; ok && now.Before(ent.expiresAt) && (ent.limit >= effLimit || len(ent.items) < ent.limit) {
		out := slices.Clone(ent.items)
		c.mu.Unlock()
		if len(out) > effLimit {
			out = out[:effLimit]
		}
		return out, nil
	}
	gen := c.pendingJobsGen
	c.mu.Unlock()

	list, err := c.inner.ListPendingJobsByCab(ctx, cabID, limit)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.pendingJobsGen == gen {
		trimExpiredMap(c.pendingJobs, c.cfg.MaxEntries, c.now(), func(v cachedList[Job]) time.Time { return v.expiresAt })
		c.pendingJobs[cabID] = cachedList[Job]{
			items:     slices.Clone(list),
			limit:     effLimit,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	return slices.Clone(list), nil
}

func (c *CachedStore) ListActiveJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error) {
	return c.inner.ListActiveJobsByCab(ctx, cabID, limit)
}

// --- Remote cab commands ---

func (c *CachedStore) CreateCommand(ctx context.Context, cmd Command) error {
	err := c.inner.CreateCommand(ctx, cmd)
	if err == nil {
		c.mu.Lock()
		delete(c.pendingCmds, cmd.CabID)
		c.pendingCmdsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) GetCommand(ctx context.Context, cmdID string) (Command, error) {
	return c.inner.GetCommand(ctx, cmdID)
}

func (c *CachedStore) UpdateCommand(ctx context.Context, cmd Command) error {
	err := c.inner.UpdateCommand(ctx, cmd)
	if err == nil {
		c.mu.Lock()
		delete(c.pendingCmds, cmd.CabID)
		c.pendingCmdsGen++
		c.mu.Unlock()
	}
	return err
}

func (c *CachedStore) ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error) {
	cur := c.now()
	c.mu.Lock()
	if ent, ok := c.pendingCmds[cabID]; ok && cur.Before(ent.expiresAt) {
		anyExpired := false
		for _, cmd := range ent.val {
			if !cmd.ExpiresAt.IsZero() && now.After(cmd.ExpiresAt) {
				anyExpired = true
				break
			}
		}
		if !anyExpired {
			out := slices.Clone(ent.val)
			c.mu.Unlock()
			return out, nil
		}
	}
	gen := c.pendingCmdsGen
	c.mu.Unlock()

	list, err := c.inner.ListPendingCommandsByCab(ctx, cabID, now)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.pendingCmdsGen == gen {
		trimExpiredMap(c.pendingCmds, c.cfg.MaxEntries, c.now(), func(v cachedValue[[]Command]) time.Time { return v.expiresAt })
		c.pendingCmds[cabID] = cachedValue[[]Command]{
			val:       slices.Clone(list),
			found:     true,
			expiresAt: c.now().Add(c.cfg.TTL),
		}
	}
	c.mu.Unlock()
	return slices.Clone(list), nil
}

// --- Change detection helpers ---

func cabHeartbeatMeaningfullyChanged(prev, next CabHeartbeat) bool {
	if prev.OBSConnected != next.OBSConnected ||
		prev.RecordingActive != next.RecordingActive ||
		prev.SplitSupported != next.SplitSupported ||
		prev.RecordingError != next.RecordingError ||
		prev.DVRRetentionHours != next.DVRRetentionHours ||
		prev.OBSVersion != next.OBSVersion ||
		prev.DaemonVersion != next.DaemonVersion {
		return true
	}
	if !slices.Equal(prev.OBSSources, next.OBSSources) {
		return true
	}
	return cabReportMeaningfullyChanged(prev.Report, next.Report)
}

func cabReportMeaningfullyChanged(prev, next *CabReport) bool {
	if prev == nil && next == nil {
		return false
	}
	if (prev == nil) != (next == nil) {
		return true
	}
	if prev.SplitMinutes != next.SplitMinutes ||
		prev.KeepRecording != next.KeepRecording ||
		prev.OBSState != next.OBSState ||
		prev.OBSRunning != next.OBSRunning ||
		prev.OBSDetail != next.OBSDetail ||
		prev.OBSRestartRequired != next.OBSRestartRequired ||
		prev.FFmpegAvailable != next.FFmpegAvailable ||
		prev.WingetAvailable != next.WingetAvailable ||
		prev.EventLog != next.EventLog ||
		!slices.Equal(prev.OBSChanges, next.OBSChanges) {
		return true
	}
	if (prev.Storage == nil) != (next.Storage == nil) {
		return true
	}
	if prev.Storage != nil && next.Storage != nil {
		if prev.Storage.LowSpace != next.Storage.LowSpace ||
			prev.Storage.AutoSavePaused != next.Storage.AutoSavePaused {
			return true
		}
	}
	return false
}

// --- Cloning and eviction helpers ---

func trimExpiredMap[V any](m map[string]V, maxEntries int, now time.Time, expiry func(V) time.Time) {
	if len(m) < maxEntries {
		return
	}
	for k, v := range m {
		if !now.Before(expiry(v)) {
			delete(m, k)
		}
	}
	if len(m) >= maxEntries {
		clear(m)
	}
}

func cloneArcade(a Arcade) Arcade {
	a.AdminSubs = slices.Clone(a.AdminSubs)
	return a
}

func cloneCabReport(r *CabReport) *CabReport {
	if r == nil {
		return nil
	}
	cp := *r
	cp.OBSChanges = slices.Clone(r.OBSChanges)
	if r.Storage != nil {
		st := *r.Storage
		cp.Storage = &st
	}
	return &cp
}

func cloneCab(c Cab) Cab {
	c.OBSSources = slices.Clone(c.OBSSources)
	if c.KeepRecording != nil {
		v := *c.KeepRecording
		c.KeepRecording = &v
	}
	c.Report = cloneCabReport(c.Report)
	return c
}

func cloneCabHeartbeat(hb CabHeartbeat) CabHeartbeat {
	hb.OBSSources = slices.Clone(hb.OBSSources)
	hb.Report = cloneCabReport(hb.Report)
	return hb
}

func cloneArcadeProfile(p ArcadeProfile) ArcadeProfile {
	p.GameTags = maps.Clone(p.GameTags)
	p.GameTagLinkedAt = maps.Clone(p.GameTagLinkedAt)
	return p
}

func cloneArcadeProfiles(list []ArcadeProfile) []ArcadeProfile {
	if list == nil {
		return nil
	}
	out := make([]ArcadeProfile, len(list))
	for i, p := range list {
		out[i] = cloneArcadeProfile(p)
	}
	return out
}

func cloneCabTimeline(tl CabTimeline) CabTimeline {
	if tl.Chunks != nil {
		tl.Chunks = slices.Clone(tl.Chunks)
	}
	if tl.HLSGenerations != nil {
		gens := make([]HLSGeneration, len(tl.HLSGenerations))
		for i, g := range tl.HLSGenerations {
			g.DurationsMs = slices.Clone(g.DurationsMs)
			gens[i] = g
		}
		tl.HLSGenerations = gens
	}
	if tl.Annotations != nil {
		anns := make([]DVRAnnotation, len(tl.Annotations))
		for i, a := range tl.Annotations {
			a.RawTags = slices.Clone(a.RawTags)
			anns[i] = a
		}
		tl.Annotations = anns
	}
	if tl.Songs != nil {
		songs := make([]DVRSongAnnotation, len(tl.Songs))
		for i, s := range tl.Songs {
			s.Players = slices.Clone(s.Players)
			songs[i] = s
		}
		tl.Songs = songs
	}
	return tl
}

func cloneClips(list []Clip) []Clip {
	return slices.Clone(list)
}
