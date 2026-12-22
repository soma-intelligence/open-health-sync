import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";

import { errorLine } from "../lib/errorText";
import { Icon } from "./Icon";

type Tone = "ok" | "bad";

/** A second step offered in the toast, most often Undo for a change the server can reverse. */
export interface ToastAction {
  label: string;
  /** Runs once. A rejection is shown as a toast of its own. */
  run: () => unknown;
  /** Said once run has resolved, "Undone." when left out. */
  done?: string;
}

export interface ToastOptions {
  action?: ToastAction;
}

interface Item {
  id: number;
  message: string;
  tone: Tone;
  action?: ToastAction | undefined;
  /** Set while the item plays its way out. */
  leaving?: boolean;
}

/** How long a toast stays: long enough to read and press Undo. An error stays until it is closed. */
export const TOAST_MS = 6000;
export const TOAST_ACTION_MS = 10000;
// The length of the exit animation in components.css (--op-dur-2).
const EXIT_MS = 220;

export type PushToast = (message: string, tone?: Tone, options?: ToastOptions) => void;

const ToastContext = createContext<PushToast | null>(null);

export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<Item[]>([]);
  const next = useRef(0);
  const timers = useRef(new Map<number, ReturnType<typeof setTimeout>>());

  useEffect(() => {
    const pending = timers.current;
    return () => {
      pending.forEach(clearTimeout);
      pending.clear();
    };
  }, []);

  const remove = useCallback((id: number) => {
    const t = timers.current.get(id);
    if (t !== undefined) clearTimeout(t);
    timers.current.delete(id);
    setItems((all) => all.map((i) => (i.id === id ? { ...i, leaving: true } : i)));
    const gone = setTimeout(() => {
      setItems((all) => all.filter((i) => i.id !== id));
    }, EXIT_MS);
    // Not tracked by id: the exit always finishes.
    timers.current.set(-1 - id, gone);
  }, []);

  const schedule = useCallback(
    (id: number, ms: number) => {
      const old = timers.current.get(id);
      if (old !== undefined) clearTimeout(old);
      timers.current.set(
        id,
        setTimeout(() => {
          remove(id);
        }, ms),
      );
    },
    [remove],
  );

  const push = useCallback<PushToast>(
    (message, tone = "ok", options) => {
      const id = next.current++;
      setItems((all) => [...all, { id, message, tone, action: options?.action }]);
      if (tone === "ok") schedule(id, options?.action ? TOAST_ACTION_MS : TOAST_MS);
    },
    [schedule],
  );

  // Hovered or focused, a toast waits: nobody loses an Undo they were reaching for.
  const hold = (id: number) => {
    const t = timers.current.get(id);
    if (t !== undefined) clearTimeout(t);
    timers.current.delete(id);
  };
  const resume = (item: Item) => {
    if (item.tone === "ok" && !item.leaving) schedule(item.id, item.action ? TOAST_ACTION_MS : TOAST_MS);
  };

  const value = useMemo(() => push, [push]);
  return (
    <ToastContext value={value}>
      {children}
      <section className="toasts" aria-label="Notifications">
        <div className="toast-stack" role="status" aria-live="polite">
          {items
            .filter((i) => i.tone === "ok")
            .map((i) => (
              <ToastItem key={i.id} item={i} onClose={remove} onHold={hold} onResume={resume} push={push} />
            ))}
        </div>
        {/* Each error is an alert of its own, read out as it appears; an empty alert region would sit in the page for nothing. */}
        <div className="toast-stack">
          {items
            .filter((i) => i.tone === "bad")
            .map((i) => (
              <ToastItem key={i.id} item={i} onClose={remove} onHold={hold} onResume={resume} push={push} />
            ))}
        </div>
      </section>
    </ToastContext>
  );
}

function ToastItem({
  item,
  onClose,
  onHold,
  onResume,
  push,
}: {
  item: Item;
  onClose: (id: number) => void;
  onHold: (id: number) => void;
  onResume: (item: Item) => void;
  push: PushToast;
}) {
  const [busy, setBusy] = useState(false);
  const { action } = item;
  return (
    <div
      className={`toast ${item.tone}${item.leaving ? " leaving" : ""}`}
      role={item.tone === "bad" ? "alert" : undefined}
      onMouseEnter={() => {
        onHold(item.id);
      }}
      onMouseLeave={() => {
        onResume(item);
      }}
      onFocus={() => {
        onHold(item.id);
      }}
      onBlur={() => {
        onResume(item);
      }}
    >
      <Icon name={item.tone === "bad" ? "alert" : "check"} size="sm" />
      <p className="toast-text">{item.message}</p>
      {action ? (
        <button
          type="button"
          className="toast-action"
          disabled={busy}
          aria-busy={busy}
          onClick={() => {
            setBusy(true);
            Promise.resolve()
              .then(() => action.run())
              .then(
                () => {
                  onClose(item.id);
                  push(action.done ?? "Undone.");
                },
                (e: unknown) => {
                  onClose(item.id);
                  push(errorLine(e, `${action.label} did not go through. Try it from the page.`), "bad");
                },
              );
          }}
        >
          {action.label}
        </button>
      ) : null}
      <button
        type="button"
        className="toast-close"
        aria-label="Dismiss"
        onClick={() => {
          onClose(item.id);
        }}
      >
        <Icon name="x" size="sm" />
      </button>
    </div>
  );
}

export function useToast(): PushToast {
  const push = useContext(ToastContext);
  if (!push) throw new Error("ToastProvider is missing");
  return push;
}
