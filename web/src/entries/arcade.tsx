import { StrictMode, Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { AccountMenu } from "../components/AccountMenu";
import { AccessRequests } from "../components/admin/AccessRequests";
import type { Act } from "../components/admin/ui";
import { BrandHeader } from "../components/BrandHeader";
import { useConfirmDialog } from "../components/ConfirmDialog";
import { DemoBanner } from "../components/DemoBanner";
import { PastUploads } from "../components/PastUploads";
import { PlayerView } from "../components/PlayerView";
import { UploadDefaultsDialog } from "../components/UploadDefaultsDialog";
import { APIError, createArcadeAPI, platformAPI } from "../lib/api";
import {
  RECENT_ADMIN_KEY,
  RECENT_PLAYER_KEY,
  YOUTUBE_DEMO_HINT,
  arcadeLoginURL,
  parseHubPageConfig,
  upsertByID,
  upsertRecentArcade,
} from "../lib/hub";
import { reloadWhenCodeIsGone } from "../lib/staleCode";
import type { AdminPlayer, CabView, ClipItem, GameProfile, JobItem, UserProfile, YouTubeDefaults } from "../types";
import "../styles.css";

// Most visitors are players, who never see this view.
const loadAdminView = () => import("../components/AdminView");
const AdminView = lazy(() => loadAdminView().then((m) => ({ default: m.AdminView })));

const FAST_POLL_INTERVAL_MS = 3_000;
const IDLE_POLL_INTERVAL_MS = 15_000;
const PENDING_POLL_INTERVAL_MS = 20_000;

const AUTH_ERROR_MESSAGES: Record<string, string> = {
  access_denied: "Google sign-in was canceled.",
  expired_state: "Your sign-in took too long. Tap Sign in with Google again.",
  invalid_state: "Could not verify that sign-in. Try again.",
  exchange_failed: "Could not complete Google sign-in. Check the server OAuth configuration.",
  signin_required: "Sign in with Google before connecting YouTube for this arcade.",
  session_mismatch: "Your sign-in changed while connecting YouTube. Try again.",
  invalid_arcade: "Could not determine which arcade to connect YouTube for.",
};

function hasActiveClips(clips: ClipItem[]): boolean {
  return clips.some(
    (c) => c.status === "queued" || c.status === "extracting" || c.status === "uploading",
  );
}

function hasActiveJobs(jobs: JobItem[]): boolean {
  return jobs.some((j) => j.status === "queued" || j.status === "uploading");
}

function GoogleIcon() {
  return (
    <svg viewBox="0 0 24 24" width="18" height="18" aria-hidden="true">
      <path
        fill="#EA4335"
        d="M12 5.38c1.62 0 3.06.56 4.21 1.64l3.15-3.15C17.45 2.09 14.97 1 12 1 7.7 1 3.99 3.47 2.18 7.07l3.66 2.84c.87-2.6 3.3-4.53 6.16-4.53z"
      />
      <path
        fill="#4285F4"
        d="M23.49 12.27c0-.79-.07-1.54-.19-2.27H12v4.51h6.47c-.29 1.48-1.14 2.73-2.4 3.58l3.73 2.9c2.18-2.01 3.69-4.97 3.69-8.72z"
      />
      <path
        fill="#FBBC05"
        d="M5.84 14.09c-.22-.66-.35-1.36-.35-2.09s.13-1.43.35-2.09V7.07H2.18C1.43 8.55 1 10.22 1 12s.43 3.45 1.18 4.93l3.66-2.84z"
      />
      <path
        fill="#34A853"
        d="M12 23c2.97 0 5.46-.98 7.28-2.66l-3.73-2.9c-1.02.68-2.32 1.09-3.55 1.09-2.86 0-5.29-1.93-6.16-4.53H2.18v2.84C3.99 20.53 7.7 23 12 23z"
      />
    </svg>
  );
}

function ArcadeApp({ onResetDemo }: { onResetDemo?: () => void }) {
  const cfg = useMemo(() => parseHubPageConfig(), []);
  const slug = cfg.slug;
  const api = useMemo(() => createArcadeAPI(slug), [slug]);
  const returnTo = useMemo(() => window.location.pathname || `/a/${slug}`, [slug]);
  const authHref = useMemo(
    () => (cfg.demo ? "?demo_signin=1" : arcadeLoginURL(slug, returnTo, "signin")),
    [cfg.demo, returnTo, slug],
  );
  const connectHref = useMemo(
    () => arcadeLoginURL(slug, returnTo, "youtube"),
    [returnTo, slug],
  );
  const youtubeDisabledHint = cfg.demo ? YOUTUBE_DEMO_HINT : undefined;
  const rememberArcade = useCallback(
    (name: string) => {
      if (cfg.demo) return;
      upsertRecentArcade(cfg.mode === "admin" ? RECENT_ADMIN_KEY : RECENT_PLAYER_KEY, {
        slug,
        name,
        lastVisited: Date.now(),
      });
    },
    [cfg.demo, cfg.mode, slug],
  );
  const adminLink = slug ? `/admin/${encodeURIComponent(slug)}` : "/admin";
  const playerLink = slug ? `/a/${encodeURIComponent(slug)}` : "/";

  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [retryingLoad, setRetryingLoad] = useState(false);
  const [pollFailures, setPollFailures] = useState(0);
  const [alertMsg, setAlertMsg] = useState("");
  const [authenticated, setAuthenticated] = useState(false);
  const [oauthConfigured, setOauthConfigured] = useState(true);
  const [arcadeName, setArcadeName] = useState(cfg.name || cfg.slug || "Stream Cab");
  const [arcadeTimezone, setArcadeTimezone] = useState("UTC");
  const [user, setUser] = useState<UserProfile | null>(null);
  const [supportedGames, setSupportedGames] = useState<GameProfile[]>([]);
  const [cabs, setCabs] = useState<CabView[]>([]);
  const [clips, setClips] = useState<ClipItem[]>([]);
  const [jobs, setJobs] = useState<JobItem[]>([]);
  const [accessRequests, setAccessRequests] = useState<AdminPlayer[]>([]);
  const [showingAdmin, setShowingAdmin] = useState(cfg.mode === "admin");
  const [signingOut, setSigningOut] = useState(false);
  const [deletingAccount, setDeletingAccount] = useState(false);
  const [disconnectingYT, setDisconnectingYT] = useState(false);
  const [editingUploadDefaults, setEditingUploadDefaults] = useState(false);
  const { confirm, dialog: confirmDialog } = useConfirmDialog();
  const [retryingJobIDs, setRetryingJobIDs] = useState<Set<string>>(() => new Set());
  const [archivingJobIDs, setArchivingJobIDs] = useState<Set<string>>(() => new Set());
  const [archivingAllJobs, setArchivingAllJobs] = useState(false);

  const bootStartedRef = useRef(false);
  // Monotonic sequence so stale /me responses never overwrite newer state or local mutations.
  const meSeqRef = useRef(0);
  const meAppliedRef = useRef(0);

  const bumpMutationSeq = useCallback(() => {
    meSeqRef.current += 1;
    meAppliedRef.current = meSeqRef.current;
  }, []);

  const canAccessAdmin = Boolean(user?.is_arcade_admin);
  const sessionDisplayName = user?.display_name?.trim() || "";

  const refreshMe = useCallback(
    async (isInitial: boolean) => {
      const reqID = ++meSeqRef.current;
      const data = await api.getMe();
      if (reqID < meAppliedRef.current) return;
      meAppliedRef.current = reqID;
      setLoadError("");
      setPollFailures(0);

      const nextName = data.arcade?.name || cfg.name || cfg.slug || "Stream Cab";
      setArcadeName(nextName);
      if (data.arcade?.timezone) setArcadeTimezone(data.arcade.timezone);
      setOauthConfigured(data.oauth_configured !== false);

      if (!data.authenticated || !data.user) {
        setAuthenticated(false);
        setUser(null);
        setSupportedGames([]);
        setCabs([]);
        setClips([]);
        setJobs([]);
        setAccessRequests([]);
        return;
      }

      setAuthenticated(true);
      setUser(data.user);
      setSupportedGames(data.supported_games || []);
      const nextCabs = data.cabs || [];
      setCabs(nextCabs);
      setClips(data.clips || []);
      setJobs(data.jobs || []);
      setAccessRequests(data.access_requests || []);

      if (slug) {
        document.title =
          cfg.mode === "admin" ? `${nextName} Admin · Stream Cab` : `${nextName} · Stream Cab`;
        rememberArcade(nextName);
      }

      if (isInitial) {
        if (cfg.mode === "admin") {
          setShowingAdmin(true);
        } else if (cfg.mode === "" && nextCabs.length === 0 && data.user.is_arcade_admin) {
          setShowingAdmin(true);
        }
      }
    },
    [api, cfg.mode, cfg.name, cfg.slug, rememberArcade, slug],
  );

  // One-time startup: persist recent arcade, read auth errors, load session.
  useEffect(() => {
    if (bootStartedRef.current) return;
    bootStartedRef.current = true;

    const initialName = cfg.name || cfg.slug || "Stream Cab";
    if (slug) {
      document.title =
        cfg.mode === "admin" ? `${initialName} Admin · Stream Cab` : `${initialName} · Stream Cab`;
      rememberArcade(initialName);
    }

    const run = async () => {
      try {
        if (!slug) {
          setAlertMsg("Missing arcade identifier.");
          return;
        }

        const searchParams = new URLSearchParams(window.location.search);
        const authErr = searchParams.get("auth_error");
        if (authErr) {
          setAlertMsg(
            AUTH_ERROR_MESSAGES[authErr] || `Sign-in failed (${authErr}). Try again.`,
          );
          searchParams.delete("auth_error");
          const qs = searchParams.toString();
          window.history.replaceState(
            {},
            "",
            window.location.pathname + (qs ? `?${qs}` : "") + window.location.hash,
          );
        }

        await refreshMe(true);
      } catch (err) {
        setLoadError(
          err instanceof Error
            ? `Could not reach the server: ${err.message}`
            : "Could not reach the server. Please try again.",
        );
      } finally {
        setLoading(false);
      }
    };

    void run();
  }, [cfg.mode, cfg.name, cfg.slug, refreshMe, rememberArcade, slug]);

  const handleRetryInitialLoad = useCallback(async () => {
    if (retryingLoad) return;
    setRetryingLoad(true);
    try {
      await refreshMe(true);
    } catch (err) {
      setLoadError(
        err instanceof Error
          ? `Could not reach the server: ${err.message}`
          : "Could not reach the server. Please try again.",
      );
    } finally {
      setRetryingLoad(false);
    }
  }, [refreshMe, retryingLoad]);

  // Poll /me every 3s while clips/jobs are active, 15s while approved, or 20s while pending approval.
  const hasFastPoll = hasActiveClips(clips) || hasActiveJobs(jobs);
  const approved = user?.access.status === "approved";
  const isPending = user?.access.status === "pending";
  const pollIntervalMs = hasFastPoll
    ? FAST_POLL_INTERVAL_MS
    : approved
      ? IDLE_POLL_INTERVAL_MS
      : isPending
        ? PENDING_POLL_INTERVAL_MS
        : 0;

  useEffect(() => {
    if (!authenticated || pollIntervalMs <= 0) return;
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void refreshMe(false).catch(() => {
          setPollFailures((prev) => Math.min(10, prev + 1));
        });
      }
    }, pollIntervalMs);
    return () => window.clearInterval(timer);
  }, [authenticated, pollIntervalMs, refreshMe]);

  // Refresh immediately when returning to the tab.
  useEffect(() => {
    if (!authenticated || pollIntervalMs <= 0) return;
    const onVisibilityChange = () => {
      if (document.visibilityState === "visible") {
        void refreshMe(false).catch(() => {
          setPollFailures((prev) => Math.min(10, prev + 1));
        });
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => document.removeEventListener("visibilitychange", onVisibilityChange);
  }, [authenticated, pollIntervalMs, refreshMe]);

  const handleClipsUpdated = useCallback(
    (updater: ClipItem[] | ((prev: ClipItem[]) => ClipItem[])) => {
      bumpMutationSeq();
      setClips(updater);
    },
    [bumpMutationSeq],
  );

  const handleJobsUpdated = useCallback(
    (updater: JobItem[] | ((prev: JobItem[]) => JobItem[])) => {
      bumpMutationSeq();
      setJobs(updater);
    },
    [bumpMutationSeq],
  );

  const handleCabsUpdated = useCallback(
    (updater: (prev: CabView[]) => CabView[]) => {
      bumpMutationSeq();
      setCabs(updater);
    },
    [bumpMutationSeq],
  );

  const handleSignOut = async () => {
    setSigningOut(true);
    try {
      await api.logout();
    } catch {
      // Reload even if logout request fails so session state resets cleanly.
    } finally {
      bumpMutationSeq();
      setAuthenticated(false);
      setUser(null);
      setCabs([]);
      setClips([]);
      setJobs([]);
      setSigningOut(false);
      window.location.reload();
    }
  };

  const handleDeleteAccount = async () => {
    if (deletingAccount || cfg.demo) return;
    const confirmed = await confirm({
      title: "Delete your account?",
      message:
        "This permanently deletes your Stream Cab account, display names, arcade access, YouTube connections, clips, and upload history.",
      confirmLabel: "Delete account",
      tone: "danger",
    });
    if (!confirmed) return;
    setAlertMsg("");
    setDeletingAccount(true);
    try {
      await platformAPI.deleteAccount();
      window.location.href = "/";
    } catch (err) {
      setAlertMsg(err instanceof Error ? err.message : "Could not delete your account.");
      setDeletingAccount(false);
    }
  };

  const handleNeedsReconnect = useCallback(() => {
    bumpMutationSeq();
    setUser((prev) => (prev ? { ...prev, needs_reconnect: true } : prev));
  }, [bumpMutationSeq]);

  const handleRefreshMe = useCallback(async () => {
    try {
      await refreshMe(false);
    } catch {
      setPollFailures((prev) => Math.min(10, prev + 1));
    }
  }, [refreshMe]);

  const handleAccessRequest: Act = async (change) => {
    setAlertMsg("");
    let ok = true;
    try {
      await change();
    } catch (err) {
      ok = false;
      setAlertMsg(err instanceof Error ? err.message : "That did not work.");
    }
    // Also after a failure, because another admin may have answered first.
    bumpMutationSeq();
    await handleRefreshMe();
    return ok;
  };

  const handleJoin = useCallback(
    async (displayName: string) => {
      const res = await api.join(displayName);
      bumpMutationSeq();
      setUser((prev) =>
        prev ? { ...prev, display_name: res.display_name, access: res.access } : prev,
      );
    },
    [api, bumpMutationSeq],
  );

  const handleSaveDisplayName = useCallback(
    async (trimmed: string) => {
      setAlertMsg("");
      const res = await api.updateProfile({ display_name: trimmed });
      const next = res.display_name || trimmed;
      bumpMutationSeq();
      setUser((prev) => (prev ? { ...prev, display_name: next } : prev));
      void refreshMe(false).catch(() => {});
    },
    [api, bumpMutationSeq, refreshMe],
  );

  const handleSaveUploadDefaults = useCallback(
    async (defaults: YouTubeDefaults) => {
      const res = await api.updateYouTubeDefaults(defaults);
      bumpMutationSeq();
      setUser((prev) => (prev ? { ...prev, youtube_defaults: res.youtube_defaults } : prev));
    },
    [api, bumpMutationSeq],
  );

  const handleDisconnectYouTube = useCallback(async () => {
    if (disconnectingYT) return;
    setAlertMsg("");
    setDisconnectingYT(true);
    try {
      await api.disconnectYouTube();
      bumpMutationSeq();
      setUser((prev) =>
        prev ? { ...prev, youtube_connected: false, needs_reconnect: false } : prev,
      );
      await refreshMe(false);
    } catch (err) {
      setAlertMsg(err instanceof Error ? err.message : "Could not disconnect YouTube.");
    } finally {
      setDisconnectingYT(false);
    }
  }, [api, bumpMutationSeq, disconnectingYT, refreshMe]);

  const handleRetryJob = useCallback(
    async (jobID: string) => {
      setAlertMsg("");
      setRetryingJobIDs((prev) => new Set(prev).add(jobID));
      try {
        const { job } = await api.retryJob(jobID);
        if (job) {
          handleJobsUpdated((prev) => upsertByID(prev, job));
        }
      } catch (err) {
        if (
          err instanceof APIError &&
          (err.code === "reauth_required" || err.code === "youtube_not_connected")
        ) {
          handleNeedsReconnect();
        }
        setAlertMsg(err instanceof Error ? err.message : "Retry failed.");
      } finally {
        setRetryingJobIDs((prev) => {
          const next = new Set(prev);
          next.delete(jobID);
          return next;
        });
      }
    },
    [api, handleJobsUpdated, handleNeedsReconnect],
  );

  const handleSetJobArchived = useCallback(
    async (jobID: string, archived: boolean) => {
      setAlertMsg("");
      setArchivingJobIDs((prev) => new Set(prev).add(jobID));
      try {
        const { job } = await api.setJobArchived(jobID, archived);
        if (job) {
          handleJobsUpdated((prev) => upsertByID(prev, job));
        }
      } catch (err) {
        setAlertMsg(err instanceof Error ? err.message : "Failed to update archive status.");
      } finally {
        setArchivingJobIDs((prev) => {
          const next = new Set(prev);
          next.delete(jobID);
          return next;
        });
      }
    },
    [api, handleJobsUpdated],
  );

  const handleArchiveAllJobs = useCallback(async () => {
    setAlertMsg("");
    setArchivingAllJobs(true);
    try {
      await api.archiveAllJobs();
      handleJobsUpdated((prev) =>
        prev.map((j) => (j.status === "done" && !j.archived ? { ...j, archived: true } : j)),
      );
    } catch (err) {
      setAlertMsg(err instanceof Error ? err.message : "Failed to archive uploads.");
    } finally {
      setArchivingAllJobs(false);
    }
  }, [api, handleJobsUpdated]);

  const handleArcadeUpdated = useCallback(
    (name: string) => {
      if (!name) return;
      setArcadeName(name);
      if (slug) {
        document.title =
          cfg.mode === "admin" ? `${name} Admin · Stream Cab` : `${name} · Stream Cab`;
        rememberArcade(name);
      }
    },
    [cfg.mode, rememberArcade, slug],
  );

  // Get the code early, so that the Admin button works at once.
  useEffect(() => {
    if (canAccessAdmin) void loadAdminView().catch(() => {});
  }, [canAccessAdmin]);
  const adminView = (
    <Suspense fallback={<p className="p-8 text-center text-sm text-muted">Loading…</p>}>
      <AdminView
        api={api}
        baseUrl={cfg.base_url}
        onArcadeUpdated={handleArcadeUpdated}
        onChanged={handleRefreshMe}
      />
    </Suspense>
  );

  const isAdminMode = cfg.mode === "admin";
  const isPlayerMode = cfg.mode === "player";
  const isViewingAdmin = isAdminMode || (showingAdmin && canAccessAdmin);

  const navButtonClass =
    "inline-flex min-h-11 items-center rounded-md border border-border bg-surface px-3.5 text-sm font-medium text-ink transition hover:border-border-strong hover:bg-elevated";
  const adminToggle = !canAccessAdmin ? null : isPlayerMode || isAdminMode ? (
    <a href={isAdminMode ? playerLink : adminLink} className={navButtonClass}>
      {isAdminMode ? "Player view" : "Admin"}
    </a>
  ) : (
    <button
      type="button"
      onClick={() => setShowingAdmin((prev) => !prev)}
      className={navButtonClass}
    >
      {showingAdmin ? "Player view" : "Admin"}
    </button>
  );

  const headerSubtitle = isAdminMode ? "Admin console" : "";
  const headerAction =
    authenticated && user ? (
      <div className="flex items-center gap-2.5">
        {adminToggle}
        <AccountMenu
          displayName={sessionDisplayName}
          onSaveDisplayName={handleSaveDisplayName}
          isAdminView={isViewingAdmin}
          gameTags={user.game_tags}
          supportedGames={supportedGames}
          youtubeConnected={user.youtube_connected}
          needsReconnect={user.needs_reconnect}
          connectHref={connectHref}
          youtubeDisabledHint={youtubeDisabledHint}
          disconnectingYT={disconnectingYT}
          onDisconnectYouTube={() => void handleDisconnectYouTube()}
          onEditUploadDefaults={() => setEditingUploadDefaults(true)}
          signingOut={signingOut}
          onSignOut={() => void handleSignOut()}
          deletingAccount={deletingAccount}
          onDeleteAccount={cfg.demo ? undefined : () => void handleDeleteAccount()}
        />
        {editingUploadDefaults ? (
          <UploadDefaultsDialog
            defaults={user.youtube_defaults}
            arcade={{ name: arcadeName, timezone: arcadeTimezone }}
            onSave={handleSaveUploadDefaults}
            onClose={() => setEditingUploadDefaults(false)}
          />
        ) : null}
      </div>
    ) : null;

  return (
    <main className="mx-auto max-w-4xl px-4 py-5 sm:px-6 sm:py-8">
      {onResetDemo ? <DemoBanner isAdmin={isAdminMode} onReset={onResetDemo} /> : null}

      <BrandHeader
        title={arcadeName}
        subtitle={headerSubtitle}
        href={isAdminMode ? "/admin" : "/"}
        action={headerAction}
      />

      {alertMsg ? (
        <div
          role="alert"
          className="mb-5 flex items-start justify-between gap-3 rounded-lg border border-danger/35 bg-danger/10 px-4 py-3 text-sm text-danger-ink"
        >
          <span>{alertMsg}</span>
          <button
            type="button"
            onClick={() => setAlertMsg("")}
            className="shrink-0 text-xs font-medium text-danger-ink hover:text-ink"
          >
            Dismiss
          </button>
        </div>
      ) : null}

      {/* AdminView has its own copy. */}
      {canAccessAdmin && !isViewingAdmin && accessRequests.length > 0 ? (
        <div className="mb-5">
          <AccessRequests
            api={api}
            players={accessRequests}
            act={handleAccessRequest}
            heading="h2"
          />
        </div>
      ) : null}

      {authenticated && pollFailures >= 2 ? (
        <div
          role="status"
          className="mb-5 flex flex-wrap items-center justify-between gap-3 rounded-lg border border-warn/40 bg-warn/12 px-4 py-3 text-sm text-warn-ink"
        >
          <span>Connection lost. Status may be out of date.</span>
          <button
            type="button"
            onClick={() => void handleRefreshMe()}
            className="inline-flex min-h-11 shrink-0 items-center justify-center rounded-md border border-warn/45 bg-warn/15 px-3.5 text-sm font-medium text-warn-ink transition hover:bg-warn/25"
          >
            Retry now
          </button>
        </div>
      ) : null}

      {loading ? (
        <div className="rounded-lg border border-border bg-surface p-8 text-center text-sm text-muted">
          Loading…
        </div>
      ) : loadError && !authenticated ? (
        <section
          role="alert"
          className="rounded-lg border border-danger/35 bg-surface p-6 sm:p-8"
        >
          <h2 className="text-lg font-semibold text-ink">Unable to connect</h2>
          <p className="mt-2 text-sm leading-relaxed text-muted">{loadError}</p>
          <button
            type="button"
            disabled={retryingLoad}
            onClick={() => void handleRetryInitialLoad()}
            className="mt-5 inline-flex min-h-11 items-center justify-center rounded-md bg-accent px-5 text-sm font-medium text-on-accent transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle"
          >
            {retryingLoad ? "Retrying…" : "Retry"}
          </button>
        </section>
      ) : !authenticated || !user ? (
        <section className="rounded-lg border border-border bg-surface p-6 sm:p-8">
          <h2 className="text-xl font-semibold text-ink">
            Your songs, clipped automatically
          </h2>
          <p className="mt-2.5 max-w-xl text-sm leading-relaxed text-muted">
            Sign in with Google to get private clips of the songs you play. Clips
            delete by themselves after a time the arcade sets (24 hours by default). Stream Cab
            never asks for your email, name, or profile photo.
          </p>

          {!oauthConfigured ? (
            <div
              role="status"
              className="mt-4 rounded-md border border-warn/35 bg-warn/10 px-4 py-3 text-xs leading-relaxed text-warn-ink"
            >
              Google OAuth is not configured on this server yet. Set{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono">GOOGLE_CLIENT_ID</code>{" "}
              and{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono">GOOGLE_CLIENT_SECRET</code>{" "}
              and refresh this page.
            </div>
          ) : (
            <div className="mt-6">
              <a
                href={authHref}
                className="inline-flex min-h-11 w-full items-center justify-center gap-2.5 rounded-md bg-white px-5 text-sm font-semibold text-[#1f1f1f] transition hover:bg-[#e8eaed] sm:w-auto"
              >
                <GoogleIcon />
                <span>Sign in with Google</span>
              </a>
            </div>
          )}
        </section>
      ) : isAdminMode ? (
        canAccessAdmin ? (
          adminView
        ) : (
          <section className="rounded-lg border border-border bg-surface p-6">
            <h2 className="text-base font-semibold text-ink">Admin access required</h2>
            <p className="mt-2 text-sm text-muted">
              This account isn&apos;t an admin for this arcade. Ask an arcade owner for a co-admin
              invite code (redeemable at{" "}
              <a href="/admin" className="text-accent underline hover:text-accent-hover">
                /admin
              </a>
              ), or open the player view.
            </p>
            <a
              href={playerLink}
              className="mt-4 inline-flex min-h-11 items-center rounded-md bg-accent px-4 text-sm font-medium text-on-accent transition hover:bg-accent-hover"
            >
              Open player view
            </a>
          </section>
        )
      ) : showingAdmin && canAccessAdmin ? (
        adminView
      ) : approved && cabs.length === 0 ? (
        <section className="rounded-lg border border-border bg-surface p-6 text-center">
          <h2 className="text-base font-semibold text-ink">No cabs yet</h2>
          <p className="mt-2 text-sm text-muted">
            No cabs have been added to {arcadeName} yet. Ask an arcade admin to add one.
          </p>
        </section>
      ) : (
        <PlayerView
          api={api}
          slug={slug}
          timezone={arcadeTimezone}
          arcadeName={arcadeName}
          displayName={sessionDisplayName}
          access={user.access}
          cabs={cabs}
          clips={clips}
          jobs={jobs}
          youtubeConnected={user.youtube_connected}
          needsReconnect={user.needs_reconnect}
          gameTags={user.game_tags}
          youtubeDisabledHint={youtubeDisabledHint}
          youtubeDefaults={user.youtube_defaults}
          retryingJobIDs={retryingJobIDs}
          onRetryJob={(id) => void handleRetryJob(id)}
          onClipsUpdated={handleClipsUpdated}
          onJobsUpdated={handleJobsUpdated}
          onCabsUpdated={handleCabsUpdated}
          onNeedsReconnect={handleNeedsReconnect}
          onJoin={handleJoin}
          onRefreshMe={handleRefreshMe}
          onAlert={setAlertMsg}
        />
      )}

      {authenticated && user && !isViewingAdmin ? (
        <PastUploads
          jobs={jobs}
          connectHref={connectHref}
          retryingJobIDs={retryingJobIDs}
          archivingJobIDs={archivingJobIDs}
          archivingAllJobs={archivingAllJobs}
          onRetryJob={(id) => void handleRetryJob(id)}
          onSetJobArchived={(id, archived) => void handleSetJobArchived(id, archived)}
          onArchiveAllJobs={() => void handleArchiveAllJobs()}
        />
      ) : null}

      <footer className="mt-10 flex flex-wrap items-center justify-center gap-x-3 gap-y-1 border-t border-border/60 pt-4 text-center text-xs text-subtle">
        <a href="/privacy" className="transition hover:text-muted hover:underline">
          Privacy Policy
        </a>
        <span aria-hidden="true">·</span>
        <a href="/terms" className="transition hover:text-muted hover:underline">
          Terms of Service
        </a>
        {cfg.version ? (
          <>
            <span aria-hidden="true">·</span>
            <span>{cfg.version}</span>
          </>
        ) : null}
      </footer>
      {confirmDialog}
    </main>
  );
}

async function start(el: HTMLElement) {
  const cfg = parseHubPageConfig();
  // Loaded only here, so that real arcades never download the demo.
  const onResetDemo = cfg.demo ? (await import("../demo/install")).installDemo(cfg) : undefined;
  createRoot(el).render(
    <StrictMode>
      <ArcadeApp onResetDemo={onResetDemo} />
    </StrictMode>,
  );
}

const rootEl = document.getElementById("root");
if (rootEl) {
  reloadWhenCodeIsGone();
  void start(rootEl);
}
