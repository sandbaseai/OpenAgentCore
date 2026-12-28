-- name: CreateRuntimeAllocation :one
INSERT INTO runtime_allocations (id, environment_id, device_id, provider_key, node_id, deployment_generation)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING *;

-- name: GetLatestRuntimeAllocation :one
SELECT sqlc.embed(a), s.id AS attached_session_id, e.tenant_id, l.ended::boolean AS ended, (a.compute_phase NOT IN ('disabled', 'running') AND a.compute_retained_until IS NOT NULL AND a.compute_retained_until <= clock_timestamp())::boolean AS expired
FROM runtime_allocations a
JOIN environments e ON e.id = a.environment_id
JOIN environment_liveness l ON l.id = e.id
LEFT JOIN sessions s ON s.environment_id = e.id AND s.deleted_at IS NULL
WHERE e.tenant_id = $1 AND a.environment_id = $2
ORDER BY a.created_at DESC, a.id DESC LIMIT 1;

-- name: ListRuntimeAllocations :many
SELECT sqlc.embed(a), s.id AS attached_session_id, e.tenant_id, l.ended::boolean AS ended, (a.compute_phase NOT IN ('disabled', 'running') AND a.compute_retained_until IS NOT NULL AND a.compute_retained_until <= clock_timestamp())::boolean AS expired
FROM runtime_allocations a
JOIN environments e ON e.id = a.environment_id
JOIN environment_liveness l ON l.id = e.id
LEFT JOIN sessions s ON s.environment_id = e.id AND s.deleted_at IS NULL
WHERE a.id > $1 AND a.state <> 'released'
ORDER BY a.id LIMIT 32;

-- name: ListRuntimeObservationSessions :many
SELECT s.id, s.tenant_id
FROM sessions s
JOIN environments e ON e.id = s.environment_id
LEFT JOIN runtime_allocations a ON a.environment_id = e.id AND a.state <> 'released'
WHERE s.id > $1
  AND s.deleted_at IS NULL
  AND e.configuration->>'type' = 'openai_hosted'
  AND (a.id IS NULL OR a.state <> 'released')
ORDER BY s.id
LIMIT $2;

-- name: ObserveRuntimeRunning :one
UPDATE runtime_allocations SET state = 'running', create_settled = true
WHERE id = $1 AND state IN ('creating', 'running')
RETURNING *;

-- name: RequestRuntimeCleanup :one
UPDATE runtime_allocations SET state = 'cleanup_pending'
WHERE id = $1 AND state <> 'released' RETURNING *;

-- name: SettleRuntimeCreation :one
UPDATE runtime_allocations SET create_settled = true
WHERE id = $1 AND state <> 'released' RETURNING *;

-- name: ReleaseRuntimeAllocation :one
UPDATE runtime_allocations SET state = 'released', released_at = clock_timestamp()
WHERE id = $1 AND state = 'cleanup_pending' AND create_settled RETURNING *;

-- name: ReleaseDeferredRuntimeAllocation :one
-- Only a never-connected Create explicitly refused for capacity can carry
-- this marker. New allocations always start with their own empty state.
UPDATE runtime_allocations a
SET state = 'released', released_at = clock_timestamp(), compute_state = '{"capacity_deferred":true}'::jsonb,
    -- Preserve an explicit wake across a refused replacement. A pending
    -- input alone still expires according to its own deadline.
    compute_wake_requested = a.compute_wake_requested OR COALESCE((
        SELECT prior.compute_wake_requested FROM runtime_allocations prior
        WHERE prior.environment_id = a.environment_id AND prior.state = 'released'
          AND (prior.created_at, prior.id) < (a.created_at, a.id)
        ORDER BY prior.created_at DESC, prior.id DESC LIMIT 1
    ), false)
WHERE a.id = $1 AND a.state = 'cleanup_pending' AND a.create_settled
  AND a.compute_phase = 'disabled' AND a.compute_revision = 0 AND a.compute_state = '{}'::jsonb
  AND EXISTS (SELECT 1 FROM devices d WHERE d.id = a.device_id AND d.environment_id = a.environment_id
              AND d.revoked_at IS NOT NULL AND d.executor_key_id IS NULL
              AND d.last_seen_at IS NULL AND d.supported_agent_kinds = '[]'::jsonb)
RETURNING a.*;

