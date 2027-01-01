package cloudserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/demo"
	"github.com/kevinmost/stream-cab/internal/events"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/tunnel"
	"github.com/kevinmost/stream-cab/internal/updater"
	"github.com/kevinmost/stream-cab/internal/webui"
)

const (
	sessionCookieName      = "stream_cab_session"
	oauthStateCookieName   = "stream_cab_oauth"
	defaultReleaseRepo     = "kevinmost/stream-cab"
	defaultTitlePrefix     = "Cab Clip"
	defaultTimezone        = "UTC"
	robotsTxtBody          = "User-agent: *\nAllow: /$\nAllow: /privacy\nAllow: /terms\nAllow: /favicon.svg\nAllow: /.well-known/security.txt\nDisallow: /\n"
	oauthStateTTL          = 10 * time.Minute
	splitCooldown          = 15 * time.Second
	staleUploadRetryAfter  = 15 * time.Minute
	maxClipTitleRunes      = 100
	maxTitleTemplateRunes  = 200
	maxVideoDescBytes      = 5000 // YouTube counts bytes here.
	inviteTTL              = 14 * 24 * time.Hour
	maxTimelineHLSSegments = 24000 // 24 hours of 4-second segments, and some to spare
	timelineCacheTTL       = 2 * time.Second
	inviteCodeAlphabet     = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

	healthzDiskMinFreeBytes      = int64(2 << 30)  // 2 GiB absolute floor
	healthzDiskMinFreePercent    = 15.0            // warn at >= 85% full...
	healthzDiskLargeFreeOverride = int64(10 << 30) // ...unless >= 10 GiB is still free
)

