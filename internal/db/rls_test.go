package db_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/petersimmons1972/factvault/internal/db"
	"github.com/petersimmons1972/factvault/internal/testdb"
)

func mustUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	if err := id.Scan(s); err != nil {
		t.Fatalf("scan UUID: %v", err)
	}
	return id
}

func TestTenantContext_GUCIsSet(t *testing.T) {
	pool := testdb.New(t)
	ctx := db.WithPool(context.Background(), pool)
	ctx, tx, err := db.TenantContext(ctx, mustUUID(t, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"))
	if err != nil {
		t.Fatalf("TenantContext: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Logf("rollback (expected after commit): %v", err)
		}
	}()

	var got string
	if err := tx.QueryRow(ctx, "SELECT current_setting('app.tenant_id', true)").Scan(&got); err != nil {
		t.Fatalf("QueryRow GUC: %v", err)
	}
	if got != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Fatalf("unexpected app.tenant_id: %q", got)
	}
	var currentUser string
	if err := tx.QueryRow(ctx, "SELECT current_user").Scan(&currentUser); err != nil {
		t.Fatalf("QueryRow current_user: %v", err)
	}
	if currentUser != "app_user" {
		t.Fatalf("expected role app_user, got %q", currentUser)
	}
}

func TestTenantContext_RLSFiltersRows(t *testing.T) {
	pool := testdb.New(t)
	setup := context.Background()

	_, err := pool.Exec(
		setup, "INSERT INTO entities (tenant_id, label) VALUES ($1, 'Alpha Corp'), ($2, 'Beta Corp')",
		"11111111-1111-1111-1111-111111111111",
		"22222222-2222-2222-2222-222222222222",
	)
	if err != nil {
		t.Fatalf("setup insert: %v", err)
	}

	ctx := db.WithPool(context.Background(), pool)
	ctx, tx, err := db.TenantContext(ctx, mustUUID(t, "11111111-1111-1111-1111-111111111111"))
	if err != nil {
		t.Fatalf("TenantContext: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Logf("rollback (expected after commit): %v", err)
		}
	}()

	rows, err := tx.Query(ctx, "SELECT label FROM entities ORDER BY label")
	if err != nil {
		t.Fatalf("query entities: %v", err)
	}
	defer rows.Close()

	var labels []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			t.Fatalf("scan: %v", err)
		}
		labels = append(labels, label)
	}
	if len(labels) != 1 || labels[0] != "Alpha Corp" {
		t.Fatalf("unexpected labels: %v", labels)
	}
}

func TestTenantContext_PropertiesIncludeGlobalRows(t *testing.T) {
	pool := testdb.New(t)
	setup := context.Background()
	tenantA := mustUUID(t, "33333333-3333-3333-3333-333333333333")
	tenantB := mustUUID(t, "44444444-4444-4444-4444-444444444444")

	_, err := pool.Exec(setup, `
		INSERT INTO properties (tenant_id, slug, label, value_type)
		VALUES
			($1, 'tenant_a_only', 'Tenant A only', 'string'),
			($2, 'tenant_b_only', 'Tenant B only', 'string'),
			(NULL, 'date', 'Date', 'date')
	`, tenantA, tenantB)
	if err != nil {
		t.Fatalf("setup properties: %v", err)
	}

	ctx := db.WithPool(context.Background(), pool)
	ctx, tx, err := db.TenantContext(ctx, tenantA)
	if err != nil {
		t.Fatalf("TenantContext: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Logf("rollback (expected after commit): %v", err)
		}
	}()

	rows, err := tx.Query(ctx, "SELECT slug FROM properties ORDER BY slug")
	if err != nil {
		t.Fatalf("query properties: %v", err)
	}
	defer rows.Close()

	var slugs []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			t.Fatalf("scan property slug: %v", err)
		}
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}

	if len(slugs) != 2 || slugs[0] != "date" || slugs[1] != "tenant_a_only" {
		t.Fatalf("unexpected property slugs: %v", slugs)
	}
}

func TestTenantContext_GlobalPropertiesAreImmutable(t *testing.T) {
	pool := testdb.New(t)
	setup := context.Background()
	tenantA := mustUUID(t, "55555555-5555-5555-5555-555555555555")

	var globalID string
	if err := pool.QueryRow(setup, `
		INSERT INTO properties (tenant_id, slug, label, value_type)
		VALUES (NULL, 'global_date', 'Global date', 'date')
		RETURNING id::text
	`).Scan(&globalID); err != nil {
		t.Fatalf("insert global property: %v", err)
	}

	t.Run("insert global denied", func(t *testing.T) {
		ctx := db.WithPool(context.Background(), pool)
		ctx, tx, err := db.TenantContext(ctx, tenantA)
		if err != nil {
			t.Fatalf("TenantContext: %v", err)
		}
		defer func() {
			if err := tx.Rollback(ctx); err != nil {
				t.Logf("rollback (expected after commit): %v", err)
			}
		}()

		if _, err := tx.Exec(ctx, `
			INSERT INTO properties (tenant_id, slug, label, value_type)
			VALUES (NULL, 'blocked_global', 'Blocked global', 'string')
		`); err == nil {
			t.Fatal("expected inserting a global property as app_user to fail")
		}
	})

	t.Run("update global denied", func(t *testing.T) {
		ctx := db.WithPool(context.Background(), pool)
		ctx, tx, err := db.TenantContext(ctx, tenantA)
		if err != nil {
			t.Fatalf("TenantContext: %v", err)
		}
		defer func() {
			if err := tx.Rollback(ctx); err != nil {
				t.Logf("rollback (expected after commit): %v", err)
			}
		}()

		tag, err := tx.Exec(ctx, "UPDATE properties SET label = 'Mutated' WHERE id = $1::uuid", globalID)
		if err != nil {
			t.Fatalf("update global property: %v", err)
		}
		if tag.RowsAffected() != 0 {
			t.Fatalf("update affected %d rows, want 0", tag.RowsAffected())
		}
	})

	t.Run("delete global denied", func(t *testing.T) {
		ctx := db.WithPool(context.Background(), pool)
		ctx, tx, err := db.TenantContext(ctx, tenantA)
		if err != nil {
			t.Fatalf("TenantContext: %v", err)
		}
		defer func() {
			if err := tx.Rollback(ctx); err != nil {
				t.Logf("rollback (expected after commit): %v", err)
			}
		}()

		tag, err := tx.Exec(ctx, "DELETE FROM properties WHERE id = $1::uuid", globalID)
		if err != nil {
			t.Fatalf("delete global property: %v", err)
		}
		if tag.RowsAffected() != 0 {
			t.Fatalf("delete affected %d rows, want 0", tag.RowsAffected())
		}
	})

	var label string
	if err := pool.QueryRow(setup, "SELECT label FROM properties WHERE id = $1::uuid", globalID).Scan(&label); err != nil {
		t.Fatalf("select global property: %v", err)
	}
	if label != "Global date" {
		t.Fatalf("label=%q want %q", label, "Global date")
	}
}
