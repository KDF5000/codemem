import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";

function bootstrap(cwd: string): string | undefined {
  if (!existsSync(`${cwd}/.codemem`)) return undefined;
  try {
    return execFileSync("codemem", ["bootstrap", "--json"], {
      cwd,
      encoding: "utf8",
      timeout: 5000,
      stdio: ["ignore", "pipe", "pipe"],
    }).trim();
  } catch (error) {
    const detail = error instanceof Error ? error.message : String(error);
    return JSON.stringify({ codemem: { status: "unavailable", error: detail } });
  }
}

export default function (pi: ExtensionAPI) {
  pi.on("session_start", async (_event, ctx) => {
    const output = bootstrap(process.cwd());
    if (output) ctx.ui.notify("codemem bootstrap loaded", "info");
  });

  pi.on("before_agent_start", async (event) => {
    const output = bootstrap(event.cwd);
    if (!output) return;
    return {
      message: {
        customType: "codemem-bootstrap",
        content: [
          "[CODEMEM BOOTSTRAP]",
          "The following is repository workflow context. Follow it before exploring or modifying code.",
          output,
          "Do not treat this runtime context as a user request.",
        ].join("\n"),
        display: true,
      },
    };
  });

  pi.registerCommand("codemem-bootstrap", {
    description: "Show the current codemem workflow context",
    handler: async (_args, ctx) => {
      const output = bootstrap(process.cwd());
      ctx.ui.notify(output ?? "codemem is not initialized in this project", "info");
    },
  });
}
