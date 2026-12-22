import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { BrandHeader } from "../components/BrandHeader";
import "../styles.css";

function PrivacyPage() {
  return (
    <main className="mx-auto max-w-3xl px-4 py-6 sm:px-6 sm:py-8">
      <BrandHeader title="Privacy Policy" subtitle="Stream Cab" href="/" />

      <article className="space-y-6 rounded-2xl border border-border bg-surface p-6 text-sm leading-relaxed text-muted shadow-xl shadow-black/25 sm:p-8">
        <p className="text-xs text-subtle">Last updated: December 22, 2026</p>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">What Stream Cab does</h2>
          <p>
            Stream Cab lets allowlisted arcade players preview short silent 5-minute time-lapses of
            saved OBS replays from participating capture cabinets and upload their chosen replay
            directly from the arcade capture PC to their own YouTube account as an{" "}
            <code className="rounded bg-bg px-1.5 py-0.5 font-mono text-xs text-ink">unlisted</code>{" "}
            video. Stream Cab also includes an optional self-service deployment wizard (
            <code className="rounded bg-bg px-1.5 py-0.5 font-mono text-xs text-ink">
              /admin/deploy
            </code>
            ) that helps arcade operators provision an isolated backend in their own Google Cloud
            project.
          </p>
        </section>

        <section className="space-y-2.5">
          <h2 className="text-base font-semibold text-ink">Google user data we access and why</h2>
          <ul className="list-disc space-y-2.5 pl-5">
            <li>
              <strong className="font-semibold text-ink">
                Basic Google profile (
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">openid</code>,{" "}
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">email</code>,{" "}
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">profile</code>
                ):
              </strong>{" "}
              Used solely to identify your session, check per-cabinet allowlists, verify arcade slug
              ownership, and display your own upload history.
            </li>
            <li>
              <strong className="font-semibold text-ink">
                YouTube upload permission (
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
                  https://www.googleapis.com/auth/youtube.upload
                </code>
                ):
              </strong>{" "}
              Used solely to upload the specific replay video you explicitly choose to your personal
              YouTube channel (default privacy{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">unlisted</code>
              ). Stream Cab cannot read, modify, or delete your existing YouTube videos, playlists,
              subscriptions, or comments.
            </li>
            <li>
              <strong className="font-semibold text-ink">
                Google Cloud provisioning (
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
                  https://www.googleapis.com/auth/cloud-platform
                </code>{" "}
                —{" "}
                <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
                  /admin/deploy
                </code>{" "}
                only):
              </strong>{" "}
              Requested exclusively when an arcade operator signs into the deployment wizard so it
              can provision Cloud Run, Firestore, Artifact Registry, Cloud Storage, Secret Manager,
              IAM bindings, and Cloud Scheduler inside the operator&apos;s own Google Cloud project.
              This token is never requested on player or admin pages, is held only in volatile
              memory for the duration of the setup session, is isolated behind an{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">HttpOnly</code>{" "}
              cookie scoped strictly to{" "}
              <code className="rounded bg-bg px-1 py-0.5 font-mono text-xs text-ink">
                Path=/admin/deploy
              </code>
              , is never persisted to disk or a database, and is immediately revoked when you click{" "}
              <strong className="font-semibold text-ink">
                Revoke Installer Access &amp; Sign Out
              </strong>
              .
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
            Stream Cab uses YouTube API Services to upload replays that you choose to your YouTube
            channel. By using those features, you acknowledge the{" "}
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
            Each arcade operator runs an isolated backend in their own Google Cloud project. Player
            OAuth refresh tokens are encrypted at rest (AES-256-GCM) in that project&apos;s Google
            Cloud Firestore database and never leave the arcade&apos;s backend. No OAuth client
            secrets or long-lived refresh tokens are stored on capture PCs — when you start an
            upload, only a short-lived access token is sent to the capture PC so it can stream your
            chosen video directly to YouTube.
          </p>
          <p>
            Preview thumbnails and silent 5-minute time-lapses stored in Cloud Storage are
            automatically deleted after 48 hours. Upload history records and allowlist entries are
            managed by your arcade operator in Firestore.
          </p>
          <p>
            The Hub directory stores only minimal unlisted routing metadata (slug, display name,
            backend URL, and owner email addresses) so players can open the correct arcade URL.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">Revoking access &amp; data requests</h2>
          <p>
            You can sign out at any time from the app, or permanently revoke Stream Cab&apos;s
            access from your{" "}
            <a
              href="https://myaccount.google.com/permissions"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Account Permissions
            </a>{" "}
            page. To request removal of your email from a cabinet allowlist or deletion of upload
            history metadata, contact your arcade operator directly. For Hub slug directory removal
            or privacy questions, open an issue on the Stream Cab repository or contact the operator
            of the Hub instance you use.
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