var (
	validCabIDRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}$`)
	validSegmentIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	safeFilenameRe   = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
)

// Config holds runtime configuration for the multi-tenant Stream Cab server.
type Config struct {
	PublicBaseURL string
	SigningSecret []byte
	SessionTTL    time.Duration
	SecureCookies bool
	IdlePollSec   int
	ActivePollSec int
	ActiveWindow  time.Duration
	Logger        *slog.Logger
	ServerVersion string
	ReleaseRepo   string
	CanaryCabID   string
	TunnelRecheck time.Duration // how often a live cab tunnel's token is re-validated
	ContactEmail  string
	CacheDir      string                                    // directory for bounded VPS LRU media cache (empty disables disk caching)
	CacheMaxBytes int64                                     // max bytes for VPS LRU media cache (defaults to DefaultCacheMaxBytes)
	DiskCheckDir  string                                    // directory whose filesystem free space is checked by /healthz
	DiskUsageFn   func(dir string) (media.DiskUsage, error) // defaults to media.DiskUsageOf
	Diagnostics   *Diagnostics                              // the diagnostic log (nil keeps none)
}

type cachedTimeline struct {
	tl        cloudstore.CabTimeline
	found     bool
	expiresAt time.Time
}

type cachedHLSPlaylist struct {
	gen       uint64
	updatedAt time.Time
	mediaSeq  int64
	epoch     int64
	genCount  int
	body      string
	ok        bool
}

type keyedMutexEntry struct {
	mu   sync.Mutex
	refs int
}

// Server is the single multi-tenant control plane & web UI for Stream Cab.
type Server struct {
	store       cloudstore.Store
	google      *auth.GoogleClient
	cfg         Config
	mux         *http.ServeMux
	handler     http.Handler
	stateMACKey []byte
	// playerLogKey scrambles account IDs in logs.
	playerLogKey []byte
	tunnels      *tunnel.Hub
	cache        *TunnelCache

	authLimiter           *ipRateLimiter
	directoryLimiter      *ipRateLimiter
	inviteLimiter         *ipRateLimiter
	badDaemonTokenLimiter *ipRateLimiter
	pairLimiter           *ipRateLimiter
	pairPollLimiter       *ipRateLimiter
	pairings              pairings

	timelineMu    sync.Mutex
	timelineCache map[string]cachedTimeline
	playlistCache map[string]cachedHLSPlaylist
	timelineGen   map[string]uint64
	timelineTTL   time.Duration

	canaryMu            sync.Mutex
	canarySelectedCabID string
	canaryVerified      bool

	autoSaveStampMu   sync.Mutex
	autoSaveStamped   map[string]bool
	autoSaveClaimedMu sync.Mutex
	autoSaveClaimed   map[string]time.Time

	clipLimitMu    sync.Mutex // guards clipLimitLocks
	clipLimitLocks map[string]*keyedMutexEntry
	clipDeletesMu  sync.Mutex
	clipDeletes    map[string][]string // by cab

	logSettingsMu sync.Mutex // held while the log settings change
	logNotesMu    sync.Mutex // guards what was last logged about each cab
	cabStates     map[string]string
	cabSkews      map[string]time.Duration
	skipNotes     map[string]time.Time

	demo atomic.Pointer[demo.Bundle] // nil until the public demo's footage is ready
}

// New constructs a multi-tenant Server.
func New(st cloudstore.Store, g *auth.GoogleClient, cfg Config) *Server {
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 90 * 24 * time.Hour
	}
	if cfg.IdlePollSec <= 0 {
		cfg.IdlePollSec = 15
	}
	if cfg.ActivePollSec <= 0 {
		cfg.ActivePollSec = 2
	}
	if cfg.ActiveWindow <= 0 {
		cfg.ActiveWindow = 5 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if strings.TrimSpace(cfg.ReleaseRepo) == "" {
		cfg.ReleaseRepo = defaultReleaseRepo
	}
	if cfg.TunnelRecheck <= 0 {
		cfg.TunnelRecheck = defaultTunnelRecheck
	}
	if cfg.CacheMaxBytes <= 0 {
		cfg.CacheMaxBytes = DefaultCacheMaxBytes
	}
	if cfg.DiskUsageFn == nil {
		cfg.DiskUsageFn = media.DiskUsageOf
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	cfg.ContactEmail = strings.TrimSpace(cfg.ContactEmail)
	if len(cfg.SigningSecret) == 0 {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			panic("generate signing secret: " + err.Error())
		}
		cfg.SigningSecret = secret
	} else {
		cp := make([]byte, len(cfg.SigningSecret))
		copy(cp, cfg.SigningSecret)
		cfg.SigningSecret = cp
	}

	mac := hmac.New(sha256.New, cfg.SigningSecret)
	_, _ = mac.Write([]byte("oauth-state-cookie-v1"))
	stateKey := mac.Sum(nil)

	var cache *TunnelCache
	if strings.TrimSpace(cfg.CacheDir) != "" {
		var err error
		cache, err = NewTunnelCache(cfg.CacheDir, cfg.CacheMaxBytes, cfg.Logger)
		if err != nil {
			cfg.Logger.Warn("Failed to initialize tunnel disk cache; falling back to direct streaming", "dir", cfg.CacheDir, "err", err)
		}
	}

	s := &Server{
		store:                 st,
		google:                g,
		cfg:                   cfg,
		mux:                   http.NewServeMux(),
		stateMACKey:           stateKey,
		playerLogKey:          newPlayerLogKey(cfg.SigningSecret),
		tunnels:               tunnel.NewHub(tunnel.HubConfig{Logger: cfg.Logger}),
		cache:                 cache,
		authLimiter:           newIPRateLimiter(30, 20),
		directoryLimiter:      newIPRateLimiter(60, 30),
		inviteLimiter:         newIPRateLimiter(20, 10),
		badDaemonTokenLimiter: newIPRateLimiter(30, 15),
		pairLimiter:           newIPRateLimiter(10, 5),
		pairPollLimiter:       newIPRateLimiter(120, 30),
		timelineCache:         make(map[string]cachedTimeline),
		playlistCache:         make(map[string]cachedHLSPlaylist),
		timelineGen:           make(map[string]uint64),
		timelineTTL:           timelineCacheTTL,
		autoSaveStamped:       make(map[string]bool),
		autoSaveClaimed:       make(map[string]time.Time),
		clipLimitLocks:        make(map[string]*keyedMutexEntry),
		clipDeletes:           make(map[string][]string),
		cabStates:             make(map[string]string),
		cabSkews:              make(map[string]time.Duration),
		skipNotes:             make(map[string]time.Time),
	}
	s.registerRoutes()
	csrf := http.NewCrossOriginProtection()
	csrf.AddInsecureBypassPattern("/daemon/")
	s.handler = csrf.Handler(s.mux)
	return s
}

func isDiskHealthy(du media.DiskUsage) bool {
	if du.FreeBytes < healthzDiskMinFreeBytes {
		return false
	}
	if du.TotalBytes > 0 && du.FreeBytes < healthzDiskLargeFreeOverride {
		freePct := (float64(du.FreeBytes) / float64(du.TotalBytes)) * 100
		if freePct < healthzDiskMinFreePercent {
			return false
		}
	}
	return true
}

func (s *Server) diskOK() bool {
	dir := strings.TrimSpace(s.cfg.DiskCheckDir)
	if dir == "" {
		dir = strings.TrimSpace(s.cfg.CacheDir)
	}
	if dir == "" {
		return true
	}
	du, err := s.cfg.DiskUsageFn(dir)
	if err != nil {
		s.cfg.Logger.Warn("Healthz disk space check failed", "dir", dir, "err", err)
		return false
	}
	return isDiskHealthy(du)
}

func (s *Server) lockPlayerClipLimit(cabID, userSub string) func() {
	key := cabID + "\x00" + userSub
	s.clipLimitMu.Lock()
	if s.clipLimitLocks == nil {
		s.clipLimitLocks = make(map[string]*keyedMutexEntry)
	}
	ent := s.clipLimitLocks[key]
	if ent == nil {
		ent = &keyedMutexEntry{}
		s.clipLimitLocks[key] = ent
	}
	ent.refs++
	s.clipLimitMu.Unlock()

	ent.mu.Lock()
	return func() {
		ent.mu.Unlock()
		s.clipLimitMu.Lock()
		ent.refs--
		if ent.refs == 0 {
			delete(s.clipLimitLocks, key)
		}
		s.clipLimitMu.Unlock()
	}
}

func isRequestCanceled(r *http.Request, err error) bool {
	return errors.Is(r.Context().Err(), context.Canceled) || errors.Is(err, context.Canceled)
}

func inviteCodePrefix(kind cloudstore.InviteKind) string {
	switch kind {
	case cloudstore.InviteSuperAdmin:
		return "SA-"
	case cloudstore.InviteArcadeCreate:
		return "AR-"
	case cloudstore.InviteArcadeCoAdmin:
		return "CO-"
	default:
		return "SC-"
	}
}

func generateInviteCode(kind cloudstore.InviteKind) (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	prefix := inviteCodePrefix(kind)
	var out strings.Builder
	out.Grow(len(prefix) + 9)
	out.WriteString(prefix)
	for i := range buf {
		if i == 4 {
			out.WriteByte('-')
		}
		out.WriteByte(inviteCodeAlphabet[int(buf[i])%len(inviteCodeAlphabet)])
	}
	return out.String(), nil
}

func (s *Server) oauthConfigured() bool {
	return clientConfigured(s.google)
}

func clientConfigured(c *auth.GoogleClient) bool {
	return c != nil &&
		strings.TrimSpace(c.ClientID) != "" &&
		strings.TrimSpace(c.ClientSecret) != ""
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.applySecurityHeaders(w)
	s.handler.ServeHTTP(w, r)
}

func (s *Server) applySecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	if s.cfg.SecureCookies {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}

	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self' blob:; connect-src 'self'; worker-src 'self' blob:; object-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'self'"
	w.Header().Set("Content-Security-Policy", csp)
}

func (s *Server) registerRoutes() {
	sub := webui.FS()

	// Page & static asset routes.
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "users.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "admin-home.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "admin-home.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /super-admin", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "super-admin.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /super-admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "super-admin.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /admin/{slug}", func(w http.ResponseWriter, r *http.Request) {
		slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		if s.serveDemoPage(w, r, sub, slug, "admin") {
			return
		}
		arcade, err := s.store.GetArcade(r.Context(), slug)
		if err != nil {
			s.serveNotFound(w, slug)
			return
		}
		s.serveHTMLWithConfig(w, r, sub, "index.html", s.arcadePageConfig(r, arcade, "admin"))
	})
	serveArcadePlayer := func(w http.ResponseWriter, r *http.Request) {
		slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		if s.serveDemoPage(w, r, sub, slug, "player") {
			return
		}
		if cloudstore.IsReservedSlug(slug) {
			s.serveNotFound(w, slug)
			return
		}
		arcade, err := s.store.GetArcade(r.Context(), slug)
		if err != nil {
			s.serveNotFound(w, slug)
			return
		}
		s.serveHTMLWithConfig(w, r, sub, "index.html", s.arcadePageConfig(r, arcade, "player"))
	}
	s.mux.HandleFunc("GET /a/{slug}", serveArcadePlayer)
	s.mux.HandleFunc("GET /a/{slug}/{$}", serveArcadePlayer)
	s.mux.HandleFunc("GET /arcade/{slug}", serveArcadePlayer)
	s.mux.HandleFunc("GET /arcade/{slug}/{$}", serveArcadePlayer)
	s.mux.HandleFunc("GET /privacy", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "privacy.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /terms", func(w http.ResponseWriter, r *http.Request) {
		s.serveHTMLWithConfig(w, r, sub, "terms.html", s.hubPageConfig(r))
	})
	s.mux.HandleFunc("GET /favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		s.serveEmbedded(w, sub, "favicon.svg", "image/svg+xml")
	})
	s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/static/favicon.svg", http.StatusFound)
	})
	s.mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(w, robotsTxtBody)
	})
	s.mux.HandleFunc("GET /.well-known/security.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		var b strings.Builder
		if s.cfg.ContactEmail != "" {
			fmt.Fprintf(&b, "Contact: mailto:%s\n", s.cfg.ContactEmail)
		} else if s.cfg.ReleaseRepo != "" {
			fmt.Fprintf(&b, "Contact: https://github.com/%s/security/advisories/new\n", s.cfg.ReleaseRepo)
		}
		if base := s.requestBaseURL(r); base != "" {
			fmt.Fprintf(&b, "Canonical: %s/.well-known/security.txt\n", base)
		}
		b.WriteString("Preferred-Languages: en\n")
		expires := time.Now().UTC().AddDate(1, 0, 0).Format(time.RFC3339)
		fmt.Fprintf(&b, "Expires: %s\n", expires)
		_, _ = io.WriteString(w, b.String())
	})
	staticHandler := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	s.mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		staticHandler.ServeHTTP(w, r)
	}))
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"version":          s.cfg.ServerVersion,
			"oauth_configured": s.oauthConfigured(),
			"disk_ok":          s.diskOK(),
		})
	})

	// Google OAuth routes (single central client, zero-PII openid sign-in).
	s.registerDemoRoutes()

	s.mux.HandleFunc("GET /auth/google/login", s.handleGoogleLogin)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("POST /auth/logout", s.handleLogout)
	s.mux.HandleFunc("DELETE /api/account", s.handleDeleteAccount)

	// Public unlisted directory route (single slug lookup only; no list-all endpoint).
	s.mux.HandleFunc("GET /api/directory/{slug}", s.handleDirectoryLookup)

	// Platform / Super-Admin APIs.
	s.mux.HandleFunc("GET /api/platform/me", s.handlePlatformMe)
	s.mux.HandleFunc("GET /api/platform/slug-check", s.handlePlatformSlugCheck)
	s.mux.HandleFunc("POST /api/platform/arcades", s.handlePlatformCreateArcade)
	s.mux.HandleFunc("POST /api/platform/invites", s.handlePlatformCreateInvite)
	s.mux.HandleFunc("DELETE /api/platform/invites/{code}", s.handlePlatformDeleteInvite)
	s.mux.HandleFunc("POST /api/platform/redeem-invite", s.handlePlatformRedeemInvite)
	s.mux.HandleFunc("POST /api/platform/redeem-coadmin", s.handlePlatformRedeemCoAdmin)
	s.mux.HandleFunc("DELETE /api/platform/super-admins/{sub}", s.handlePlatformRemoveSuperAdmin)
	s.mux.HandleFunc("DELETE /api/platform/arcades/{slug}", s.handlePlatformDeleteArcade)
	s.mux.HandleFunc("GET /api/platform/logs", s.handlePlatformGetLogs)
	s.mux.HandleFunc("PUT /api/platform/logs", s.handlePlatformUpdateLogs)

	// Arcade Player APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/me", s.handleArcadeMe)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/profile", s.handleUpdateArcadeProfile)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/youtube", s.handleDisconnectArcadeYouTube)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/youtube-defaults", s.handleUpdateYouTubeDefaults)
	s.mux.HandleFunc("POST /api/arcades/{slug}/join", s.handleArcadeJoin)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/timeline", s.handleDVRTimeline)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/waveforms", s.handleDVRWaveforms)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/hls/playlist.m3u8", s.handleDVRHLSPlaylist)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/hls/files/{name}", s.handleDVRHLSFile)
	s.mux.HandleFunc("GET /api/arcades/{slug}/cabs/{cabId}/dvr/chunks/{chunkId}/sprite", s.handleDVRChunkSprite)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/dvr/split", s.handleDVRSplit)
	s.mux.HandleFunc("GET /api/arcades/{slug}/commands/{cmdId}", s.handleGetCommand)
	s.mux.HandleFunc("POST /api/arcades/{slug}/cabs/{cabId}/clips", s.handleCreateClip)
	s.mux.HandleFunc("GET /api/arcades/{slug}/clips/{clipId}/video", s.handleClipVideo)
	s.mux.HandleFunc("GET /api/arcades/{slug}/clips/{clipId}/thumbnail", s.handleClipThumbnail)
	s.mux.HandleFunc("POST /api/arcades/{slug}/clips/{clipId}/upload", s.handleUploadClip)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/clips/{clipId}", s.handleDeleteClip)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/{jobId}/retry", s.handleRetryJob)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/{jobId}/archive", s.handleSetJobArchived)
	s.mux.HandleFunc("POST /api/arcades/{slug}/jobs/archive-all", s.handleArchiveAllJobs)
	s.mux.HandleFunc("POST /api/arcades/{slug}/reports", s.handleCreateReport)

	// Arcade Admin APIs (multi-tenant, strictly scoped by slug).
	s.mux.HandleFunc("GET /api/arcades/{slug}/admin/overview", s.handleAdminOverview)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/settings", s.handleAdminUpdateSettings)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/coadmin-invites", s.handleAdminCreateCoAdminInvite)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/coadmin-invites/{code}", s.handleAdminDeleteCoAdminInvite)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/admins", s.handleAdminAddArcadeAdmin)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/admins/{userSub}", s.handleAdminRemoveArcadeAdmin)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs", s.handleAdminCreateCab)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminUpdateCab)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/test-detection", s.handleAdminTestCabDetection)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/restart", s.handleAdminRestartCab)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}/storage", s.handleAdminUpdateCabStorage)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}/recording", s.handleAdminUpdateCabRecording)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/configure-obs", s.handleAdminConfigureOBS)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/obs/launch", s.handleAdminLaunchOBS)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/obs/restart", s.handleAdminRestartOBS)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/install-ffmpeg", s.handleAdminInstallFFmpeg)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/pair", s.handleAdminPairCab)
	s.mux.HandleFunc("GET /api/arcades/{slug}/admin/cabs/{cabId}/logs", s.handleAdminCabLogs)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/cabs/{cabId}/log-upload", s.handleAdminUpdateCabLogUpload)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/send-logs", s.handleAdminSendCabLogs)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/game-tags", s.handleAdminSetGameTag)
	s.mux.HandleFunc("PUT /api/arcades/{slug}/admin/players/{userSub}", s.handleAdminUpdatePlayer)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/players/{userSub}", s.handleAdminRemovePlayer)
	s.mux.HandleFunc("POST /api/arcades/{slug}/admin/cabs/{cabId}/rotate-token", s.handleAdminRotateToken)
	s.mux.HandleFunc("DELETE /api/arcades/{slug}/admin/cabs/{cabId}", s.handleAdminDeleteCab)

	// Outbound Cab Daemon APIs (authenticated via per-cab Bearer token). A PC gets its
	// token by pairing, which gives out nothing until an admin enters its code.
	s.mux.HandleFunc("POST /daemon/v1/pair/start", s.handleDaemonPairStart)
	s.mux.HandleFunc("POST /daemon/v1/pair/finish", s.handleDaemonPairFinish)
	s.mux.HandleFunc("GET /install-daemon.exe", s.handleDaemonInstaller)
	s.mux.HandleFunc("POST /daemon/v1/heartbeat", s.handleDaemonHeartbeat)
	s.mux.HandleFunc("GET "+tunnel.Path, s.handleDaemonTunnel)
	s.mux.HandleFunc("POST /daemon/v1/dvr/timeline", s.handleDaemonUploadDVRTimeline)
	s.mux.HandleFunc("POST /daemon/v1/events", s.handleDaemonEvents)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}/result", s.handleDaemonCommandResult)
	s.mux.HandleFunc("POST /daemon/v1/commands/{cmdId}", s.handleDaemonCommandResult)
	s.mux.HandleFunc("POST /daemon/v1/clips/reconcile", s.handleDaemonReconcileClips)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/claim", s.handleDaemonClaimClip)
	s.mux.HandleFunc("POST /daemon/v1/clips/{clipId}/progress", s.handleDaemonClipProgress)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/claim", s.handleDaemonClaimJob)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/progress", s.handleDaemonJobProgress)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/complete", s.handleDaemonJobComplete)
	s.mux.HandleFunc("POST /daemon/v1/jobs/{jobId}/fail", s.handleDaemonJobFail)
}

func (s *Server) requestBaseURL(r *http.Request) string {
	if s.cfg.PublicBaseURL != "" {
		return s.cfg.PublicBaseURL
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	if r.Host != "" {
		return scheme + "://" + r.Host
	}
	return ""
}

func (s *Server) hubPageConfig(r *http.Request) map[string]any {
	base := s.requestBaseURL(r)
	host := r.Host
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		host = u.Host
	}
	return map[string]any{
		"host":           host,
		"base_url":       base,
		"version":        s.cfg.ServerVersion,
		"github_repo":    s.cfg.ReleaseRepo,
		"contact_email":  s.cfg.ContactEmail,
		"demo_available": s.demo.Load() != nil,
	}
}

func (s *Server) arcadePageConfig(r *http.Request, a cloudstore.Arcade, mode string) map[string]any {
	return map[string]any{
		"slug":        a.Slug,
		"name":        a.Name,
		"mode":        mode,
		"base_url":    s.requestBaseURL(r),
		"version":     s.cfg.ServerVersion,
		"github_repo": s.cfg.ReleaseRepo,
	}
}

func (s *Server) serveEmbedded(w http.ResponseWriter, fsys fs.FS, name, ct string) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(raw)
}

func (s *Server) serveHTMLWithConfig(w http.ResponseWriter, _ *http.Request, fsys fs.FS, name string, cfg any) {
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	injected := injectPageConfig(raw, cfg)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(injected)
}

func injectPageConfig(raw []byte, cfg any) []byte {
	data, err := json.Marshal(cfg)
	if err != nil {
		return raw
	}
	snippet := []byte(`<script id="stream-cab-config" type="application/json">` + string(data) + `</script>`)
	lower := bytes.ToLower(raw)
	if idx := bytes.Index(lower, []byte("</head>")); idx >= 0 {
		out := make([]byte, 0, len(raw)+len(snippet)+1)
		out = append(out, raw[:idx]...)
		out = append(out, snippet...)
		out = append(out, '\n')
		out = append(out, raw[idx:]...)
		return out
	}
	return append(snippet, raw...)
}

func (s *Server) serveNotFound(w http.ResponseWriter, slug string) {
	safeSlug := html.EscapeString(slug)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en" class="dark">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <meta name="theme-color" content="#0c0d10" />
    <link rel="icon" type="image/svg+xml" href="/static/favicon.svg" />
    <link rel="stylesheet" href="/static/notfound.css" />
    <title>Arcade not found · Stream Cab</title>
  </head>
  <body>
    <main class="card">
      <h1>Arcade not found</h1>
      <p>No arcade is registered at <code>/a/%s</code>. Check the link with your arcade's organizer.</p>
      <a class="btn" href="/">Find your arcade</a>
    </main>
  </body>
</html>`, safeSlug)
}

// --- Auth & membership helpers ---

func (s *Server) superAdminSubs(ctx context.Context) []string {
	subs, err := s.store.ListSuperAdminSubs(ctx)
	if err != nil {
		s.cfg.Logger.Warn("ListSuperAdminSubs failed", "err", err)
		return nil
	}
	return subs
}

func (s *Server) isSuperAdmin(ctx context.Context, sub string) bool {
	target := strings.TrimSpace(sub)
	if target == "" {
		return false
	}
	return slices.ContainsFunc(s.superAdminSubs(ctx), func(id string) bool {
		return strings.TrimSpace(id) == target
	})
}

func (s *Server) isArcadeOwner(ctx context.Context, a cloudstore.Arcade, sub string) bool {
	return a.IsOwner(sub, s.superAdminSubs(ctx))
}

func (s *Server) isArcadeAdmin(ctx context.Context, a cloudstore.Arcade, sub string) bool {
	return a.CanAdmin(sub, s.superAdminSubs(ctx))
}

