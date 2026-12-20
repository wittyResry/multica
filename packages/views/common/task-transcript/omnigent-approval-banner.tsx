"use client";

import { useState } from "react";
import { ShieldAlert, Check, X } from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import {
  findPendingOmnigentApprovals,
  formatOmnigentApprovalCommand,
  type OmnigentApprovalRequest,
} from "@multica/core/runtimes";

export interface OmnigentApprovalBannerProps {
  messages: readonly { seq: number; type: string; content?: string }[];
  /**
   * Callback that delivers `/approve <id>` or `/deny <id>` to the running
   * Omnigent session (typically via Multica's issue comment or chat supplement).
   */
  onRespond?: (command: string, request: OmnigentApprovalRequest) => Promise<void> | void;
}

/**
 * Interactive Web & Desktop approval bar rendered whenever a live Omnigent
 * execution pauses on a CEL or cost-budget ASK gate.
 */
export function OmnigentApprovalBanner({
  messages,
  onRespond,
}: OmnigentApprovalBannerProps) {
  const pending = findPendingOmnigentApprovals(messages);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [submittedIds, setSubmittedIds] = useState<Record<string, "accept" | "decline">>({});

  if (pending.length === 0) return null;

  const handleDecision = async (
    req: OmnigentApprovalRequest,
    action: "accept" | "decline",
  ) => {
    if (!onRespond || busyId === req.elicitationId) return;
    setBusyId(req.elicitationId);
    try {
      await onRespond(formatOmnigentApprovalCommand(action, req.elicitationId), req);
      setSubmittedIds((prev) => ({ ...prev, [req.elicitationId]: action }));
    } finally {
      setBusyId(null);
    }
  };

  return (
    <div
      data-slot="omnigent-approval-banner"
      className="space-y-2 rounded-lg border border-warning/40 bg-warning/10 px-3 py-2.5 text-caption"
    >
      {pending.map((req) => {
        const decided = submittedIds[req.elicitationId];
        const busy = busyId === req.elicitationId;
        return (
          <div
            key={req.elicitationId}
            className="flex flex-wrap items-center justify-between gap-2"
          >
            <div className="flex min-w-0 flex-1 items-start gap-2">
              <ShieldAlert className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden="true" />
              <div className="min-w-0">
                <div className="font-medium text-foreground">
                  Omnigent Approval Required
                  <span className="ml-1.5 font-mono text-micro text-muted-foreground">
                    {req.elicitationId}
                  </span>
                </div>
                <p className="text-muted-foreground break-words">{req.message}</p>
              </div>
            </div>
            {onRespond ? (
              <div className="flex shrink-0 items-center gap-1.5">
                {decided ? (
                  <span className="rounded bg-muted px-2 py-0.5 font-mono text-micro text-muted-foreground">
                    {decided === "accept" ? "Approved" : "Denied"}
                  </span>
                ) : (
                  <>
                    <Button
                      type="button"
                      size="sm"
                      variant="default"
                      disabled={busy}
                      onClick={() => void handleDecision(req, "accept")}
                    >
                      <Check className="mr-1 size-3.5" aria-hidden="true" />
                      Approve
                    </Button>
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      disabled={busy}
                      onClick={() => void handleDecision(req, "decline")}
                    >
                      <X className="mr-1 size-3.5" aria-hidden="true" />
                      Deny
                    </Button>
                  </>
                )}
              </div>
            ) : null}
          </div>
        );
      })}
    </div>
  );
}
