import type { ReactNode } from "react";

import { Icon, type IconName } from "./Icon";

export interface EmptyStateProps {
  title: string;
  /** One human sentence: why it is empty, what comes next. */
  children?: ReactNode;
  /** The mark above the title; the page's own icon reads best. */
  icon?: IconName;
  /** The next step, as buttons or links, right where the data will land. */
  action?: ReactNode;
  /** Inside a card or a tab: left aligned and without the mark. */
  compact?: boolean;
}

export function EmptyState({ title, children, icon, action, compact = false }: EmptyStateProps) {
  return (
    <div className={compact ? "empty compact" : "empty"}>
      {icon && !compact ? (
        <span className="empty-mark" aria-hidden="true">
          <Icon name={icon} />
        </span>
      ) : null}
      <h4>{title}</h4>
      {children ? <p>{children}</p> : null}
      {action ? <div className="empty-actions">{action}</div> : null}
    </div>
  );
}
