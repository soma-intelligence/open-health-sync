import { onlineManager } from "@tanstack/react-query";
import { act, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Route, Routes } from "react-router";

import type { ConsoleSession, Pipeline } from "../../api/types";
import { AppShell } from "../../shell/AppShell";
import { fakeApi, type FakeApi, type FakeReply } from "../../test/fake-api";
import sessionJson from "../../test/fixtures/session.json";
import { renderWithApp } from "../../test/render";
import { OverviewPage } from "./OverviewPage";

const session = sessionJson as ConsoleSession;

const quiet: Pipeline = {
  generated_at: "2026-10-13T12:00:00Z",
  users: { active: 2, deleting: 0 },
  sources: [{ slug: "oura", name: "Oura", kinds: ["oauth"], enabled: true, connections: { active: 2 }, broken: 0, records: 0, paused_until: null }],
  sync: { queued: 1, running: 0, retrying: 0, rate_limited: 0, failed_24h: 0, succeeded_24h: 40 },
  processing: { pending: 0, running: 0, parked: 0, rejected_records: 0 },
  storage: { raw_objects_24h: 12, raw_bytes_24h: 2_500_000 },
  delivery: { endpoints: 1, endpoints_failing: 0, endpoints_disabled: 0, pending: 0, parked: 0 },
  data: { records: 1234, users: 2, sources: 1, last_synced_at: "2026-10-13T11:00:00Z" },
};

const fresh: Pipeline = {
  ...quiet,
  users: { active: 0, deleting: 0 },
  sources: [],
  sync: { ...quiet.sync, queued: 0, succeeded_24h: 0 },
  storage: { raw_objects_24h: 0, raw_bytes_24h: 0 },
  delivery: { ...quiet.delivery, endpoints: 0 },
  data: { records: 0, users: 0, sources: 0, last_synced_at: null },
};

const trouble: Pipeline = {
  ...quiet,
  sources: [{ ...(quiet.sources[0] as Pipeline["sources"][number]), connections: { active: 1, needs_reauth: 1 } }],
  processing: { ...quiet.processing, parked: 2 },
};

const up: FakeReply = { status: 200, body: "ok" };

function view(pipeline: FakeReply, extra: Record<string, FakeReply> = {}): ReturnType<typeof renderWithApp> & { api: FakeApi } {
  const api = fakeApi({ "GET /v1/pipeline": pipeline, "GET /healthz": up, "GET /readyz": up, ...extra });
  const ui = (
    <Routes>
      <Route element={<AppShell />}>
        <Route path="overview" element={<OverviewPage />} />
        <Route path="jobs" element={<p>jobs page</p>} />
      </Route>
    </Routes>
  );
  return renderWithApp(ui, { session, api, route: "/console/overview" });
}

