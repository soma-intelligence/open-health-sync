import { ApiError } from "../../api/client";
import { probeState } from "./OverviewPage";

describe("probeState", () => {
  const ok = { isPending: false, isError: false, error: null };

  it("is never green while the browser is offline", () => {
    expect(probeState("health", ok, false)).toMatchObject({ tone: "off", text: "Offline" });
    expect(probeState("ready", ok, false)).toBeNull();
  });

  it("says unreachable when no answer came back", () => {
    const down = { isPending: false, isError: true, error: new TypeError("Failed to fetch") };
    expect(probeState("health", down, true)).toMatchObject({ tone: "bad", text: "API unreachable" });
    expect(probeState("ready", down, true)).toBeNull();
  });

  it("says degraded when the server answers with an error", () => {
    const sick = { isPending: false, isError: true, error: new ApiError(500, "internal error", null, null) };
    expect(probeState("health", sick, true)).toMatchObject({ tone: "warn", text: "API degraded" });
    expect(probeState("ready", { ...sick, error: new ApiError(503, "database not ready", null, null) }, true)).toMatchObject({
      tone: "bad",
      text: "Not ready",
    });
  });

  it("is live when the probe answered", () => {
    expect(probeState("health", ok, true)).toMatchObject({ tone: "ok", text: "API live" });
    expect(probeState("health", { ...ok, isPending: true }, true)).toBeNull();
  });
});
