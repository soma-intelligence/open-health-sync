import { useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";

import { ApiError } from "../../api/client";
import { isDemoUser } from "../../lib/demo";
import { relTime } from "../../lib/format";
import { gettingStarted, needsYou } from "../../lib/pipeline";
import { useInspect, type InspectorEntry } from "../../inspector/InspectorProvider";
import { useOnline } from "../../shell/OfflineNotice";
import { useSession } from "../../session/SessionProvider";
import { Button } from "../../ui/Button";
import { ErrorPanel } from "../../ui/ErrorPanel";
import { Icon } from "../../ui/Icon";
import { Pill } from "../../ui/Pill";
import { RefreshFailed } from "../../ui/RefreshFailed";
import { useKeysQuery } from "../keys/api";
import { PAGE_SIZE, useUsersQuery } from "../users/api";
import { useWebhooksQuery } from "../webhooks/api";
import { PIPELINE_KEY, usePipelineQuery, useProbe } from "./api";
import { AttentionList } from "./AttentionList";
import { GettingStarted } from "./GettingStarted";
import { PipelineBand } from "./PipelineBand";
import { SourcesCard } from "./SourcesCard";
import { Skeleton } from "../../ui/Skeleton";

/**
 * What the probes say, honestly: a pill that stayed green while the browser was offline or the
 * server stopped answering would tell the operator all is well when nobody knows.
 */
export function probeState(
  kind: "health" | "ready",
  probe: { isPending: boolean; isError: boolean; error: unknown },
  online: boolean,
): { tone: "ok" | "warn" | "bad" | "off"; text: string; title: string } | null {
  if (!online) {
    return kind === "health"
      ? { tone: "off", text: "Offline", title: "This browser has no connection: the state of the API is unknown until it is back." }
      : null;
  }
  if (probe.isPending) return null;
  if (!probe.isError) {
    return kind === "health"
      ? { tone: "ok", text: "API live", title: "GET /healthz answered just now." }
      : { tone: "ok", text: "Ready", title: "GET /readyz answered: the database and the raw store are reachable." };
  }
  const error = probe.error;
  // No answer at all: the server is down, restarting or out of reach. Readiness then says nothing more.
  if (!(error instanceof ApiError)) {
    return kind === "health"
      ? { tone: "bad", text: "API unreachable", title: "GET /healthz got no answer. Check that the server is running and reachable from this browser." }
      : null;
  }
  const detail = error.detail !== "" ? error.detail : `HTTP ${String(error.status)}`;
  if (kind === "ready") return { tone: "bad", text: "Not ready", title: `GET /readyz: ${detail}` };
  return { tone: "warn", text: "API degraded", title: `GET /healthz answered ${String(error.status)}: ${detail}` };
}

function Probe({ path }: { path: "/healthz" | "/readyz" }) {
  const probe = useProbe(path);
  const online = useOnline();
  const state = probeState(path === "/healthz" ? "health" : "ready", probe, online);
  if (!state) return null;
  return (
    <span title={state.title}>
      <Pill tone={state.tone}>{state.text}</Pill>
    </span>
  );
}

export function OverviewPage() {
  const { session } = useSession();
  const queryClient = useQueryClient();
  const pipeline = usePipelineQuery();
  const online = useOnline();
  const { data, error } = pipeline;
  // Endpoints are only listed when the pipeline counts one in trouble, so a quiet tenant reads no list.
  const troubled = data !== undefined && data.delivery.endpoints_failing + data.delivery.endpoints_disabled > 0;
  const webhooks = useWebhooksQuery({ enabled: troubled });
  const keys = useKeysQuery({ glance: true });
  const steps = data ? gettingStarted(data) : [];
  const setupLeft = steps.some((i) => !i.done);
  const items = data ? needsYou(data, troubled ? webhooks.data?.data : undefined, keys.data?.data) : [];
  // Demo data only: every user is a demo persona. Read when one page holds every user.
  const few = data !== undefined && data.users.active > 0 && data.users.active <= PAGE_SIZE && data.data.records > 0;
  const users = useUsersQuery(undefined, "", { enabled: few });
  const demoOnly = few && users.data !== undefined && users.data.next_cursor === null && users.data.data.length > 0 && users.data.data.every(isDemoUser);

  const entry = useMemo<InspectorEntry | null>(() => {
    if (data === undefined && !(error instanceof ApiError)) return null;
    const base = { kind: "pipeline" as const, title: "Pipeline", request: { method: "GET" as const, path: "/v1/pipeline" } };
    return error instanceof ApiError && data === undefined ? { ...base, response: undefined, error } : { ...base, response: data };
  }, [data, error]);
  useInspect(entry);

  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: PIPELINE_KEY });
    void queryClient.invalidateQueries({ queryKey: ["probe"] });
  };

  // Until setup is done and nothing is broken, the steps are the one priority: they come first.
  const stepsFirst = setupLeft && items.every((i) => i.chip === "Setup");

  return (
    <div className="page">
      <header className="page-head">
        <div>
          <h1 className="page-title">Overview</h1>
          {session ? <p className="page-sub">{`Everything flowing into ${session.acting_tenant.name}, right now.`}</p> : null}
        </div>
        <div className="page-actions">
          <Probe path="/healthz" />
          <Probe path="/readyz" />
          <Button onClick={refresh} disabled={pipeline.isFetching} aria-busy={pipeline.isFetching}>
            <Icon name="refresh" size="sm" />
            {pipeline.isFetching && !pipeline.isPending ? "Refreshing" : "Refresh"}
          </Button>
        </div>
      </header>
      {pipeline.isPending ? (
        <Skeleton kind="tiles" count={5} label="Loading the pipeline" />
      ) : null}
      {error !== null && data === undefined ? <ErrorPanel error={error} retry /> : null}
      {error !== null && data !== undefined ? (
        <RefreshFailed error={error} updatedAt={pipeline.dataUpdatedAt} onRetry={refresh} busy={pipeline.isFetching} />
      ) : null}
      {data ? (
        <>
          {demoOnly ? (
            <div className="notice-bar demo-notice" role="note">
              <Icon name="alert" size="sm" />
              <p>
                Demo data only: every user here was made by <span className="mono">ohs seed --demo</span>, and their records are
                synthetic.
              </p>
            </div>
          ) : null}
          {stepsFirst ? <GettingStarted items={steps} /> : null}
          <PipelineBand
            pipeline={data}
            stale={error !== null}
            offline={!online}
            foot={
              items.length === 0 ? (
                <p className="all-clear">
                  <Icon name="check" size="sm" />
                  <span>
                    <b>Nothing needs you.</b> {`Last check ${relTime(data.generated_at)}.`}
                  </span>
                </p>
              ) : undefined
            }
          />
          <div className={items.length === 0 ? "overview-cards single" : "overview-cards"}>
            {items.length > 0 ? <AttentionList items={items} setupLeft={setupLeft} /> : null}
            <SourcesCard sources={data.sources} />
          </div>
          {setupLeft && !stepsFirst ? <GettingStarted items={steps} /> : null}
        </>
      ) : null}
    </div>
  );
}
