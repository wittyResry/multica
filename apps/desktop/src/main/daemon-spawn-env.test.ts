// @vitest-environment node
import { delimiter, join, resolve } from "path";
import { describe, expect, it } from "vitest";

import { daemonSpawnEnv } from "./daemon-spawn-env";

const repo = resolve("/repo");
const desktop = join(repo, "apps", "desktop");
const userPath = [resolve("/opt/homebrew/bin"), resolve("/usr/bin")];
const scriptBins = [
  join(desktop, "node_modules", ".bin"),
  join(repo, "node_modules", ".bin"),
  resolve("/pnpm/dist/node-gyp-bin"),
];

// What `pnpm dev:desktop` → turbo → `electron-vite dev` adds, as observed in a
// dev Desktop's daemon.
const LAUNCHER_ENV = {
  NODE: "/opt/homebrew/bin/node",
  NODE_PATH: "/repo/node_modules/.pnpm/electron-vite@5.0.0/node_modules",
  INIT_CWD: desktop,
  PNPM_SCRIPT_SRC_DIR: desktop,
  npm_command: "run-script",
  npm_config_catalog: '{"react":"19.2.0"}',
  npm_config_frozen_lockfile: "",
  npm_config_registry: "https://registry.npmjs.org/",
  npm_config_shamefully_hoist: "true",
  npm_config_verify_deps_before_run: "false",
  npm_execpath: "/pnpm/bin/pnpm.cjs",
  npm_lifecycle_event: "dev",
  npm_package_name: "@multica/desktop",
  pnpm_config_verify_deps_before_run: "false",
  TURBO_HASH: "1cb7045295f9eb44",
  TURBO_INVOCATION_DIR: repo,
  NODE_ENV: "development",
  NODE_ENV_ELECTRON_VITE: "development",
  ELECTRON_CLI_ARGS: "[]",
  ELECTRON_EXEC_PATH: "/repo/node_modules/electron/dist/Electron",
  ELECTRON_MAJOR_VER: "44",
  ELECTRON_RENDERER_URL: "http://localhost:5173",
};

// Same prefixes as the launcher env, but set by the user.
const USER_ENV = {
  HOME: "/Users/me",
  PNPM_HOME: "/Users/me/Library/pnpm",
  TURBO_TOKEN: "secret",
  ELECTRON_MIRROR: "https://mirror.example/electron/",
  NODE_OPTIONS: "--max-old-space-size=8192",
};

// fix-path's login-shell PATH: the user's entries, then what pnpm added.
const DEV_PATH = [...userPath, ...scriptBins, resolve("/usr/local/bin")].join(delimiter);

describe("daemonSpawnEnv", () => {
  it("drops the launcher env under a dev Desktop and keeps the user's", () => {
    const env = daemonSpawnEnv({ ...USER_ENV, ...LAUNCHER_ENV, PATH: DEV_PATH });

    expect(env).toEqual({
      ...USER_ENV,
      PATH: [...userPath, resolve("/usr/local/bin")].join(delimiter),
      MULTICA_LAUNCHED_BY: "desktop",
    });
  });

  it("keeps the same variables when electron-vite did not launch the Desktop", () => {
    const { NODE_ENV_ELECTRON_VITE: _marker, ...rest } = LAUNCHER_ENV;
    const source = { ...USER_ENV, ...rest, NODE_ENV: "test", PATH: DEV_PATH };

    const env = daemonSpawnEnv(source);

    expect(env).toEqual({ ...source, MULTICA_LAUNCHED_BY: "desktop" });
  });

  it("does not mutate the source env", () => {
    const source = { ...LAUNCHER_ENV, PATH: DEV_PATH };

    daemonSpawnEnv(source);

    expect(source).toEqual({ ...LAUNCHER_ENV, PATH: DEV_PATH });
  });

  it("injects Desktop-configured Omnigent engine env without overriding shell exports", () => {
    const env = daemonSpawnEnv(
      { ...USER_ENV, MULTICA_OMNIGENT_TOKEN: "shell-token" },
      {
        endpoint: "http://127.0.0.1:6767",
        token: "prefs-token",
        agentName: "coder-polly",
        hostType: "managed",
        maxCostUsd: "5.0",
        maxConcurrentTasks: 120,
        archiveOnComplete: true,
      },
    );

    expect(env.MULTICA_OMNIGENT_ENDPOINT).toBe("http://127.0.0.1:6767");
    expect(env.MULTICA_OMNIGENT_TOKEN).toBe("shell-token");
    expect(env.MULTICA_OMNIGENT_AGENT_NAME).toBe("coder-polly");
    expect(env.MULTICA_OMNIGENT_HOST_TYPE).toBe("managed");
    expect(env.MULTICA_OMNIGENT_MAX_COST_USD).toBe("5.0");
    expect(env.MULTICA_MAX_CONCURRENT_TASKS).toBe("120");
    expect(env.MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE).toBe("true");
  });
});
