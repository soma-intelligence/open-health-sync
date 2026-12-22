import { Link } from "react-router";

import { Card } from "../ui/Card";
import { EmptyState } from "../ui/EmptyState";

export function NotFoundPage() {
  return (
    <div className="page">
      <header className="page-head">
        <div>
          <h1 className="page-title">Page not found</h1>
          <p className="page-sub">There is nothing at this address in the console.</p>
        </div>
      </header>
      <Card>
        <EmptyState
          icon="search"
          title="Nothing here"
          action={
            <Link className="btn" to="/overview">
              Go to the overview
            </Link>
          }
        >
          The link may be old or mistyped. Search with the box at the top, or start again from the overview.
        </EmptyState>
      </Card>
    </div>
  );
}
