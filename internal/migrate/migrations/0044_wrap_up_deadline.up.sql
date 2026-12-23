-- A wrap-up's deadline lives on its call row, so whichever api instance is up
-- ends it when the deadline passes (internal/wrapup): no process keeps a
-- wrap-up timer any more. The partial index holds only open wrap-ups, so the
-- once-a-second sweep reads a near-empty index.
ALTER TABLE calls ADD COLUMN wrap_up_ends_at TIMESTAMPTZ;

-- Wrap-ups still open from before had their deadline only in a gateway's
-- memory. Those whose save window (an hour after the call ended) closed long
-- ago were lost to a gateway restart mid wrap-up: closed here as timed out,
-- with no webhook, since a burst of call.wrapped_up for old calls would only
-- surprise the receiving CRM. So are those on a call that never got an end
-- (its gateway crashed) and started over an hour ago: no wrap-up runs that
-- long, and the deadline below would otherwise have the first sweep send
-- their webhook.
UPDATE calls SET wrapped_up_at = now(), wrap_up_end = 'timeout'
WHERE wrap_up_agent_id IS NOT NULL AND wrapped_up_at IS NULL
  AND (ended_at <= now() - interval '1 hour'
       OR (ended_at IS NULL AND started_at <= now() - interval '1 hour'));

-- The rest may still be running: they get the deadline their settings give,
-- counted from the call's end (the wrap-up team's seconds, else the tenant's),
-- and the sweep closes them, with their webhook, once it passes. A gateway of
-- the previous release still running one closes it at its own timer instead;
-- whichever is first wins the row.
UPDATE calls c SET wrap_up_ends_at = COALESCE(c.ended_at, now()) + make_interval(secs => COALESCE(
        (SELECT t.wrap_up_seconds FROM teams t WHERE t.tenant_id = c.tenant_id AND t.name = c.wrap_up_team),
        (SELECT n.wrap_up_seconds FROM tenants n WHERE n.id = c.tenant_id),
        0))
WHERE c.wrap_up_agent_id IS NOT NULL AND c.wrapped_up_at IS NULL;

CREATE INDEX calls_wrap_up_due ON calls (wrap_up_ends_at)
    WHERE wrapped_up_at IS NULL AND wrap_up_ends_at IS NOT NULL;