// EnsureBootstrapSuperAdminInvite ensures an active one-time super_admin bootstrap invite code exists
// and logs it whenever no super-admin is configured in the store.
func (s *Server) EnsureBootstrapSuperAdminInvite(ctx context.Context) (string, bool, error) {
	return s.ensureBootstrapSuperAdminInvite(ctx, true)
}

func (s *Server) ensureBootstrapSuperAdminInvite(ctx context.Context, logIfExisting bool) (string, bool, error) {
	subs, err := s.store.ListSuperAdminSubs(ctx)
	if err != nil {
		return "", false, fmt.Errorf("list super-admins: %w", err)
	}
	if len(subs) > 0 {
		return "", false, nil
	}

	now := time.Now().UTC()
	existing, err := s.store.ListInviteCodes(ctx, cloudstore.InviteSuperAdmin, "")
	if err != nil {
		return "", false, fmt.Errorf("list super-admin invites: %w", err)
	}
	for _, inv := range existing {
		if strings.TrimSpace(inv.RedeemedBySub) == "" && (inv.ExpiresAt.IsZero() || inv.ExpiresAt.After(now)) {
			if logIfExisting {
				s.logBootstrapInvite(inv)
			}
			return inv.Code, false, nil
		}
	}

	inv, err := s.createUniqueInvite(ctx, cloudstore.InviteCode{
		Kind:         cloudstore.InviteSuperAdmin,
		Label:        "Initial bootstrap super-admin",
		CreatedBySub: "system",
	})
	if err != nil {
		return "", false, fmt.Errorf("create bootstrap super-admin invite: %w", err)
	}
	s.logBootstrapInvite(inv)
	return inv.Code, true, nil
}

func (s *Server) logBootstrapInvite(inv cloudstore.InviteCode) {
	adminURL := "/super-admin"
	if s.cfg.PublicBaseURL != "" {
		adminURL = s.cfg.PublicBaseURL + "/super-admin"
	}
	args := []any{
		"bootstrap_invite_code", inv.Code,
		"admin_url", adminURL,
	}
	if !inv.ExpiresAt.IsZero() {
		args = append(args, "expires_at", inv.ExpiresAt.UTC().Format(time.RFC3339))
	}
	s.cfg.Logger.Warn("NO SUPER-ADMIN CONFIGURED — sign in at /super-admin and redeem this one-time bootstrap invite code", args...)
}

var fullAccess = cloudstore.PlayerAccess{
	Status:        cloudstore.AccessApproved,
	AutoSave:      true,
	LiveView:      true,
	LiveViewLevel: cloudstore.LiveViewFull,
}

// playerAccess returns what sub may do in the arcade. Admins always have everything.
func (s *Server) playerAccess(ctx context.Context, arcade cloudstore.Arcade, sub string) cloudstore.PlayerAccess {
	if s.isArcadeAdmin(ctx, arcade, sub) {
		return fullAccess
	}
	p, err := s.store.GetArcadeProfile(ctx, arcade.Slug, sub)
	if err != nil {
		if !errors.Is(err, cloudstore.ErrNotFound) {
			s.cfg.Logger.Warn("GetArcadeProfile failed during access check", "arcade", arcade.Slug, "err", err)
		}
		return cloudstore.PlayerAccess{}
	}
	return p.Access
}

func isValidSegmentID(id string) bool {
	return validSegmentIDRe.MatchString(id)
}

func isValidSpriteFilename(name string) bool {
	if name == "" {
		return true
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	base, ok := strings.CutSuffix(strings.ToLower(name), ".jpg")
	return ok && isValidSegmentID(base)
}

func slugifyFilename(title string) string {
	s := strings.TrimSpace(title)
	s = safeFilenameRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 80 {
		s = strings.Trim(s[:80], "-_")
	}
	if s == "" {
		return "stream-cab-clip"
	}
	return s
}

// --- Release tag pinning & canary rollout ---

func (s *Server) desiredDaemonVersion() string {
	if updater.IsValidTag(s.cfg.ServerVersion) {
		return s.cfg.ServerVersion
	}
	return ""
}

// desiredDaemonVersionForCab returns the server's release tag for the canary cab first,
// holding other cabs on their current version until one cab checks in healthy on the target tag.
func (s *Server) desiredDaemonVersionForCab(cabID, reportedVersion string) string {
	target := s.desiredDaemonVersion()
	if target == "" {
		return ""
	}
	s.canaryMu.Lock()
	defer s.canaryMu.Unlock()

	if reportedVersion == target {
		if !s.canaryVerified {
			s.canaryVerified = true
			s.cfg.Logger.Info("Canary cab verified on target daemon version; opening rollout to all cabs",
				"cab_id", cabID, "target_version", target)
		}
		return target
	}
	if s.canaryVerified {
		return target
	}
	if canary := strings.TrimSpace(s.cfg.CanaryCabID); canary != "" {
		if cabID == canary {
			return target
		}
		return ""
	}
	if s.canarySelectedCabID == "" {
		s.canarySelectedCabID = cabID
		s.cfg.Logger.Info("Selected canary cab for daemon rollout",
			"cab_id", cabID, "target_version", target)
		return target
	}
	if cabID == s.canarySelectedCabID {
		return target
	}
	return ""
}

// --- Google OAuth (single central client, openid-only sign-in) ---

type oauthStatePayload struct {
	Nonce        string `json:"nonce"`
	PKCEVerifier string `json:"pkce_verifier"`
	ReturnTo     string `json:"return_to"`
	ScopeMode    string `json:"scope_mode"` // "signin" or "youtube"
	LinkUserSub  string `json:"link_user_sub,omitempty"`
	ArcadeSlug   string `json:"arcade_slug,omitempty"`
	ExpiresAt    int64  `json:"exp"`
}

func (s *Server) encodeOAuthState(p oauthStatePayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.stateMACKey)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func (s *Server) decodeOAuthState(token string) (oauthStatePayload, error) {
	encoded, sigB64, ok := strings.Cut(token, ".")
	if !ok || encoded == "" || sigB64 == "" {
		return oauthStatePayload{}, errors.New("malformed oauth state")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state signature encoding")
	}
	mac := hmac.New(sha256.New, s.stateMACKey)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return oauthStatePayload{}, errors.New("invalid oauth state signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state payload encoding")
	}
	var p oauthStatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return oauthStatePayload{}, errors.New("invalid oauth state payload json")
	}
	if time.Now().UTC().Unix() > p.ExpiresAt {
		return oauthStatePayload{}, errors.New("oauth state expired")
	}
	return p, nil
}

func validateReturnTo(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return "/"
	}
	if strings.ContainsAny(s, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(u.Path, "/") {
		return "/"
	}
	return u.RequestURI()
}

