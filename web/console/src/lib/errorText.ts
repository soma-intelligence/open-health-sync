import { ApiError } from "../api/client";

/** What an operator reads for a failed request: what happened and what to do, in words. */
export interface ErrorText {
  /** One sentence for the page. */
  message: string;
  /** The server's own words, when they add something to the message; shown smaller. */
  detail: string | null;
  /** What to check before trying again, when the message alone does not say; null when it does. */
  check: string | null;
}

// Server details that say nothing the message does not already say.
const BLAND = new Set(["internal error", "internal server error", "service unavailable", "bad gateway", "gateway timeout"]);

/** "in 30 s" or "in 2 min", and the clock time it ends, for a Retry-After. */
export function waitText(seconds: number, now = Date.now()): string {
  const at = new Date(now + seconds * 1000).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
  const span = seconds < 90 ? `${String(Math.max(1, seconds))} s` : `${String(Math.round(seconds / 60))} min`;
  return `in ${span} (at ${at})`;
}

export function errorText(error: unknown, now = Date.now()): ErrorText {
  if (error instanceof ApiError) {
    const detail = error.detail.trim();
    const extra = detail !== "" && !BLAND.has(detail.toLowerCase()) ? detail : null;
    const wait = error.retryAfter !== null ? waitText(error.retryAfter, now) : null;
    if (error.status === 503) {
      return {
        message: wait ? `The server is not ready yet. Try again ${wait}.` : "The server is not ready yet. Try again in a moment.",
        detail: extra,
        check: "If it stays this way, run ohs doctor on the server: it says which part is not ready (database, raw store, migrations).",
      };
    }
    if (error.status >= 500) {
      return {
        message: "The server had a problem with this request. Try again; if it keeps failing, give the request id below to whoever runs this server.",
        detail: extra,
        check: "The server log has the full error under the same request id.",
      };
    }
    if (error.status === 429) {
      return {
        message: wait ? `Too many requests. You can try again ${wait}.` : "Too many requests. Wait a moment, then try again.",
        detail: extra,
        check: null,
      };
    }
    return { message: detail !== "" ? detail : `The server refused this request (HTTP ${String(error.status)}).`, detail: null, check: null };
  }
  // fetch rejects with a TypeError when no answer came back at all.
  if (error instanceof TypeError) {
    return {
      message: "Cannot reach the server. Check your connection, then try again.",
      detail: null,
      check: "Still failing with a working connection? The server may be down or restarting: check that it is running.",
    };
  }
  if (error instanceof Error && error.message !== "") return { message: error.message, detail: null, check: null };
  return { message: "Something went wrong.", detail: null, check: null };
}

/** errorText in one line, for a toast. */
export function errorLine(error: unknown, fallback: string): string {
  if (!(error instanceof Error)) return fallback;
  const { message, detail } = errorText(error);
  return detail ? `${message} (${detail})` : message;
}
