package migrations_test

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/persistence/postgres/pgtest"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/persistence/postgres/pgunit"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/persistence/postgres/sessionpg"
	"github.com/MiniMax-AI/OpenAgentCore/services/core/migrations"
)

// The Environment migration carries a populated database forward: the Session
// keeps its Environment, which takes over the Project, configuration and
// preparation input the Session held.
func TestFirstClassEnvironmentsMigrationKeepsPopulatedData(t *testing.T) {
	admin := pgtest.Open(t)
	name := "oac_migration_" + uuid.NewString()[:8] + "_tests"
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(context.Background(), "DROP DATABASE "+quoted+" WITH (FORCE)") })
	cfg := admin.Config().ConnConfig.Copy()
	cfg.Database = name
	dsn := stdlib.RegisterConnConfig(cfg)
	defer stdlib.UnregisterConnConfig(dsn)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		t.Fatal(err)
	}
	// The same version table Apply uses, over the same migration files.
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("."),
		goose.WithTableName("oac_schema_version"), goose.WithSessionLocker(locker))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(t.Context(), 10); err != nil {
		t.Fatal(err)
	}

	// Frozen with beta's Session binding and pgtest.CredentialKey. Keep these
	// bytes as wire-format fixtures independent of the installed cipher implementation.
	const tenant = "a0000000-0000-4000-8000-000000000001"
	const session = "a0000000-0000-4000-8000-000000000002"
	const file = "a0000000-0000-4000-8000-000000000003"
	const frozenSetup = "01bf3d289062e4019ef9ac1731dac55972ecf61beac7ccc5c7e4de09a2bc91c6953890bf16fec9f61c4002a99910a1639a08dbce51c8f21b2528166a503917dee9b89bcffa202605879ba644bfd4eaf4b7310f2cfe4ef7cf02a6ffa4"
	const frozenFile = "01a45821fc247d1bd292549f6dae452d9702e0b56a025b38c84ca41f36e9"
	environment := uuid.NewString()
	for _, statement := range []string{
		`INSERT INTO sessions(id, tenant_id, engine, idempotency_key, request_hash, configuration) VALUES ('` + session + `', '` + tenant + `', 'codex', 'key', 'hash', '{"environment":{"type":"openai_hosted"},"agent":{"model":"m"}}')`,
		`INSERT INTO environments(id, session_id) VALUES ('` + environment + `', '` + session + `')`,
		`INSERT INTO environment_setups(session_id, contents) VALUES ('` + session + `', decode('` + frozenSetup + `','hex'))`,
		`INSERT INTO initial_environment_files(id, session_id, position, path, size_bytes, contents) VALUES ('` + file + `', '` + session + `', 0, 'a.txt', 1, decode('` + frozenFile + `','hex'))`,
		`INSERT INTO turns(id, session_id, status, completed_at) VALUES (gen_random_uuid(), '` + session + `', 'completed', clock_timestamp())`,
		`INSERT INTO environment_input_reservations(id, session_id, idempotency_key, batch, state, created_at, deadline, settled_at, is_initial) VALUES (gen_random_uuid(), '` + session + `', 'old-input', '[{}]', 'expired', now()-interval '6 minutes', now()-interval '1 minute', now(), true)`,
		`INSERT INTO session_compute_generations(session_id,profile,generation) VALUES ('` + session + `','large',7)`,
		`UPDATE runtime_deployment SET compute_profiles = '{"large":7}', specification = '{"resources":{"cpus":2}}'`,
		`INSERT INTO runtime_deployment_generations(generation,provider_kind,specification) VALUES (7,'e2b','{"resources":{"cpus":2}}')`,
		`INSERT INTO deployment_model_providers(harness, protocol, base_url, encrypted_api_key, headers) VALUES ('codex','responses','https://fixture.invalid',decode('04','hex'),'{"x-route":"fixture"}')`,
	} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err, statement)
		}
	}
	if err := migrations.Apply(t.Context(), dsn); err != nil {
		t.Fatal(err)
	}

	var attached, kind string
	var sessionOwned bool
	var stored string
	if err := db.QueryRowContext(t.Context(), `SELECT s.environment_id::text, e.tenant_id::text || (e.configuration->>'type'), e.session_owned, s.configuration::text
		FROM sessions s JOIN environments e ON e.id = s.environment_id WHERE s.id = $1`, session).Scan(&attached, &kind, &sessionOwned, &stored); err != nil {
		t.Fatal(err)
	}
	if attached != environment || kind != tenant+"openai_hosted" || !sessionOwned || stored != `{"agent": {"model": "m"}}` {
		t.Fatal(attached, kind, sessionOwned, stored)
	}

	poolConfig := admin.Config().Copy()
	poolConfig.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	adapter := sessionpg.New(pgunit.NewPool(pool), pgtest.CredentialKey(t))
	setup, err := adapter.ReadEnvironmentSetup(t.Context(), tenant, environment)
	if err != nil || setup.Env["GREETING"] != "legacy" {
		t.Fatal("beta setup failed authenticated read", err)
	}
	metadata, body, err := adapter.ReadInitialEnvironmentFile(t.Context(), tenant, environment, 0)
	if err != nil || metadata.ID != file || metadata.Path != "a.txt" || string(body) != "b" {
		t.Fatal("beta initial file failed authenticated read", err)
	}

	if err := migrations.Apply(t.Context(), dsn); err != nil {
		t.Fatal("second startup", err)
	}
	for name, query := range map[string]string{
		"Goose ledger":         `SELECT array_agg(version_id ORDER BY version_id) = ARRAY(SELECT generate_series(0,18))::bigint[] FROM oac_schema_version WHERE is_applied`,
		"completed turn":       `SELECT status='completed' AND settings->>'model'='m' FROM turns WHERE session_id=$1`,
		"expired reservation":  `SELECT state='expired' AND is_initial AND settings->>'model'='m' FROM environment_input_reservations WHERE session_id=$1`,
		"frozen profile":       `SELECT profile='large' AND generation=7 FROM session_compute_generations WHERE session_id=$1`,
		"deployment defaults":  `SELECT compute_profiles='{"large":7}'::jsonb AND specification='{"resources":{"cpus":2},"network":{"public":true,"domains":[]}}'::jsonb FROM runtime_deployment`,
		"immutable generation": `SELECT specification='{"resources":{"cpus":2},"network":{"public":true,"domains":[]}}'::jsonb FROM runtime_deployment_generations WHERE generation=7`,
		"provider headers":     `SELECT headers='{"x-route":"fixture"}'::jsonb AND encrypted_api_key=decode('04','hex') FROM deployment_model_providers WHERE harness='codex'`,
	} {
		var args []any
		if strings.Contains(query, "$1") {
			args = []any{session}
		}
		var kept bool
		if err := db.QueryRowContext(t.Context(), query, args...).Scan(&kept); err != nil || !kept {
			t.Fatalf("%s: %t, %v", name, kept, err)
		}
	}
}