func (s *Server) redirectAuthError(w http.ResponseWriter, r *http.Request, returnTo, code string) {
	target := validateReturnTo(returnTo)
	u, err := url.Parse(target)
	if err != nil {
		http.Redirect(w, r, "/?auth_error="+url.QueryEscape(code), http.StatusFound)
		return
	}
	q := u.Query()
	q.Set("auth_error", code)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.RequestURI(), http.StatusFound)
}

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.authLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many sign-in requests. Please wait a minute and try again."})
		return
	}
	q := r.URL.Query()
	returnTo := validateReturnTo(q.Get("return_to"))
	scopeMode := strings.ToLower(strings.TrimSpace(q.Get("scope")))
	if scopeMode == "" {
		scopeMode = "signin"
	}
	if scopeMode != "signin" && scopeMode != "youtube" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid scope parameter (expected signin or youtube)."})
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured yet. Set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET.",
		})
		return
	}

	var (
		linkUserSub string
		arcadeSlug  string
	)
	scopes := auth.ScopeSignIn
	forceConsent := false
	if scopeMode == "youtube" {
		u, authed := s.currentUser(r)
		if !authed {
			s.redirectAuthError(w, r, returnTo, "signin_required")
			return
		}
		arcadeSlug = strings.ToLower(strings.TrimSpace(q.Get("arcade")))
		if arcadeSlug == "" {
			if uParsed, parseErr := url.Parse(returnTo); parseErr == nil {
				parts := strings.Split(strings.Trim(uParsed.Path, "/"), "/")
				if len(parts) >= 2 && (parts[0] == "a" || parts[0] == "arcade" || parts[0] == "admin") {
					if cand := strings.ToLower(strings.TrimSpace(parts[1])); cand != "" && !cloudstore.IsReservedSlug(cand) {
						arcadeSlug = cand
					}
				} else if len(parts) >= 1 {
					if cand := strings.ToLower(strings.TrimSpace(parts[0])); cand != "" && !cloudstore.IsReservedSlug(cand) {
						arcadeSlug = cand
					}
				}
			}
		}
		if arcadeSlug == "" || cloudstore.IsReservedSlug(arcadeSlug) {
			s.redirectAuthError(w, r, returnTo, "invalid_arcade")
			return
		}
		if _, err := s.store.GetArcade(r.Context(), arcadeSlug); err != nil {
			if errors.Is(err, cloudstore.ErrNotFound) {
				s.redirectAuthError(w, r, returnTo, "invalid_arcade")
				return
			}
			s.cfg.Logger.Error("GetArcade failed during YouTube OAuth start", "slug", arcadeSlug, "err", err)
			s.redirectAuthError(w, r, returnTo, "store_failed")
			return
		}
		linkUserSub = u.GoogleSub
		scopes = auth.ScopeYouTubeUploadOnly
		forceConsent = true
	}

	nonce, err := crypto.RandomToken(24)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth state nonce", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}
	verifier, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate OAuth PKCE verifier", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}

	cookieVal, err := s.encodeOAuthState(oauthStatePayload{
		Nonce:        nonce,
		PKCEVerifier: verifier,
		ReturnTo:     returnTo,
		ScopeMode:    scopeMode,
		LinkUserSub:  linkUserSub,
		ArcadeSlug:   arcadeSlug,
		ExpiresAt:    time.Now().UTC().Add(oauthStateTTL).Unix(),
	})
	if err != nil {
		s.cfg.Logger.Error("Failed to encode OAuth state cookie", "err", err)
		http.Error(w, "failed to start login", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    cookieVal,
		Path:     "/auth/google/callback",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oauthStateTTL.Seconds()),
	})

	http.Redirect(w, r, s.google.AuthCodeURLWithScopes(nonce, verifier, scopes, forceConsent), http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	var (
		saved    oauthStatePayload
		hasState bool
	)
	if cookie, err := r.Cookie(oauthStateCookieName); err == nil {
		http.SetCookie(w, &http.Cookie{
			Name:     oauthStateCookieName,
			Value:    "",
			Path:     "/auth/google/callback",
			HttpOnly: true,
			Secure:   s.cfg.SecureCookies,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
		if decoded, decErr := s.decodeOAuthState(cookie.Value); decErr == nil {
			saved = decoded
			hasState = true
		}
	}
	returnTo := validateReturnTo(saved.ReturnTo)

	if errParam := r.URL.Query().Get("error"); errParam != "" {
		s.cfg.Logger.Warn("OAuth callback returned error", "oauth_error", errParam)
		s.redirectAuthError(w, r, returnTo, errParam)
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		s.cfg.Logger.Warn("OAuth callback missing code or state")
		s.redirectAuthError(w, r, returnTo, "missing_code")
		return
	}
	if !hasState {
		s.cfg.Logger.Warn("OAuth callback missing, invalid, or expired state cookie")
		s.redirectAuthError(w, r, returnTo, "expired_state")
		return
	}
	if saved.Nonce == "" || subtle.ConstantTimeCompare([]byte(saved.Nonce), []byte(state)) != 1 || saved.PKCEVerifier == "" {
		s.cfg.Logger.Warn("OAuth callback state mismatch")
		s.redirectAuthError(w, r, returnTo, "invalid_state")
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Google OAuth credentials are not configured.",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	tokens, err := s.google.Exchange(ctx, code, saved.PKCEVerifier)
	if err != nil {
		s.cfg.Logger.Warn("OAuth token exchange failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "exchange_failed")
		return
	}

	if saved.ScopeMode == "youtube" {
		if saved.LinkUserSub == "" || saved.ArcadeSlug == "" {
			s.redirectAuthError(w, r, returnTo, "invalid_state")
			return
		}
		u, authed := s.currentUser(r)
		if !authed || u.GoogleSub != saved.LinkUserSub {
			s.redirectAuthError(w, r, returnTo, "session_mismatch")
			return
		}
		expiry := time.Now().UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
		if err := s.store.UpdateArcadeProfileYouTubeTokens(ctx, saved.ArcadeSlug, saved.LinkUserSub, tokens.AccessToken, tokens.RefreshToken, expiry); err != nil {
			s.cfg.Logger.Error("Failed to persist per-arcade YouTube OAuth token", "arcade", saved.ArcadeSlug, "err", err)
			s.redirectAuthError(w, r, returnTo, "store_failed")
			return
		}
		http.Redirect(w, r, returnTo, http.StatusFound)
		return
	}

	info, err := s.google.FetchUserInfo(ctx, tokens.AccessToken)
	if err != nil {
		s.cfg.Logger.Warn("OAuth userinfo failed", "err", err)
		s.redirectAuthError(w, r, returnTo, "userinfo_failed")
		return
	}

	if err := s.store.UpsertUser(ctx, cloudstore.User{
		GoogleSub: info.Sub,
	}); err != nil {
		s.cfg.Logger.Error("Failed to upsert user", "err", err)
		s.redirectAuthError(w, r, returnTo, "store_failed")
		return
	}

	rawSession, err := s.store.CreateSession(ctx, info.Sub, s.cfg.SessionTTL)
	if err != nil {
		s.cfg.Logger.Error("Failed to create session", "err", err)
		s.redirectAuthError(w, r, returnTo, "session_failed")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawSession,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
	http.Redirect(w, r, returnTo, http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if delErr := s.store.DeleteSession(r.Context(), c.Value); delErr != nil {
			s.cfg.Logger.Warn("DeleteSession failed", "err", delErr)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) currentUser(r *http.Request) (cloudstore.User, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return cloudstore.User{}, false
	}
	u, err := s.store.GetUserBySession(r.Context(), c.Value, s.cfg.SessionTTL)
	if err != nil {
		return cloudstore.User{}, false
	}
	return u, true
}

// --- Arcade Player APIs ---

var (
	handleAdjectives = []string{
		"Cosmic", "Neon", "Turbo", "Hyper", "Pixel", "Retro", "Sonic", "Amber",
		"Velvet", "Crimson", "Golden", "Silver", "Cobalt", "Stellar", "Rapid", "Lucky",
	}
	handleNouns = []string{
		"Step", "Arrow", "Beat", "Pulse", "Arcade", "Combo", "Groove", "Rhythm",
		"Dash", "Spark", "Drift", "Flash", "Tempo", "Sync", "Chord", "Wave",
	}
)

func generateRandomDisplayName() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	adj := handleAdjectives[int(b[0])%len(handleAdjectives)]
	noun := handleNouns[int(b[1])%len(handleNouns)]
	num := 10 + (int(b[2]) % 90)
	return fmt.Sprintf("%s%s-%d", adj, noun, num)
}

func validateDisplayName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := len([]rune(name))
	if n < 1 || n > 40 {
		return "", errors.New("Display name must be between 1 and 40 characters.")
	}
	return name, nil
}

func (s *Server) resolveArcadeDisplayName(ctx context.Context, arcadeSlug, userSub string, autoCreate bool) string {
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	sub := strings.TrimSpace(userSub)
	if slug == "" || sub == "" {
		return ""
	}
	if p, err := s.store.GetArcadeProfile(ctx, slug, sub); err == nil && strings.TrimSpace(p.DisplayName) != "" {
		return strings.TrimSpace(p.DisplayName)
	}
	if autoCreate {
		dn := generateRandomDisplayName()
		if err := s.store.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
			ArcadeSlug:  slug,
			UserSub:     sub,
			DisplayName: dn,
		}); err != nil {
			s.cfg.Logger.Warn("Failed to persist auto-generated arcade display name", "arcade", slug, "err", err)
		}
		return dn
	}
	return ""
}

func (s *Server) setArcadeDisplayName(ctx context.Context, arcadeSlug, userSub, rawName string) (cloudstore.ArcadeProfile, error) {
	name, err := validateDisplayName(rawName)
	if err != nil {
		return cloudstore.ArcadeProfile{}, err
	}
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	sub := strings.TrimSpace(userSub)
	profile := cloudstore.ArcadeProfile{
		ArcadeSlug:  slug,
		UserSub:     sub,
		DisplayName: name,
	}
	if err := s.store.UpsertArcadeProfile(ctx, profile); err != nil {
		return cloudstore.ArcadeProfile{}, err
	}
	return profile, nil
}

const (
	playTimelineWindow   = 6 * time.Hour
	playTimelineMergeGap = 5 * time.Second
)

type playTimelineSpanView struct {
	Side      int       `json:"side"` // 1 or 2
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	Label     string    `json:"label,omitempty"`
	Mapped    bool      `json:"mapped,omitempty"`
	IsMe      bool      `json:"is_me,omitempty"`
	BasicMode bool      `json:"basic_mode,omitempty"`
}

type playTimelineView struct {
	WindowStart time.Time              `json:"window_start"`
	WindowEnd   time.Time              `json:"window_end"`
	Anonymized  bool                   `json:"anonymized"`
	Spans       []playTimelineSpanView `json:"spans"`
}

type cabView struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	GameType          string            `json:"game_type,omitempty"`
	OBSCaptureSource  string            `json:"obs_capture_source,omitempty"`
	OBSSources        []string          `json:"obs_sources,omitempty"`
	AutoSaveDisabled  bool              `json:"auto_save_disabled,omitempty"`
	LowBitratePreview bool              `json:"low_bitrate_preview,omitempty"`
	Online            bool              `json:"online"`
	OBSConnected      bool              `json:"obs_connected"`
	RecordingActive   bool              `json:"recording_active"`
	SplitSupported    bool              `json:"split_supported"`
	RecordingError    string            `json:"recording_error,omitempty"`
	DVRChunkCount     int               `json:"dvr_chunk_count"`
	DVRRetentionHours int               `json:"dvr_retention_hours"`
	DVRSpanSec        float64           `json:"dvr_span_sec"`
	LastSeenAt        time.Time         `json:"last_seen_at"`
	PlayTimeline      *playTimelineView `json:"play_timeline,omitempty"`
	cabLimitsView
}

type dvrAnnotationPlayerView struct {
	Label  string `json:"label"`
	RawTag string `json:"raw_tag"`
	Mapped bool   `json:"mapped"`
	IsMe   bool   `json:"is_me"`
}

type dvrAnnotationView struct {
	StartTime time.Time                 `json:"start_time"`
	EndTime   time.Time                 `json:"end_time"`
	Side      int                       `json:"side,omitempty"`
	Players   []dvrAnnotationPlayerView `json:"players"`
	// BasicMode spans have no Side or Players.
	BasicMode bool `json:"basic_mode,omitempty"`
}

type dvrSongPlayerView struct {
	Label  string `json:"label"`
	RawTag string `json:"raw_tag,omitempty"`
	Side   int    `json:"side,omitempty"`
	Chart  string `json:"chart,omitempty"`
	Score  int    `json:"score,omitempty"`
	Result string `json:"result,omitempty"`
	Plate  string `json:"plate,omitempty"`
	Mapped bool   `json:"mapped"`
	IsMe   bool   `json:"is_me"`
}

type dvrSongView struct {
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	// ResultAt is a moment when the song's results are on screen. Absent if they never were.
	ResultAt time.Time           `json:"result_at,omitzero"`
	Outcome  string              `json:"outcome,omitempty"`
	Title    string              `json:"title"`
	Players  []dvrSongPlayerView `json:"players"`
}

type dvrChunkView struct {
	cloudstore.DVRChunkMeta
	SpriteURL string `json:"sprite_url,omitempty"`
}

type clipView struct {
	cloudstore.Clip
	VideoURL     string `json:"video_url,omitempty"`
	DownloadURL  string `json:"download_url,omitempty"`
	ThumbnailURL string `json:"thumbnail_url,omitempty"`
}

type commandView struct {
	ID           string                   `json:"id"`
	ArcadeSlug   string                   `json:"arcade_slug"`
	CabID        string                   `json:"cab_id"`
	Type         string                   `json:"type"`
	Status       cloudstore.CommandStatus `json:"status"`
	StatusDetail string                   `json:"status_detail,omitempty"`
	ErrorMessage string                   `json:"error_message,omitempty"`
	ResultJSON   string                   `json:"result_json,omitempty"`
	CreatedAt    time.Time                `json:"created_at"`
	UpdatedAt    time.Time                `json:"updated_at"`
	ExpiresAt    time.Time                `json:"expires_at"`
}

func toCommandView(c cloudstore.Command) commandView {
	return commandView{
		ID:           c.ID,
		ArcadeSlug:   c.ArcadeSlug,
		CabID:        c.CabID,
		Type:         c.Type,
		Status:       c.Status,
		StatusDetail: c.StatusDetail,
		ErrorMessage: c.ErrorMessage,
		ResultJSON:   c.ResultJSON,
		CreatedAt:    c.CreatedAt,
		UpdatedAt:    c.UpdatedAt,
		ExpiresAt:    c.ExpiresAt,
	}
}

func toCabView(c cloudstore.Cab, now time.Time) cabView {
	return cabView{
		ID:                c.ID,
		Name:              c.Name,
		GameType:          c.GameType,
		OBSCaptureSource:  c.OBSCaptureSource,
		OBSSources:        c.OBSSources,
		AutoSaveDisabled:  c.AutoSaveDisabled,
		LowBitratePreview: c.LowBitratePreview,
		Online:            c.Online(now),
		OBSConnected:      c.OBSConnected,
		RecordingActive:   c.RecordingActive,
		SplitSupported:    c.SplitSupported,
		RecordingError:    c.RecordingError,
		DVRChunkCount:     c.DVRChunkCount,
		DVRRetentionHours: c.DVRRetentionHours,
		DVRSpanSec:        c.DVRSpanSec,
		LastSeenAt:        c.LastSeenAt,
		cabLimitsView:     toCabLimitsView(c, now),
	}
}

func (s *Server) loadArcade(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, bool) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if cloudstore.IsReservedSlug(slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return cloudstore.Arcade{}, false
	}
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return cloudstore.Arcade{}, false
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return cloudstore.Arcade{}, false
		}
		s.cfg.Logger.Error("GetArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
		return cloudstore.Arcade{}, false
	}
	s.cfg.Diagnostics.knowArcade(arcade.Slug)
	return arcade, true
}

func youtubeStatusFromProfile(p cloudstore.ArcadeProfile, now time.Time) (connected bool, needsReconnect bool) {
	if p.YouTubeRefreshToken != "" {
		return true, false
	}
	if p.YouTubeAccessToken != "" && now.Before(p.YouTubeTokenExpiry) {
		return true, false
	}
	if p.YouTubeAccessToken != "" {
		return false, true
	}
	return false, false
}

func (s *Server) youtubeTokenStatus(ctx context.Context, arcadeSlug, googleSub string, now time.Time) (connected bool, needsReconnect bool) {
	p, err := s.store.GetArcadeProfile(ctx, arcadeSlug, googleSub)
	if err != nil {
		return false, false
	}
	return youtubeStatusFromProfile(p, now)
}

