import { useId, useState } from "react";
import { useNavigate } from "react-router";

import { ConfirmDialog } from "../../ui/ConfirmDialog";
import { useToast } from "../../ui/Toast";
import { useCreateUser } from "./api";

/** The confirmation for POST /v1/users. A blank external id makes a user with none. */
export function CreateUserDialog({ onClose }: { onClose: () => void }) {
  const navigate = useNavigate();
  const create = useCreateUser();
  const toast = useToast();
  const inputId = useId();
  const [externalRef, setExternalRef] = useState("");

  return (
    <ConfirmDialog
      title="New user"
      confirmLabel="Create user"
      onClose={onClose}
      dirty={externalRef.trim() !== ""}
      onConfirm={async () => {
        const user = await create.mutateAsync(externalRef.trim());
        // The next step is on the page it opens: a connection link for this person.
        toast(user.external_ref ? `User ${user.external_ref} created. Next: a connection link.` : "User created. Next: a connection link.");
        void navigate(`/users/${user.id}`);
      }}
      body={
        <div className="field">
          <label htmlFor={inputId}>External id</label>
          <input
            id={inputId}
            className="input mono"
            autoComplete="off"
            spellCheck={false}
            value={externalRef}
            onChange={(e) => {
              setExternalRef(e.target.value);
            }}
          />
          <p className="muted">Your own id for this person. Leave it empty to create a user without one.</p>
        </div>
      }
    />
  );
}
