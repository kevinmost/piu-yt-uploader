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

      <article className="space-y-6 rounded-2xl border border-border bg-surface p-6 text-sm leading-relaxed text-muted shadow-xl shadow-black/25 sm:p-8">
        <p className="text-xs text-subtle">Last updated: December 23, 2026</p>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">What Stream Cab does</h2>
          <p>
            Stream Cab lets approved arcade players scrub 5-second storyboard sprite sheets and
            audio waveform previews from a cabinet&apos;s rolling continuous DVR buffer, extract
            private 24-hour MP4 clips to preview or download, and optionally upload a chosen clip directly from the arcade
            capture PC to their own YouTube channel as an{" "}
            <code className="rounded bg-bg px-1.5 py-0.5 font-mono text-xs text-ink">unlisted</code>{" "}
            video.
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
              keep your session signed in, track cabinet membership approvals and arcade-level
              administration, and associate your private clips and optional YouTube upload jobs with
              your session.
            </li>
            <li>
              <strong className="font-semibold text-ink">
                Per-arcade self-chosen display name:
              </strong>{" "}
              When requesting access to an arcade, you choose any display name once per arcade
              (1–40 characters). It is stored per arcade and shown only to that arcade&apos;s
              administrators so they can approve or manage cabinet access without seeing your Google
              identity.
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
              <strong className="font-semibold text-ink">Connect YouTube to Upload</strong>.
              Timeline scrubbing, private clip preview, and MP4 downloads work without granting
              YouTube access. Connections are stored strictly per arcade and decoupled from your
              Stream Cab sign-in, so you can connect a personal channel or a YouTube Brand Account
              independently for each arcade and disconnect at any time. When connected, this scope
              is used solely to upload the specific clip you choose (default privacy{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">unlisted</code>
              ). Stream Cab cannot read, modify, or delete your existing YouTube videos, playlists,
              subscriptions, or comments.
            </li>
          </ul>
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
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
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
          <h2 className="text-base font-semibold text-ink">YouTube API Services</h2>
          <p>
            Stream Cab optionally uses YouTube API Services to upload clips that you choose to your
            YouTube channel. By using those features, you acknowledge the{" "}
            <a
              href="https://policies.google.com/privacy"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Privacy Policy
            </a>{" "}
            and agree to the{" "}
            <a
              href="https://www.youtube.com/t/terms"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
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
            If you connect YouTube, your OAuth refresh token is encrypted at rest (AES-256-GCM) in
            Google Cloud Firestore. No OAuth client secrets or long-lived refresh tokens are ever
            stored on arcade capture PCs — when you start an upload, only a short-lived access token
            is sent to the capture PC so it can stream your extracted MP4 directly to YouTube.
          </p>
          <p>
            5-second timeline JPEG sprite sheets and private extracted MP4 clips are stored in{" "}
            <strong className="font-semibold text-ink">Cloudflare R2</strong> with automatic{" "}
            <strong className="font-semibold text-ink">24-hour expiration</strong>. Private clips
            are accessible only to the session that extracted them via short-lived signed URLs.
            Full continuous MKV recordings remain on the participating arcade&apos;s local capture
            PC (default 6-hour rolling retention).
          </p>
          <p>
            Opaque account identifiers, invite codes, per-arcade display names and admin lists,
            per-cabinet membership states, timeline manifests (including low-resolution audio
            waveform peak arrays for timeline scrubbing), clip metadata, and upload job history are
            stored in Google Cloud Firestore.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">Revoking access &amp; data requests</h2>
          <p>
            You can disconnect a linked YouTube account per arcade inside the app, sign out at any
            time, or permanently revoke Stream Cab&apos;s access from your{" "}
            <a
              href="https://myaccount.google.com/permissions"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Account Permissions
            </a>{" "}
            page. To request removal of your display name, membership, or clip and upload metadata,
            contact your arcade administrator directly or{" "}
            {contactEmail ? (
              <>
                email{" "}
                <a
                  href={`mailto:${contactEmail}`}
                  className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
                >
                  {contactEmail}
                </a>
                .
              </>
            ) : (
              "reach out to the operator of the Stream Cab instance you use."
            )}
          </p>
        </section>

        <div className="flex flex-wrap items-center gap-3 pt-2">
          <a
            href="/"
            className="inline-flex items-center rounded-xl border border-border-strong bg-elevated px-4 py-2 text-xs font-semibold text-ink transition hover:bg-border"
          >
            Back to Stream Cab
          </a>
          <a
            href="/terms"
            className="inline-flex items-center rounded-xl border border-border bg-bg/60 px-4 py-2 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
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