func (s *Server) handleArcadeMe(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	arcadeInfo := map[string]any{
		"slug":         arcade.Slug,
		"name":         arcade.Name,
		"timezone":     arcade.Timezone,
		"title_prefix": arcade.TitlePrefix,
	}
	oauthReady := s.oauthConfigured()

	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": oauthReady,
			"arcade":           arcadeInfo,
		})
		return
	}

	now := time.Now().UTC()
	isArcadeAdmin := s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub)
	var ytConnected, needsReconnect bool
	profile, profErr := s.store.GetArcadeProfile(r.Context(), arcade.Slug, u.GoogleSub)
	if profErr == nil {
		ytConnected, needsReconnect = youtubeStatusFromProfile(profile, now)
	} else if !errors.Is(profErr, cloudstore.ErrNotFound) {
		s.cfg.Logger.Warn("GetArcadeProfile failed in handleArcadeMe", "arcade", arcade.Slug, "err", profErr)
	}
	displayName := strings.TrimSpace(profile.DisplayName)
	if isArcadeAdmin && displayName == "" {
		displayName = s.resolveArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, true)
	}

	access := profile.Access
	if isArcadeAdmin {
		access = fullAccess
	}

	cabViews := []cabView{}
	clips := []clipView{}
	userJobs := []cloudstore.Job{}
	var arcadeProfiles []cloudstore.ArcadeProfile
	loadedProfiles := false
	loadProfilesOnce := func() []cloudstore.ArcadeProfile {
		if loadedProfiles {
			return arcadeProfiles
		}
		loadedProfiles = true
		if profiles, err := s.store.ListArcadeProfiles(r.Context(), arcade.Slug); err != nil {
			s.cfg.Logger.Warn("ListArcadeProfiles failed in handleArcadeMe", "arcade", arcade.Slug, "err", err)
		} else {
			arcadeProfiles = profiles
		}
		return arcadeProfiles
	}
	level := access.EffectiveLiveViewLevel()
	if isArcadeAdmin || access.Status == cloudstore.AccessApproved {
		cabs, err := s.store.ListCabsByArcade(r.Context(), arcade.Slug)
		if err != nil {
			if isRequestCanceled(r, err) {
				return
			}
			s.cfg.Logger.Error("ListCabsByArcade failed", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
			return
		}
		needProfilesForTimeline := (level == cloudstore.LiveViewNames || level == cloudstore.LiveViewFull) &&
			slices.ContainsFunc(cabs, func(c cloudstore.Cab) bool { return strings.TrimSpace(c.GameType) != "" })
		if needProfilesForTimeline {
			loadProfilesOnce()
		}
		cabViews = make([]cabView, 0, len(cabs))
		for _, c := range cabs {
			cv := toCabView(c, now)
			if access.CanViewPlayTimeline() && strings.TrimSpace(c.GameType) != "" {
				tl, tlErr := s.getCabTimelineCached(r.Context(), c.ID)
				if tlErr != nil && !errors.Is(tlErr, cloudstore.ErrNotFound) && !isRequestCanceled(r, tlErr) {
					s.cfg.Logger.Warn("getCabTimelineCached failed for play_timeline", "arcade", arcade.Slug, "cab_id", c.ID, "err", tlErr)
				}
				cv.PlayTimeline = buildPlayTimeline(level, c, tl, arcadeProfiles, u.GoogleSub, now)
			}
			cabViews = append(cabViews, cv)
		}

		rawClips, err := s.store.ListClipsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, allClipsLimit)
		if err != nil {
			if isRequestCanceled(r, err) {
				return
			}
			s.cfg.Logger.Error("ListClipsByUserAndArcade failed", "arcade", arcade.Slug, "err", err)
			rawClips = nil
		}
		clips = make([]clipView, 0, len(rawClips))
		for _, cl := range rawClips {
			if !cl.ExpiresAt.After(now) {
				continue
			}
			cv := clipView{Clip: cl}
			base := fmt.Sprintf("/api/arcades/%s/clips/%s", url.PathEscape(arcade.Slug), url.PathEscape(cl.ID))
			switch {
			case cl.Status == cloudstore.ClipStatusReady:
				cv.VideoURL = base + "/video"
				cv.DownloadURL = base + "/video?download=1"
				cv.ThumbnailURL = base + "/thumbnail"
			case cl.AutoSaved && (cl.Status == cloudstore.ClipStatusQueued || cl.Status == cloudstore.ClipStatusExtracting || cl.Status == cloudstore.ClipStatusUploading):
				cv.ThumbnailURL = base + "/thumbnail?preview=1"
			}
			clips = append(clips, cv)
		}

		jobs, err := s.store.ListJobsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 100)
		if err != nil {
			if isRequestCanceled(r, err) {
				return
			}
			s.cfg.Logger.Error("ListJobsByUserAndArcade failed", "arcade", arcade.Slug, "err", err)
			jobs = nil
		}
		if jobs != nil {
			userJobs = make([]cloudstore.Job, 0, len(jobs))
			for _, j := range jobs {
				if j.IsExpired(now) {
					continue
				}
				userJobs = append(userJobs, j)
			}
		}
	}

	body := map[string]any{
		"authenticated":    true,
		"oauth_configured": oauthReady,
		"arcade":           arcadeInfo,
		"supported_games":  gamedetect.SupportedGames(),
		"user": map[string]any{
			"sub":               u.GoogleSub,
			"display_name":      displayName,
			"is_arcade_admin":   isArcadeAdmin,
			"access":            toAccessView(access),
			"youtube_connected": ytConnected,
			"needs_reconnect":   needsReconnect,
			"youtube_defaults":  profile.YouTubeDefaults.OrStandard(),
			"game_tags":         profile.GameTags,
		},
		"cabs":  cabViews,
		"clips": clips,
		"jobs":  userJobs,
	}
	if isArcadeAdmin {
		// The rest of the page still works without the requests.
		profiles := loadProfilesOnce()
		if profiles != nil {
			body["access_requests"] = slices.DeleteFunc(s.adminPlayers(r.Context(), arcade, profiles), func(p adminPlayerView) bool {
				return p.Status != string(cloudstore.AccessPending)
			})
		}
	}
	writeJSON(w, http.StatusOK, body)
}

type cabAuthResult struct {
	arcade     cloudstore.Arcade
	user       cloudstore.User
	cab        cloudstore.Cab
	statusCode int
	errMsg     string
	canceled   bool
}

// authorizeLiveView guards everything that shows or uses a cab's recording.
func (s *Server) authorizeLiveView(r *http.Request) cabAuthResult {
	u, ok := s.currentUser(r)
	if !ok {
		return cabAuthResult{statusCode: http.StatusUnauthorized, errMsg: "Please sign in with Google first."}
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if cloudstore.IsReservedSlug(slug) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Arcade not found."}
	}
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Arcade not found."}
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return cabAuthResult{canceled: true}
		}
		s.cfg.Logger.Error("GetArcade failed during cab authorization", "slug", slug, "err", err)
		return cabAuthResult{statusCode: http.StatusInternalServerError, errMsg: "Failed to load arcade."}
	}

	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		return cabAuthResult{statusCode: http.StatusNotFound, errMsg: "Cab not found."}
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return cabAuthResult{canceled: true}
		}
		s.cfg.Logger.Error("GetCab failed during cab authorization", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		return cabAuthResult{statusCode: http.StatusInternalServerError, errMsg: "Failed to load cab."}
	}

	access := s.playerAccess(r.Context(), arcade, u.GoogleSub)
	if !access.CanLiveView() {
		msg := "Ask this arcade for access first."
		switch access.Status {
		case cloudstore.AccessApproved:
			msg = "Live view is turned off for you at this arcade."
		case cloudstore.AccessPending:
			msg = "Your request is waiting for an arcade admin."
		case cloudstore.AccessBlocked:
			msg = "This arcade has blocked your access."
		}
		return cabAuthResult{statusCode: http.StatusForbidden, errMsg: msg}
	}
	return cabAuthResult{
		arcade:     arcade,
		user:       u,
		cab:        cab,
		statusCode: http.StatusOK,
	}
}

func (s *Server) handleUpdateArcadeProfile(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		DisplayName *string `json:"display_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if req.DisplayName == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Provide display_name to update."})
		return
	}

	profile, err := s.setArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, *req.DisplayName)
	if err != nil {
		if strings.Contains(err.Error(), "Display name must be") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		s.cfg.Logger.Error("setArcadeDisplayName failed", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update display name."})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"display_name": profile.DisplayName,
	})
}

func (s *Server) revokeYouTubeProfileTokens(ctx context.Context, p cloudstore.ArcadeProfile) {
	if !s.oauthConfigured() {
		return
	}
	tok := p.YouTubeRefreshToken
	if tok == "" {
		tok = p.YouTubeAccessToken
	}
	if tok == "" {
		return
	}
	revokeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.google.RevokeToken(revokeCtx, tok); err != nil {
		s.cfg.Logger.Warn("Failed to revoke YouTube token", "arcade", p.ArcadeSlug, "err", err)
	}
}

func (s *Server) handleDisconnectArcadeYouTube(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	if profile, err := s.store.GetArcadeProfile(r.Context(), arcade.Slug, u.GoogleSub); err == nil {
		s.revokeYouTubeProfileTokens(r.Context(), profile)
	}
	if err := s.store.ClearArcadeProfileYouTubeTokens(r.Context(), arcade.Slug, u.GoogleSub); err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("ClearArcadeProfileYouTubeTokens failed", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to disconnect YouTube."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// videoSettingsRequest holds the parts of a request that uploads and upload defaults share. A page
// can leave out any of them.
type videoSettingsRequest struct {
	Description *string `json:"description"`
	Privacy     *string `json:"privacy"`
}

// apply changes d as requested. Its error is meant for the player.
func (r videoSettingsRequest) apply(d *cloudstore.YouTubeDefaults) error {
	if r.Description != nil {
		description, err := validateVideoDescription(*r.Description)
		if err != nil {
			return err
		}
		d.Description = description
	}
	if r.Privacy != nil {
		privacy, ok := cloudstore.ParseVideoPrivacy(*r.Privacy)
		if !ok {
			return errors.New("Visibility must be public, unlisted or private.")
		}
		d.Privacy = privacy
	}
	return nil
}

func (s *Server) handleUpdateYouTubeDefaults(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		TitleTemplate *string `json:"title_template"`
		videoSettingsRequest
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	var invalid error
	saved, err := s.store.UpdateArcadeProfileYouTubeDefaults(r.Context(), arcade.Slug, u.GoogleSub, func(d *cloudstore.YouTubeDefaults) error {
		*d = d.OrStandard()
		if invalid = req.apply(d); invalid != nil || req.TitleTemplate == nil {
			return invalid
		}
		d.TitleTemplate = strings.TrimSpace(*req.TitleTemplate)
		if strings.ContainsAny(d.TitleTemplate, "<>") {
			invalid = errors.New("Title format cannot contain '<' or '>' characters.")
		} else if utf8.RuneCountInString(d.TitleTemplate) > maxTitleTemplateRunes {
			invalid = errors.New("Title format must be 200 characters or fewer.")
		}
		return invalid
	})
	switch {
	case invalid != nil:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": invalid.Error()})
	case errors.Is(err, cloudstore.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Connect YouTube for this arcade first."})
	case err != nil:
		s.cfg.Logger.Error("UpdateArcadeProfileYouTubeDefaults failed", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save your upload defaults."})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"youtube_defaults": saved})
	}
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	if profiles, err := s.store.ListArcadeProfilesByUser(r.Context(), u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("ListArcadeProfilesByUser failed during account deletion", "err", err)
	} else {
		for _, p := range profiles {
			s.revokeYouTubeProfileTokens(r.Context(), p)
		}
	}
	deletedClips, err := s.store.DeleteUser(r.Context(), u.GoogleSub)
	if errors.Is(err, cloudstore.ErrOwnsArcades) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Delete your arcades first before deleting your account."})
		return
	}
	if errors.Is(err, cloudstore.ErrLastSuperAdmin) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Add another site admin before deleting your account."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("DeleteUser failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete account."})
		return
	}
	for _, cl := range deletedClips {
		s.queueClipDelete(cl.CabID, cl.ID)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type accessView struct {
	Status        string `json:"status"` // none, pending, approved, or blocked
	AutoSave      bool   `json:"auto_save"`
	LiveView      bool   `json:"live_view"`
	LiveViewLevel string `json:"live_view_level"`
}

func toAccessView(a cloudstore.PlayerAccess) accessView {
	level := a.EffectiveLiveViewLevel()
	v := accessView{
		Status:        string(a.Status),
		AutoSave:      a.CanAutoSave(),
		LiveView:      level == cloudstore.LiveViewFull,
		LiveViewLevel: string(level),
	}
	if v.Status == "" {
		v.Status = "none"
	}
	return v
}

var errPlayerBlocked = errors.New("player is blocked")

func (s *Server) handleArcadeJoin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	displayName, err := validateDisplayName(req.DisplayName)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if s.playerAccess(r.Context(), arcade, u.GoogleSub).Status == cloudstore.AccessBlocked {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "This arcade has blocked your access."})
		return
	}
	profile, err := s.setArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, displayName)
	if err != nil {
		s.cfg.Logger.Error("setArcadeDisplayName failed during join", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save display name."})
		return
	}
	access := s.playerAccess(r.Context(), arcade, u.GoogleSub)
	if access.Status != cloudstore.AccessApproved {
		access, err = s.store.UpdateArcadeProfileAccess(r.Context(), arcade.Slug, u.GoogleSub, func(a *cloudstore.PlayerAccess) error {
			switch a.Status {
			case cloudstore.AccessBlocked:
				return errPlayerBlocked
			case "":
				*a = cloudstore.PlayerAccess{Status: cloudstore.AccessPending, RequestedAt: time.Now().UTC()}
			}
			return nil
		})
		if errors.Is(err, errPlayerBlocked) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "This arcade has blocked your access."})
			return
		}
		if err != nil {
			s.cfg.Logger.Error("UpdateArcadeProfileAccess failed during join", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to send your request."})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"display_name": profile.DisplayName, "access": toAccessView(access)})
}

func (s *Server) handleDVRTimeline(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}
	now := time.Now().UTC()
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
	}

	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("GetCabTimeline failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load DVR timeline."})
		return
	}

	chunks := make([]dvrChunkView, 0, len(tl.Chunks))
	for _, ch := range tl.Chunks {
		v := dvrChunkView{DVRChunkMeta: ch}
		if !ch.Live {
			// Players ask for the timeline every 15 seconds, and the sound of finished chunks would be
			// most of the reply. waveform_interval_ms tells the page that handleDVRWaveforms has it.
			v.WaveformPeaks = ""
		}
		if ch.SpriteFile != "" {
			v.SpriteURL = fmt.Sprintf("/api/arcades/%s/cabs/%s/dvr/chunks/%s/sprite",
				url.PathEscape(authRes.arcade.Slug),
				url.PathEscape(authRes.cab.ID),
				url.PathEscape(ch.ID),
			)
			if ch.SpriteRev != "" {
				v.SpriteURL += "?v=" + url.QueryEscape(ch.SpriteRev)
			}
		}
		chunks = append(chunks, v)
	}

	hlsGens := tl.HLSGenerations
	if hlsGens == nil {
		hlsGens = []cloudstore.HLSGeneration{}
	}
	hlsPlaylistURL := ""
	if len(hlsGens) > 0 {
		hlsPlaylistURL = fmt.Sprintf("/api/arcades/%s/cabs/%s/dvr/hls/playlist.m3u8",
			url.PathEscape(authRes.arcade.Slug),
			url.PathEscape(authRes.cab.ID),
		)
		if tl.HLSPlaylistEpoch > 0 {
			hlsPlaylistURL += "?e=" + strconv.FormatInt(tl.HLSPlaylistEpoch, 10)
		}
	}

	var profiles []cloudstore.ArcadeProfile
	if (len(tl.Annotations) > 0 || len(tl.Songs) > 0) && strings.TrimSpace(authRes.cab.GameType) != "" {
		profiles, _ = s.store.ListArcadeProfiles(r.Context(), authRes.arcade.Slug)
	}
	annotations := resolveTimelineAnnotations(profiles, authRes.cab.GameType, authRes.user.GoogleSub, tl.Annotations)
	if strings.TrimSpace(authRes.cab.GameType) != "" {
		annotations = append(annotations, anonymousSets(tl.Annotations, tl.Songs)...)
	}
	songs := resolveTimelineSongs(profiles, authRes.cab.GameType, authRes.user.GoogleSub, tl.Annotations, tl.Songs)

	cv := toCabView(authRes.cab, now)
	cvForETag := cv
	cvForETag.LastSeenAt = time.Time{}
	etagBytes, _ := json.Marshal(map[string]any{
		"cab":              cvForETag,
		"chunks":           chunks,
		"hls_generations":  hlsGens,
		"hls_playlist_url": hlsPlaylistURL,
		"annotations":      annotations,
		"songs":            songs,
	})
	sum := sha256.Sum256(etagBytes)
	etag := `W/"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	resp := map[string]any{
		"cab":              cv,
		"chunks":           chunks,
		"hls_generations":  hlsGens,
		"hls_playlist_url": hlsPlaylistURL,
		"annotations":      annotations,
		"songs":            songs,
	}
	writeJSON(w, http.StatusOK, resp)
}