-- name: CanReplaceRuntimeAllocation :one
SELECT EXISTS (
    SELECT 1 FROM runtime_allocations a JOIN devices d ON d.id = a.device_id AND d.environment_id = a.environment_id
    WHERE a.id = $1 AND a.state = 'released' AND a.create_settled
      AND d.revoked_at IS NOT NULL AND d.executor_key_id IS NULL
      AND NOT EXISTS (SELECT 1 FROM runtime_allocations current WHERE current.environment_id = a.environment_id AND current.state <> 'released')
      AND NOT EXISTS (SELECT 1 FROM devices current WHERE current.environment_id = a.environment_id AND current.revoked_at IS NULL)
)::boolean;

-- name: AllRuntimeCreatesDeferred :one
-- Even an Environment that requires no setup may still be waiting for its
-- first successful Create. No real device may precede these refusals.
SELECT NOT EXISTS (
    SELECT 1 FROM runtime_allocations a
    WHERE a.environment_id = $1
      AND NOT (a.state = 'released' AND a.create_settled AND a.compute_phase = 'disabled'
          AND a.compute_revision = 0 AND a.compute_state = '{"capacity_deferred":true}'::jsonb
          AND EXISTS (SELECT 1 FROM devices d WHERE d.id = a.device_id AND d.environment_id = a.environment_id
                      AND d.revoked_at IS NOT NULL AND d.executor_key_id IS NULL
                      AND d.last_seen_at IS NULL AND d.supported_agent_kinds = '[]'::jsonb))
)::boolean;

-- name: CanRetainRuntimeEnvironment :one
SELECT EXISTS (
    SELECT 1 FROM runtime_allocations a
    -- Walk only consecutive proven capacity refusals. Select the nearest
    -- other device before checking its capabilities, even if ineligible.
    JOIN LATERAL (
        SELECT h.id, h.device_id, h.state, h.create_settled, h.compute_state
        FROM runtime_allocations h
        WHERE h.environment_id = a.environment_id
          AND (h.created_at, h.id) <= (a.created_at, a.id)
          AND NOT (h.state = 'released' AND h.create_settled
              AND h.compute_phase = 'disabled' AND h.compute_revision = 0
              AND h.compute_state = '{"capacity_deferred":true}'::jsonb
              AND EXISTS (SELECT 1 FROM devices refused
                          WHERE refused.id = h.device_id AND refused.environment_id = h.environment_id
                            AND refused.revoked_at IS NOT NULL AND refused.executor_key_id IS NULL
                            AND refused.last_seen_at IS NULL AND refused.supported_agent_kinds = '[]'::jsonb))
        ORDER BY h.created_at DESC, h.id DESC LIMIT 1
    ) evidence ON true
    JOIN devices d ON d.id = evidence.device_id AND d.environment_id = a.environment_id
    JOIN environments e ON e.id = a.environment_id
    JOIN environment_liveness l ON l.id = e.id AND l.active
    JOIN sessions s ON s.environment_id = e.id AND s.deleted_at IS NULL
    JOIN environment_workspaces w ON w.environment_id = e.id AND w.state = 'ready'
    WHERE a.id = $1
      AND NOT (evidence.compute_state ? 'capacity_deferred')
      AND (evidence.id = a.id OR (evidence.state = 'released' AND evidence.create_settled
          AND d.revoked_at IS NOT NULL AND d.executor_key_id IS NULL
          AND NOT EXISTS (SELECT 1 FROM runtime_allocations newer WHERE newer.environment_id = a.environment_id
                          AND (newer.created_at, newer.id) > (a.created_at, a.id))
          AND NOT EXISTS (SELECT 1 FROM devices live WHERE live.environment_id = a.environment_id AND live.revoked_at IS NULL)))
      AND e.initialization = 'complete'
      AND e.configuration->>'type' = 'openai_hosted'
      AND d.supported_agent_kinds @> jsonb_build_array(jsonb_build_object(
        'kind', s.engine, 'available', true, 'capabilities', jsonb_build_object('retained_native_history', true)))
)::boolean;

-- name: IsUnattachedRuntimeEnvironment :one
-- An active Environment without a live Session is an unattached standalone one:
-- a Session-owned Environment has ended once its Session is gone.
SELECT EXISTS (
    SELECT 1 FROM runtime_allocations a
    JOIN environment_liveness l ON l.id = a.environment_id AND l.active
    WHERE a.id = $1
      AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.environment_id = a.environment_id AND s.deleted_at IS NULL)
)::boolean;
