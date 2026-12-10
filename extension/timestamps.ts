// timestamps — user-level pi extension
//
// Stamps every user message with [MM/DD/YY HH:MM:SS] (24 h, host local
// time) so the agent can reason about the time between messages and
// always knows roughly what "now" is, without a clock tool call.
//
// Scope:
//   - Typed (interactive) and RPC (app/daemon) prompts are stamped.
//   - Extension-authored messages (sendUserMessage: goal pings, call
//     prompts, cron firings) are NOT — they carry their own semantics
//     and stamping them would impersonate the user.
//   - Slash-prefixed text passes through untouched: extension commands
//     never reach this hook, but /skill:… and /template… expand later
//     and a prefix would break their matching.
//   - Empty/whitespace input passes through.

import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

function stamp(d: Date): string {
  const p = (n: number) => String(n).padStart(2, "0");
  return (
    `[${p(d.getMonth() + 1)}/${p(d.getDate())}/${String(d.getFullYear()).slice(-2)} ` +
    `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}]`
  );
}

export default function (pi: ExtensionAPI) {
  pi.on("input", async (event) => {
    if (event.source === "extension") return { action: "continue" };
    const text = event.text ?? "";
    if (!text.trim() || text.startsWith("/")) return { action: "continue" };
    return { action: "transform", text: `${stamp(new Date())} ${text}` };
  });
}