describe("overview", () => {
  afterEach(() => {
    window.localStorage.clear();
  });

  it("opens on the Pipeline, live card with five stages", async () => {
    view({ body: quiet });
    expect(await screen.findByRole("heading", { name: "Overview", level: 1 })).toBeInTheDocument();
    expect(screen.getByText("Everything flowing into Acme, right now.")).toBeInTheDocument();
    const band = await screen.findByRole("region", { name: "Pipeline, live" });
    expect(band).toHaveClass("pipeline");
    // Totals stored lead Sources and Storage: the same counts as the user page, over every user.
    const headline: Record<string, string> = { Sources: "1", Sync: "40", Processing: "0", Storage: "1,234", Delivery: "1" };
    const stages = within(within(band).getByRole("list", { name: "Stages, in the order data flows" }));
    for (const [title, figure] of Object.entries(headline)) {
      const stage = stages.getByRole("listitem", { name: title });
      expect(stage.querySelector(".stage-num")).toHaveTextContent(new RegExp(`^${figure}$`));
    }
    expect(stages.getAllByRole("listitem")).toHaveLength(5);
    expect(stages.getAllByRole("listitem").map((s) => s.querySelector(".stage-step")?.textContent)).toEqual(["1", "2", "3", "4", "5"]);
    const storage = within(stages.getByRole("listitem", { name: "Storage" }));
    expect(storage.getByText("Records stored")).toBeInTheDocument();
    expect(storage.getByText("2.5 MB")).toBeInTheDocument();
    expect(storage.getByText(/^Raw data, last 24\sh$/)).toBeInTheDocument();
    expect(within(stages.getByRole("listitem", { name: "Sync" })).getByText("OK")).toBeInTheDocument();
  });

  it("lists what needs you, each with one button to the page that fixes it", async () => {
    view({ body: trouble });
    const card = (await screen.findByRole("heading", { name: "Needs you" })).closest("section");
    expect(card).not.toBeNull();
    const list = within(card as HTMLElement);
    expect(list.getByRole("link", { name: /Oura token expired for 1 user/ })).toHaveAttribute("href", "/console/users");
    expect(list.getByRole("link", { name: /2 processing jobs are parked/ })).toHaveAttribute("href", "/console/jobs");
  });

  it("says so in one line under the stages when nothing needs attention", async () => {
    view({ body: quiet });
    const band = await screen.findByRole("region", { name: "Pipeline, live" });
    expect(within(band).getByText("Nothing needs you.")).toBeInTheDocument();
    expect(within(band).getByText(/Last check/)).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Needs you" })).not.toBeInTheDocument();
  });

  it("shows the getting started checklist until every item is done", async () => {
    const first = view({ body: fresh });
    const heading = await screen.findByRole("heading", { name: "Get started" });
    expect(screen.getByText("0 of 5 done")).toBeInTheDocument();
    const card = within(heading.closest("section") as HTMLElement);
    // One line a step; only the next one has a button.
    expect(card.getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      expect.stringContaining("Turn on a cloud provider"),
      "Add a user",
      "Connect an account or an app",
      "Receive data",
      "Add a webhook endpoint",
    ]);
    expect(card.getAllByRole("link")).toHaveLength(1);
    expect(card.getByRole("link", { name: "Open providers: Turn on a cloud provider" })).toHaveAttribute("href", "/console/providers");
    first.unmount();

    view({ body: quiet });
    await screen.findByRole("region", { name: "Pipeline, live" });
    expect(screen.queryByRole("heading", { name: "Get started" })).not.toBeInTheDocument();
  });

  it("counts the steps that are done, and the next step carries the button", async () => {
    view({ body: { ...fresh, users: { active: 1, deleting: 0 } } });
    expect(await screen.findByText("1 of 5 done")).toBeInTheDocument();
    const card = within(screen.getByRole("heading", { name: "Get started" }).closest("section") as HTMLElement);
    expect(card.getByText("Add a user").closest("li")).toHaveClass("done");
    expect(card.getByRole("link", { name: "Open providers: Turn on a cloud provider" })).toBeInTheDocument();
  });

  it("says when the tenant holds demo data only", async () => {
    const demo = (ref: string) => ({
      id: `id-${ref}`,
      external_ref: ref,
      status: "active",
      created_at: "2026-10-01T08:00:00Z",
      timezone: null,
      timezone_source: null,
      sources: 2,
      last_data_at: "2026-10-13T11:00:00Z",
    });
    const first = view({ body: quiet }, { "GET /v1/users": { body: { data: [demo("demo-user"), demo("demo-runner")], next_cursor: null } } });
    expect(await screen.findByRole("note")).toHaveTextContent(/Demo data only/);
    first.unmount();

    view({ body: quiet }, { "GET /v1/users": { body: { data: [demo("demo-user"), demo("customer-9")], next_cursor: null } } });
    await screen.findByRole("region", { name: "Pipeline, live" });
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByText(/Demo data only/)).not.toBeInTheDocument();
  });

  it("shows healthz and readyz", async () => {
    view({ body: quiet });
    expect(await screen.findByText("API live")).toBeInTheDocument();
    expect(await screen.findByText("Ready")).toBeInTheDocument();
  });

  it("turns API live and Live grey while the browser is offline", async () => {
    view({ body: quiet });
    expect(await screen.findByText("API live")).toBeInTheDocument();
    await screen.findByRole("region", { name: "Pipeline, live" });
    act(() => {
      onlineManager.setOnline(false);
    });
    try {
      expect(screen.queryByText("API live")).not.toBeInTheDocument();
      expect(screen.getByText("Offline")).toBeInTheDocument();
      expect(screen.getByRole("region", { name: "Pipeline, last known" })).toHaveTextContent("Offline, last known");
    } finally {
      act(() => {
        onlineManager.setOnline(true);
      });
    }
  });

  it("says the API is unreachable when the probe gets no answer", async () => {
    view({ body: quiet }, {
        // No answer at all: fetch rejects, as it does when the server is down.
        "GET /healthz": (() => {
          throw new TypeError("Failed to fetch");
        }) as unknown as FakeReply,
      });
    expect(await screen.findByText("API unreachable")).toBeInTheDocument();
  });

  it("shows a probe that fails", async () => {
    view({ body: quiet }, { "GET /readyz": { status: 503, body: { title: "Service Unavailable", status: 503, detail: "database not ready" } } });
    expect(await screen.findByText("Not ready")).toBeInTheDocument();
    expect(screen.getByText("API live")).toBeInTheDocument();
  });

  it("puts the pipeline call in the inspector", async () => {
    view({ body: quiet });
    await screen.findByRole("region", { name: "Pipeline, live" });
    const pane = within(screen.getByRole("complementary", { name: "Inspector" }));
    expect(await pane.findByText("pipeline")).toBeInTheDocument();
    expect(pane.getByText("GET")).toBeInTheDocument();
    expect(pane.getByText("/v1/pipeline")).toBeInTheDocument();
    expect(pane.getByText(/"succeeded_24h": 40/)).toBeInTheDocument();
  });

  it("refetches when Refresh is pressed", async () => {
    const { api } = view({ body: quiet });
    await screen.findByRole("region", { name: "Pipeline, live" });
    expect(api.callsTo("GET /v1/pipeline")).toHaveLength(1);
    await userEvent.setup().click(screen.getByRole("button", { name: "Refresh" }));
    await vi.waitFor(() => {
      expect(api.callsTo("GET /v1/pipeline")).toHaveLength(2);
    });
  });

  it("says what failed in words, with the API detail and a way to try again", async () => {
    const { api } = view({ status: 503, body: { title: "Service Unavailable", status: 503, detail: "the database is not reachable" } });
    const alert = await screen.findByRole("alert");
    expect(within(alert).getByText("The server is not ready yet. Try again in a moment.")).toBeInTheDocument();
    expect(within(alert).getByText("the database is not reachable")).toBeInTheDocument();
    // Said once: no raw status line beside the panel.
    expect(screen.queryByText(/HTTP 503/)).not.toBeInTheDocument();
    const calls = api.callsTo("GET /v1/pipeline").length;
    await userEvent.setup().click(within(alert).getByRole("button", { name: "Try again" }));
    await vi.waitFor(() => {
      expect(api.callsTo("GET /v1/pipeline").length).toBeGreaterThan(calls);
    });
    expect(screen.queryByRole("region", { name: "Pipeline, live" })).not.toBeInTheDocument();
    const pane = within(screen.getByRole("complementary", { name: "Inspector" }));
    expect(await pane.findByText("503")).toBeInTheDocument();
  });
});
