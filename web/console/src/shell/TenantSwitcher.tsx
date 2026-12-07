import { useEffect, useState } from "react";
import { useNavigate } from "react-router";

import { errorLine } from "../lib/errorText";
import type { AdminTenant, AdminTenantList } from "../api/types";
import { useApi, useSession } from "../session/SessionProvider";
import { useToast } from "../ui/Toast";

/** Instance admin only: acts as another tenant. The list is not cached, so a switch leaves the cache with the session alone. */
export function TenantSwitcher() {
  const api = useApi();
  const { session, switchTenant } = useSession();
  const navigate = useNavigate();
  const toast = useToast();
  const [tenants, setTenants] = useState<AdminTenant[]>([]);
  const [busy, setBusy] = useState(false);
  // Said under the picker, once: the page shows its own error, so a toast here would say it twice.
  const [failed, setFailed] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let live = true;
    api
      .get<AdminTenantList>("/v1/admin/tenants")
      .then((page) => {
        if (!live) return;
        setTenants(page.data);
        setFailed(null);
      })
      .catch((e: unknown) => {
        if (live) setFailed(errorLine(e, "The request failed."));
      });
    return () => {
      live = false;
    };
  }, [api, attempt]);

  if (!session) return null;
  const acting = session.acting_tenant;
  const options = tenants.some((t) => t.id === acting.id) ? tenants : [{ id: acting.id, name: acting.name }, ...tenants];

  const choose = async (id: string) => {
    if (id === acting.id || busy) return;
    setBusy(true);
    try {
      await switchTenant(id);
      void navigate("/overview");
    } catch (e) {
      toast(errorLine(e, "The tenant could not be switched."), "bad");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="tenant-switch">
      <label htmlFor="acting-tenant">Acting tenant</label>
      <select
        id="acting-tenant"
        className="input"
        value={acting.id}
        disabled={busy}
        onChange={(e) => {
          void choose(e.target.value);
        }}
      >
        {options.map((t) => (
          <option key={t.id} value={t.id}>
            {t.name}
          </option>
        ))}
      </select>
      {failed ? (
        <p className="tenant-switch-error" role="status">
          {`The other tenants did not load. ${failed}`}{" "}
          <button
            type="button"
            className="link-btn"
            onClick={() => {
              setAttempt((n) => n + 1);
            }}
          >
            Try again
          </button>
        </p>
      ) : null}
    </div>
  );
}
