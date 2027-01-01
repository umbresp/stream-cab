# Self-Hosting Stream Cab

This guide walks through deploying your own multi-tenant Stream Cab instance on an **Ubuntu VPS (`systemd` + Caddy) + Google Cloud Firestore** (for example at `https://example.com`).

## 1. Prerequisites

**`mise` is the only local tool prerequisite.** All other tooling (`go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, and a hermetic `gcloud` isolated under `.gcloud/`) is pinned in [`mise.toml`](../mise.toml).

You will need:
- An Ubuntu x86_64 VPS with `systemd`, root SSH key login, and at least 5+ GB free disk for the bounded 4 GB LRU media relay cache
- A Google Cloud project with Firestore (Native mode) and Secret Manager enabled
- A public domain name (e.g., `https://example.com`) pointing to your VPS

Install the pinned toolchain and web dependencies:

```bash
mise install
mise run web:install
```

---

## 2. `fnox` + `age` Secrets Setup

Project configuration and encrypted secrets live in [`fnox.toml`](../fnox.toml) using `age` encryption. Ciphertext committed to git is safe; only holders of the matching private key (`~/.config/fnox/stream-cab-age.txt`, or the `FNOX_AGE_KEY` secret in GitHub Actions) can decrypt it.

1. Generate a dedicated `age` identity (skip if you already have one in `fnox.toml`):
   ```bash
   mise run secrets:keygen
   ```
   - Save the contents of `~/.config/fnox/stream-cab-age.txt` in your password manager.
   - Copy the printed public recipient (`age1...` or `age1pq1...`) into `[providers.age].recipients` in `fnox.toml`.

2. Set your core deployment values:
   ```bash
   fnox set HUB_GCP_PROJECT_ID     # your GCP project ID
   fnox set HUB_BASE_URL           # e.g. https://example.com
   fnox set HUB_CONTACT_EMAIL      # public contact email shown on /privacy and /terms
   fnox set HUB_VPS_HOST           # VPS hostname or IP (root SSH key login)
   fnox set HUB_VPS_TLS_MODE       # acme (after DNS points to VPS), file, or internal
   ```
   *(No super-admin env var is needed—on first startup with zero super-admins, the server logs a one-time `SA-XXXX-XXXX` bootstrap invite code. See [Bootstrapping Your First Super-Admin](#bootstrapping-your-first-super-admin).)*

3. Check that your `fnox` configuration parses cleanly:
   ```bash
   mise run secrets:list
   ```

---

## 3. Optional: Cloudflare DMARC Token

If your domain uses Cloudflare nameservers, store a scoped API token so `mise run cf:dmarc` can manage your `_dmarc` TXT record:

```bash
mise run fnox:store-cloudflare-token
```

The guided script prompts for a **Zone → DNS → Edit** token scoped to your specific zone, verifies it against the Cloudflare API, and encrypts it into `fnox.toml` as `HUB_CLOUDFLARE_API_TOKEN`.

---

## 4. Google OAuth 2.0 Web Client (`openid` + `youtube.upload` Only)

Stream Cab requests **zero Google PII**—only `openid` for sign-in and `https://www.googleapis.com/auth/youtube.upload` when a player opts to upload directly to YouTube. **`email` and `profile` are NOT requested.**

Set `HUB_BASE_URL` first, then run:

```bash
mise run fnox:store-gcloud-api-credentials
```

Configure the Google Auth Platform consent screen and Web Client using the exact values printed by the script:
- **Branding links:**
  - Home page: `https://example.com`
  - Privacy policy: `https://example.com/privacy`
  - Terms of service: `https://example.com/terms`
- **Data Access scopes (add ONLY these two — do NOT add `email` or `profile`):**
  - `openid`
  - `https://www.googleapis.com/auth/youtube.upload`
- **Audience:** Click **Publish App** and confirm so the app is **In production**. Leaving it in **Testing** blocks everyone with `Error 403: access_denied` unless manually listed as a Test User.
- **OAuth 2.0 Web application client:**
  - Authorized JavaScript origin: `https://example.com`
  - Authorized redirect URI: `https://example.com/auth/google/callback`

Provide the downloaded `client_secret_*.json` file (or paste the ID and secret). Both values are encrypted into `fnox.toml` as `HUB_GOOGLE_CLIENT_ID` and `HUB_GOOGLE_CLIENT_SECRET`.

---

## 5. GCP One-Time Setup & Super-Admin Bootstrap

Sign in to Google Cloud inside the project's hermetic `.gcloud/` directory:

```bash
mise run gcloud:auth
```

Enable Firestore, Secret Manager, and the YouTube Data API, create the `(default)` Firestore database if needed, create the `stream-cab-vps` service account (Firestore-only), and create the `stream-cab-encryption-key` secret once (replace `PROJECT_ID` and `REGION`):

```bash
mise x -- gcloud services enable firestore.googleapis.com secretmanager.googleapis.com youtube.googleapis.com --project=PROJECT_ID
mise x -- gcloud firestore databases create --location=us-central1 --type=firestore-native --project=PROJECT_ID
mise x -- gcloud iam service-accounts create stream-cab-vps --project=PROJECT_ID
mise x -- gcloud projects add-iam-policy-binding PROJECT_ID \
  --member=serviceAccount:stream-cab-vps@PROJECT_ID.iam.gserviceaccount.com \
  --role=roles/datastore.user --condition=None
openssl rand -hex 32 | tr -d '\n' | mise x -- gcloud secrets create stream-cab-encryption-key \
  --data-file=- --project=PROJECT_ID
```

Then deploy to your VPS (see [Section 9](#9-deploy-to-the-vps)):

```bash
mise run deploy
```

(`mise run vps:deploy` is an alias for `mise run deploy`.)

### Bootstrapping Your First Super-Admin

Super-admins are stored directly in the database (Firestore `platform_config/singleton` or SQLite `super_admins`). When the server starts with zero super-admins configured, it logs a one-time `SA-XXXX-XXXX` bootstrap invite code:

1. After your first deploy, run:
   ```bash
   mise run vps:bootstrap-code
   ```
   (When running locally, check stdout from `mise run dev`.)
2. Copy the printed `SA-XXXX-XXXX` bootstrap invite code.
3. Visit `https://example.com/super-admin` and sign in with Google (`openid` only).
4. Enter the code under **Claim Super-Admin access**.

Once redeemed, the bootstrap code (and any other unredeemed system bootstrap code) is immediately invalidated. On `/super-admin`, the **Super-Admins** section mints one-time `SA-` invite codes to add co-super-admins (redeemed under **Claim Super-Admin access** on the same page) and removes super-admins (at least one must remain). The **Arcades** section issues one-time `AR-` arcade creation invite codes.

---

## 6. Google OAuth Verification Checklist

Publishing your app on the **Audience** screen immediately enables production sign-in for up to **100 lifetime unique users** (with a one-time "Google hasn't verified this app" screen; personal YouTube accounts work, while Brand Accounts require verification).

To remove the 100-user cap, hide the warning screen, and support YouTube Brand Accounts, complete Google's free **Sensitive Scope verification** for `https://www.googleapis.com/auth/youtube.upload`:

- [ ] **Homepage live** at `https://example.com` clearly describing what Stream Cab does and linking to the Privacy Policy and Terms of Service.
- [ ] **Privacy Policy live** at `https://example.com/privacy` explaining `openid` + optional `youtube.upload` (no `email` or `profile` collected), encrypted token storage, local cab media storage with temporary VPS relay caching, and user data deletion/revocation steps.
- [ ] **Terms of Service live** at `https://example.com/terms`.
- [ ] **Domain verified** in Google Search Console under the same Google account that owns the GCP project.
- [ ] **Branding matches** the exact app name, logo (optional), support email, and links (`https://example.com`, `/privacy`, `/terms`).
- [ ] **Scopes minimized** to ONLY `openid` and `https://www.googleapis.com/auth/youtube.upload` (do **not** request `email`, `profile`, or unused sensitive/restricted scopes).
- [ ] **Demo video recorded** (unlisted YouTube video) showing:
  1. Navigating to your homepage and clicking **Sign in with Google** (`openid`).
  2. Scrubbing a cabinet's 5-second sprite-sheet timeline and extracting a private MP4 clip.
  3. Connecting `youtube.upload` on the Google OAuth consent screen (clearly showing the URL bar, app name, and `youtube.upload` scope in English).
  4. Uploading the clip as an unlisted video and confirming it appears on the user's YouTube channel.
- [ ] **Scope justification written** concisely explaining why `youtube.upload` is needed (uploading the player's own extracted arcade clip, with the title, description, and visibility they choose, directly to their personal YouTube channel).

---

## 7. Environment Variable Reference

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `STORE_BACKEND` | No | `firestore` if `GCP_PROJECT_ID` is set, else `sqlite` | Persistence backend (`firestore` or `sqlite`). |
| `GCP_PROJECT_ID` | Firestore only | — | GCP project hosting Firestore. |
| `FIRESTORE_DATABASE_ID` | No | `(default)` | Optional Firestore database ID. |
| `PUBLIC_BASE_URL` | Production | `http://localhost:<PORT>` | Public origin used for OAuth callbacks and links (e.g., `https://example.com`). |
| `CONTACT_EMAIL` | No | — | Optional public support/privacy email shown on `/privacy` and `/terms` (forwarded from `HUB_CONTACT_EMAIL` during deploy). VPS deploys require `HUB_CONTACT_EMAIL`. |
| `GOOGLE_CLIENT_ID` | Yes (for OAuth) | — | Google OAuth 2.0 Web Client ID (Secret Manager in prod). |
| `GOOGLE_CLIENT_SECRET` | Yes (for OAuth) | — | Google OAuth 2.0 Web Client Secret (Secret Manager in prod). |
| `ENCRYPTION_KEY_HEX` | Production | auto-generated file in `DATA_DIR` | 32-byte (64 hex chars) AES-256-GCM key for encrypting YouTube refresh tokens (`HUB_ENCRYPTION_KEY_HEX` in `fnox.toml`, falling back to `stream-cab-encryption-key` in Secret Manager if unset). |
| `CACHE_DIR` | No | `<DATA_DIR>/cache` | Directory for the bounded VPS LRU media relay cache (HLS segments, filmstrips, clips). |
| `DEMO_ASSETS_URL`, `DEMO_ASSETS_SHA256` | No | — | Footage for the [public demo](demo.md) at `/a/demo`, and its checksum (forwarded from `HUB_DEMO_ASSETS_URL` and `HUB_DEMO_ASSETS_SHA256` during deploy). The demo is off without them. |
| `DEMO_ASSETS_DIR` | No | — | Unpacked demo footage to use instead of a download, for local development. |
| `CACHE_MAX_BYTES` | No | `4294967296` (4 GiB) | Max disk size in bytes for the VPS LRU media relay cache. |
| `GITHUB_REPO` | No | `kevinmost/stream-cab` | GitHub repository (`owner/repo`) used for daemon installer links and release tag lookup. |
| `DATA_DIR` | Local / VPS | `./data-server` | Directory for SQLite DB (local) and the bounded LRU media cache (`<DATA_DIR>/cache`). |
| `LISTEN_ADDR` | No | `""` (all interfaces) | Bind address for the HTTP server (the VPS systemd unit sets `127.0.0.1` so only Caddy can reach it). |
| `PORT` | No | `8080` | HTTP listen port. |
| `COOKIE_SECURE` | No | `true` when `PUBLIC_BASE_URL` is `https://` | Override `Secure` attribute on session/OAuth cookies. |
| `DAEMON_IDLE_POLL_SEC` | No | `15` | Daemon heartbeat interval when no viewer or active work is queued. |
| `DAEMON_ACTIVE_POLL_SEC` | No | `2` | Daemon heartbeat interval when a timeline, clip, or command is active. |
| `LOG_LEVEL` | No | `info` | Structured JSON log verbosity (`debug`, `info`, `warn`, `error`). |

### Useful Operations

```bash
mise run deploy            # build and deploy the committed release to the VPS (`mise run vps:deploy` alias)
mise run logs              # list arcades and cabs, or with options read their diagnostic log
mise run vps:logs          # read the last 100 stream-cab log lines from the VPS
mise run vps:bootstrap-code # fetch the one-time SA-XXXX-XXXX bootstrap code from VPS logs
mise run secrets:check     # verify fnox secrets resolve cleanly
mise run dev               # run cmd/server locally with SQLite + fnox secrets
```

---

## 8. Deploy to the VPS

`mise run vps:deploy` builds the committed code, installs it on your own Ubuntu server behind [Caddy](../deploy/vps/Caddyfile.template), and leaves DNS alone.

### VPS Requirements

- Ubuntu on x86_64 with systemd. The end-to-end install test targets Ubuntu 26.04; other releases are untested.
- SSH key login for `root` that works without a prompt. Connect once by hand with `ssh root@203.0.113.10` and verify the host key fingerprint (for example, against your provider's console) so it is in `known_hosts`.
- A firewall allowing inbound TCP **22, 80 and 443 only**. The VPS systemd unit binds `LISTEN_ADDR=127.0.0.1` on port 8080; keep port 8080 blocked at the firewall as defense in depth.
- A public DNS name in `HUB_BASE_URL` (`https://example.com`, lowercase, no port or path) and `HUB_CONTACT_EMAIL`.
- The Google Cloud setup from sections 4 and 5 (OAuth client, Firestore, and either `HUB_ENCRYPTION_KEY_HEX` in `fnox.toml` or Secret Manager `stream-cab-encryption-key` with `mise run gcloud:auth`). `gcloud` is only needed on the first install (to create `/etc/stream-cab/gcp.json`), when rotating the key, or when `HUB_VPS_VERIFY_GCP_KEY=1` is set.

### VPS Service Account (One Time)

The server gets its own service account with access to Firestore only. Replace `PROJECT_ID`:

```bash
mise x -- gcloud iam service-accounts create stream-cab-vps --project=PROJECT_ID
mise x -- gcloud projects add-iam-policy-binding PROJECT_ID --member=serviceAccount:stream-cab-vps@PROJECT_ID.iam.gserviceaccount.com --role=roles/datastore.user --condition=None
```

### Deploy to the VPS

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `HUB_VPS_HOST` | Yes | — | Server hostname, IPv4 or IPv6 address (no user, port or brackets). |
| `HUB_VPS_TLS_MODE` | Yes | — | `internal`, `file` or `acme` (see [TLS Modes](#tls-modes)). |
| `HUB_VPS_CERT_FILE` | No | — | `file` mode only: path to the full-chain certificate. Set together with the key. |
| `HUB_VPS_KEY_FILE` | No | — | `file` mode only: path to its private key (no passphrase). |
| `HUB_ENCRYPTION_KEY_HEX` | No | Secret Manager fallback | 64-hex encryption key stored in `fnox.toml` so routine deploys do not need `gcloud`. |
| `HUB_VPS_VERIFY_GCP_KEY` | No | `0` | Set to `1` to verify the server's existing `/etc/stream-cab/gcp.json` key against IAM via `gcloud`. Default `0` skips the IAM lookup because `install.sh` verifies a live Firestore read before cutting over. |
| `HUB_VPS_BINARY` | No | — | Prebuilt Linux amd64 `cmd/server` binary (used by GitHub Actions to skip rebuilding web + Go). |
| `HUB_VPS_VERSION` | No | `git describe` | Overrides the release version passed to `install.sh`. Cabs only update to a version like `v1.2.3`. With any other, they stay on the version they have. |

The TLS mode applies to every deploy, so save the one in use. Set each variable by **one** method: in the environment, or saved with `fnox set`. For every `HUB_VPS_*` variable, a value saved in `fnox.toml` wins over one given on the command line or exported in your shell. Change a saved value with `fnox set` and commit it. The inline examples below assume these variables are not saved. `fnox set` changes the tracked file `fnox.toml`: commit it before deploying.

Commit your changes first: the deploy refuses a git tree with modified or untracked files. A first test deploy:

```bash
HUB_VPS_HOST=203.0.113.10 HUB_VPS_TLS_MODE=internal mise run vps:deploy
```

The deploy reads `HUB_ENCRYPTION_KEY_HEX` from `fnox.toml` (or falls back to Secret Manager via `gcloud` if unset), builds the release (unless `HUB_VPS_BINARY` is set), checks the server, creates `/etc/stream-cab/gcp.json` on a first install (or checks the existing file's owner/mode/account/project, skipping the IAM lookup unless `HUB_VPS_VERIFY_GCP_KEY=1`), uploads, and runs [`install.sh`](../deploy/vps/install.sh). The install adds Caddy's apt repository and turns on unattended upgrades. It then checks the version, OAuth settings, a Firestore lookup, and HTTPS through Caddy. In `file` and `acme` modes, your computer checks `/healthz` too.

### Automated Deploys via GitHub Actions

Pushing a signed `v*` tag triggers [`release.yml`](../.github/workflows/release.yml): the `release` job builds and signs the daemon binaries plus the Linux `cmd/server` artifact, and the `deploy` job pushes that prebuilt binary to the VPS using `deploy-vps.sh` with `HUB_VPS_BINARY` and `HUB_VPS_VERSION`.

The `deploy` job is gated on the `production` GitHub Environment (deployment policy restricted to `v*` tags), with three environment secrets:
- `FNOX_AGE_KEY`: age identity decrypting `fnox.toml` (including `HUB_ENCRYPTION_KEY_HEX`)
- `VPS_DEPLOY_SSH_KEY`: dedicated ed25519 SSH private key restricted in `/root/.ssh/authorized_keys` with `no-port-forwarding,no-X11-forwarding,no-agent-forwarding,no-pty`
- `VPS_SSH_KNOWN_HOSTS`: pinned VPS host key line for strict host key checking

Routine tag pushes require no local `gcloud` auth. `mise run deploy` remains available locally as a fallback.

### TLS Modes

- **`internal`** (testing only): Caddy signs with its own CA. Browsers reject it, and the check from your computer is skipped.
- **`file`**: a publicly trusted certificate you supply, for example from a Let's Encrypt DNS challenge before DNS points at the VPS. Use absolute paths outside the repository:
  ```bash
  HUB_VPS_HOST=203.0.113.10 HUB_VPS_TLS_MODE=file \
  HUB_VPS_CERT_FILE=/path/to/fullchain.pem HUB_VPS_KEY_FILE=/path/to/privkey.pem \
  mise run vps:deploy
  ```
  Your local files are copied, not consumed. The certificate **does not renew itself**: deploy again with new files to replace it. Without the two file variables, a `file` deploy keeps the certificate on the server, and fails if it has expired or does not match the host.
- **`acme`**: Caddy obtains and renews the certificate. Use it only after DNS points at the VPS and nothing else. The install refuses it unless every address the name resolves to is configured on one of the server's network interfaces, so it does not work where the public address is NATed.

### When a VPS Deploy Fails

If the new release fails its checks, `install.sh` restores the previous release, settings, Caddy config and certificate. On a first install it stops and disables the service instead. The Google key is not rolled back: a key installed by this run stays on the server.

The printed messages decide what happened. A failed local step, such as the web build, can exit with its own status, which can equal one in this table or be any other number. The meanings that come from `install.sh` apply only if `Running install.sh on the server...` was printed.

| Exit code from `deploy-vps.sh` | Meaning |
| --- | --- |
| `0` | Installed. |
| `1` | A setting is missing or invalid, a step failed before `install.sh` ran, or `install.sh` failed before changing the live release. Also used when the install's state needs checking, so read the message. |
| `2` | `install.sh` rejected its arguments and changed nothing (this run may already have installed a Google key). |
| `3` | Install failed; previous release restored and healthy (first install: service stopped). |
| `4` | Rollback failed or is unverified, or an interrupted install could not be undone. **Check the server now.** |
| `5` | Installed, but the check from your computer failed. Nothing is rolled back. |
| `75` | Another install is running. |
| `255` | SSH connection lost, or the install was killed. It may still be running. |
| `129`, `130`, `141`, `143` | Stopped by a signal (hangup, Ctrl-C, closed pipe, termination). |
| Any other status | After `Running install.sh on the server...`: passed through from `install.sh`; the script reports that it `ended with unexpected status` and may not have finished, so **check the server's state.** Without that line: a local step failed; read its output. |

To stop a deploy, press Ctrl-C **once** and wait for cleanup to finish. The script prints the path of a private message file (`stream-cab-cleanup.*` in your temporary directory) and keeps it after a signal; read it for anything left to do. After other failures, cleanup messages are shown together at the end, and the file is kept only if they cannot be shown. In tests through `mise` and `fnox` (macOS, simulated server), cleanup during a new Google key installation also finished after a second Ctrl-C or a closed terminal.

The script leaves its upload directory, `/root/stream-cab-deploy.*`, on the server if it cannot confirm that the install is over (still running, interrupted or unknown) or cannot remove the directory during cleanup, for example because the server is unreachable. It may hold secrets, including the env file and TLS key. Remove it only once `ssh root@203.0.113.10 'systemctl list-units "stream-cab-install-*"'` lists no running unit, using the exact path and removal command that the script printed.

An install cut off by a reboot or power loss is **not repaired at boot**; only the next deploy repairs it. If its backup is incomplete, that deploy stops and prints manual steps.

There is no rollback command. To return to an older version, check out its commit and deploy it. The commit must include `vps:deploy`. Its own `fnox.toml` is used, which may hold a different host, mode or certificate paths, or credentials you have since replaced. These commands override the host and mode:

```bash
mise run web:install
mise x -- fnox exec -- env HUB_VPS_HOST=203.0.113.10 HUB_VPS_TLS_MODE=acme bash deploy/vps/deploy-vps.sh
```

Replace `acme` with the mode in use. For a mode other than `file`, if that commit saved certificate paths, add `-u HUB_VPS_CERT_FILE -u HUB_VPS_KEY_FILE` directly after `env`. In `file` mode, add the same options to keep the server's certificate, or give both variables after `env` with your current paths.

#### Google Returns 403 over IPv6

From one VPS provider's IPv6 address, `firestore.googleapis.com` and `secretmanager.googleapis.com` answered every request with an HTML "403 (Forbidden)" page, while IPv4 worked. The install failed with `directory lookup returned HTTP 500, expected 404 (500 means Firestore failed)` and exit code `3`, and the app log (`journalctl -u stream-cab`) showed `PermissionDenied ... 403 (Forbidden) ... text/html`.

To confirm, run both commands on the server:

```bash
curl -4 -g -sS -i "https://firestore.googleapis.com/v1/projects/x/databases/(default)/documents/x/y"
curl -6 -g -sS -i "https://firestore.googleapis.com/v1/projects/x/databases/(default)/documents/x/y"
```

The requests are unauthenticated, so JSON containing `PERMISSION_DENIED` is the normal answer. An HTML 403 page from the `-6` command only is this problem.

The fix limits the app to IPv4; Caddy still serves visitors over IPv6. On the server, create the directory:

```bash
mkdir -p /etc/systemd/system/stream-cab.service.d
```

Create `/etc/systemd/system/stream-cab.service.d/ipv4-only.conf` with exactly:

```ini
[Service]
RestrictAddressFamilies=
RestrictAddressFamilies=AF_INET AF_UNIX AF_NETLINK
```

Run `systemctl daemon-reload`, then deploy again; the deploy restarts the app. To apply the file to an app that is already running without deploying, you also need `systemctl restart stream-cab`.

Later deploys keep the file, but you must create it again on a new server. To undo the fix, remove the file, then run `systemctl daemon-reload` and `systemctl restart stream-cab`.

### VPS Logs & Status

Run these on the server:

```bash
systemctl status stream-cab caddy --no-pager
curl http://127.0.0.1:8080/healthz
readlink /opt/stream-cab/current                  # live release
journalctl -u stream-cab -n 100 --no-pager        # app log (no routine cab check-ins)
journalctl -u caddy -n 100 --no-pager             # Caddy and certificate log
tail -n 50 "$(ls -t /var/log/stream-cab/install-*.log | head -n 1)"   # latest install
systemctl list-units "stream-cab-install-*"       # is an install running?
```

The [first-super-admin code](#bootstrapping-your-first-super-admin) is logged only while the database has no super-admin, so a database already in use with Cloud Run normally prints none. To look for it, run `journalctl -u stream-cab | grep bootstrap_invite_code`.

To find out why a recording or clip went wrong, use the [diagnostic log](technical-guide.md#diagnostic-log) instead: `mise run logs`. It takes at most 5 GB in `<DATA_DIR>/logs`.

The VPS installer caps systemd journal retention at 14 days and 500 MB via `/etc/systemd/journald.conf.d/stream-cab.conf`, and installs a Caddy systemd hardening drop-in at `/etc/systemd/system/caddy.service.d/stream-cab-hardening.conf`.

For Firestore deployments, the server periodically purges expired rows on startup (+5 minutes) and every 6 hours. You can optionally enable native Firestore TTL policies on the `expires_at` field of `sessions`, `clips`, `commands`, `auto_save_claims`, `problem_reports`, and `invite_codes` (unredeemed invites only — note that Firestore TTL deletes *any* document with a past `expires_at`, so skip `invite_codes` if you want to keep redeemed invite audit history).

### Production Hardening & Backups

- **SSH hardening (VPS):** Disable X11 forwarding in `/etc/ssh/sshd_config.d/99-stream-cab.conf` (`X11Forwarding no`) and reload `sshd` (`systemctl reload ssh`).
- **Firestore backups & PITR (GCP):** Enable Point-in-Time Recovery (PITR) (`gcloud firestore databases update --database='(default)' --enable-pitr --project=PROJECT_ID`) and managed daily/weekly backup schedules:
  - Daily (7-day retention): `gcloud firestore backups schedules create --database='(default)' --project=PROJECT_ID --recurrence=daily --retention=7d`
  - Weekly on Sunday (14-week retention, ~98 days, beyond 7-day PITR): `gcloud firestore backups schedules create --database='(default)' --project=PROJECT_ID --recurrence=weekly --day-of-week=SUN --retention=14w`
- **Firestore delete protection (GCP Console):** Enable deletion protection (`gcloud firestore databases update --database='(default)' --delete-protection --project=PROJECT_ID`).
- **Billing budget alert (GCP Console):** Set a monthly Cloud Billing budget alert (e.g., $10/$25/$50 thresholds with email notifications) so runaway Firestore or bandwidth usage surfaces quickly.
- **External uptime check (GCP Cloud Monitoring or third-party):** Monitor `GET https://example.com/healthz` every 5 minutes and alert on non-200 responses.
- **VPS disk-space alert (GCP Cloud Monitoring or third-party):** Monitor `GET https://example.com/healthz` for `"disk_ok":true` (turns `false` when the filesystem holding `DATA_DIR` drops below 15% free under 10 GiB or below 2 GiB free; HTTP status stays `200` so deploys and uptime checks are unaffected).

### VPS Google Key

A deploy that finds no key on the server creates one for `stream-cab-vps` and stores it only there, at `/etc/stream-cab/gcp.json` (root, mode 0600). Later deploys check it and never replace it automatically. If organization policy `iam.disableServiceAccountKeyCreation` or `iam.managed.disableServiceAccountKeyCreation` blocks key creation, an Organization Policy Administrator must allow it. An exception for this project alone is enough, and it can be removed once the key exists, because the policy blocks only creation. **The key does not expire by itself**, and it gives database access to anyone who gets root on the VPS.

To **rotate** the key, or to **recover** when a deploy reports that it is invalid, disabled or not listed:

1. List the keys and note the old key's ID:
   ```bash
   mise x -- gcloud iam service-accounts keys list --iam-account=stream-cab-vps@PROJECT_ID.iam.gserviceaccount.com --project=PROJECT_ID
   ssh root@203.0.113.10 'grep -oE "private_key_id[^0-9a-f]+[0-9a-f]+" /etc/stream-cab/gcp.json'
   ```
   If no ID is shown, compare the key list before and after the deploy, and do not delete any Google key unless you are sure nothing uses it.
2. Make sure you are ready to deploy (clean tree, signed in), then move the server's copy aside. Google does not let you download a key again, so keep this copy until the new key works:
   ```bash
   ssh root@203.0.113.10 'mv -n /etc/stream-cab/gcp.json /etc/stream-cab/gcp.json.old'
   ssh root@203.0.113.10 'ls -l /etc/stream-cab/gcp.json'
   ```
   The second command must report `No such file or directory`. If the file is still there, `gcp.json.old` already existed and nothing was moved: do not deploy, and do not overwrite that copy.
3. Run `mise run vps:deploy` with your usual variables, including `HUB_VPS_TLS_MODE`. It creates a new key and restarts the app.
4. Confirm that the deploy succeeded and printed the new key ID. Its health check reads Firestore.
5. Only then remove the old copy from the server. If the old Google key still exists, delete it: use only the old ID noted in step 1, never the ID the new deploy printed.
   ```bash
   ssh root@203.0.113.10 'rm /etc/stream-cab/gcp.json.old'
   mise x -- gcloud iam service-accounts keys delete OLD_KEY_ID --iam-account=stream-cab-vps@PROJECT_ID.iam.gserviceaccount.com --project=PROJECT_ID
   ```

If the deploy fails and `/etc/stream-cab/gcp.json` does not exist, move the old key back, provided it is still valid:

```bash
ssh root@203.0.113.10 'mv -n /etc/stream-cab/gcp.json.old /etc/stream-cab/gcp.json'
```

If the file does exist, keep it, fix the failure and deploy again. Do not repeat step 2: while `gcp.json.old` exists, `mv -n` moves nothing.

Do steps 2 and 3 together. systemd [loads the credential when the service starts](https://systemd.io/CREDENTIALS/), so moving the file does not affect the running app, but a restart or reboot before the new key is installed should leave it unable to start (not tested).

### Test Before Switching DNS

In `file` mode, send one request to the VPS without changing DNS:

```bash
curl --connect-to example.com:443:203.0.113.10:443 https://example.com/healthz
```

In `internal` mode, first copy Caddy's root CA from the server (keep it outside the repository):

```bash
scp root@203.0.113.10:/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt /tmp/stream-cab-vps-root.crt
curl --cacert /tmp/stream-cab-vps-root.crt --connect-to example.com:443:203.0.113.10:443 https://example.com/healthz
```

To read the version the VPS runs, request its home page the same way (in `internal` mode, also add the `--cacert` option):

```bash
curl -sS --connect-to example.com:443:203.0.113.10:443 https://example.com/ | grep -oE '"version": ?"[^"]*"'
```

To use a browser, add `203.0.113.10 example.com` to your computer's hosts file. With `internal` TLS you must also trust that root CA: the app sends HSTS, so you cannot click past the warning. **When you finish, remove the hosts entry and the trusted CA.** Cabs still connect to Cloud Run during this test, so do not expect features that need a cab tunnel to work on the VPS.

### Switching DNS to the VPS

> **Blocker: stop all Cloud Run deploys first.** A Cloud Run deploy can write Google's DNS records back: with `HUB_CLOUDFLARE_API_TOKEN` set, when the domain mapping is not reported ready, it can add them next to yours. Pushes to `main` can run that deploy automatically.

- [ ] Disable auto-deploy with `gh workflow disable deploy-hub.yml` (or in the GitHub Actions tab), check that no run is in progress, and stop running `mise run deploy` / `mise run hub:deploy`.
- [ ] Deploy the same commit as Cloud Run to the VPS in [`file` mode](#tls-modes) and test it as above. With `internal` TLS, visitors would get certificate errors after the switch.
- [ ] Write down the old DNS records (type, name, value, TTL, proxy status).
- [ ] Replace **all** `A` and `AAAA` records (or the `CNAME` on a subdomain) with the VPS addresses. Add `AAAA` only if the VPS serves IPv6. On Cloudflare, set them to **DNS only** and keep them so for as long as you use `acme`: every `acme` deploy checks the addresses, and refuses a proxied name because it resolves to Cloudflare's.
- [ ] Verify with `curl https://example.com/healthz` and in a browser, after removing any hosts entry. JSON with `version` shows that the VPS answered; a Google 404 page means the name still reaches Cloud Run.
- [ ] Switch to `acme`. The deploy refuses certificate files in this mode, so remove any saved `HUB_VPS_CERT_FILE` and `HUB_VPS_KEY_FILE`. If the mode is saved, change it, commit, then deploy (put any unsaved variables, such as the host, in front). Leave out the `fnox remove` line for any variable that is not saved:
  ```bash
  mise x -- fnox set HUB_VPS_TLS_MODE acme
  mise x -- fnox remove HUB_VPS_CERT_FILE
  mise x -- fnox remove HUB_VPS_KEY_FILE
  git commit -m "Use acme on the VPS" fnox.toml
  mise run vps:deploy
  ```
  If the mode is not saved, commit any removal above, then use this instead:
  ```bash
  HUB_VPS_HOST=203.0.113.10 HUB_VPS_TLS_MODE=acme mise run vps:deploy
  ```
- [ ] Before relying on renewal, confirm that the site serves a certificate Caddy obtained, not your file. Check the issuer, serial number and issue date (`notBefore`). The second command reads your file, whose serial must differ:
  ```bash
  openssl s_client -connect 203.0.113.10:443 -servername example.com </dev/null 2>/dev/null | openssl x509 -noout -issuer -serial -startdate
  openssl x509 -in /path/to/fullchain.pem -noout -serial
  ```
- [ ] Keep the Cloud Run service so that you can roll DNS back by restoring the old records.
- [ ] Keep Cloud Run running until the VPS log shows that every cab connected to it. A running cab may stay connected to Cloud Run until its connection drops or the Stream Cab program on the cab is restarted. To list the cabs that connected since yesterday, run on the server:
  ```bash
  journalctl -u stream-cab --since yesterday -o cat --no-pager | grep "Cab tunnel connected"
  ```

Cab tunnels are held in one server's memory, and cabs reconnect after a restart. A cab already connected to Cloud Run can stay there until its connection drops (Cloud Run limits a request to 60 minutes). Restarting the daemon on each cab should move it sooner (untested). It is also untested how long Cloud Run's Google-managed certificate stays valid for a DNS rollback.

While the workflow is enabled, a push to `main` still redeploys Cloud Run if it touches the paths listed under [Automatic Deploys](#automatic-deploys-via-github-actions). This includes `mise.toml` and `fnox.toml`, but **not** files in `deploy/vps/`, because `deploy/*.sh` does not match subdirectories.
