/**
 * Where the console sends people outside itself: the other surfaces of Open Health Sync and a
 * human to ask. Absolute URLs: the console runs on any instance, the rest lives on these hosts.
 */
export const LINKS = {
  site: "https://openhealthsync.com",
  portal: "https://app.openhealthsync.com/portal",
  docs: "https://openhealthsync.com/docs",
  /** The API keys guide: what a tenant key is and where an instance prints its first one. */
  keysGuide: "https://openhealthsync.com/docs/self-hosting/console#sign-in",
  apiGuide: "https://openhealthsync.com/docs/api-reference",
  github: "https://github.com/soma-intelligence/open-health-sync",
  issues: "https://github.com/soma-intelligence/open-health-sync/issues/new/choose",
  support: "mailto:support@openhealthsync.com",
} as const;

export const SUPPORT_EMAIL = "support@openhealthsync.com";
