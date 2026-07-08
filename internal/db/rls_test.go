package db_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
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

// TestTenantContext_PropertiesIncludeGlobalRows re-verifies the core
// acceptance criterion of issue #269: under app_user RLS, a tenant-scoped
// SELECT on `properties` returns both that tenant's own rows and global
// (tenant_id IS NULL) rows, and nothing from other tenants.
func TestTenantContext_PropertiesIncludeGlobalRows(t *testing.T) {
	pool := testdb.New(t)
	setup := context.Background()

	tenantA := mustUUID(t, "33333333-3333-3333-3333-333333333333")
	tenantB := mustUUID(t, "44444444-4444-4444-4444-444444444444")

	globalID := uuid.New().String()
	tenantAPropertyID := uuid.New().String()
	tenantBPropertyID := uuid.New().String()

	_, err := pool.Exec(setup, `
		INSERT INTO properties (id, tenant_id, slug, label, value_type)
		VALUES
			($1, NULL, 'shared_vocab_global', 'Shared vocab', 'string'),
			($2, $3, 'tenant_a_only', 'Tenant A only', 'string'),
			($4, $5, 'tenant_b_only', 'Tenant B only', 'string')
	`,
		globalID,
		tenantAPropertyID, tenantA,
		tenantBPropertyID, tenantB,
	)
	if err != nil {
		t.Fatalf("setup insert properties: %v", err)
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

	// Filter to just the rows this test inserted: testdb.New shares one
	// database across the whole package's test run, so an unfiltered SELECT
	// would also pick up rows left behind by other tests.
	rows, err := tx.Query(ctx, `
		SELECT slug FROM properties
		WHERE id IN ($1, $2, $3)
		ORDER BY slug
	`, globalID, tenantAPropertyID, tenantBPropertyID)
	if err != nil {
		t.Fatalf("query properties: %v", err)
	}
	defer rows.Close()

	var slugs []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			t.Fatalf("scan: %v", err)
		}
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}

	want := []string{"shared_vocab_global", "tenant_a_only"}
	if len(slugs) != len(want) {
		t.Fatalf("slugs=%v want %v (tenantB's row must be filtered by RLS)", slugs, want)
	}
	for i, s := range want {
		if slugs[i] != s {
			t.Fatalf("slugs=%v want %v", slugs, want)
		}
	}
}

// TestTenantContext_PropertiesRejectGlobalMutations asserts app_user cannot
// insert a new global (tenant_id IS NULL) property, and cannot update or
// delete an existing global property. Each assertion runs in its own
// TenantContext transaction: Postgres aborts the entire transaction after a
// row-level security violation (SQLSTATE 42501), so reusing a single tx
// across an expected-failure assertion and a subsequent assertion produces a
// misleading 25P02 "current transaction is aborted" error on the second call
// rather than the intended result.
//
// The DELETE subtest is the regression guard for the gap fixed in this same
// commit: migration 00008's original single ALL-command policy protected
// INSERT/UPDATE via WITH CHECK but left DELETE governed only by USING, which
// admitted global rows — so app_user could actually delete a global property.
func TestTenantContext_PropertiesRejectGlobalMutations(t *testing.T) {
	pool := testdb.New(t)
	setup := context.Background()

	tenantA := mustUUID(t, "33333333-3333-3333-3333-333333333333")
	globalID := uuid.New().String()

	if _, err := pool.Exec(setup, `
		INSERT INTO properties (id, tenant_id, slug, label, value_type)
		VALUES ($1, NULL, $2, 'Global lock', 'string')
	`, globalID, "global_lock_"+uuid.New().String()[:8]); err != nil {
		t.Fatalf("setup insert global property: %v", err)
	}

	t.Run("insert global property rejected", func(t *testing.T) {
		ctx := db.WithPool(context.Background(), pool)
		ctx, tx, err := db.TenantContext(ctx, tenantA)
		if err != nil {
			t.Fatalf("TenantContext: %v", err)
		}
		defer func() {
			if err := tx.Rollback(ctx); err != nil {
				t.Logf("rollback (expected after RLS violation): %v", err)
			}
		}()

		_, err = tx.Exec(ctx, `
			INSERT INTO properties (tenant_id, slug, label, value_type)
			VALUES (NULL, $1, 'Tenant cannot create global', 'string')
		`, "tenant_cannot_create_global_"+uuid.New().String()[:8])
		if err == nil || !strings.Contains(err.Error(), "row-level security policy") {
			t.Fatalf("insert global property err=%v want row-level security policy error", err)
		}
	})

	t.Run("update global property is a no-op or rejected", func(t *testing.T) {
		ctx := db.WithPool(context.Background(), pool)
		ctx, tx, err := db.TenantContext(ctx, tenantA)
		if err != nil {
			t.Fatalf("TenantContext: %v", err)
		}
		defer func() {
			if err := tx.Rollback(ctx); err != nil {
				t.Logf("rollback (expected): %v", err)
			}
		}()

		updateTag, err := tx.Exec(ctx, `
			UPDATE properties
			SET label = 'Updated global'
			WHERE id = $1
		`, globalID)
		// Either outcome is an acceptable way to block the mutation: a
		// row-level security policy violation error (WITH CHECK failing on
		// the new row), or a silent zero-rows-affected (USING excluding the
		// row entirely). What is NOT acceptable is the update succeeding.
		if err != nil {
			if !strings.Contains(err.Error(), "row-level security policy") {
				t.Fatalf("update global property err=%v want row-level security policy error", err)
			}
			return
		}
		if updateTag.RowsAffected() != 0 {
			t.Fatalf("updated %d global rows want 0", updateTag.RowsAffected())
		}
	})

	t.Run("delete global property is a no-op", func(t *testing.T) {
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

		deleteTag, err := tx.Exec(ctx, `DELETE FROM properties WHERE id = $1`, globalID)
		if err != nil {
			t.Fatalf("delete global property: %v", err)
		}
		if deleteTag.RowsAffected() != 0 {
			t.Fatalf("deleted %d global rows want 0 (issue #269 DELETE gap regression)", deleteTag.RowsAffected())
		}
	})

	// Final ground-truth check outside any of the above transactions: the
	// global row must still exist, untouched, regardless of which failure
	// mode (error vs. no-op) each mutation subtest hit above.
	var label string
	if err := pool.QueryRow(setup, `SELECT label FROM properties WHERE id = $1`, globalID).Scan(&label); err != nil {
		t.Fatalf("verify global property survives: %v", err)
	}
	if label != "Global lock" {
		t.Fatalf("label=%q want unchanged %q", label, "Global lock")
	}
}
