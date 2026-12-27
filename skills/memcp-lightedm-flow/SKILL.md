---
name: memcp-lightedm-flow
description: Orchestrate persistent memory (memcp) with event-driven coordination (lightedm) during daily coding, debugging, and multi-agent tasks. Use whenever starting a task that touches prior repo knowledge, handing work off between agents, tracking shared session state on a blackboard, or retrying/auditing flaky tool calls.
---

# memcp + lightedm Workflow

Use **`memcp`** for what agents *know* (long-term memory across sessions) and **`lightedm`** for how agents *coordinate* (active tasks, handoffs, blackboard state, retries/DLQ, trace replay).

> **Core loop:** Recall from `memcp` → Coordinate & execute via `lightedm` → Save distilled lessons back to `memcp`.

## 1. Start of Task (Recall & Orient)

1. **Recall prior context from `memcp`:**
   - Call `agent_recall(query="<task keywords / error / ticket>")` first so you don't repeat past debugging.
   - If starting a named multi-step task, call `agent_session(operation="create", name="<session-id>")` (or reuse the active session).
2. **Check active coordination state on `lightedm`:**
   - If working on a shared ticket/session, call `lightedm_blackboard_get(topic="bb.<session-id>", key="status")` to pick up existing hypotheses or plans.
   - If picking up queued work, call `lightedm_subscribe` + `lightedm_poll(group="<your-group>", limit=5, visibility="60s")`.

## 2. During Execution (Coordinate & Recover)

- **Share intermediate state on the blackboard** instead of duplicating context across messages:
  ```text
  lightedm_blackboard_set(
    topic="bb.<session-id>",
    key="plan",
    session_id="<session-id>",
    trace_id="<trace-id>",
    payload={"step": "root-cause-found", "summary": "..."}
  )
  ```
- **Hand off sub-tasks asynchronously** using `lightedm_publish`:
  - Always include `session_id`, `trace_id`, and `agent_id` for auditability.
  - Set a stable `id` on retries so duplicate publishes are idempotent.
- **Acknowledge or retry cleanly:**
  - Success → call `lightedm_ack` with the exact `{topic, partition, offset}`.
  - Transient error (429 rate limit, timeout, flaky API) → call `lightedm_nack` with an explicit `delay` (e.g., `"30s"`) and brief `error`.
  - After `max_retries`, the event moves to DLQ automatically — inspect with `lightedm_dlq_list` and re-queue with `lightedm_dlq_replay` once fixed.

## 3. End of Task (Persist & Audit)

1. **Update blackboard status** (`key="status"`) to `"done"` (or `"blocked"` with next action).
2. **Save only distilled, reusable lessons to `memcp`:**
   - Call `agent_save(key="<concise-slug>", content="<root cause / decision / fix>", tags="<domain,topic>", importance=1|2)`.
   - Never dump raw event logs into `memcp`; keep raw timelines in `lightedm` and inspect them later with `lightedm_query_events(trace_id="<trace-id>")`.

## Topic Naming Convention

| Purpose | Topic Pattern | Mode |
| :--- | :--- | :--- |
| Work queues / handoffs | `tasks.<domain>` (e.g., `tasks.review`, `tasks.investigate`) | `log` |
| Completed outputs / findings | `events.<domain>` (e.g., `events.findings`) | `log` |
| Shared session blackboard | `bb.<session-id>` | `compact` |
| Human approval gates | `approvals.pending` / `approvals.resolved` | `log` |

## Minimal Dual-MCP Config

```json
{
  "mcpServers": {
    "memcp": {
      "command": "/path/to/memcp",
      "env": { "MEMCP_CONFIG": "standalone" }
    },
    "lightedm": {
      "command": "/path/to/lightedm",
      "args": ["mcp", "-db", "/path/to/lightedm.db"]
    }
  }
}
```