type dvrWaveformView struct {
	ChunkID string `json:"chunk_id"`
	Peaks   string `json:"peaks"`
}

// handleDVRWaveforms returns the sound of the finished chunks, which handleDVRTimeline leaves out.
func (s *Server) handleDVRWaveforms(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}
	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("GetCabTimeline failed for waveforms", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load the sound wave."})
		return
	}
	waveforms := make([]dvrWaveformView, 0, len(tl.Chunks))
	for _, ch := range tl.Chunks {
		if !ch.Live && ch.WaveformPeaks != "" {
			waveforms = append(waveforms, dvrWaveformView{ChunkID: ch.ID, Peaks: ch.WaveformPeaks})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"waveforms": waveforms})
}

func ifNoneMatchMatches(headerVal, etag string) bool {
	if headerVal == "" || etag == "" {
		return false
	}
	norm := func(tag string) string {
		tag = strings.TrimSpace(tag)
		tag = strings.TrimPrefix(tag, "W/")
		return tag
	}
	target := norm(etag)
	for _, part := range strings.Split(headerVal, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" || norm(cand) == target {
			return true
		}
	}
	return false
}

func buildPlayTimeline(
	level cloudstore.LiveViewLevel,
	cab cloudstore.Cab,
	tl cloudstore.CabTimeline,
	profiles []cloudstore.ArcadeProfile,
	viewerSub string,
	now time.Time,
) *playTimelineView {
	if level == cloudstore.LiveViewNone || strings.TrimSpace(cab.GameType) == "" {
		return nil
	}
	windowEnd := now.UTC()
	windowStart := windowEnd.Add(-playTimelineWindow)
	spans := []playTimelineSpanView{}

	clampSpan := func(rawStart, rawEnd time.Time) (time.Time, time.Time, bool) {
		s := rawStart.UTC()
		e := rawEnd.UTC()
		if s.Before(windowStart) {
			s = windowStart
		}
		if e.After(windowEnd) {
			e = windowEnd
		}
		if !e.After(s) {
			return time.Time{}, time.Time{}, false
		}
		return s, e, true
	}

	sortSpans := func(items []playTimelineSpanView) {
		slices.SortFunc(items, func(a, b playTimelineSpanView) int {
			if a.Side != b.Side {
				if a.Side < b.Side {
					return -1
				}
				return 1
			}
			if a.StartTime.Before(b.StartTime) {
				return -1
			}
			if a.StartTime.After(b.StartTime) {
				return 1
			}
			if a.EndTime.Before(b.EndTime) {
				return -1
			}
			if a.EndTime.After(b.EndTime) {
				return 1
			}
			return 0
		})
	}

	if level == cloudstore.LiveViewAnonymized {
		for _, ann := range tl.Annotations {
			start, end, ok := clampSpan(ann.StartTime, ann.EndTime)
			if !ok {
				continue
			}
			if ann.BasicMode {
				spans = append(spans,
					playTimelineSpanView{Side: 1, StartTime: start, EndTime: end},
					playTimelineSpanView{Side: 2, StartTime: start, EndTime: end},
				)
				continue
			}
			if len(ann.RawTags) == 0 {
				continue
			}
			if ann.Side == 1 || ann.Side == 2 {
				spans = append(spans, playTimelineSpanView{Side: ann.Side, StartTime: start, EndTime: end})
				continue
			}
			if len(ann.RawTags) >= 1 {
				spans = append(spans, playTimelineSpanView{Side: 1, StartTime: start, EndTime: end})
			}
			if len(ann.RawTags) >= 2 {
				spans = append(spans, playTimelineSpanView{Side: 2, StartTime: start, EndTime: end})
			}
		}
		for _, set := range anonymousSets(tl.Annotations, tl.Songs) {
			if start, end, ok := clampSpan(set.StartTime, set.EndTime); ok {
				spans = append(spans, playTimelineSpanView{Side: set.Side, StartTime: start, EndTime: end})
			}
		}
		sortSpans(spans)
		merged := make([]playTimelineSpanView, 0, len(spans))
		for _, sp := range spans {
			if n := len(merged); n > 0 && merged[n-1].Side == sp.Side && !sp.StartTime.After(merged[n-1].EndTime.Add(playTimelineMergeGap)) {
				if sp.EndTime.After(merged[n-1].EndTime) {
					merged[n-1].EndTime = sp.EndTime
				}
				continue
			}
			merged = append(merged, sp)
		}
		return &playTimelineView{
			WindowStart: windowStart,
			WindowEnd:   windowEnd,
			Anonymized:  true,
			Spans:       merged,
		}
	}

	resolved := resolveTimelineAnnotations(profiles, cab.GameType, viewerSub, tl.Annotations)
	resolved = append(resolved, anonymousSets(tl.Annotations, tl.Songs)...)
	for _, ann := range resolved {
		start, end, ok := clampSpan(ann.StartTime, ann.EndTime)
		if !ok {
			continue
		}
		if ann.BasicMode {
			spans = append(spans,
				playTimelineSpanView{Side: 1, StartTime: start, EndTime: end, Label: "Basic Mode", BasicMode: true},
				playTimelineSpanView{Side: 2, StartTime: start, EndTime: end, Label: "Basic Mode", BasicMode: true},
			)
			continue
		}
		makeNamed := func(side int, players []dvrAnnotationPlayerView) playTimelineSpanView {
			labels := make([]string, 0, len(players))
			mapped := false
			isMe := false
			for _, p := range players {
				labels = append(labels, p.Label)
				if p.Mapped {
					mapped = true
				}
				if p.IsMe {
					isMe = true
				}
			}
			return playTimelineSpanView{
				Side:      side,
				StartTime: start,
				EndTime:   end,
				Label:     strings.Join(labels, " · "),
				Mapped:    mapped,
				IsMe:      isMe,
			}
		}
		if ann.Side == 1 || ann.Side == 2 {
			if len(ann.Players) > 0 {
				spans = append(spans, makeNamed(ann.Side, ann.Players))
			}
			continue
		}
		if len(ann.Players) >= 1 {
			spans = append(spans, makeNamed(1, ann.Players[:1]))
		}
		if len(ann.Players) >= 2 {
			spans = append(spans, makeNamed(2, ann.Players[1:2]))
		}
	}
	sortSpans(spans)
	return &playTimelineView{
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
		Anonymized:  false,
		Spans:       spans,
	}
}

func resolveTimelineAnnotations(profiles []cloudstore.ArcadeProfile, gameType, viewerSub string, raw []cloudstore.DVRAnnotation) []dvrAnnotationView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrAnnotationView{}
	}
	out := make([]dvrAnnotationView, 0, len(raw))
	for _, ann := range raw {
		if ann.BasicMode {
			out = append(out, dvrAnnotationView{
				StartTime: ann.StartTime.UTC(),
				EndTime:   ann.EndTime.UTC(),
				Players:   []dvrAnnotationPlayerView{},
				BasicMode: true,
			})
			continue
		}
		if len(ann.RawTags) == 0 {
			continue
		}
		players := make([]dvrAnnotationPlayerView, 0, len(ann.RawTags))
		for _, rt := range ann.RawTags {
			normTag := gamedetect.NormalizeGameTag(rt)
			if normTag == "" {
				continue
			}
			pv := dvrAnnotationPlayerView{
				Label:  normTag,
				RawTag: normTag,
			}
			for _, p := range profiles {
				cfgTag := p.GameTags[gameType]
				if cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
					name := strings.TrimSpace(p.DisplayName)
					if name == "" {
						name = normTag
					}
					pv.Label = name
					pv.Mapped = true
					pv.IsMe = p.UserSub == viewerSub
					break
				}
			}
			players = append(players, pv)
		}
		if len(players) > 0 {
			out = append(out, dvrAnnotationView{
				StartTime: ann.StartTime.UTC(),
				EndTime:   ann.EndTime.UTC(),
				Side:      ann.Side,
				Players:   players,
			})
		}
	}
	return out
}

func resolveTimelineSongs(profiles []cloudstore.ArcadeProfile, gameType, viewerSub string, annotations []cloudstore.DVRAnnotation, raw []cloudstore.DVRSongAnnotation) []dvrSongView {
	if len(raw) == 0 || strings.TrimSpace(gameType) == "" {
		return []dvrSongView{}
	}
	out := make([]dvrSongView, 0, len(raw))
	anonymous := anonymousSets(annotations, raw)
	for _, song := range raw {
		players := make([]dvrSongPlayerView, 0, len(song.Players))
		for _, sp := range song.Players {
			normTag := gamedetect.NormalizeGameTag(sp.RawTag)
			pv := dvrSongPlayerView{
				Label:  normTag,
				RawTag: normTag,
				Side:   sp.Side,
				Chart:  strings.ToUpper(strings.TrimSpace(sp.Chart)),
				Score:  sp.Score,
				Result: sp.Result,
				Plate:  sp.Plate,
			}
			if normTag != "" {
				for _, p := range profiles {
					cfgTag := p.GameTags[gameType]
					if cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
						name := strings.TrimSpace(p.DisplayName)
						if name == "" {
							name = normTag
						}
						pv.Label = name
						pv.Mapped = true
						pv.IsMe = p.UserSub == viewerSub
						break
					}
				}
			}
			if pv.Label == "" && inAnonymousSet(anonymous, sp.Side, song) {
				pv.Label = anonymousPlayerLabel
			} else if pv.Label == "" && sp.Side > 0 {
				pv.Label = fmt.Sprintf("P%d", sp.Side)
			}
			players = append(players, pv)
		}
		if strings.TrimSpace(song.Title) != "" || len(players) > 0 || song.Outcome != cloudstore.SongOutcomeFinished {
			out = append(out, dvrSongView{
				StartTime: song.StartTime.UTC(),
				EndTime:   song.EndTime.UTC(),
				ResultAt:  song.ResultTime().UTC(),
				Outcome:   song.Outcome,
				Title:     strings.TrimSpace(song.Title),
				Players:   players,
			})
		}
	}
	return out
}

