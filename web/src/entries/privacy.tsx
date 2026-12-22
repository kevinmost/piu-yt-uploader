import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { BrandHeader } from "../components/BrandHeader";
import "../styles.css";

function PrivacyPage() {
  return (
    <main className="mx-auto max-w-3xl px-4 py-6 sm:px-6 sm:py-8">
      <BrandHeader title="Privacy Policy" subtitle="Stream Cab" href="/" />

      <article className="space-y-6 rounded-2xl border border-border bg-surface p-6 text-sm leading-relaxed text-muted shadow-xl shadow-black/25 sm:p-8">
        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">What this app does</h2>
          <p>
            Stream Cab lets allowlisted arcade players preview short silent 5-minute time-lapses of
            saved OBS replays from participating capture cabinets and upload their chosen replay
            directly from the arcade capture PC to their own personal YouTube account as an{" "}
            <code className="rounded bg-bg px-1.5 py-0.5 font-mono text-xs text-ink">unlisted</code>{" "}
            video.
          </p>
        </section>

        <section className="space-y-2.5">
          <h2 className="text-base font-semibold text-ink">Google data we request and why</h2>
          <ul className="list-disc space-y-2 pl-5">
            <li>
              <strong className="font-semibold text-ink">
                Basic Google profile (
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">openid</code>,{" "}
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">email</code>,{" "}
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">profile</code>
                ):
              </strong>{" "}
              Used solely to identify your session, check cab allowlists, and show your own upload
              history.
            </li>
            <li>
              <strong className="font-semibold text-ink">
                YouTube upload permission (
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
                  https://www.googleapis.com/auth/youtube.upload
                </code>
                ):
              </strong>{" "}
              Used solely to upload the replay video you explicitly choose to your personal YouTube
              channel with privacy set to{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">unlisted</code>.
              We cannot read, modify, or delete your existing YouTube videos, playlists, or
              comments.
            </li>
          </ul>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            Token encryption &amp; preview retention
          </h2>
          <p>
            Each arcade operator runs their own backend in their own Google Cloud project. OAuth
            refresh tokens are encrypted at rest (AES-256-GCM) in Google Cloud Firestore and never
            leave that arcade&apos;s cloud backend. No OAuth client secrets or long-lived refresh
            tokens are stored on cab PCs — when you start an upload, a single short-lived access
            token is sent to the capture PC so it can stream your chosen video directly to YouTube.
          </p>
          <p>
            Preview thumbnails and silent 5-minute time-lapses are retained for 48 hours and then
            automatically expired.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">Revoking access</h2>
          <p>
            You can sign out at any time from the app, or revoke access permanently from your{" "}
            <a
              href="https://myaccount.google.com/permissions"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Account Permissions
            </a>{" "}
            page.
          </p>
        </section>

        <div className="pt-2">
          <a
            href="/"
            className="inline-flex items-center rounded-xl border border-border-strong bg-elevated px-4 py-2 text-xs font-semibold text-ink transition hover:bg-border"
          >
            Back to Stream Cab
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
