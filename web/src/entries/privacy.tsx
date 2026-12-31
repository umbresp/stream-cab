import { StrictMode, useMemo } from "react";
import { createRoot } from "react-dom/client";
import { BrandHeader } from "../components/BrandHeader";
import { parseHubPageConfig } from "../lib/hub";
import "../styles.css";

function PrivacyPage() {
  const { contact_email: contactEmail } = useMemo(() => parseHubPageConfig(), []);

  return (
    <main className="mx-auto max-w-3xl px-4 py-6 sm:px-6 sm:py-8">
      <BrandHeader title="Privacy Policy" subtitle="Stream Cab" href="/" />

      <article className="space-y-6 rounded-lg border border-border bg-surface p-6 text-sm leading-relaxed text-muted sm:p-8">
        <p className="text-xs text-subtle">Last updated: December 30, 2026</p>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">What Stream Cab does</h2>
          <p>
            Stream Cab automatically saves private MP4 clips of songs you play once an
            arcade admin links your game tag (such as AMPass), lets players an admin has given live
            view open the live DVR timeline to extract clips manually, and lets players optionally
            upload a chosen clip directly from the arcade capture PC to their own YouTube channel, with the
            title, description, and visibility they choose (public, unlisted, or private).
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            Automatic clips for linked game tags
          </h2>
          <p>
            Once an arcade admin links your game tag (such as AMPass) to your account for that arcade,
            songs you play on that arcade&apos;s cabs (unless an admin turns automatic clips off on
            a cab) are saved automatically as private clips visible only to you. They are stored on
            the arcade&apos;s capture PC, with temporary copies on the Stream Cab server when
            streamed, and deleted after a period set by the arcade&apos;s admins (24 hours by
            default). Admins also set how many clips each player can have on a cab. At that limit,
            your oldest automatic clip is deleted early to make room for a new one; clips you saved
            by hand are not. There is no player setting to turn automatic clips off. You can delete
            individual clips at any time, and you can ask an arcade admin to unlink your tag to
            stop future automatic clips.
          </p>
        </section>

        <section className="space-y-2.5">
          <h2 className="text-base font-semibold text-ink">
            Google user data we access (zero PII sign-in)
          </h2>
          <ul className="list-disc space-y-2.5 pl-5">
            <li>
              <strong className="font-semibold text-ink">
                Opaque sign-in identifier (
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">openid</code>
                ):
              </strong>{" "}
              Stream Cab does <strong className="font-semibold text-ink">not</strong> request your
              Google email address, real name, or profile picture (<code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">email</code>{" "}
              and{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">profile</code>{" "}
              scopes are never requested). We store only Google&apos;s opaque account identifier (
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">sub</code>) to
              keep your session signed in, track arcade access and permissions and arcade-level
              administration, and associate your private clips and optional YouTube upload jobs with
              your account.
            </li>
            <li>
              <strong className="font-semibold text-ink">
                Per-arcade self-chosen display name:
              </strong>{" "}
              When requesting access to an arcade, you choose any display name once per arcade
              (1–40 characters). It is stored per arcade and shown to that arcade&apos;s
              administrators (so they can approve and manage your access) and to players granted{" "}
              <strong className="font-semibold text-ink">With names</strong> or{" "}
              <strong className="font-semibold text-ink">Full</strong> live view at that arcade on
              the play timeline and DVR timeline, without revealing your Google identity. Players on{" "}
              <strong className="font-semibold text-ink">Anonymized</strong> (the default for newly
              approved players) see only unnamed cabinet activity blocks, and players on{" "}
              <strong className="font-semibold text-ink">None</strong> see no timeline at all.
            </li>
            <li>
              <strong className="font-semibold text-ink">
                Optional YouTube upload permission (
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
                  https://www.googleapis.com/auth/youtube.upload
                </code>
                ):
              </strong>{" "}
              Requested only if you explicitly click{" "}
              <strong className="font-semibold text-ink">Connect YouTube</strong>.
              Timeline scrubbing, private clip preview, and MP4 downloads work without granting
              YouTube access. Connections are stored strictly per arcade and decoupled from your
              Stream Cab sign-in, so you can connect a personal channel or a YouTube Brand Account
              independently for each arcade and disconnect at any time. When connected, this scope
              is used solely to upload the specific clip you choose, with the visibility you choose (default{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">unlisted</code>
              ). Stream Cab cannot read, modify, or delete your existing YouTube videos, playlists,
              subscriptions, or comments. If you save upload
              defaults, we store that title format, description, and visibility for that arcade until you change
              them or delete your account. With each upload we store the title,
              description, and visibility you chose, and the video ID and visibility YouTube
              returns, so we can retry a failed upload and link you to your video.
            </li>
          </ul>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            On-screen game tags and gameplay metadata
          </h2>
          <p>
            While a cabinet is recording, its capture PC reads on-screen game tags, song titles,
            charts, and scores (including for players who have not signed up for Stream Cab) to
            annotate the rolling DVR timeline. Arcade admins control what each approved player sees
            using a 4-tier Live View permission: <strong className="font-semibold text-ink">None</strong>{" "}
            (hidden), <strong className="font-semibold text-ink">Anonymized</strong> (default: P1/P2
            occupancy blocks over the last 6 hours with no names, tags, or video),{" "}
            <strong className="font-semibold text-ink">With names</strong> (player display names,
            unlinked game tags, &ldquo;Anonymous player&rdquo; for anyone without a game tag, and
            Basic Mode over the last 6 hours, no song details or video), and{" "}
            <strong className="font-semibold text-ink">Full</strong> (play timeline plus full live
            DVR video, song annotations, and clip extraction). Data is kept only for the
            cabinet&apos;s rolling live-view retention window (6 hours by default, up to 24 hours).
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            Google API Services User Data Policy (Limited Use)
          </h2>
          <p>
            Stream Cab&apos;s use and transfer of information received from Google APIs to any other
            app will adhere to the{" "}
            <a
              href="https://developers.google.com/terms/api-services-user-data-policy"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-accent underline decoration-accent/40 underline-offset-2 transition-colors hover:text-accent-hover"
            >
              Google API Services User Data Policy
            </a>
            , including the Limited Use requirements.
          </p>
          <p>
            We do not sell, rent, or trade Google user data. We do not use Google user data for
            advertising, user profiling, or training artificial intelligence or machine learning
            models. Human access to stored Google data occurs only when required by law, for
            security investigation, or with your explicit consent to troubleshoot a support request.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">Who receives Google user data</h2>
          <p>
            We share Google user data only as needed to run Stream Cab, and only with:
          </p>
          <ul className="list-disc space-y-2 pl-5">
            <li>
              <strong className="font-semibold text-ink">Google Cloud (Firestore),</strong> our
              database host, which stores your account identifier, encrypted YouTube tokens, and
              upload history.
            </li>
            <li>
              <strong className="font-semibold text-ink">Our server hosting provider,</strong> whose
              machine runs the Stream Cab server that processes this data.
            </li>
            <li>
              <strong className="font-semibold text-ink">
                The capture PC at the arcade where you made the clip,
              </strong>{" "}
              run by that arcade. When you start an upload, it receives a short-lived YouTube access
              token and the video&apos;s title, description, and visibility so it can send your clip to your channel.
            </li>
          </ul>
          <p>
            We do not share Google user data with advertisers, data brokers, or AI providers.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">YouTube API Services</h2>
          <p>
            Stream Cab optionally uses YouTube API Services to upload clips that you choose to your
            YouTube channel. By using those features, you acknowledge the{" "}
            <a
              href="https://policies.google.com/privacy"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-accent underline decoration-accent/40 underline-offset-2 transition-colors hover:text-accent-hover"
            >
              Google Privacy Policy
            </a>{" "}
            and agree to the{" "}
            <a
              href="https://www.youtube.com/t/terms"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-accent underline decoration-accent/40 underline-offset-2 transition-colors hover:text-accent-hover"
            >
              YouTube Terms of Service
            </a>
            .
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            Storage, encryption, retention &amp; deletion
          </h2>
          <p>
            Data sent between your browser, the Stream Cab server, arcade capture PCs, and Google is
            encrypted in transit (HTTPS/TLS). If you connect YouTube, your OAuth access and refresh
            tokens are also encrypted at rest (AES-256-GCM) in Google Cloud Firestore. No OAuth
            client secrets or long-lived refresh tokens are ever stored on arcade capture PCs. When
            you start an upload, only a short-lived access token is sent to the capture PC so it can stream your extracted MP4 directly to YouTube.
          </p>
          <p>
            Live DVR preview segments, 5-second filmstrip thumbnails, and private extracted MP4
            clips remain stored locally on the participating arcade&apos;s capture PC for periods set by the
            arcade&apos;s admins (by default, 6 hours of rolling DVR footage and 24 hours for
            clips), and are streamed on demand
            through an encrypted outbound tunnel and a bounded temporary relay cache on the Stream
            Cab server. Private clips are accessible only to your Stream Cab account (whether
            extracted manually or saved automatically), while their video files remain stored on
            that arcade&apos;s capture PC until they expire or are deleted.
          </p>
          <p>
            Opaque account identifiers, invite codes, per-arcade display names and admin lists,
            per-arcade access and permissions, timeline manifests (including low-resolution audio
            waveform peak arrays for timeline scrubbing), clip metadata (such as its title,
            its song, game tag name, chart, and score, and whether you passed the song), problem reports, and upload job history are stored in
            Google Cloud Firestore.
          </p>
          <p>
            We keep your YouTube tokens for an arcade until you disconnect YouTube there or ask us to
            delete them. If Google reports that access was revoked or expired, we delete them the
            next time we try to use them. Completed and failed upload job records (including YouTube
            video IDs) are deleted automatically after 30 days (videos uploaded to your YouTube
            channel remain on YouTube). We keep your account identifier until you delete your
            account or ask us to delete it.
          </p>
        </section>

        <section className="space-y-2.5">
          <h2 className="text-base font-semibold text-ink">Logs &amp; problem reports</h2>
          <p>
            We keep logs to find out why a recording, clip, or upload went wrong, and to keep the
            service secure. Only the people who run this Stream Cab server can read them, and they
            may use automated tools, including AI assistants, to look into problems. The server
            deletes all of it after 14 days. Backups of its database can hold a problem report for
            some weeks longer.
          </p>
          <ul className="list-disc space-y-2 pl-5">
            <li>
              <strong className="font-semibold text-ink">Diagnostic logs</strong> say what the
              server and the cabs did: which arcade and cab, when a song was played, its title and
              chart, whether the P1 or P2 side could be read, whether a pass was found there, and
              whether a clip was saved or why not. They never contain your display name, game tag,
              Google account identifier, IP address, scores, clip titles, video, or audio. The
              server can record that two events were about the same player by using a scrambled code
              that is different at each arcade. Only the server has the key to that code.
            </li>
            <li>
              <strong className="font-semibold text-ink">Logs from capture PCs</strong> reach the
              server only if an arcade admin turns that on for a cab, or sends them once. They
              follow the same rules, which are checked on the capture PC and again on the server.
              Each capture PC also keeps its own technical log, which that arcade&apos;s admins can
              open. It does not record your name, game tag, Google account identifier, or clip
              titles. Entries written by older versions of the software can contain account
              identifiers and clip titles. That log is limited by size instead of age: the oldest
              entries go once it reaches about 40 MB.
            </li>
            <li>
              <strong className="font-semibold text-ink">Server request logs</strong> are separate.
              They record IP addresses, request paths, status codes, and errors, for security and
              operations.
            </li>
            <li>
              <strong className="font-semibold text-ink">Problem reports</strong> exist only if you
              send one. A report stores what you chose and wrote, details of the clip or cab, and
              the diagnostic log entries from around that time. It also stores your account
              identifier, so that your reports can be deleted with your account, but whoever looks up
              a report does not see it. The code you get does not show the report to anyone else:
              only the people who run the server can look it up.
            </li>
          </ul>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">Revoking access &amp; data requests</h2>
          <p>
            You can disconnect a linked YouTube account per arcade inside the app, which deletes the
            YouTube tokens stored for that arcade. You can also sign out at any time, or permanently
            revoke Stream Cab&apos;s access from your{" "}
            <a
              href="https://myaccount.google.com/permissions"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-accent underline decoration-accent/40 underline-offset-2 transition-colors hover:text-accent-hover"
            >
              Google Account Permissions
            </a>{" "}
            page. You can delete your Stream Cab account and stored data directly from the Account
            menu inside the app (after deleting any arcades you own), or to request deletion by
            email,{" "}
            {contactEmail ? (
              <>
                email{" "}
                <a
                  href={`mailto:${contactEmail}`}
                  className="font-medium text-accent underline decoration-accent/40 underline-offset-2 transition-colors hover:text-accent-hover"
                >
                  {contactEmail}
                </a>
                .
              </>
            ) : (
              "contact the operator of the Stream Cab instance you use."
            )}
          </p>
        </section>

        <div className="flex flex-wrap items-center gap-3 pt-2">
          <a
            href="/"
            className="inline-flex items-center rounded-md border border-border-strong bg-elevated px-4 py-2 text-xs font-semibold text-ink transition hover:bg-border"
          >
            Back to Stream Cab
          </a>
          <a
            href="/terms"
            className="inline-flex items-center rounded-md border border-border bg-bg/60 px-4 py-2 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
          >
            Terms of Service
          </a>
        </div>
      </article>
    </main>
  );
}

const rootEl = document.getElementById("root");
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <PrivacyPage />
    </StrictMode>,
  );
}
