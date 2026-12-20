import { describe, expect, it } from "vitest";
import {
  findPendingOmnigentApprovals,
  formatOmnigentApprovalCommand,
  parseOmnigentNotice,
} from "./omnigent-approval";

describe("omnigent-approval", () => {
  it("parses approval required, resolved, and policy denied notices", () => {
    expect(
      parseOmnigentNotice(
        "[Omnigent Approval Required] id=elicit_777: Allow git push to main?\nReply with `/approve elicit_777` or `/deny elicit_777` (or `/approve` for latest).",
      ),
    ).toEqual({
      kind: "approval_required",
      elicitationId: "elicit_777",
      message: "Allow git push to main?",
    });

    expect(
      parseOmnigentNotice("[Omnigent Approval accept] id=elicit_777"),
    ).toEqual({
      kind: "approval_resolved",
      action: "accept",
      elicitationId: "elicit_777",
    });

    expect(
      parseOmnigentNotice("[Omnigent Policy Denied (tool_call)] Shell rm -rf blocked"),
    ).toEqual({
      kind: "policy_denied",
      phase: "tool_call",
      reason: "Shell rm -rf blocked",
    });

    expect(parseOmnigentNotice("normal assistant text")).toBeNull();
  });

  it("tracks pending approvals and drops resolved ones", () => {
    const pending = findPendingOmnigentApprovals([
      {
        seq: 1,
        type: "notice",
        content: "[Omnigent Approval Required] id=e1: Run migration?\nReply with `/approve e1`",
      },
      {
        seq: 2,
        type: "notice",
        content: "[Omnigent Approval Required] id=e2: Push to prod?\nReply with `/approve e2`",
      },
      {
        seq: 3,
        type: "text",
        content: "Checking diff...\n\n[Omnigent Approval accept] id=e1\n\nContinuing work.",
      },
    ]);

    expect(pending).toEqual([
      { elicitationId: "e2", message: "Push to prod?", seq: 2 },
    ]);
  });

  it("formats slash commands matching omnigent.go", () => {
    expect(formatOmnigentApprovalCommand("accept", "e2")).toBe("/approve e2");
    expect(formatOmnigentApprovalCommand("decline", "e2")).toBe("/deny e2");
    expect(formatOmnigentApprovalCommand("cancel", "e2")).toBe("/cancel e2");
  });
});
