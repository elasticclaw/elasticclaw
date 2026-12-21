package hub

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// T-A3.1: an existing hub database predates claws.llm_providers. The
// migration is additive: the column appears, existing rows read NULL (initial
// provider only, no backfill) and the rest of the row survives.
func TestMigrateAddsLLMProvidersColumnToExistingClaws(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "hub.db")+"?_time_format=sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE claws (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL,
		name TEXT NOT NULL,
		template TEXT NOT NULL DEFAULT '',
		provider TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'offline',
		created_at DATETIME NOT NULL
	)`); err != nil {
		t.Fatalf("create old claws table: %v", err)
	}
	for _, id := range []string{"old-1", "old-2"} {
		if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at) VALUES(?,?,?,?,?,?)`,
			id, "tenant", "Claw "+id, "docker", "connected", time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	// Additive and idempotent.
	for i := range 2 {
		if err := migrate(db); err != nil {
			t.Fatalf("migrate #%d: %v", i+1, err)
		}
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('claws') WHERE name='llm_providers'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("claws.llm_providers columns = %d, want 1", n)
	}
	rows, err := db.Query(`SELECT id, name, provider, status, llm_providers FROM claws ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var id, name, provider, status string
		var providers sql.NullString
		if err := rows.Scan(&id, &name, &provider, &status, &providers); err != nil {
			t.Fatal(err)
		}
		seen++
		if providers.Valid {
			t.Errorf("claw %s llm_providers = %q, want NULL (no backfill)", id, providers.String)
		}
		if name != "Claw "+id || provider != "docker" || status != "connected" {
			t.Errorf("claw %s lost data: name=%q provider=%q status=%q", id, name, provider, status)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != 2 {
		t.Fatalf("rows after migration = %d, want 2", seen)
	}
}

// T-A3.2: a fresh schema has llm_providers nullable with no default, so a
// claw inserted without it (the bridge registration path, older INSERTs)
// reads NULL.
func TestFreshSchemaHasLLMProvidersColumn(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	var colType string
	var notNull int
	var dflt sql.NullString
	if err := db.QueryRow(`SELECT type, "notnull", dflt_value FROM pragma_table_info('claws') WHERE name='llm_providers'`).Scan(&colType, &notNull, &dflt); err != nil {
		t.Fatalf("fresh schema is missing claws.llm_providers: %v", err)
	}
	if colType != "TEXT" || notNull != 0 || dflt.Valid {
		t.Fatalf("llm_providers type=%q notnull=%d default=%v, want TEXT nullable without default", colType, notNull, dflt)
	}

	if _, err := db.Exec(`INSERT INTO tenants(id,name,token,claw_token,created_at) VALUES('tenant','Tenant','token','claw-token',?)`, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO claws(id,tenant_id,name,provider,status,created_at) VALUES('fresh','tenant','Fresh','noop','connected',?)`, now()); err != nil {
		t.Fatal(err)
	}
	var providers sql.NullString
	if err := db.QueryRow(`SELECT llm_providers FROM claws WHERE id='fresh'`).Scan(&providers); err != nil {
		t.Fatal(err)
	}
	if providers.Valid {
		t.Fatalf("claw inserted without llm_providers reads %q, want NULL", providers.String)
	}
}
