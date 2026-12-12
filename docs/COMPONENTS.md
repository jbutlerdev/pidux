# Components — declarative chat UI

Extensions (and the daemon itself) publish **declarative JSON trees** that
the pidux app renders inside the chat. There are no per-extension widgets:
anything an extension can show, any other extension can compose from the
same vocabulary. Older apps never break — every node carries a plain-text
`text` fallback that renders when the app doesn't know the node's `type`.

## Lifecycle

- Publisher sends `{type:"component", session_id, id, title?, tree}` over
  the extension WS (`/ext/ws`). Setting the same `id` **replaces** the tree.
- `{type:"component_remove", session_id, id}` drops it.
- The daemon caches the latest tree per `(session, id)` and fans updates
  out as `component` / `component_remove` hub events. Clients hydrate with
  `GET /api/sessions/{id}/components` when the chat opens, then follow the
  event stream — late joiners see the same UI.
- Buttons post back via `POST /api/sessions/{id}/component_action`
  `{id, action, value}`. The daemon routes actions on `pidux:`-prefixed
  components to itself (the cron list does this today) and everything else
  to the publishing extension as `{type:"component_action", component_id,
  action, value}` on its WS. The extension updates its state and re-publishes
  the tree — the tree is always the publisher's statement of *what is*,
  never an append-log.

## Publishing from an extension

`pidux.ts` exposes a shared surface on `globalThis.piduxComponents` (the
extension opens the WS; sibling extensions loaded in the same pi process use
it):

```ts
const ui = (globalThis as any).piduxComponents;
if (ui) {
  ui.setComponent("goal", { type: "checkbox-list", items: [...] }, "Goal");
  ui.onAction("goal", ({ action, value }) => {
    if (action === "toggle") { toggle(value); refresh(); }
  });
}
```

`setComponent` returns `false` when the daemon link is down — degrade to
`ctx.ui.notify(...)` in that case.

## Node vocabulary

Every node is an object with `type`. Every node **should** include `text`:
the single-line plain-text meaning of that node (used by unknown-type
fallback, notifications, and accessibility).

| `type` | Fields | Renders as |
|--------|--------|-----------|
| `text` | `text`, `style?: "plain"\|"muted"\|"title"\|"mono"` | styled text |
| `row` | `children: Node[]` | horizontal layout |
| `card` | `title?`, `children: Node[]` | titled container |
| `list` | `items: Node[]`, `ordered?: bool` | bullets or numbering |
| `checkbox-list` | `items: [{label, done, note?}]` | checklist + x/y progress |
| `progress` | `label?`, `value`, `max? (default 1)` | progress bar |
| `status-chip` | `text`, `tone?: "ok"\|"warn"\|"error"\|"info"\|"muted"` | pill |
| `kv-grid` | `rows: [[key, value], …]` | two-column key/value |
| `button-row` | `buttons: [{label, action, value, tone?}]` | tappable actions |
| `thread` | `title`, `collapsed?`, `live?`, `children: Node[]` | collapsible group (nested chat / subagents); `live: true` means "in progress" and withholds the app's ✕ |
| `tabs` | `tabs: [{label, children: Node[]}]` | tab strip |
| `divider` | — | hairline |

Unknown types render their `text` fallback (and nothing else), so the
vocabulary can grow without app releases; when a type becomes common its
renderer ships with the next app version.

### Buttons

`button-row.buttons[].action` is a stable verb the publisher understands;
`value` is an opaque payload (e.g. a job id). The app never interprets
them — it posts `{id, action, value}` and the owner reacts.

### Closing

A card the app renders can be dismissed with its ✕, which posts
`{id, action: "dismiss"}`. The **daemon** answers that, not the publisher: it
drops the component and remembers the tree that was showing, so a later
repaint — or an extension reconnect, which republishes everything — of the
same tree stays dropped. Changed content counts as something new to show and
the card comes back. That is what `live: true` is for on a `thread`: the app
withholds the ✕ rather than let you close the only view of running work.

## Validation

The daemon stores a tree only if the root object has a `type`, or a `text`
fallback. Trees are stored verbatim (no rewriting) and depth is capped at
the renderer. Publishing is session-scoped and unauthenticated beyond the
extension WS token — same trust level as `notify`/`setStatus`.

## First consumers

- **`pidux:cron`** (daemon-owned): the scheduled-jobs card with run /
  pause / remove buttons, refreshed on every schedule change — the cron
  list promised by backlog item 3.
- **Goal checklist** (extension): `/goal` publishes a `checkbox-list` of
  session goals with progress — the reference extension-owned component.
- **`subagent`** (extension, `pidux-extensions/subagent.ts`): a `thread` with
  one row per background subagent — status chip, task, elapsed time, turn
  count and the tool it is on right now. Republished as the child streams and
  once more when it exits; removed when there is nothing left to show. The
  finished card carries `live: false`, so the app offers a ✕ to close it; the
  live card does not.

## Wire examples

```json
{ "type": "card", "title": "Scheduled jobs", "text": "3 jobs", "children": [
  { "type": "row", "text": "standup — @daily (on)", "children": [
    { "type": "status-chip", "text": "on", "tone": "ok" },
    { "type": "text", "text": "standup" },
    { "type": "text", "text": "@daily", "style": "muted" },
    { "type": "button-row", "text": "run | off | rm", "buttons": [
      { "label": "run", "action": "run",  "value": "cj_9f2a…" },
      { "label": "off", "action": "enable", "value": "cj_9f2a…" },
      { "label": "rm",  "action": "rm",   "value": "cj_9f2a…", "tone": "error" }
    ]}
  ]}
]}
```

```json
{ "type": "checkbox-list", "text": "2/3 done", "items": [
  { "label": "schema", "done": true },
  { "label": "renderer", "done": true },
  { "label": "goal command", "done": false, "note": "in progress" }
]}
```
