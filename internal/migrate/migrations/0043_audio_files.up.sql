-- The bytes of every sound the api writes under audio_dir: uploaded sounds
-- (<tenant>/<uuid>.ogg), prepared campaign audio (<tenant>/campaigns/<uuid>.ogg)
-- and synthesized prompts (tts/<sha256>.ogg). The gateway plays sounds from
-- its own cache, filled from here on first play, so it needs no access to the
-- api's folder. path is relative to audio_dir and is what the references in
-- flows, teams, tenants and campaigns resolve to. Files are never rewritten in
-- place, so a row never changes. tenant_id is NULL only for tts/ files, which
-- are named by a hash of their text and shared by every tenant.
CREATE TABLE audio_files (
    path       TEXT PRIMARY KEY,
    tenant_id  UUID REFERENCES tenants(id) ON DELETE CASCADE,
    data       BYTEA NOT NULL,
    size_bytes BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Jobs the api runs once per install, recorded so they don't run again. The
-- first is 'audio-files-backfill': copying the sounds that were in audio_dir
-- before audio_files existed. Delete a row to make its job run again on the
-- next start. A system table like schema_migrations: it belongs to no tenant.
CREATE TABLE one_time_tasks (
    name    TEXT PRIMARY KEY,
    done_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