func (s *Server) getCabTimelineCached(ctx context.Context, cabID string) (cloudstore.CabTimeline, error) {
	now := time.Now()
	s.timelineMu.Lock()
	if ent, ok := s.timelineCache[cabID]; ok && now.Before(ent.expiresAt) {
		s.timelineMu.Unlock()
		if !ent.found {
			return cloudstore.CabTimeline{}, cloudstore.ErrNotFound
		}
		return ent.tl, nil
	}
	gen := s.timelineGen[cabID]
	ttl := s.timelineTTL
	if ttl <= 0 {
		ttl = timelineCacheTTL
	}
	s.timelineMu.Unlock()

	tl, err := s.store.GetCabTimeline(ctx, cabID)
	if err != nil && !errors.Is(err, cloudstore.ErrNotFound) {
		return cloudstore.CabTimeline{}, err
	}
	ent := cachedTimeline{
		tl:        tl,
		found:     err == nil,
		expiresAt: time.Now().Add(ttl),
	}
	s.timelineMu.Lock()
	if s.timelineGen[cabID] == gen {
		if s.timelineCache == nil {
			s.timelineCache = make(map[string]cachedTimeline)
		}
		s.timelineCache[cabID] = ent
	}
	s.timelineMu.Unlock()
	if !ent.found {
		return cloudstore.CabTimeline{}, cloudstore.ErrNotFound
	}
	return tl, nil
}

func (s *Server) invalidateCabTimelineCache(cabID string) {
	s.timelineMu.Lock()
	delete(s.timelineCache, cabID)
	delete(s.playlistCache, cabID)
	if s.timelineGen == nil {
		s.timelineGen = make(map[string]uint64)
	}
	s.timelineGen[cabID]++
	s.timelineMu.Unlock()
}

func (s *Server) handleDVRChunkSprite(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	chunkID := r.PathValue("chunkId")
	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	for _, ch := range tl.Chunks {
		if ch.ID == chunkID && ch.SpriteFile != "" {
			rev := ""
			cacheControl := "private, max-age=86400, immutable"
			if ch.Live {
				rev = ch.SpriteRev
				if rev == "" {
					rev = r.URL.Query().Get("v")
				}
				cacheControl = "private, max-age=15"
			}
			s.serveCabFileCached(w, r, authRes.cab.ID, tunnel.RootSprites, ch.SpriteFile, rev, "image/jpeg", cacheControl, "")
			return
		}
	}
	http.NotFound(w, r)
}

func (s *Server) handleDVRHLSPlaylist(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	now := time.Now().UTC()
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed for HLS playlist", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
	}

	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil || len(tl.HLSGenerations) == 0 {
		http.Error(w, "Live HLS preview is not ready yet.", http.StatusNotFound)
		return
	}
	body, ok := s.getRenderedHLSPlaylistCached(authRes.cab.ID, tl)
	if !ok {
		http.Error(w, "Live HLS preview is not ready yet.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func (s *Server) getRenderedHLSPlaylistCached(cabID string, tl cloudstore.CabTimeline) (string, bool) {
	s.timelineMu.Lock()
	gen := s.timelineGen[cabID]
	if ent, ok := s.playlistCache[cabID]; ok &&
		ent.gen == gen &&
		ent.updatedAt.Equal(tl.UpdatedAt) &&
		ent.mediaSeq == tl.HLSMediaSequence &&
		ent.epoch == tl.HLSPlaylistEpoch &&
		ent.genCount == len(tl.HLSGenerations) {
		body, valid := ent.body, ent.ok
		s.timelineMu.Unlock()
		return body, valid
	}
	s.timelineMu.Unlock()

	body, ok := renderHLSPlaylist(tl)
	s.timelineMu.Lock()
	if s.timelineGen[cabID] == gen {
		if s.playlistCache == nil {
			s.playlistCache = make(map[string]cachedHLSPlaylist)
		}
		s.playlistCache[cabID] = cachedHLSPlaylist{
			gen:       gen,
			updatedAt: tl.UpdatedAt,
			mediaSeq:  tl.HLSMediaSequence,
			epoch:     tl.HLSPlaylistEpoch,
			genCount:  len(tl.HLSGenerations),
			body:      body,
			ok:        ok,
		}
	}
	s.timelineMu.Unlock()
	return body, ok
}

func writeHLSPlaylist(w http.ResponseWriter, tl cloudstore.CabTimeline) {
	body, ok := renderHLSPlaylist(tl)
	if !ok {
		http.Error(w, "Live HLS preview is not ready yet.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func renderHLSPlaylist(tl cloudstore.CabTimeline) (string, bool) {
	maxDurSec := 4
	totalSegs := 0
	for _, gen := range tl.HLSGenerations {
		if len(gen.DurationsMs) == 0 {
			continue
		}
		for _, ms := range gen.DurationsMs {
			totalSegs++
			sec := (ms + 999) / 1000
			if sec > maxDurSec {
				maxDurSec = sec
			}
		}
	}
	if totalSegs == 0 {
		return "", false
	}

	mediaSeq := int64(0)
	if tl.HLSPlaylistEpoch > 0 || tl.HLSMediaSequence > 0 {
		mediaSeq = max(tl.HLSMediaSequence, 0)
	}
	discSeq := max(tl.HLSDiscontinuitySequence, 0)

	var b strings.Builder
	b.Grow(totalSegs*48 + 256)
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", maxDurSec)
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", mediaSeq)
	fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", discSeq)
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	genWritten := 0
	for _, gen := range tl.HLSGenerations {
		if len(gen.DurationsMs) == 0 || !isValidSegmentID(gen.ID) {
			continue
		}
		if genWritten > 0 {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"files/init-%s.mp4\"\n", gen.ID)
		if !gen.StartTime.IsZero() {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", gen.StartTime.UTC().Format(time.RFC3339Nano))
		}
		for i, ms := range gen.DurationsMs {
			fmt.Fprintf(&b, "#EXTINF:%.3f,\n", float64(ms)/1000.0)
			fmt.Fprintf(&b, "files/seg-%s-%06d.m4s\n", gen.ID, gen.FirstSeq+i)
		}
		genWritten++
	}

	return b.String(), true
}

func hlsFileAllowed(gens []cloudstore.HLSGeneration, name string) (contentType string, ok bool) {
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", false
	}
	if strings.HasPrefix(name, "init-") && strings.HasSuffix(name, ".mp4") {
		genID := strings.TrimSuffix(strings.TrimPrefix(name, "init-"), ".mp4")
		for _, g := range gens {
			if g.ID == genID {
				return "video/mp4", true
			}
		}
		return "", false
	}
	if strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".m4s") {
		body := strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".m4s")
		idx := strings.LastIndexByte(body, '-')
		if idx <= 0 {
			return "", false
		}
		genID := body[:idx]
		seq, err := strconv.Atoi(body[idx+1:])
		if err != nil || seq < 0 {
			return "", false
		}
		for _, g := range gens {
			if g.ID == genID && seq >= g.FirstSeq && seq < g.FirstSeq+len(g.DurationsMs) {
				return "video/iso.segment", true
			}
		}
	}
	return "", false
}

func (s *Server) handleDVRHLSFile(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		http.Error(w, authRes.errMsg, authRes.statusCode)
		return
	}
	name := r.PathValue("name")
	tl, err := s.getCabTimelineCached(r.Context(), authRes.cab.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct, ok := hlsFileAllowed(tl.HLSGenerations, name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.serveCabFileCached(w, r, authRes.cab.ID, tunnel.RootHLS, name, "", ct, "private, max-age=86400, immutable", "")
}

func (s *Server) handleDVRSplit(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}

	now := time.Now().UTC()
	if !authRes.cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !authRes.cab.RecordingActive {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS recording is not active on this cab."})
		return
	}
	if !authRes.cab.LastSplitAt.IsZero() {
		elapsed := now.Sub(authRes.cab.LastSplitAt)
		if elapsed < splitCooldown {
			retryAfter := int((splitCooldown - elapsed + time.Second - 1) / time.Second)
			if retryAfter < 1 {
				retryAfter = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": fmt.Sprintf("Please wait %d seconds before splitting again.", retryAfter),
			})
			return
		}
	}

	if err := s.store.TouchCabSplit(r.Context(), authRes.cab.ID, now); err != nil {
		s.cfg.Logger.Error("TouchCabSplit failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to record split cooldown."})
		return
	}

	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     authRes.arcade.Slug,
		CabID:          authRes.cab.ID,
		Type:           "split_now",
		RequestedBySub: authRes.user.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Queued — waiting for cab daemon…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(60 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for split_now", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue split command."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed after split_now", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "cmd_id", cmd.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) handleGetCommand(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	cmdID := r.PathValue("cmdId")
	cmd, err := s.store.GetCommand(r.Context(), cmdID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cmd.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Command not found."})
		return
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("GetCommand failed", "arcade", arcade.Slug, "cmd_id", cmdID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load command."})
		return
	}
	cab, err := s.store.GetCab(r.Context(), cmd.CabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("GetCab failed in handleGetCommand", "arcade", arcade.Slug, "cab_id", cmd.CabID, "cmd_id", cmd.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if cmd.Type != "split_now" {
		if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
			return
		}
	} else if cmd.RequestedBySub != u.GoogleSub && !s.playerAccess(r.Context(), arcade, u.GoogleSub).CanLiveView() {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "You do not have access to this command."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) arcadeLocation(a cloudstore.Arcade) *time.Location {
	if tz := strings.TrimSpace(a.Timezone); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	return time.UTC
}

func (s *Server) arcadeTitlePrefix(a cloudstore.Arcade) string {
	if p := strings.TrimSpace(a.TitlePrefix); p != "" {
		return p
	}
	return defaultTitlePrefix
}

func parseRFC3339Flexible(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("timestamp is required")
	}
	return time.Parse(time.RFC3339Nano, s)
}

func validateClipTitle(raw string) (string, error) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", errors.New("Title is required.")
	}
	if strings.ContainsAny(title, "<>") {
		return "", errors.New("Title cannot contain '<' or '>' characters.")
	}
	if utf8.RuneCountInString(title) > maxClipTitleRunes {
		return "", errors.New("Title must be 100 characters or fewer.")
	}
	return title, nil
}

func isSaneClipSong(song *cloudstore.ClipSong) bool {
	return song != nil && song.Score >= 0 && song.Score <= 1_000_000 &&
		utf8.RuneCountInString(song.Title) <= 120 && len(song.Player) <= 64 && len(song.Chart) <= 16 && len(song.Plate) <= 32
}

func validateVideoDescription(raw string) (string, error) {
	desc := strings.TrimSpace(raw)
	if strings.ContainsAny(desc, "<>") {
		return "", errors.New("Description cannot contain '<' or '>' characters.")
	}
	if len(desc) > maxVideoDescBytes {
		return "", errors.New("Description is too long for YouTube.")
	}
	return desc, nil
}

