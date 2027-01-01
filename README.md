# Stream Cab

A private arcade DVR and automatic clip recorder for rhythm-game and arcade communities. Players watch live cabinet footage from their phone, get clips of their songs saved automatically, cut custom clips up to 4 hours long, and optionally send them straight to their own YouTube channel—without sharing their email address.

## Try the Live Demo

Explore Stream Cab with no account or cabinet required:

- **Player view:** [https://stream.cab/a/demo](https://stream.cab/a/demo) — scrub the live DVR timeline, browse detected songs, and cut clips.
- **Admin view:** [https://stream.cab/admin/demo](https://stream.cab/admin/demo) — preview player approvals, cabinet health, and remote controls.

## Features

- **Automatic song clips & detection:** Link your in-game tag (for supported games like Pump It Up) and Stream Cab detects songs, charts, scores, and pass/fail results automatically—saving clips of your plays with no manual cutting. Basic Mode sessions appear cleanly on the timeline too.
- **Live DVR playback & timeline scrubbing:** Watch and rewind hours of cabinet video from your phone with a zoomable audio waveform, visual thumbnail strip, and clickable song markers.
- **Custom clips up to 4 hours:** Drag start and end handles or tap quick presets (**Last 2m / 5m / 15m / 30m**) to save clips up to 4 hours long. Preview and download in the browser; clips expire automatically after your arcade's retention period (24 hours by default, up to 30 days).
- **YouTube uploads:** Optionally connect YouTube per arcade to send clips directly to your personal channel. Choose the title, description, and visibility (unlisted by default), save your own defaults and title format per arcade, with live upload progress and archiving.
- **Privacy-first access:** Sign in with Google without sharing your email address, real name, or profile picture—pick your own display name per arcade. Arcades are unlisted and approval-only, and you can disconnect YouTube or delete your account anytime.
- **Multi-cabinet arcade & player management:** Run multiple cabinets under one arcade link, approve or block players by display name (with pending requests surfaced right at the top of the player page for admins), toggle per-player **Auto-save** and **Live view** permissions, and invite co-admins with one-time codes.
- **Remote cabinet controls:** Monitor cabinet and recording health remotely, switch low-bandwidth live preview on or off without lowering clip quality, toggle recording, apply recommended recording settings in one click, set live-view and clip retention with live disk-space estimates, and safely restart a cabinet from the dashboard.

## For Players

Everything runs in your phone's browser—no app install or arcade PC login needed.

1. **Open your arcade's link:** Visit `https://stream.cab/a/<slug>` shared by your arcade organizer, or enter the slug at [https://stream.cab](https://stream.cab).
2. **Sign in with Google:** No email address, name, or profile photo is shared with Stream Cab or your arcade.
3. **Request access:** Pick a display name your arcade admin will recognize.
4. **Get approved & link your game tag:** Once approved, songs played under your linked game tag are saved automatically when **Auto-save** is enabled.
5. **Watch, clip, and share:** If **Live view** is enabled for you, scrub the timeline and extract custom clips up to **4 hours** long (clips over `14:55` show a reminder in case your YouTube account isn't verified for uploads over 15 minutes). Download clips directly or upload them to YouTube with the title, description, and visibility you choose.

See `/privacy` and `/terms` on your instance for full privacy details.

## For Arcade Operators

One arcade supports multiple cabinets, each with its own live status, storage limits, and recording controls.

1. **Create your arcade:** Open [https://stream.cab/admin](https://stream.cab/admin), sign in with Google, and redeem a one-time invite code from your instance operator. Optionally generate one-time invite codes to add co-admins.
2. **Add cabinets & run setup:** Create a cabinet in the admin dashboard, copy its one-time token, and run the Windows setup wizard on the cabinet PC to connect OBS automatically.
3. **Adjust storage & recording remotely:** Open any online cabinet on `/admin/<slug>` to set live-view retention (1–24 hours), saved clip retention (1–30 days), per-player clip limits (10–500), recording on/off, split length, and recommended recording settings—with live free-space estimates.
4. **Approve players:** Review pending access requests at the top of `/a/<slug>` or inside `/admin/<slug>`, and manage **Auto-save** and **Live view** per player.

For Windows installation commands, OBS setup details, troubleshooting logs, and self-hosting instructions, see the [Technical Guide](docs/technical-guide.md).

## Documentation

- [Technical Guide & Local Development](docs/technical-guide.md) — architecture, Windows/OBS setup, logs, self-hosting quickstart, and dev commands
- [Self-Hosting Guide](docs/self-hosting.md) — full VPS deployment, backups, TLS, and environment reference
- [Public Demo Setup](docs/demo.md) — hosting your own `/a/demo` instance
- [Design Document](DESIGN.md) — architecture and design decisions
- [Rules for Contributors & Coding Agents](AGENTS.md) — read this before changing the code
