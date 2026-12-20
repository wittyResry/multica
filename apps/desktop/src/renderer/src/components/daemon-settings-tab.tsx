import { useState, useEffect, useCallback, type ReactNode } from "react";
import { AlertCircle, Info, LogIn } from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import { Switch } from "@multica/ui/components/ui/switch";
import { cn } from "@multica/ui/lib/utils";
import { TruncatedTooltip } from "@multica/ui/components/common/truncated-tooltip";
import { toast } from "sonner";
import {
  SettingsCard,
  SettingsRow,
  SettingsSection,
  SettingsTab,
} from "@multica/views/settings";
import { useT } from "@multica/views/i18n";
import { reauthenticateDaemon } from "../platform/daemon-reauth";
import type {
  CodexHookSetting,
  DaemonPrefs,
  DaemonStatus,
  OmnigentEnginePrefs,
} from "../../../shared/daemon-types";
import {
  DAEMON_STATE_COLORS,
  formatUptime,
} from "../../../shared/daemon-types";
import { daemonStateLabel } from "./daemon-i18n";

// One row inside the diagnostics block. Values that are likely to be
// long IDs / URLs render as monospaced + truncated with a tooltip.
function DiagnosticsRow({
  label,
  value,
  mono,
}: {
  label: string;
  value: ReactNode;
  mono?: boolean;
}) {
  return (
    <div className="grid grid-cols-[140px_minmax(0,1fr)] items-baseline gap-3 py-1.5">
      <span className="text-caption text-muted-foreground">{label}</span>
      <TruncatedTooltip content={typeof value === "string" ? value : undefined} focusable>
        <span
          className={cn(
            "min-w-0 truncate text-body",
            mono && "font-mono text-caption",
          )}
        >
          {value}
        </span>
      </TruncatedTooltip>
    </div>
  );
}

function CodexHooksRow({ status }: { status: DaemonStatus }) {
  const { t } = useT("settings");
  const [setting, setSetting] = useState<CodexHookSetting>();
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  const { profile, externallyManaged, codexInheritUserHooks: active, codexHooksEnvOverride } = status;
  const running = status.state === "running";
  const unsupported = running && active === undefined;
  const pending = running && setting && !setting.managed && setting.enabled !== active;
  useEffect(() => {
    if (!profile || externallyManaged || unsupported) return;
    let cancelled = false;
    setFailed(false);
    window.daemonAPI.codexHooks(profile).then(
      (value) => { if (!cancelled) setSetting(value); },
      () => { if (!cancelled) setFailed(true); },
    );
    return () => { cancelled = true; };
  }, [profile, externallyManaged, unsupported, active, codexHooksEnvOverride]);

  const save = async (enabled: boolean) => {
    if (!profile) return;
    setBusy(true);
    try {
      setSetting(await window.daemonAPI.codexHooks(profile, enabled));
      toast.success(t(($) => $.desktop.daemon.settings_saved));
    } catch {
      toast.error(t(($) => $.desktop.daemon.settings_save_failed));
    } finally {
      setBusy(false);
    }
  };

  const title = t(($) => $.desktop.daemon.codex_hooks);
  return (
    <SettingsRow label={title} description={
      <span className="flex flex-col gap-1">
        <span>{t(($) => $.desktop.daemon.codex_hooks_description)}</span>
        {externallyManaged ? (
          <span>{t(($) => $.desktop.daemon.codex_hooks_external)} <code>multica config set codex_inherit_user_hooks true --profile {profile}</code></span>
        ) : unsupported || failed ? (
          <span>{t(($) => $.desktop.daemon.codex_hooks_unavailable)}</span>
        ) : setting?.managed ? (
          <span>{t(($) => $.desktop.daemon.codex_hooks_override)} <code>MULTICA_CODEX_INHERIT_USER_HOOKS</code></span>
        ) : pending ? (
          <span role="status">{t(($) => $.desktop.daemon.codex_hooks_pending)}</span>
        ) : null}
      </span>
    }>
      <Switch
        aria-label={title}
        checked={setting?.enabled ?? active ?? false}
        onCheckedChange={save}
        disabled={!profile || !setting || busy || failed || externallyManaged || unsupported || setting.managed}
      />
    </SettingsRow>
  );
}

