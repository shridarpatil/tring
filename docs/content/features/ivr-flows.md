---
title: IVR flows
description: The flow graph model, every node type and its fields, flow variables, transfer targets, text-to-speech prompts and the Test panel.
order: 2
---

An IVR flow is a graph of nodes that decides what a caller hears and where the call goes. You build flows in the console's visual editor (**Flows**) or through the [Flows API](/tring/api-reference/flows/). The same flow runs for web calls, phone calls and WhatsApp calls.

A flow runs when:

- a visitor web call starts (the flow is pinned in the visitor's call token, see [Web calling](/tring/features/web-calling/)), or
- a phone or WhatsApp call arrives on an inbound number that has a flow attached (see [Numbers and trunks](/tring/features/numbers-and-trunks/)).

## The flow model

A flow record has a name, an `is_active` flag and a `definition`. Only **active** flows can run or be used as a default flow.

The definition is JSON:

```json
{
  "version": 2,
  "entry_node": "node_start",
  "nodes": [
    { "id": "node_start", "type": "start", "label": "Start", "position": { "x": 0, "y": 0 }, "config": {} }
  ],
  "edges": [
    { "from": "node_start", "to": "welcome", "condition": "default" }
  ]
}
```

| Field | What it is |
|---|---|
| `version` | `2`. The editor loads only version 2 definitions. |
| `entry_node` | Id of the first node. The editor always saves its Start node, `node_start`. Required. |
| `nodes[]` | `id`, `type`, `label`, `position` (editor canvas only) and a type-specific `config` object. |
| `edges[]` | `from` node id, `to` node id, and `condition`: the **outcome** of the `from` node that follows this edge. |
| `end_webhook_id` | Optional. The webhook that receives every call event for calls that enter through this flow (answered, ended, recording ready, wrapped up). Not used for calls that reach this flow through another flow's [Go to flow](#go-to-flow). Set with **Call events** in the editor's toolbar. See [Webhooks](/tring/features/webhooks/). |

### How a call walks the graph

1. Start at `entry_node`.
2. Run the node. It returns an outcome, for example `default`, `digit:1` or `no_answer`.
3. Follow the edge whose `from` is this node and whose `condition` equals the outcome.
4. Stop when a node is terminal (Hangup), when **no edge matches the outcome**, or after 64 steps (protects against loops).

Wire every outcome you care about. On a live call, an outcome with no edge ends the flow. The path a call took is saved on the call record as `ivr_path` (see [Recording and call logs](/tring/features/recording-and-call-logs/)).

## Node types

Every node can also **notify a webhook**: pick one under **Notify webhook** in its properties panel (`config.webhook_id`). The step then sends `ivr.node` with its result and the caller's input when it finishes. A transfer sends it when someone answers, or when nobody does. It runs in the background and never changes or delays the call. See [Webhooks](/tring/features/webhooks/).

Prompt fields are shared by several nodes:

| Field | What it does |
|---|---|
| `greeting_text` | Text to speak. Synthesized to audio when you save the flow (see [Text-to-speech](#text-to-speech-prompts)). |
| `audio_file` | A sound from your [sound library](/tring/features/sounds-and-hold-music/) (its `file_path`). An uploaded sound always wins over `greeting_text`. |

### Start

`type: "start"`. The entry anchor. No config. Outcome: `default`.

### Greeting

`type: "greeting"`. Plays a prompt, then continues.

| Field | Default | What it does |
|---|---|---|
| `greeting_text` / `audio_file` | | The prompt. |
| `interruptible` | `false` | When `true`, the caller's first keypress stops the greeting and the flow moves on. That key only skips the greeting; it isn't passed to a following menu. |

Outcome: `default`.

### Menu

`type: "menu"`. Plays a prompt and collects **one** digit.

| Field | Default | What it does |
|---|---|---|
| `greeting_text` / `audio_file` | | The prompt, for example "Press 1 for sales, 2 for support". |
| `options` | `{}` | Map of digit to option, for example `{"1": {"label": "Sales"}}`. Only these digits are valid. |
| `timeout_seconds` | `10` | How long to wait for a digit after the prompt ends. |
| `max_retries` | `3` | How many times to replay the prompt after silence or an invalid digit. `0`: one try, no replay. |
| `invalid_text` / `invalid_audio_file` | | Invalid-input message, for example "Sorry, that's not a valid option." Played after an invalid digit, before the prompt is replayed. Text is turned into speech when the flow is saved. Empty: the prompt is just replayed. |
| `store_as` | | Optional variable name to keep the digit pressed in, for example `lang`. Shown in the editor as **Save choice as**. Only a valid option is stored; a timeout or an invalid key stores nothing. |

The caller can press a valid option while the prompt is still playing (barge-in); invalid keys are ignored until the prompt ends. After the prompt, silence replays the prompt and an invalid key plays the invalid-input message and replays it, until `max_retries` replays are used up. The last try's ending picks the exit.

| Outcome | When |
|---|---|
| `digit:<d>` | A configured digit was pressed, for example `digit:1`. |
| `timeout` | The last try got no key within `timeout_seconds`. |
| `max_retries` | The last try got an invalid key. |

### Gather

`type: "gather"`. Plays a prompt and collects several digits into a variable.

| Field | Default | What it does |
|---|---|---|
| `greeting_text` / `audio_file` | | The prompt, for example "Enter your account number followed by #". |
| `store_as` | | Variable name to store the digits in, for example `account_number`. |
| `timeout_seconds` | `10` | Wait for each digit. |
| `max_digits` | `10` | Maximum digits collected. Flows from the older API may set `num_digits` instead; it's used when `max_digits` isn't set. |
| `terminator` | `#` | Key that ends input early. |
| `min_digits` | `1` | Fewer digits than this takes `timeout`. |

Input ends at `#`, at the digit limit, or on timeout. Any key barges in on the prompt.

| Outcome | When |
|---|---|
| `default` | At least one digit was collected (stored in `store_as`). |
| `timeout` | Nothing was entered. |

:::caution
The live call reads the digit limit from `num_digits` (default `1`) and always ends input on `#`. The editor saves `max_digits` and `terminator` instead, so a Gather built in the editor collects a single digit on a real call. Until the two agree, add `"num_digits": <n>` to the node's config through the [Flows API](/tring/api-reference/flows/) when you need more than one digit.
:::

### HTTP callback

`type: "http_callback"`. Calls your backend so the flow can route on data only you have.

| Field | Default | What it does |
|---|---|---|
| `url` | | Request URL. Variables are substituted. |
| `method` | `GET` | `GET`, `POST`, `PUT`, `PATCH` or `DELETE`. |
| `headers` | `{}` | Map of header name to value (string values only). |
| `body_template` | | Request body. Variables are substituted. When set, `Content-Type: application/json` is sent. |
| `timeout_seconds` | `10` | Request timeout. |

If the response is `2xx` with a JSON **object** body, each top-level field becomes a flow variable (strings as-is, numbers and booleans as text, nested values as JSON). Up to 1 MiB of the response is read. The callback never fails the call: a bad URL, a network error or a non-`2xx` status simply takes the error branch.

| Outcome | When |
|---|---|
| `http:2xx` | The response status was 200–299. |
| `http:non2xx` | Any other status, a timeout, or a request error. |

:::caution[Security]
Use an `https://` URL. Authenticate the request with a header (for example `Authorization: Bearer <secret>`) and check it on your side, because anyone who learns the URL can call it. Header values are stored in the flow definition in plain text, so use a dedicated, low-privilege secret, never a Tring API key.

The URL must resolve to a public address. Requests to loopback, private, link-local (including cloud metadata) and other internal ranges are refused, on redirects too (at most 3 are followed), and take `http:non2xx`. A backend on a private network needs its range in [`TRING_OUTBOUND_ALLOW_CIDRS`](/tring/getting-started/configuration/).
:::

### Transfer

`type: "transfer"`. Hands the call to people. The editor's **Transfer to** picker sets one of these targets:

| Target | Config | What happens |
|---|---|---|
| All available agents | none of `team`, `agent_sip`, `number` | Rings every connected, free agent of the tenant at once. |
| A team | `team`: team name | Rings the team's members with the team's strategy, queueing if all are busy. See [Agents and routing](/tring/features/agents-and-routing/). |
| One agent | `agent_sip`: the agent's `sip_username` | Rings that agent. If they are busy the caller waits for them (`max_wait`); if they are Away or not logged in the step takes `no_answer` at once. |
| A phone number | `number`: the number to dial | Dials the number over your outbound trunk and connects it to the caller. |

All target fields accept variables, for example `"team": "{{team}}"` or `"number": "{{dest}}"` from an earlier HTTP callback. In the editor, pick **Agent from a variable…** or **Team from a variable…** under **Transfer to** and type the variable, for example `{{agent}}`.

A team or agent variable that the call never got, or that came back empty, rings nobody: the step takes `no_answer`. It does not fall back to ringing all agents.

Other fields:

| Field | Applies to | Default | What it does |
|---|---|---|---|
| `label` | team, agent, all | the caller's identity | What the ringing agent sees instead of the caller's number. Use it to mask the number, for example `Customer {{mask}}`. With no label and no caller identity, agents see `Web Caller`. |
| `ring_seconds` | number | `30` | How long to ring the number. |
| `max_wait` | agent | `120` | Seconds the caller holds for one agent who is busy (on a call or wrapping up), before the step takes `queue_timeout`. An agent who is Away or not logged in is not waited for: the step takes `no_answer` at once. **Wait for this agent** in the editor. At most 3600. Once the agent is free they ring for up to 30 seconds, which can run past this time. A team uses its own wait time from the Teams page. |
| `caller_id` | number | the trunk's own number | The number the person dialed sees. Must be one of your tenant's active numbers, or the dial is refused. |
| `greeting_text` | all | | An announcement played to the caller before anyone rings, for example "This call may be recorded for quality purposes". Spoken with text-to-speech when the flow is saved. |
| `audio_file` | all | | An announcement from your sound library instead of text. If it can't be played, the transfer goes ahead without it. |
| `priority` | team | `false` | Saved by the editor ("let them skip the line"). The live routing engine does not apply it yet; callers queue in arrival order. |

While a number rings, the caller hears the tenant's hold music, which stops when it answers. A number transfer needs the SIP plug (`TRING_FSPLUG_ENABLED=true`) and an outbound trunk. The live call normalizes the number by the server's [outbound number rules](/tring/getting-started/configuration/#outbound-number-rules) (Indian mobile numbers only, unless the operator changed them). A blank number, or one that still contains an unresolved variable, is not dialed.

| Outcome | When |
|---|---|
| `completed` | Someone answered. The edge runs **after the agent (or the dialed number) hangs up** while the caller, web or phone, is still on the line, so you can play a survey or goodbye. If the agent transferred the call to another agent or team, it runs when whoever ends up with the call hangs up. If the caller hangs up first, the flow stops. With no `completed` edge, the call ends when the agent or dialed number hangs up. |
| `queue_timeout` | The team's `max_wait` ran out while the caller queued. Only taken when the node wires a `queue_timeout` edge; otherwise the node takes `no_answer`. |
| `no_answer` | Nobody answered in time, no one was available, the agent (`agent_sip`) declined (taken at once, without waiting), the team doesn't exist, the number was busy or invalid, there was no trunk, or the caller ID was refused. Also the team wait running out, when `queue_timeout` isn't wired. |

An agent who answered can transfer the call on. If that transfer fails with nobody to give the call back to (a team transfer whose queue timed out, or an agent transfer the agent hung up on), the caller comes back to this node and the flow takes `queue_timeout` (the team's wait ran out) or `no_answer`, instead of hearing the tenant's transfer failed message. See [Blind transfer](/tring/features/call-control/#blind-transfer).

### Timing

`type: "timing"`. Branches on business hours.

| Field | What it does |
|---|---|
| `schedule` | One entry per weekday: `{"day": "monday", "enabled": true, "start_time": "09:00", "end_time": "17:00"}`. |

Hours are evaluated in the server's timezone (`TZ`, see [Configuration](/tring/getting-started/configuration/#0-timezone)). A day with `enabled: false`, or a day missing from the schedule, is closed. An enabled day with missing or invalid times is open all day. A node with no schedule is always open. The end time is exclusive.

| Outcome | When |
|---|---|
| `in_hours` | Open now. |
| `out_of_hours` | Closed now. |

### Condition

`type: "condition"`. Branches on one [variable](#variables) the call already holds, for example a field returned by an HTTP callback or a Menu's saved choice. It plays nothing and takes no time.

| Field | What it does |
|---|---|
| `variable` | The variable to check, for example `lang`. |
| `rules` | A list of rules, each `{"id": "...", "op": "eq", "value": "en"}`. Every rule is its own exit. The editor creates the `id`; over the API, give each rule a short unique one. |

The rules are checked top to bottom and the call leaves by the first one that is true. If none is, it takes **Otherwise**, which every Condition node has.

| Operator in the editor | `op` | Compares as |
|---|---|---|
| equals | `eq` | Text, ignoring upper and lower case and spaces around the value. |
| not equals | `ne` | Text, the same way. |
| greater than | `gt` | Numbers. |
| less than | `lt` | Numbers. |
| greater than or equal to | `gte` | Numbers. |
| less than or equal to | `lte` | Numbers. |

- Variables are stored as text, so a callback's `45` and `"45"` are the same value. The number operators read both sides as numbers when they run; if either side is not a number, the rule is false.
- "Equals" is a text match: `45.0` does not equal `45`. Use the number operators for amounts.
- If the call never got the variable (the callback that should set it failed, or returned no such field), the node takes **Otherwise** whatever the rules say. So "not equals" is not true for every caller during an outage. The same goes for a rule whose `value` is a `{{variable}}` the call never set: that rule is skipped.
- A variable that is set but empty (a callback returned `""` or `null`) is compared as empty text: "equals" with a blank value matches it.
- A rule's `value` accepts variables, for example `{{limit}}`.
- One node checks one variable. To check a second one (language, then customer tier), put another Condition node on each exit.

| Outcome | When |
|---|---|
| `rule:<id>` | That rule was the first true one. |
| `default` | Otherwise: no rule was true. Also taken when the true rule's exit isn't connected and Otherwise is. |

Example: skip the language menu for callers whose language your CRM already knows.

```json
{
  "id": "lang_check",
  "type": "condition",
  "config": {
    "variable": "lang",
    "rules": [
      { "id": "en", "op": "eq", "value": "en" },
      { "id": "hi", "op": "eq", "value": "hi" }
    ]
  }
}
```

With an HTTP callback before it that answers `{"lang": "hi"}`, the call takes `rule:hi`. If the callback fails or returns no `lang`, it takes `default`, which you connect to the language menu.

### Go to flow

`type: "goto_flow"`. Config: `flow_id`, the target flow.

On a live call the caller carries on at the start of the target flow, keeping any values gathered so far. The target flow must be active; if it is inactive or deleted the call ends at this step with an error. Two flows that send callers to each other stop after 64 steps.

Call events (`call.answered`, `call.ended`, `call.recording_ready`, `call.wrapped_up`) keep going to the **Call events** webhook of the flow the call entered. The target flow's Call events webhook is not used for calls that arrive through this step, so set it on the entry flow: if the entry flow has none, the call sends no call events. A step's **Notify webhook** in the target flow is sent as usual.

:::note
The Test panel does not follow the jump: it stops at this node with "would jump to flow …". Test the target flow on its own. Campaigns do not accept flows with a Go to flow node.
:::

### Hangup

`type: "hangup"`. Plays an optional prompt (`greeting_text` / `audio_file`), then ends the call. Terminal: no outgoing edges.

## Variables

Use `{{name}}` in an HTTP callback's `url` and `body_template`, in a Transfer's `team`, `agent_sip`, `number`, `caller_id` and `label`, and in a Condition rule's `value`. A [Condition](#condition) node branches on a variable. Unknown variables are left in place as `{{name}}`, which makes typos visible in logs.

| Variable | Set by | Value |
|---|---|---|
| `caller` | the call | Phone and WhatsApp: the caller's number (a WhatsApp caller without a visible number can appear as a WhatsApp user id). Web: the visitor's `client_ref`, empty for anonymous visitors. |
| `did` | the call | Phone and WhatsApp: the number the caller dialed. Not set on web calls. |
| your `store_as` name | Gather | The digits entered. |
| your `store_as` name | Menu | The digit of the option chosen. |
| any top-level field | HTTP callback | Fields of a `2xx` JSON object response. |

Example: route callers by your CRM's answer.

```json
{
  "id": "lookup",
  "type": "http_callback",
  "config": {
    "method": "POST",
    "url": "https://crm.example.com/tring/route",
    "headers": { "Authorization": "Bearer <ivr-callback-secret>" },
    "body_template": "{\"caller\":\"{{caller}}\",\"did\":\"{{did}}\"}",
    "timeout_seconds": 5
  }
}
```

If your backend answers `{"team": "priority", "mask": "A-1042"}`, a following Transfer with `"team": "{{team}}"` and `"label": "Customer {{mask}}"` rings the `priority` team and shows `Customer A-1042`.

Text with variables is not synthesized to speech (it can only be known at call time), so keep spoken prompts static.

## Text-to-speech prompts

When you save a flow, the api synthesizes every node's `greeting_text` that has no uploaded `audio_file`, using local Piper and ffmpeg, into a cached Opus file under `<audio_dir>/tts`. It writes that file's path into the node's `audio_file`, so calls play it like any other sound, with no speech synthesis during the call.

- Edit the text and save: the prompt is re-synthesized. Clear the text: the synthesized audio is removed.
- An uploaded sound in `audio_file` is never replaced.
- Text containing `{{` is skipped.
- If TTS is unavailable (no Piper, model or ffmpeg), the save still succeeds and text-only nodes play nothing.

See [Sounds and hold music](/tring/features/sounds-and-hold-music/#text-to-speech) for voices.

## Test panel (simulator)

The editor's **Test** panel walks the saved flow without placing a call. No one is dialed. Three switches decide what the test really does:

| Switch | Default | On | Off |
|---|---|---|---|
| **Make real API calls** | on | HTTP callback nodes send their request (same URL, headers, body and timeout as a call) and branch on the response. A 2xx JSON response sets variables as on a call, and the trace shows the status and the variables set. | No request is sent; every callback takes `http:2xx`. |
| **Send notify webhooks** | off | Each node with a **Notify webhook** sends `ivr.node`, with `"call": null` and `"simulated": true`. | No webhook is sent. |
| **Play audio** | on | Prompts play in your browser in order, and each step with audio gets a play button. | Silent. |

:::caution
With real API calls on, a test does whatever your endpoint does: a `POST` that creates a record creates one on every run. The flow's **Call events** webhook (`call.answered`, `call.ended`, …) is never sent by a test, because no call exists.
:::

1. Enter a caller number (optional; defaults to `+10000000000`) and start.
2. The walk pauses at each Menu and Gather and shows the prompt. Type digits to continue.
3. The trace shows each node, its action (`play_audio`, `speak`, `prompt_dtmf`, `http_call`, `transfer`, `branch`, `hangup`), what was entered and the outcome taken.

The simulator follows the flow exactly as a live call does: menus re-prompt on invalid digits (showing the invalid-input message), gathers stop at their terminator and digit limit, and an outcome with no edge ends the flow there (the trace flags it, so wire outcomes explicitly). What it can't do is simulated:

- With real API calls off, HTTP callbacks are not sent; they take `http:2xx` (over the API, `http_outcome` can force `http:non2xx`).
- Transfers take `completed` unless forced to `no_answer` or `queue_timeout` (which falls back to `no_answer` unless the node wires a `queue_timeout` edge).
- Timing nodes use the current time unless a time is supplied.

Condition nodes run as on a call, on the variables the test has so far: digits from a Menu or Gather, and fields from a real HTTP callback. The panel has no field for typing a variable's value, so to test a branch that depends on your backend, keep **Make real API calls** on, or pass `vars` to the API's one-shot run.

The same simulator is available over the API as a one-shot run (`POST /v1/flows/{id}/simulate` with `caller`, `dtmf[]`, `vars`, `now`, `transfer_outcome`, `http_outcome`, `real_http`, `notify_webhooks`) and as an interactive session (`POST /v1/flows/{id}/simulate/start`, then `POST /v1/flows/simulate/sessions/{sid}/input` with `{"dtmf": "1"}`). Idle sessions expire after 10 minutes. See the [Flows API](/tring/api-reference/flows/).

## Full example

Open hours: a menu. Press 1 to look the caller up in your CRM and ring the team it names (falling back to `support`); press 2 to ring an on-call phone. Closed hours: a message and hang up.

```json
{
  "version": 2,
  "entry_node": "node_start",
  "nodes": [
    { "id": "node_start", "type": "start", "label": "Start", "position": { "x": 0, "y": 0 }, "config": {} },
    {
      "id": "hours", "type": "timing", "label": "Business hours", "position": { "x": 200, "y": 0 },
      "config": {
        "schedule": [
          { "day": "monday",    "enabled": true,  "start_time": "09:00", "end_time": "18:00" },
          { "day": "tuesday",   "enabled": true,  "start_time": "09:00", "end_time": "18:00" },
          { "day": "wednesday", "enabled": true,  "start_time": "09:00", "end_time": "18:00" },
          { "day": "thursday",  "enabled": true,  "start_time": "09:00", "end_time": "18:00" },
          { "day": "friday",    "enabled": true,  "start_time": "09:00", "end_time": "18:00" },
          { "day": "saturday",  "enabled": false, "start_time": "09:00", "end_time": "18:00" },
          { "day": "sunday",    "enabled": false, "start_time": "09:00", "end_time": "18:00" }
        ]
      }
    },
    {
      "id": "main_menu", "type": "menu", "label": "Main menu", "position": { "x": 400, "y": 0 },
      "config": {
        "greeting_text": "Thanks for calling. Press 1 for support, or 2 for urgent issues.",
        "timeout_seconds": 8,
        "max_retries": 2,
        "options": { "1": { "label": "Support" }, "2": { "label": "Urgent" } }
      }
    },
    {
      "id": "lookup", "type": "http_callback", "label": "CRM lookup", "position": { "x": 600, "y": -100 },
      "config": {
        "method": "POST",
        "url": "https://crm.example.com/tring/route",
        "headers": { "Authorization": "Bearer <ivr-callback-secret>" },
        "body_template": "{\"caller\":\"{{caller}}\",\"did\":\"{{did}}\"}",
        "timeout_seconds": 5
      }
    },
    {
      "id": "to_crm_team", "type": "transfer", "label": "CRM team", "position": { "x": 800, "y": -150 },
      "config": { "team": "{{team}}", "label": "Customer {{mask}}" }
    },
    {
      "id": "to_support", "type": "transfer", "label": "Support team", "position": { "x": 800, "y": -50 },
      "config": { "team": "support" }
    },
    {
      "id": "to_oncall", "type": "transfer", "label": "On-call phone", "position": { "x": 600, "y": 100 },
      "config": { "number": "+919800000001", "ring_seconds": 25, "caller_id": "+919800000002" }
    },
    {
      "id": "closed", "type": "hangup", "label": "Closed", "position": { "x": 400, "y": 200 },
      "config": { "greeting_text": "We are closed. Please call again between 9 am and 6 pm, Monday to Friday." }
    },
    {
      "id": "sorry", "type": "hangup", "label": "No one available", "position": { "x": 1000, "y": 0 },
      "config": { "greeting_text": "Sorry, no one is available right now. Please try again later." }
    },
    {
      "id": "bye", "type": "hangup", "label": "Goodbye", "position": { "x": 1000, "y": -200 },
      "config": { "greeting_text": "Thank you for calling. Goodbye." }
    }
  ],
  "edges": [
    { "from": "node_start",  "to": "hours",       "condition": "default" },
    { "from": "hours",       "to": "main_menu",   "condition": "in_hours" },
    { "from": "hours",       "to": "closed",      "condition": "out_of_hours" },
    { "from": "main_menu",   "to": "lookup",      "condition": "digit:1" },
    { "from": "main_menu",   "to": "to_oncall",   "condition": "digit:2" },
    { "from": "main_menu",   "to": "to_support",  "condition": "timeout" },
    { "from": "main_menu",   "to": "to_support",  "condition": "max_retries" },
    { "from": "lookup",      "to": "to_crm_team", "condition": "http:2xx" },
    { "from": "lookup",      "to": "to_support",  "condition": "http:non2xx" },
    { "from": "to_crm_team", "to": "to_support",  "condition": "no_answer" },
    { "from": "to_crm_team", "to": "bye",         "condition": "completed" },
    { "from": "to_support",  "to": "sorry",       "condition": "no_answer" },
    { "from": "to_support",  "to": "bye",         "condition": "completed" },
    { "from": "to_oncall",   "to": "to_support",  "condition": "no_answer" }
  ]
}
```

Save the definition above as `definition.json` and create the flow from your server (the API key never goes to a browser):

```bash
jq -n --slurpfile def definition.json \
  '{name: "Main line", is_active: true, definition: $def[0]}' |
curl -sS -X POST https://api.example.com/v1/flows \
  -H "Authorization: Bearer $TRING_API_KEY" \
  -H "Content-Type: application/json" \
  -d @-
```

Then attach the flow to an inbound number, pass its id to `POST /v1/guest-credentials`, or set it as the tenant's default flow.
