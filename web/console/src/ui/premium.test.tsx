import { act, render, renderHook, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { ApiError, parseRetryAfter } from "../api/client";
import { errorText, waitText } from "../lib/errorText";
import { useFreshKeys } from "./DataTable";
import { EmptyState } from "./EmptyState";
import { ToastProvider, TOAST_MS, useToast, type ToastOptions } from "./Toast";

function Pusher({ message, tone, options }: { message: string; tone?: "ok" | "bad"; options?: ToastOptions }) {
  const toast = useToast();
  return (
    <button
      type="button"
      onClick={() => {
        toast(message, tone, options);
      }}
    >
      push
    </button>
  );
}

describe("Toast", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("offers Undo, runs it once, and says it was undone", async () => {
    const run = vi.fn().mockResolvedValue(undefined);
    const user = userEvent.setup();
    render(
      <ToastProvider>
        <Pusher message="Endpoint paused." options={{ action: { label: "Undo", run, done: "Endpoint resumed." } }} />
      </ToastProvider>,
    );
    await user.click(screen.getByRole("button", { name: "push" }));
    const status = screen.getByRole("status");
    expect(within(status).getByText("Endpoint paused.")).toBeInTheDocument();
    await user.click(within(status).getByRole("button", { name: "Undo" }));
    expect(run).toHaveBeenCalledTimes(1);
    expect(await screen.findByText("Endpoint resumed.")).toBeInTheDocument();
  });

  it("says when Undo fails, as an error that stays", async () => {
    const user = userEvent.setup();
    const run = () => Promise.reject(new ApiError(409, "the endpoint was deleted", null, null));
    render(
      <ToastProvider>
        <Pusher message="Endpoint paused." options={{ action: { label: "Undo", run } }} />
      </ToastProvider>,
    );
    await user.click(screen.getByRole("button", { name: "push" }));
    await user.click(screen.getByRole("button", { name: "Undo" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("the endpoint was deleted");
  });

  it("closes on Dismiss, goes by itself when it is a success, and keeps an error until it is closed", () => {
    vi.useFakeTimers();
    const { rerender } = render(
      <ToastProvider>
        <Pusher message="Saved." />
      </ToastProvider>,
    );
    act(() => {
      screen.getByRole("button", { name: "push" }).click();
    });
    expect(screen.getByText("Saved.")).toBeInTheDocument();
    act(() => {
      vi.advanceTimersByTime(TOAST_MS + 500);
    });
    expect(screen.queryByText("Saved.")).not.toBeInTheDocument();

    rerender(
      <ToastProvider>
        <Pusher message="Could not save." tone="bad" />
      </ToastProvider>,
    );
    act(() => {
      screen.getByRole("button", { name: "push" }).click();
    });
    act(() => {
      vi.advanceTimersByTime(TOAST_MS * 5);
    });
    expect(screen.getByRole("alert")).toHaveTextContent("Could not save.");
    act(() => {
      screen.getByRole("button", { name: "Dismiss" }).click();
    });
    act(() => {
      vi.advanceTimersByTime(500);
    });
    expect(screen.queryByText("Could not save.")).not.toBeInTheDocument();
  });

  it("waits while hovered", () => {
    vi.useFakeTimers();
    render(
      <ToastProvider>
        <Pusher message="Saved." />
      </ToastProvider>,
    );
    act(() => {
      screen.getByRole("button", { name: "push" }).click();
    });
    const toast = screen.getByText("Saved.").closest(".toast");
    if (!(toast instanceof HTMLElement)) throw new Error("no toast");
    act(() => {
      toast.dispatchEvent(new MouseEvent("mouseover", { bubbles: true }));
    });
    act(() => {
      vi.advanceTimersByTime(TOAST_MS * 3);
    });
    expect(screen.getByText("Saved.")).toBeInTheDocument();
  });
});

describe("EmptyState", () => {
  it("says what is empty, why, and offers the next step", () => {
    render(<EmptyState icon="users" title="No users yet" action={<button type="button">Create the first user</button>}>A user is one person.</EmptyState>);
    expect(screen.getByRole("heading", { name: "No users yet" })).toBeInTheDocument();
    expect(screen.getByText("A user is one person.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Create the first user" })).toBeInTheDocument();
  });
});

describe("useFreshKeys", () => {
  it("marks a row that joins the list, not a whole new page", () => {
    const { result, rerender } = renderHook(({ keys }: { keys: string[] }) => useFreshKeys(keys), { initialProps: { keys: ["a", "b"] } });
    expect(result.current.size).toBe(0);
    rerender({ keys: ["c", "a", "b"] });
    expect([...result.current]).toEqual(["c"]);
    rerender({ keys: ["d", "e", "f", "g"] });
    expect(result.current.size).toBe(0);
  });
});

describe("errors with a wait", () => {
  it("reads Retry-After as seconds or a date", () => {
    const now = Date.parse("2026-12-07T10:00:00Z");
    expect(parseRetryAfter("30")).toBe(30);
    expect(parseRetryAfter("Mon, 07 Dec 2026 10:02:00 GMT", now)).toBe(120);
    expect(parseRetryAfter(null)).toBeNull();
    expect(parseRetryAfter("soon")).toBeNull();
  });

  it("says when a rate limit ends, and what to check on a server fault", () => {
    const now = Date.parse("2026-12-07T10:00:00Z");
    const limited = errorText(new ApiError(429, "", null, null, 30), now);
    expect(limited.message).toBe(`Too many requests. You can try again ${waitText(30, now)}.`);
    expect(limited.message).toMatch(/in 30 s \(at /);
    const fault = errorText(new ApiError(500, "internal error", "req_1", null));
    expect(fault.message).toMatch(/give the request id below to whoever runs this server/);
    expect(fault.check).toMatch(/server log/);
    expect(errorText(new TypeError("Failed to fetch")).check).toMatch(/check that it is running/);
  });
});