export function DaemonSettingsTab() {
  const { t } = useT("settings");
  const [prefs, setPrefs] = useState<DaemonPrefs>({
    autoStart: true,
    autoStop: false,
    showTrayTaskCount: false,
  });
  const [cliInstalled, setCliInstalled] = useState<boolean | null>(null);
  const [saving, setSaving] = useState(false);
  const [status, setStatus] = useState<DaemonStatus>({ state: "stopped" });
  const [reauthLoading, setReauthLoading] = useState(false);

  useEffect(() => {
    window.daemonAPI.getPrefs().then(setPrefs);
    window.daemonAPI.isCliInstalled().then(setCliInstalled);
    window.daemonAPI.getStatus().then(setStatus);
    return window.daemonAPI.onStatusChange(setStatus);
  }, []);

  const handleReauth = useCallback(async () => {
    setReauthLoading(true);
    await reauthenticateDaemon(t);
    setReauthLoading(false);
  }, [t]);

  const updatePref = useCallback(
    async (key: keyof DaemonPrefs, value: boolean) => {
      setSaving(true);
      try {
        const updated = await window.daemonAPI.setPrefs({ [key]: value });
        setPrefs(updated);
        toast.success(t(($) => $.desktop.daemon.settings_saved), {
          id: "settings-auto-save",
        });
      } catch (error) {
        toast.error(
          error instanceof Error
            ? error.message
            : t(($) => $.desktop.daemon.settings_save_failed),
        );
      } finally {
        setSaving(false);
      }
    },
    [t],
  );

  // The daemon runs somewhere the app can't drive (e.g. inside WSL2 behind a
  // Windows desktop): /health is reachable but the lifecycle CLI can't reach
  // its process. Auto-start/auto-stop can't work, so disable them and say why
  // rather than letting the toggles silently no-op. See #3916.
  const externallyManaged = status.externallyManaged === true;

  return (
    <SettingsTab
      title={t(($) => $.desktop.daemon.title)}
    >

      {status.state === "auth_expired" && (
        <div className="mt-4 flex items-start gap-3 rounded-lg border border-destructive/40 bg-destructive/5 px-4 py-3">
          <AlertCircle className="mt-0.5 size-4 shrink-0 text-destructive" />
          <div className="min-w-0 flex-1">
            <p className="text-body font-medium text-destructive">
              {t(($) => $.desktop.daemon.signin_expired)}
            </p>
            <p className="mt-0.5 text-body text-muted-foreground">
              {t(($) => $.desktop.daemon.signin_expired_description)}
            </p>
          </div>
          <Button
            size="sm"
            className="shrink-0"
            onClick={handleReauth}
            disabled={reauthLoading}
          >
            <LogIn className="size-3.5 mr-1.5" />
            {t(($) => $.desktop.daemon.signin_again)}
          </Button>
        </div>
      )}

      {externallyManaged && (
        <div className="mt-4 flex items-start gap-3 rounded-lg border bg-muted/30 px-4 py-3">
          <Info className="mt-0.5 size-4 shrink-0 text-muted-foreground" />
          <p className="min-w-0 text-body text-muted-foreground">
            {t(($) => $.desktop.daemon.external_description_before)}{" "}
            <code className="font-mono text-caption">multica daemon start</code> /{" "}
            <code className="font-mono text-caption">multica daemon stop</code>
            {t(($) => $.desktop.daemon.external_description_after)}
          </p>
        </div>
      )}

      <SettingsCard>
        <SettingsRow
          label={t(($) => $.desktop.daemon.auto_start_title)}
          description={t(($) => $.desktop.daemon.auto_start_description)}
        >
          <Switch
            checked={prefs.autoStart}
            onCheckedChange={(checked) => updatePref("autoStart", checked)}
            disabled={saving || externallyManaged}
          />
        </SettingsRow>

        <SettingsRow
          label={t(($) => $.desktop.daemon.auto_stop_title)}
          description={t(($) => $.desktop.daemon.auto_stop_description)}
        >
          <Switch
            checked={prefs.autoStop}
            onCheckedChange={(checked) => updatePref("autoStop", checked)}
            disabled={saving || externallyManaged}
          />
        </SettingsRow>

        {window.desktopAPI?.appInfo?.os === "macos" && (
          <SettingsRow
            label={t(($) => $.desktop.daemon.show_tray_task_count_title)}
            description={t(($) => $.desktop.daemon.show_tray_task_count_description)}
          >
            <Switch
              checked={Boolean(prefs.showTrayTaskCount)}
              onCheckedChange={(checked) => updatePref("showTrayTaskCount", checked)}
              disabled={saving}
            />
          </SettingsRow>
        )}

        <CodexHooksRow key={status.profile} status={status} />

        <SettingsRow
          label={t(($) => $.desktop.daemon.cli_status)}
          description={
            cliInstalled === null
              ? t(($) => $.desktop.daemon.cli_checking)
              : cliInstalled
                ? t(($) => $.desktop.daemon.cli_installed)
                : t(($) => $.desktop.daemon.cli_missing)
          }
        >
          {cliInstalled === false && (
            <Button
              variant="outline"
              size="sm"
              onClick={() =>
                window.desktopAPI.openExternal(
                  "https://github.com/multica-ai/multica#cli-installation",
                )
              }
            >
              {t(($) => $.desktop.daemon.installation_guide)}
            </Button>
          )}
          {cliInstalled !== false && <span />}
        </SettingsRow>
      </SettingsCard>

      {/* Omnigent 0.26 Remote Execution Engine (Desktop Daemon Configuration) */}
      <OmnigentEngineSection
        value={prefs.omnigent}
        externallyManaged={externallyManaged}
        onSave={async (next, restart) => {
          setSaving(true);
          try {
            const updated = await window.daemonAPI.setPrefs({ omnigent: next });
            setPrefs(updated);
            if (restart && !externallyManaged) {
              await window.daemonAPI.restart();
            }
            toast.success(t(($) => $.desktop.daemon.settings_saved), {
              id: "omnigent-settings-save",
            });
          } catch (error) {
            toast.error(
              error instanceof Error
                ? error.message
                : t(($) => $.desktop.daemon.settings_save_failed),
            );
          } finally {
            setSaving(false);
          }
        }}
        saving={saving}
      />

      {/* Diagnostics — moved out of the logs panel so the panel can focus
          on logs. These fields matter for support tickets and bug reports,
          not for everyday use. */}
      <SettingsSection
        title={t(($) => $.desktop.daemon.diagnostics_title)}
      >
        <SettingsCard>
          <div className="px-4 py-2">
          <DiagnosticsRow
            label={t(($) => $.desktop.daemon.state)}
            value={
              <span className="inline-flex items-center gap-1.5">
                <span
                  className={cn(
                    "size-1.5 rounded-full",
                    DAEMON_STATE_COLORS[status.state],
                  )}
                />
                {daemonStateLabel(status.state, t)}
              </span>
            }
          />
          <DiagnosticsRow
            label={t(($) => $.desktop.daemon.uptime)}
            value={status.uptime ? formatUptime(status.uptime) : "—"}
          />
          <DiagnosticsRow
            label="PID"
            value={status.pid ?? "—"}
            mono={!!status.pid}
          />
          <DiagnosticsRow
            label={t(($) => $.desktop.daemon.daemon_id)}
            value={status.daemonId ?? "—"}
            mono={!!status.daemonId}
          />
          <DiagnosticsRow
            label={t(($) => $.desktop.daemon.profile)}
            value={status.profile || "default"}
          />
          <DiagnosticsRow
            label={t(($) => $.desktop.daemon.server_url)}
            value={status.serverUrl ?? "—"}
            mono={!!status.serverUrl}
          />
          <DiagnosticsRow
            label={t(($) => $.desktop.daemon.device_name)}
            value={status.deviceName ?? "—"}
          />
          <DiagnosticsRow
            label={t(($) => $.desktop.daemon.workspaces)}
            value={
              typeof status.workspaceCount === "number"
                ? status.workspaceCount
                : "—"
            }
          />
          </div>
        </SettingsCard>
      </SettingsSection>
    </SettingsTab>
  );
}

