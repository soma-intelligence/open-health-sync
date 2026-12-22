import { latestVersion, portalUrl, repoUrl, siteUrl } from "@/lib/shared";

const supportEmail = "support@openhealthsync.com";

/** One quiet line under every page: where else to go, the licence, the release and who to write to. */
export function SiteFooter() {
  return (
    <footer className="ohs-site-foot">
      <nav aria-label="Footer">
        <a href={siteUrl}>Site</a>
        <a href={portalUrl}>Portal</a>
        <a href={repoUrl}>GitHub</a>
        <a href={`${repoUrl}/blob/main/LICENSE`}>Server AGPL-3.0-only</a>
        {latestVersion ? (
          <a href={`${repoUrl}/releases/tag/v${latestVersion}`} title="Release notes on GitHub">
            v{latestVersion}
          </a>
        ) : null}
        <a href={`mailto:${supportEmail}`}>{supportEmail}</a>
      </nav>
    </footer>
  );
}