func (s *Server) handleCreateClip(w http.ResponseWriter, r *http.Request) {
	authRes := s.authorizeLiveView(r)
	if authRes.canceled {
		return
	}
	if authRes.statusCode != http.StatusOK {
		writeJSON(w, authRes.statusCode, map[string]any{"error": authRes.errMsg})
		return
	}

	var req struct {
		StartTime string `json:"start_time"`
		EndTime   string `json:"end_time"`
		Title     string `json:"title"`
		// Result is how the song that the player picked on the timeline ended.
		Result string `json:"result"`
		// Song is that song.
		Song *cloudstore.ClipSong `json:"song"`
		// ReplaceClipID is the auto-saved clip that the player agreed to lose.
		ReplaceClipID string `json:"replace_clip_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	start, err := parseRFC3339Flexible(req.StartTime)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid start_time (expected RFC3339)."})
		return
	}
	end, err := parseRFC3339Flexible(req.EndTime)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid end_time (expected RFC3339)."})
		return
	}
	if end.Sub(start) < time.Second {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clip range must be at least 1 second long."})
		return
	}
	if end.Sub(start) > cloudstore.MaxClipDuration {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clips can be at most 4 hours long."})
		return
	}

	now := time.Now().UTC()
	if !authRes.cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}

	rawTitle := strings.TrimSpace(req.Title)
	if rawTitle == "" {
		rawTitle = fmt.Sprintf("%s — %s",
			s.arcadeTitlePrefix(authRes.arcade),
			start.In(s.arcadeLocation(authRes.arcade)).Format("2006-01-02 3:04 PM"),
		)
	}
	title, err := validateClipTitle(rawTitle)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	unlock := s.lockPlayerClipLimit(authRes.cab.ID, authRes.user.GoogleSub)
	defer unlock()
	shelf, err := s.loadClipShelf(r.Context(), authRes.user.GoogleSub, authRes.cab, now)
	if err != nil {
		s.cfg.Logger.Error("Counting clips failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue clip extraction."})
		return
	}
	var replaced *cloudstore.Clip
	if limit := authRes.cab.ClipLimit(); len(shelf.clips) >= limit {
		replaced = shelf.oldestAutoSaved()
		if replaced == nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error_code": "clip_limit",
				"error":      shelf.fullMessage(),
			})
			return
		}
		if req.ReplaceClipID != replaced.ID {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error_code": "clip_limit_replace",
				"error":      fmt.Sprintf("You have %d of %d clips on this cab.", len(shelf.clips), limit),
				"replace":    map[string]any{"id": replaced.ID, "title": replaced.Title, "created_at": replaced.CreatedAt},
			})
			return
		}
	}

	clip := cloudstore.Clip{
		ID:           uuid.NewString(),
		ArcadeSlug:   authRes.arcade.Slug,
		CabID:        authRes.cab.ID,
		CabName:      authRes.cab.Name,
		UserSub:      authRes.user.GoogleSub,
		Title:        title,
		StartTime:    start.UTC(),
		EndTime:      end.UTC(),
		DurationSec:  end.Sub(start).Seconds(),
		Status:       cloudstore.ClipStatusQueued,
		StatusDetail: "Queued — waiting for cab daemon…",
		CreatedAt:    now,
		UpdatedAt:    now,
		ExpiresAt:    now.Add(authRes.cab.ClipRetention()),
	}
	switch req.Result {
	case cloudstore.PlayerPassed, cloudstore.PlayerFailed, cloudstore.PlayerUnknown:
		clip.Result = req.Result
	}
	// It only fills in the player's own upload titles, so the page may say what it showed.
	if isSaneClipSong(req.Song) {
		clip.Song = req.Song
	}
	if err := s.store.CreateClip(r.Context(), clip); err != nil {
		s.cfg.Logger.Error("CreateClip failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue clip extraction."})
		return
	}
	requested := clipEventFields(clip)
	requested["player"] = s.playerLogID(clip.ArcadeSlug, clip.UserSub)
	s.logCab(authRes.cab, events.ClipRequested, requested)
	if replaced != nil {
		if err := s.deleteClip(r.Context(), *replaced, "replaced"); err != nil {
			s.cfg.Logger.Warn("Deleting the replaced clip failed", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", replaced.ID, "err", err)
		}
	}
	if err := s.store.TouchCabActivity(r.Context(), authRes.cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after CreateClip", "arcade", authRes.arcade.Slug, "cab_id", authRes.cab.ID, "clip_id", clip.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"clip": clip})
}

func (s *Server) approvedAccessError(ctx context.Context, arcade cloudstore.Arcade, userSub string) string {
	access := s.playerAccess(ctx, arcade, userSub)
	if access.Status == cloudstore.AccessApproved {
		return ""
	}
	if access.Status == cloudstore.AccessBlocked {
		return "This arcade has blocked your access."
	}
	return "Arcade access is required."
}

func (s *Server) authorizeClipRead(w http.ResponseWriter, r *http.Request) (cloudstore.Clip, bool) {
	return s.authorizeClipAccess(w, r, false)
}

func (s *Server) authorizeClipAccess(w http.ResponseWriter, r *http.Request, allowActive bool) (cloudstore.Clip, bool) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return cloudstore.Clip{}, false
	}
	u, authed := s.currentUser(r)
	if !authed {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return cloudstore.Clip{}, false
	}
	clip, err := s.store.GetClip(r.Context(), r.PathValue("clipId"))
	now := time.Now().UTC()
	statusOK := clip.Status == cloudstore.ClipStatusReady ||
		(allowActive && (clip.Status == cloudstore.ClipStatusQueued || clip.Status == cloudstore.ClipStatusExtracting || clip.Status == cloudstore.ClipStatusUploading))
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug || !statusOK || !now.Before(clip.ExpiresAt) || !isValidSegmentID(clip.ID) {
		http.NotFound(w, r)
		return cloudstore.Clip{}, false
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		http.Error(w, msg, http.StatusForbidden)
		return cloudstore.Clip{}, false
	}
	return clip, true
}

func (s *Server) handleClipVideo(w http.ResponseWriter, r *http.Request) {
	clip, ok := s.authorizeClipRead(w, r)
	if !ok {
		return
	}

	disposition := ""
	cacheControl := "private, max-age=3600"
	if r.URL.Query().Get("download") == "1" {
		disposition = fmt.Sprintf(`attachment; filename="%s.mp4"`, slugifyFilename(clip.Title))
		cacheControl = "private, no-store"
	}
	s.serveCabFileDirect(w, r, clip.CabID, tunnel.RootClips, clip.ID+".mp4", "video/mp4", cacheControl, disposition)
}

func (s *Server) handleClipThumbnail(w http.ResponseWriter, r *http.Request) {
	clip, ok := s.authorizeClipAccess(w, r, true)
	if !ok {
		return
	}
	if clip.Status == cloudstore.ClipStatusReady {
		s.serveCabFileCached(w, r, clip.CabID, tunnel.RootClips, clip.ID+".jpg", "", "image/jpeg", "private, max-age=86400", "")
		return
	}
	if !clip.AutoSaved {
		http.NotFound(w, r)
		return
	}
	previewStart := clip.StartTime
	if tl, err := s.getCabTimelineCached(r.Context(), clip.CabID); err == nil {
		for _, song := range tl.Songs {
			if song.StartTime.IsZero() || song.EndTime.IsZero() || song.StartTime.After(clip.EndTime) {
				continue
			}
			diff := song.EndTime.Sub(clip.EndTime)
			if diff < 0 {
				diff = -diff
			}
			if diff <= 10*time.Second {
				previewStart = song.StartTime
				break
			}
		}
	}
	previewName := fmt.Sprintf("song-preview-%d.jpg", previewStart.UTC().Unix())
	s.serveCabFileDirect(w, r, clip.CabID, tunnel.RootSprites, previewName, "image/jpeg", "private, no-cache", "")
}

func (s *Server) handleDeleteClip(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	clipID := r.PathValue("clipId")
	clip, err := s.store.GetClip(r.Context(), clipID)
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	if err := s.deleteClip(r.Context(), clip, "by_player"); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
			return
		}
		s.cfg.Logger.Error("DeleteClip failed", "arcade", arcade.Slug, "clip_id", clip.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete clip."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUploadClip(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	clip, err := s.store.GetClip(r.Context(), r.PathValue("clipId"))
	if err != nil || clip.UserSub != u.GoogleSub || clip.ArcadeSlug != arcade.Slug {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Clip not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	now := time.Now().UTC()
	if !now.Before(clip.ExpiresAt) {
		writeJSON(w, http.StatusGone, map[string]any{"error": "This clip has expired."})
		return
	}
	if clip.Status != cloudstore.ClipStatusReady {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Clip is not ready for YouTube upload yet."})
		return
	}

	var req struct {
		Title string `json:"title"`
		videoSettingsRequest
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
	}
	rawTitle := strings.TrimSpace(req.Title)
	if rawTitle == "" {
		rawTitle = clip.Title
	}
	title, err := validateClipTitle(rawTitle)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	// Pages from before players could choose these leave them out.
	video := cloudstore.YouTubeDefaults{}.OrStandard()
	if err := req.apply(&video); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	connected, _ := s.youtubeTokenStatus(r.Context(), arcade.Slug, u.GoogleSub, now)
	if !connected {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error_code": "youtube_not_connected",
			"error":      "Connect your YouTube account for this arcade before uploading clips.",
		})
		return
	}
	if _, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, arcade.Slug, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate YouTube token for clip upload", "arcade", arcade.Slug, "cab_id", clip.CabID, "clip_id", clip.ID, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization for this arcade expired. Please reconnect YouTube.",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Could not refresh Google token: " + err.Error()})
		return
	}

	job := cloudstore.Job{
		ID:           uuid.NewString(),
		ArcadeSlug:   arcade.Slug,
		CabID:        clip.CabID,
		CabName:      clip.CabName,
		ClipID:       clip.ID,
		UserSub:      u.GoogleSub,
		Title:        title,
		Description:  video.Description,
		Privacy:      video.Privacy,
		Status:       cloudstore.JobStatusQueued,
		StatusDetail: "Waiting for cab daemon to upload to YouTube…",
		BytesTotal:   clip.SizeBytes,
		DurationSec:  clip.DurationSec,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.store.CreateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("CreateJob failed", "arcade", arcade.Slug, "cab_id", clip.CabID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue YouTube upload."})
		return
	}
	s.logCabID(arcade.Slug, job.CabID, events.UploadRequested, events.F{
		"job_id": job.ID, "clip_id": job.ClipID, "player": s.playerLogID(arcade.Slug, u.GoogleSub)})
	if err := s.store.TouchCabActivity(r.Context(), clip.CabID, now.Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed after CreateJob", "arcade", arcade.Slug, "cab_id", clip.CabID, "job_id", job.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil || job.ArcadeSlug != arcade.Slug || job.UserSub != u.GoogleSub || job.IsExpired(time.Now().UTC()) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Upload job not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	now := time.Now().UTC()
	if job.IsExpired(now) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Upload job not found."})
		return
	}
	isStaleUploading := job.Status == cloudstore.JobStatusUploading && !job.UpdatedAt.IsZero() && now.Sub(job.UpdatedAt) > staleUploadRetryAfter
	if job.Status != cloudstore.JobStatusFailed && !isStaleUploading {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Only failed jobs or stalled uploads (inactive for over 15 minutes) can be retried."})
		return
	}
	if !s.oauthConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Google OAuth is not configured on this server yet."})
		return
	}
	if _, err := s.google.ValidArcadeYouTubeAccessToken(r.Context(), s.store, arcade.Slug, u.GoogleSub); err != nil {
		s.cfg.Logger.Warn("Failed to validate YouTube token for retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
		if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error_code": "youtube_not_connected",
				"error":      "Your YouTube authorization for this arcade expired. Please reconnect YouTube.",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	job.Status = cloudstore.JobStatusQueued
	job.ExpiresAt = time.Time{}
	job.StatusDetail = "Queued for retry…"
	job.BytesUploaded = 0
	job.ErrorCode = ""
	job.ErrorMessage = ""
	job.CanRetry = false
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to retry job."})
		return
	}
	s.logCabID(arcade.Slug, job.CabID, events.UploadRequested, events.F{
		"job_id": job.ID, "clip_id": job.ClipID, "player": s.playerLogID(arcade.Slug, u.GoogleSub), "retry": true})
	if err := s.store.TouchCabActivity(r.Context(), job.CabID, time.Now().UTC().Add(s.cfg.ActiveWindow)); err != nil {
		s.cfg.Logger.Warn("TouchCabActivity failed during retry", "arcade", arcade.Slug, "cab_id", job.CabID, "job_id", job.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleSetJobArchived(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	job, err := s.store.GetJob(r.Context(), r.PathValue("jobId"))
	if err != nil || job.ArcadeSlug != arcade.Slug || job.UserSub != u.GoogleSub || job.IsExpired(time.Now().UTC()) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Upload job not found."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	var req struct {
		Archived *bool `json:"archived"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	}
	archived := true
	if req.Archived != nil {
		archived = *req.Archived
	}
	if archived && job.Status != cloudstore.JobStatusDone {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Only completed uploads can be archived."})
		return
	}
	job.Archived = archived
	if job.IsTerminal() && job.ExpiresAt.IsZero() {
		job.ExpiresAt = job.EffectiveExpiresAt()
	}
	if err := s.store.UpdateJob(r.Context(), job); err != nil {
		s.cfg.Logger.Error("UpdateJob failed during archive toggle", "arcade", arcade.Slug, "job_id", job.ID, "archived", archived, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update upload archive state."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func (s *Server) handleArchiveAllJobs(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	if msg := s.approvedAccessError(r.Context(), arcade, u.GoogleSub); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": msg})
		return
	}
	jobs, err := s.store.ListJobsByUserAndArcade(r.Context(), u.GoogleSub, arcade.Slug, 100)
	if err != nil {
		s.cfg.Logger.Error("ListJobsByUserAndArcade failed during archive-all", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to list uploads."})
		return
	}
	now := time.Now().UTC()
	archivedCount := 0
	for _, job := range jobs {
		if job.Status != cloudstore.JobStatusDone || job.Archived || job.IsExpired(now) {
			continue
		}
		job.Archived = true
		if job.ExpiresAt.IsZero() {
			job.ExpiresAt = job.EffectiveExpiresAt()
		}
		if err := s.store.UpdateJob(r.Context(), job); err != nil {
			s.cfg.Logger.Error("UpdateJob failed during archive-all", "arcade", arcade.Slug, "job_id", job.ID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to archive uploads."})
			return
		}
		archivedCount++
	}
	writeJSON(w, http.StatusOK, map[string]any{"archived_count": archivedCount})
}