function OmnigentEngineSection({
  value,
  externallyManaged,
  saving,
  onSave,
}: {
  value?: OmnigentEnginePrefs;
  externallyManaged: boolean;
  saving: boolean;
  onSave: (next: OmnigentEnginePrefs, restart: boolean) => Promise<void>;
}) {
  const [endpoint, setEndpoint] = useState(value?.endpoint ?? "");
  const [token, setToken] = useState(value?.token ?? "");
  const [agentName, setAgentName] = useState(value?.agentName ?? "coder-polly");
  const [hostType, setHostType] = useState<"external" | "managed">(value?.hostType ?? "external");
  const [maxCostUsd, setMaxCostUsd] = useState(value?.maxCostUsd ?? "5.0");
  const [maxConcurrentTasks, setMaxConcurrentTasks] = useState(
    value?.maxConcurrentTasks ? String(value.maxConcurrentTasks) : "100",
  );
  const [archiveOnComplete, setArchiveOnComplete] = useState(value?.archiveOnComplete ?? true);

  useEffect(() => {
    setEndpoint(value?.endpoint ?? "");
    setToken(value?.token ?? "");
    setAgentName(value?.agentName ?? "coder-polly");
    setHostType(value?.hostType ?? "external");
    setMaxCostUsd(value?.maxCostUsd ?? "5.0");
    setMaxConcurrentTasks(value?.maxConcurrentTasks ? String(value.maxConcurrentTasks) : "100");
    setArchiveOnComplete(value?.archiveOnComplete ?? true);
  }, [value]);

  const buildPrefs = (): OmnigentEnginePrefs => {
    const parsedConcurrency = Number.parseInt(maxConcurrentTasks, 10);
    return {
      endpoint: endpoint.trim() || undefined,
      token: token.trim() || undefined,
      agentName: agentName.trim() || undefined,
      hostType,
      maxCostUsd: maxCostUsd.trim() || undefined,
      maxConcurrentTasks:
        Number.isFinite(parsedConcurrency) && parsedConcurrency > 0
          ? parsedConcurrency
          : undefined,
      archiveOnComplete,
    };
  };

  return (
    <SettingsSection
      title="Omnigent Remote Engine"
      description="Connect this Desktop daemon to an Omnigent 0.26 execution server for cloud sandboxes, multi-model routing, and hard USD cost budgets."
    >
      <SettingsCard>
        <div className="space-y-3 px-4 py-3">
          <div className="grid gap-3 sm:grid-cols-2">
            <label className="space-y-1">
              <span className="text-caption font-medium text-muted-foreground">
                Omnigent Server URL
              </span>
              <input
                type="url"
                value={endpoint}
                onChange={(e) => setEndpoint(e.target.value)}
                placeholder="http://127.0.0.1:6767"
                disabled={externallyManaged}
                className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-caption text-foreground focus:outline-none focus:ring-1 focus:ring-ring"
              />
            </label>
            <label className="space-y-1">
              <span className="text-caption font-medium text-muted-foreground">
                Bearer Token (optional)
              </span>
              <input
                type="password"
                value={token}
                onChange={(e) => setToken(e.target.value)}
                placeholder="Static token or leave empty for local"
                disabled={externallyManaged}
                className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-caption text-foreground focus:outline-none focus:ring-1 focus:ring-ring"
              />
            </label>
            <label className="space-y-1">
              <span className="text-caption font-medium text-muted-foreground">
                Default Omnigent Agent
              </span>
              <input
                type="text"
                value={agentName}
                onChange={(e) => setAgentName(e.target.value)}
                placeholder="coder-polly"
                disabled={externallyManaged}
                className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-caption text-foreground focus:outline-none focus:ring-1 focus:ring-ring"
              />
            </label>
            <label className="space-y-1">
              <span className="text-caption font-medium text-muted-foreground">
                Host Mode
              </span>
              <select
                value={hostType}
                onChange={(e) => setHostType(e.target.value === "managed" ? "managed" : "external")}
                disabled={externallyManaged}
                className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 text-caption text-foreground focus:outline-none focus:ring-1 focus:ring-ring"
              >
                <option value="external">External (Local / Self-Hosted Host)</option>
                <option value="managed">Managed (Cloud Sandbox Pool)</option>
              </select>
            </label>
            <label className="space-y-1">
              <span className="text-caption font-medium text-muted-foreground">
                Hard Budget Cap (USD / task)
              </span>
              <input
                type="text"
                value={maxCostUsd}
                onChange={(e) => setMaxCostUsd(e.target.value)}
                placeholder="5.0"
                disabled={externallyManaged}
                className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-caption text-foreground focus:outline-none focus:ring-1 focus:ring-ring"
              />
            </label>
            <label className="space-y-1">
              <span className="text-caption font-medium text-muted-foreground">
                Max Concurrent Remote Tasks
              </span>
              <input
                type="number"
                min={1}
                max={1000}
                value={maxConcurrentTasks}
                onChange={(e) => setMaxConcurrentTasks(e.target.value)}
                disabled={externallyManaged}
                className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-caption text-foreground focus:outline-none focus:ring-1 focus:ring-ring"
              />
            </label>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-3 border-t pt-3">
            <label className="flex items-center gap-2 text-caption text-muted-foreground">
              <Switch
                aria-label="Archive session on completion"
                checked={archiveOnComplete}
                onCheckedChange={setArchiveOnComplete}
                disabled={externallyManaged}
              />
              <span>Archive completed batch sessions immediately (reclaim cloud pods)</span>
            </label>
            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={saving || externallyManaged}
                onClick={() => void onSave(buildPrefs(), false)}
              >
                Save
              </Button>
              <Button
                type="button"
                size="sm"
                disabled={saving || externallyManaged}
                onClick={() => void onSave(buildPrefs(), true)}
              >
                Save &amp; Restart Daemon
              </Button>
            </div>
          </div>
        </div>
      </SettingsCard>
    </SettingsSection>
  );
}
