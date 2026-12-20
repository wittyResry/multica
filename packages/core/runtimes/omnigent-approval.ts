export interface OmnigentApprovalRequest {
  elicitationId: string;
  message: string;
  seq: number;
}

export interface OmnigentPolicyDenial {
  phase?: string;
  reason: string;
  seq: number;
}

export type OmnigentNoticeEvent =
  | { kind: "approval_required"; elicitationId: string; message: string }
  | { kind: "approval_resolved"; elicitationId: string; action: string }
  | { kind: "policy_denied"; phase?: string; reason: string };

const APPROVAL_REQ_LINE_RE =
  /^\[Omnigent Approval Required\]\s+id=([^\s:]+):\s*(.+)$/gm;
const APPROVAL_RESOLVED_LINE_RE =
  /^\[Omnigent Approval ([^\]]+)\]\s+id=(\S+)/gm;
const POLICY_DENIED_LINE_RE =
  /^\[Omnigent Policy Denied(?:\s+\(([^)]+)\))?\]\s*(.+)$/gm;

/**
 * Parse the first Omnigent notice found in a transcript message content block
 * (Multica's daemon flushes `agent.MessageNotice` as `type: "text"`, which may
 * be coalesced with surrounding text chunks). Pure utility shared across Web,
 * Desktop, iOS, and Android clients.
 */
export function parseOmnigentNotice(content: string | undefined | null): OmnigentNoticeEvent | null {
  if (!content || !content.includes("[Omnigent ")) return null;

  APPROVAL_REQ_LINE_RE.lastIndex = 0;
  const reqMatch = APPROVAL_REQ_LINE_RE.exec(content);
  if (reqMatch) {
    return {
      kind: "approval_required",
      elicitationId: reqMatch[1] ?? "",
      message: (reqMatch[2] ?? "").trim(),
    };
  }

  APPROVAL_RESOLVED_LINE_RE.lastIndex = 0;
  const resMatch = APPROVAL_RESOLVED_LINE_RE.exec(content);
  if (resMatch) {
    return {
      kind: "approval_resolved",
      action: (resMatch[1] ?? "").trim(),
      elicitationId: resMatch[2] ?? "",
    };
  }

  POLICY_DENIED_LINE_RE.lastIndex = 0;
  const denyMatch = POLICY_DENIED_LINE_RE.exec(content);
  if (denyMatch) {
    return {
      kind: "policy_denied",
      phase: denyMatch[1]?.trim() || undefined,
      reason: (denyMatch[2] ?? "").trim(),
    };
  }

  return null;
}

/**
 * Scan ordered task messages (including coalesced `type: "text"` blocks) and
 * return Omnigent ASK approval requests that have not yet been resolved by a
 * subsequent `[Omnigent Approval <action>]` line.
 */
export function findPendingOmnigentApprovals(
  messages: readonly { seq: number; type: string; content?: string }[],
): OmnigentApprovalRequest[] {
  const pending = new Map<string, OmnigentApprovalRequest>();
  const ordered = [...messages].sort((a, b) => a.seq - b.seq);

  for (const msg of ordered) {
    const content = msg.content;
    if (!content || !content.includes("[Omnigent ")) continue;

    for (const line of content.split(/\r?\n/)) {
      const parsed = parseOmnigentNotice(line);
      if (!parsed) continue;
      if (parsed.kind === "approval_required" && parsed.elicitationId) {
        pending.set(parsed.elicitationId, {
          elicitationId: parsed.elicitationId,
          message: parsed.message,
          seq: msg.seq,
        });
      } else if (parsed.kind === "approval_resolved" && parsed.elicitationId) {
        pending.delete(parsed.elicitationId);
      }
    }
  }

  return Array.from(pending.values());
}

/**
 * Format the slash command recognized by `parseOmnigentApprovalCommand` in
 * `server/pkg/agent/omnigent.go` when delivered via Multica supplement/comment.
 */
export function formatOmnigentApprovalCommand(
  action: "accept" | "decline" | "cancel",
  elicitationId: string,
): string {
  const verb = action === "accept" ? "/approve" : action === "decline" ? "/deny" : "/cancel";
  return elicitationId ? `${verb} ${elicitationId}` : verb;
}
