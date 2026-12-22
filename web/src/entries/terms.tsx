import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { BrandHeader } from "../components/BrandHeader";
import "../styles.css";

function TermsPage() {
  return (
    <main className="mx-auto max-w-3xl px-4 py-6 sm:px-6 sm:py-8">
      <BrandHeader title="Terms of Service" subtitle="Stream Cab" href="/" />

      <article className="space-y-6 rounded-2xl border border-border bg-surface p-6 text-sm leading-relaxed text-muted shadow-xl shadow-black/25 sm:p-8">
        <p className="text-xs text-subtle">Last updated: December 22, 2026</p>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">1. Acceptance &amp; description of service</h2>
          <p>
            By accessing or using Stream Cab, you agree to these Terms of Service. Stream Cab
            provides an unlisted web interface that lets allowlisted arcade players preview short
            time-lapses of saved OBS replays and upload selected clips directly to their own YouTube
            channels. It also provides an optional self-service deployment wizard (
            <code className="rounded bg-bg px-1.5 py-0.5 font-mono text-xs text-ink">
              /admin/deploy
            </code>
            ) that helps arcade operators provision an isolated backend inside their own Google
            Cloud project.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">2. YouTube API Services</h2>
          <p>
            Stream Cab uses YouTube API Services. By using Stream Cab to upload replays to YouTube,
            you agree to be bound by the{" "}
            <a
              href="https://www.youtube.com/t/terms"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              YouTube Terms of Service
            </a>{" "}
            and acknowledge the{" "}
            <a
              href="https://policies.google.com/privacy"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Privacy Policy
            </a>
            .
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            3. User &amp; arcade operator responsibilities
          </h2>
          <ul className="list-disc space-y-2 pl-5">
            <li>
              <strong className="font-semibold text-ink">Players:</strong> You are responsible for
              every video you choose to upload, confirming you have permission to publish footage
              from the participating arcade, complying with local arcade rules and YouTube Community
              Guidelines, and keeping your Google account secure.
            </li>
            <li>
              <strong className="font-semibold text-ink">Arcade operators:</strong> You are solely
              responsible for the Google Cloud project you deploy into, associated billing and API
              quotas, cabinet capture hardware/software, camera placement, and the allowlists you
              configure for each cabinet.
            </li>
          </ul>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            4. Third-party services &amp; self-hosted infrastructure
          </h2>
          <p>
            Each arcade backend runs independently in its operator&apos;s own Google Cloud project.
            The Stream Cab Hub does not store or host replay videos and does not control the
            availability, policies, or quotas of third-party services including Google Cloud,
            YouTube, or Google OAuth.
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">
            5. Availability, changes &amp; termination
          </h2>
          <p>
            Stream Cab is provided &ldquo;as is&rdquo; and &ldquo;as available&rdquo; without
            warranties of any kind, express or implied. Features may change or be discontinued at
            any time. Arcade operators may revoke player access or cabinet connections at any time,
            and Hub operators may remove abusive or inactive slugs. You may stop using Stream Cab and
            revoke its access to your Google account at any time via{" "}
            <a
              href="https://myaccount.google.com/permissions"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-indigo-300 underline decoration-indigo-400/40 underline-offset-2 transition hover:text-indigo-200"
            >
              Google Account Permissions
            </a>
            .
          </p>
        </section>

        <section className="space-y-2">
          <h2 className="text-base font-semibold text-ink">6. Limitation of liability</h2>
          <p>
            To the fullest extent permitted by applicable law, the Stream Cab contributors, Hub
            operators, and participating arcade operators shall not be liable for any indirect,
            incidental, special, consequential, or punitive damages, or any loss of data, footage,
            revenue, or Google/YouTube account access arising from your use of Stream Cab.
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
            href="/privacy"
            className="inline-flex items-center rounded-xl border border-border bg-bg/60 px-4 py-2 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
          >
            Privacy Policy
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
      <TermsPage />
    </StrictMode>,
  );
}
