import { type FormEvent, useEffect, useId, useMemo, useRef, useState } from "react";
import type { GameProfile } from "../types";
import { HintButton } from "./HintButton";

export interface AccountMenuProps {
  displayName: string;
  onSaveDisplayName: (name: string) => Promise<void>;
  // Player-only props (omit when in admin mode).
  isAdminView?: boolean;
  gameTags?: Record<string, string>;
  supportedGames?: GameProfile[];
  youtubeConnected?: boolean;
  needsReconnect?: boolean;
  connectHref?: string;
  /** Set where YouTube cannot be used, to say why. */
  youtubeDisabledHint?: string;
  disconnectingYT?: boolean;
  onDisconnectYouTube?: () => void;
  onEditUploadDefaults?: () => void;
  signingOut: boolean;
  onSignOut: () => void;
  deletingAccount?: boolean;
  onDeleteAccount?: () => void;
}

export function AccountMenu({
  displayName,
  onSaveDisplayName,
  isAdminView = false,
  gameTags,
  supportedGames = [],
  youtubeConnected = false,
  needsReconnect = false,
  connectHref = "",
  youtubeDisabledHint,
  disconnectingYT = false,
  onDisconnectYouTube,
  onEditUploadDefaults,
  signingOut,
  onSignOut,
  deletingAccount = false,
  onDeleteAccount,
}: AccountMenuProps) {
  const [open, setOpen] = useState(false);
  const [isMobile, setIsMobile] = useState(() =>
    typeof window !== "undefined" ? window.matchMedia("(max-width: 639px)").matches : false,
  );
  const [editingName, setEditingName] = useState(false);
  const [nameDraft, setNameDraft] = useState("");
  const [savingName, setSavingName] = useState(false);
  const [nameError, setNameError] = useState("");

  const panelId = useId();
  const nameErrorId = useId();
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  const panelRef = useRef<HTMLDivElement | null>(null);
  const wasOpenRef = useRef(false);

  const closeMenu = () => {
    setOpen(false);
  };

  // Restore focus to trigger when closed.
  useEffect(() => {
    if (wasOpenRef.current && !open) {
      triggerRef.current?.focus();
    } else if (open) {
      panelRef.current?.focus({ preventScroll: true });
    }
    wasOpenRef.current = open;
  }, [open]);

  useEffect(() => {
    const mq = window.matchMedia("(max-width: 639px)");
    const onChange = () => setIsMobile(mq.matches);
    onChange();
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);

  // Close on Escape and outside click; trap focus when open as a mobile modal sheet.
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        setOpen(false);
        return;
      }
      if (e.key === "Tab" && isMobile && panelRef.current) {
        const focusables = Array.from(
          panelRef.current.querySelectorAll<HTMLElement>(
            'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])',
          ),
        );
        if (focusables.length === 0) return;
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        const active = document.activeElement as HTMLElement | null;
        if (e.shiftKey) {
          if (active === first || active === panelRef.current || !panelRef.current.contains(active)) {
            e.preventDefault();
            last.focus();
          }
        } else if (active === last || !panelRef.current.contains(active)) {
          e.preventDefault();
          first.focus();
        }
      }
    };
    const onPointerDown = (e: MouseEvent | TouchEvent) => {
      const target = e.target as Node;
      if (
        panelRef.current &&
        !panelRef.current.contains(target) &&
        triggerRef.current &&
        !triggerRef.current.contains(target)
      ) {
        setOpen(false);
      }
    };
    document.addEventListener("keydown", onKeyDown);
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("touchstart", onPointerDown);
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("touchstart", onPointerDown);
    };
  }, [isMobile, open]);

  const gameNameByID = useMemo(
    () => new Map(supportedGames.map((g) => [g.id, g.name])),
    [supportedGames],
  );
  const linkedTags = Object.entries(gameTags || {}).filter(([, tag]) => Boolean(tag?.trim()));
  const ytConnectedClean = youtubeConnected && !needsReconnect;

  const handleSubmitName = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (savingName) return;
    const trimmed = nameDraft.trim();
    if (!trimmed) {
      setNameError("Enter 1–40 characters.");
      return;
    }
    setSavingName(true);
    setNameError("");
    try {
      await onSaveDisplayName(trimmed);
      setEditingName(false);
    } catch (err) {
      setNameError(err instanceof Error ? err.message : "Could not update display name.");
    } finally {
      setSavingName(false);
    }
  };

  const avatarInitial = displayName ? displayName.charAt(0).toUpperCase() : "";

  return (
    <div className="relative">
      <button
        ref={triggerRef}
        type="button"
        aria-label="Account menu"
        aria-haspopup="dialog"
        aria-expanded={open}
        aria-controls={panelId}
        onClick={() => setOpen((prev) => !prev)}
        className="flex h-11 w-11 items-center justify-center rounded-md border border-border-strong bg-elevated text-sm font-semibold text-ink transition hover:bg-border focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
      >
        {avatarInitial ? (
          avatarInitial
        ) : (
          <svg
            className="h-5 w-5"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.8"
            aria-hidden="true"
          >
            <circle cx="12" cy="8" r="4" />
            <path d="M4 20c1.8-4 14.2-4 16 0" strokeLinecap="round" />
          </svg>
        )}
      </button>

      {open ? (
        <>
          {/* Mobile backdrop */}
          <div
            aria-hidden="true"
            onClick={closeMenu}
            className="fixed inset-0 z-40 bg-black/60 sm:hidden"
          />

          <div
            ref={panelRef}
            id={panelId}
            role="dialog"
            aria-modal={isMobile ? true : undefined}
            aria-label="Account"
            tabIndex={-1}
            className="fixed inset-x-0 bottom-0 z-50 max-h-[85vh] overflow-y-auto rounded-t-lg border border-border-strong bg-surface p-4 pb-[max(1rem,env(safe-area-inset-bottom))] shadow-float focus:outline-none sm:absolute sm:inset-x-auto sm:top-full sm:right-0 sm:bottom-auto sm:mt-2 sm:w-96 sm:pb-4 sm:rounded-lg"
          >
            {/* Header + display name */}
            <div className="space-y-3 border-b border-border pb-3.5">
              <div className="flex items-start justify-between gap-2">
                <div className="min-w-0 flex-1">
                  <div className="text-xs font-medium text-subtle">
                    Display name
                  </div>
                  {editingName ? (
                    <form onSubmit={(e) => void handleSubmitName(e)} className="mt-1.5 space-y-2">
                      <input
                        type="text"
                        required
                        minLength={1}
                        maxLength={40}
                        autoFocus
                        value={nameDraft}
                        onChange={(e) => setNameDraft(e.target.value)}
                        placeholder="Display name"
                        aria-label="Display name"
                        aria-invalid={Boolean(nameError)}
                        aria-describedby={nameError ? nameErrorId : undefined}
                        className="min-h-11 w-full rounded-md border border-control bg-bg px-3 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                      />
                      {nameError ? (
                        <p id={nameErrorId} role="alert" className="text-xs text-danger-ink">
                          {nameError}
                        </p>
                      ) : null}
                      <div className="flex items-center gap-2">
                        <button
                          type="submit"
                          disabled={savingName}
                          className="inline-flex min-h-11 flex-1 items-center justify-center rounded-md bg-accent px-3 text-sm font-medium text-on-accent transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle"
                        >
                          {savingName ? "Saving…" : "Save"}
                        </button>
                        <button
                          type="button"
                          disabled={savingName}
                          onClick={() => {
                            setEditingName(false);
                            setNameError("");
                          }}
                          className="inline-flex min-h-11 flex-1 items-center justify-center rounded-md border border-border bg-bg px-3 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
                        >
                          Cancel
                        </button>
                      </div>
                    </form>
                  ) : (
                    <div className="mt-0.5 flex items-center gap-2">
                      <span className="truncate text-sm font-semibold text-ink">
                        {displayName || "Not set"}
                      </span>
                      <button
                        type="button"
                        onClick={() => {
                          setNameDraft(displayName);
                          setNameError("");
                          setEditingName(true);
                        }}
                        className="inline-flex min-h-8 pointer-coarse:min-h-11 shrink-0 items-center rounded-md border border-border bg-bg px-2.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
                      >
                        {displayName ? "Edit" : "Set name"}
                      </button>
                    </div>
                  )}
                </div>

                <button
                  type="button"
                  aria-label="Close account menu"
                  onClick={closeMenu}
                  className="-mr-1 -mt-1 flex h-11 w-11 shrink-0 items-center justify-center rounded-md text-muted transition hover:bg-elevated hover:text-ink"
                >
                  <svg
                    className="h-5 w-5"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="2"
                    aria-hidden="true"
                  >
                    <path d="M6 6l12 12M18 6L6 18" strokeLinecap="round" />
                  </svg>
                </button>
              </div>
            </div>

            {!isAdminView ? (
              <>
                {/* Linked game tags */}
                <div className="space-y-1.5 border-b border-border py-3.5">
                  <div className="text-xs font-medium text-subtle">
                    Game tags
                  </div>
                  {linkedTags.length > 0 ? (
                    <div className="flex flex-wrap gap-1.5">
                      {linkedTags.map(([gameID, tag]) => (
                        <span
                          key={gameID}
                          className="inline-flex items-center gap-1 rounded-sm bg-elevated px-2 py-1 text-xs text-ink"
                        >
                          <span className="text-muted">
                            {gameNameByID.get(gameID) || gameID}:
                          </span>
                          <span className="font-mono font-medium">{tag}</span>
                        </span>
                      ))}
                    </div>
                  ) : (
                    <p className="text-xs text-muted">Not linked: ask an arcade admin</p>
                  )}
                </div>

                {/* YouTube connection */}
                <div className="space-y-2 border-b border-border py-3.5">
                  <div className="text-xs font-medium text-subtle">
                    YouTube
                  </div>
                  {youtubeDisabledHint ? (
                    <div className="flex gap-2">
                      <HintButton
                        label="Switch channel"
                        hint={youtubeDisabledHint}
                        className="flex-1"
                      />
                      <HintButton
                        label="Disconnect"
                        hint={youtubeDisabledHint}
                        className="flex-1"
                      />
                    </div>
                  ) : ytConnectedClean ? (
                    <div className="space-y-2">
                      <div className="flex items-center gap-2 text-xs text-muted">
                        <span className="h-2 w-2 rounded-full bg-ok" aria-hidden="true" />
                        <span>Connected for this arcade</span>
                      </div>
                      <div className="flex flex-wrap gap-2">
                        {connectHref ? (
                          <a
                            href={connectHref}
                            className="inline-flex min-h-11 flex-1 items-center justify-center rounded-md border border-border-strong bg-elevated px-3 text-sm font-medium text-ink transition hover:bg-border"
                          >
                            Switch channel
                          </a>
                        ) : null}
                        {onDisconnectYouTube ? (
                          <button
                            type="button"
                            disabled={disconnectingYT}
                            onClick={onDisconnectYouTube}
                            className="inline-flex min-h-11 flex-1 items-center justify-center rounded-md border border-border bg-bg px-3 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-55"
                          >
                            {disconnectingYT ? "Disconnecting…" : "Disconnect"}
                          </button>
                        ) : null}
                      </div>
                      {onEditUploadDefaults ? (
                        <button
                          type="button"
                          aria-haspopup="dialog"
                          onClick={() => {
                            closeMenu();
                            onEditUploadDefaults();
                          }}
                          className="inline-flex min-h-11 w-full items-center justify-center rounded-md border border-border bg-bg px-3 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
                        >
                          Upload defaults
                        </button>
                      ) : null}
                    </div>
                  ) : (
                    <div className="space-y-2">
                      {needsReconnect ? (
                        <p className="text-xs text-warn-ink">
                          Reconnect YouTube to keep uploading clips here.
                        </p>
                      ) : (
                        <p className="text-xs text-muted">
                          Connect a personal or Brand Account for this arcade.
                        </p>
                      )}
                      {connectHref ? (
                        <a
                          href={connectHref}
                          className="inline-flex min-h-11 w-full items-center justify-center rounded-md bg-accent px-3 text-sm font-medium text-on-accent transition hover:bg-accent-hover"
                        >
                          Connect YouTube
                        </a>
                      ) : null}
                    </div>
                  )}
                </div>

              </>
            ) : null}

            {/* Sign out */}
            <div className="mt-2 space-y-1">
              <button
                type="button"
                disabled={signingOut || deletingAccount}
                onClick={onSignOut}
                className="flex min-h-11 w-full items-center rounded-md px-3 text-left text-sm font-medium text-muted transition hover:bg-elevated hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
              >
                {signingOut ? "Signing out…" : "Sign out"}
              </button>
              {onDeleteAccount ? (
                <button
                  type="button"
                  disabled={signingOut || deletingAccount}
                  onClick={onDeleteAccount}
                  className="flex min-h-11 w-full items-center rounded-md px-3 text-left text-sm font-medium text-danger-ink transition hover:bg-danger/15 hover:text-danger-ink disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {deletingAccount ? "Deleting account…" : "Delete account"}
                </button>
              ) : null}
            </div>
          </div>
        </>
      ) : null}
    </div>
  );
}
