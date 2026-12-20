import { useState } from "react";
import { View } from "react-native";
import { Ionicons } from "@expo/vector-icons";
import { useColorScheme } from "nativewind";
import {
  findPendingOmnigentApprovals,
  formatOmnigentApprovalCommand,
  type OmnigentApprovalRequest,
} from "@multica/core/runtimes";
import type { TaskMessagePayload } from "@multica/core/types";
import { Button } from "@/components/ui/button";
import { Text } from "@/components/ui/text";
import { THEME } from "@/lib/theme";

/**
 * Native iOS & Android approval card displayed inside a live run transcript
 * whenever an Omnigent session pauses on a CEL or cost-budget ASK gate.
 */
export function OmnigentApprovalCard({
  items,
  onRespond,
}: {
  items: readonly TaskMessagePayload[];
  onRespond?: (command: string, request: OmnigentApprovalRequest) => Promise<void> | void;
}) {
  const pending = findPendingOmnigentApprovals(items);
  const { colorScheme } = useColorScheme();
  const theme = THEME[colorScheme === "dark" ? "dark" : "light"];
  const [busyId, setBusyId] = useState<string | null>(null);
  const [decided, setDecided] = useState<Record<string, "accept" | "decline">>({});

  if (pending.length === 0) return null;

  const submit = async (req: OmnigentApprovalRequest, action: "accept" | "decline") => {
    if (!onRespond || busyId === req.elicitationId) return;
    setBusyId(req.elicitationId);
    try {
      await onRespond(formatOmnigentApprovalCommand(action, req.elicitationId), req);
      setDecided((prev) => ({ ...prev, [req.elicitationId]: action }));
    } finally {
      setBusyId(null);
    }
  };

  return (
    <View className="gap-3 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-3">
      {pending.map((req) => {
        const verdict = decided[req.elicitationId];
        const busy = busyId === req.elicitationId;
        return (
          <View key={req.elicitationId} className="gap-2">
            <View className="flex-row items-center gap-2">
              <Ionicons name="shield-checkmark-outline" size={16} color={theme.foreground} />
              <Text className="flex-1 text-xs font-semibold text-foreground">
                Omnigent Approval · {req.elicitationId}
              </Text>
            </View>
            <Text selectable className="text-sm text-foreground">
              {req.message}
            </Text>
            {onRespond ? (
              verdict ? (
                <Text className="font-mono text-xs text-muted-foreground">
                  {verdict === "accept" ? "Approved — resuming session…" : "Denied — sent to session"}
                </Text>
              ) : (
                <View className="flex-row gap-2 pt-1">
                  <Button
                    size="sm"
                    disabled={busy}
                    onPress={() => void submit(req, "accept")}
                    className="flex-1"
                  >
                    <Text>Approve</Text>
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={busy}
                    onPress={() => void submit(req, "decline")}
                    className="flex-1"
                  >
                    <Text>Deny</Text>
                  </Button>
                </View>
              )
            ) : null}
          </View>
        );
      })}
    </View>
  );
}
