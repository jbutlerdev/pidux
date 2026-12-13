// timestamps — user-level pi extension
//
// Stamps every user message with [MM/DD/YY HH:MM:SS] (24 h) so the
// agent can reason about the time between messages and always knows
// roughly what "now" is, without a clock tool call.
//
// Timezone: timestamps must MATCH the pidux app's message bubbles,
// which render in the phone's local zone. The host (pidev) runs UTC,
// so PIDUX_TZ (IANA name, e.g. America/New_York) pins the stamp zone;
// unset falls back to the host's local zone.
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

const TZ = process.env.PIDUX_TZ?.trim() || undefined

function stamp(d: Date): string {
  try {
    const parts = new Intl.DateTimeFormat("en-CA", {
      timeZone: TZ,
      month: "2-digit", day: "2-digit", year: "2-digit",
      hour: "2-digit", minute: "2-digit", second: "2-digit",
      hour12: false,
    }).formatToParts(d)
    const get = (t: string) => parts.find((p) => p.type === t)?.value ?? "00"
    // Intl can hand back "24" for midnight in some locales/ICU builds.
    const hh = get("hour") === "24" ? "00" : get("hour")
    return `[${get("month")}/${get("day")}/${get("year")} ${hh}:${get("minute")}:${get("second")}]`
  } catch {
    // bad PIDUX_TZ name — never eat the user's message over a stamp
    const p = (n: number) => String(n).padStart(2, "0")
    return (
      `[${p(d.getMonth() + 1)}/${p(d.getDate())}/${String(d.getFullYear()).slice(-2)} ` +
      `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}]`
    )
  }
}

export default function (pi: ExtensionAPI) {
  pi.on("input", async (event) => {
    if (event.source === "extension") return { action: "continue" };
    const text = event.text ?? "";
    if (!text.trim() || text.startsWith("/")) return { action: "continue" };
    return { action: "transform", text: `${stamp(new Date())} ${text}` };
  });
}
