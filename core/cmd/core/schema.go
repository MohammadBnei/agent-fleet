package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MohammadBnei/agent-fleet/core/internal/metrics"
)

// wantSchema is the newest db/migrations number this binary's SQL needs (schema_test.go keeps it equal to the
// newest file). The migrate hook is a PreSync job on the image pinned at sync time; ukubi-ci writes core's pin
// and migration's pin in two commits seconds apart, so a sync between them runs the older migration image and
// core starts on a schema one step behind (000050 missing: every role row fails sessions_agent_fields_definition_only).
const wantSchema = 57

// schemaBehind is whether the schema needs the migrate hook to run again.
func schemaBehind(v int64, dirty bool) bool { return v < wantSchema || dirty }

// checkSchema logs loudly and sets agentfleet_schema_behind when the database is behind wantSchema. It does not
// stop core: the older pod keeps serving until the migrate hook is run again (resync the Argo app).
func checkSchema(ctx context.Context, pool *pgxpool.Pool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var v int64
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&v, &dirty); err != nil {
		slog.Error("schema check", "error", err)
		metrics.SchemaBehind.Set(1)
		return
	}
	if schemaBehind(v, dirty) {
		slog.Error("database schema is behind this release: resync the app so the migrate hook runs", "version", v, "dirty", dirty, "want", wantSchema)
		metrics.SchemaBehind.Set(1)
		return
	}
	metrics.SchemaBehind.Set(0)
}
