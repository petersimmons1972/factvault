package briefs

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/petersimmons1972/factvault/internal/assembler"
	"github.com/petersimmons1972/factvault/internal/testdb"
)

func testBundle(tenantID string) *assembler.Bundle {
	return &assembler.Bundle{
		TenantID:   tenantID,
		EntityID:   "e1",
		Statements: []assembler.BundleStatement{{ID: "s1", EntityID: "e1", PropertySlug: "role", Value: "CEO", Confidence: 0.9, SourceIDs: []string{"src1"}}, {ID: "s2", EntityID: "e1", PropertySlug: "role", Value: "CTO", Confidence: 0.8}},
		Sources:    []assembler.BundleSource{{ID: "src1", URL: "https://example.com/1", VerificationStatus: "verified"}},
	}
}

func TestGenerateDeterministic(t *testing.T) {
	g := BriefGenerator{}
	b := testBundle("t")
	a, err := g.Generate(b)
	if err != nil {
		t.Fatalf("generate a: %v", err)
	}
	c, err := g.Generate(b)
	if err != nil {
		t.Fatalf("generate c: %v", err)
	}
	if string(a) != string(c) {
		t.Fatalf("expected deterministic output")
	}

	var parsed map[string]any
	if err := json.Unmarshal(a, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"key_claims", "citations", "conflicts", "source_health", "evidence_gaps", "writer_prompts"} {
		if _, ok := parsed[key]; !ok {
			t.Fatalf("missing key %q", key)
		}
	}
}

func TestServiceGenerateListGetTenantScoped(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Setup(ctx, t)
	defer pool.Close()
	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	entityID := uuid.NewString()

	svc := Service{Pool: pool}
	bundle := seededBundle(t, ctx, pool, tenantA, entityID)
	rec, err := svc.GenerateAndStore(ctx, tenantA, GenerateRequest{SourceKind: SourceKindDossier, EntityID: &entityID, Bundle: bundle})
	if err != nil {
		t.Fatalf("generate/store: %v", err)
	}
	if rec.ID == "" {
		t.Fatal("missing id")
	}

	listA, err := svc.List(ctx, tenantA, ListOptions{Limit: 10})
	if err != nil || len(listA) != 1 {
		t.Fatalf("listA err=%v len=%d", err, len(listA))
	}
	got, err := svc.Get(ctx, tenantA, rec.ID)
	if err != nil || got.ID != rec.ID {
		t.Fatalf("get err=%v got=%+v", err, got)
	}
	if _, err := svc.Get(ctx, tenantB, rec.ID); err == nil {
		t.Fatal("expected cross-tenant get denial")
	}
}

func TestServiceListFilters(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Setup(ctx, t)
	defer pool.Close()
	tenantID := uuid.NewString()
	entityA := uuid.NewString()
	entityB := uuid.NewString()

	svc := Service{Pool: pool}
	bundleA := seededBundle(t, ctx, pool, tenantID, entityA)
	if _, err := svc.GenerateAndStore(ctx, tenantID, GenerateRequest{SourceKind: SourceKindDossier, EntityID: &entityA, Bundle: bundleA}); err != nil {
		t.Fatalf("store dossier: %v", err)
	}
	q := "sec investigations"
	bundleB := seededBundle(t, ctx, pool, tenantID, entityB)
	if _, err := svc.GenerateAndStore(ctx, tenantID, GenerateRequest{SourceKind: SourceKindStory, EntityID: &entityB, Query: &q, Bundle: bundleB}); err != nil {
		t.Fatalf("store story: %v", err)
	}

	kind := SourceKindDossier
	rows, err := svc.List(ctx, tenantID, ListOptions{Limit: 10, SourceKind: &kind})
	if err != nil {
		t.Fatalf("list by source_kind: %v", err)
	}
	if len(rows) != 1 || rows[0].SourceKind != SourceKindDossier {
		t.Fatalf("unexpected source_kind rows=%+v", rows)
	}

	rows, err = svc.List(ctx, tenantID, ListOptions{Limit: 10, EntityID: &entityB})
	if err != nil {
		t.Fatalf("list by entity: %v", err)
	}
	if len(rows) != 1 || rows[0].EntityID == nil || *rows[0].EntityID != entityB {
		t.Fatalf("unexpected entity filter rows=%+v", rows)
	}
}

func TestGenerateAndStoreRejectsBundleTenantMismatch(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Setup(ctx, t)
	defer pool.Close()

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	entityID := uuid.NewString()

	bundle := seededBundle(t, ctx, pool, tenantA, entityID)
	bundle.TenantID = tenantB

	_, err := (Service{Pool: pool}).GenerateAndStore(ctx, tenantA, GenerateRequest{
		SourceKind: SourceKindDossier,
		EntityID:   &entityID,
		Bundle:     bundle,
	})
	if err == nil {
		t.Fatal("expected mismatched bundle tenant to be rejected")
	}
}

func TestGenerateAndStoreRejectsUnknownOrCrossTenantBundleReferences(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Setup(ctx, t)
	defer pool.Close()

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	entityA := uuid.NewString()
	entityB := uuid.NewString()

	valid := seededBundle(t, ctx, pool, tenantA, entityA)
	foreign := seededBundle(t, ctx, pool, tenantB, entityB)
	svc := Service{Pool: pool}

	t.Run("unknown statement id", func(t *testing.T) {
		bundle := cloneBundle(valid)
		bundle.Statements[0].ID = uuid.NewString()

		_, err := svc.GenerateAndStore(ctx, tenantA, GenerateRequest{
			SourceKind: SourceKindDossier,
			EntityID:   &entityA,
			Bundle:     bundle,
		})
		if err == nil {
			t.Fatal("expected unknown statement id to be rejected")
		}
	})

	t.Run("cross-tenant source id", func(t *testing.T) {
		bundle := cloneBundle(valid)
		bundle.Sources[0].ID = foreign.Sources[0].ID
		bundle.Statements[0].SourceIDs = []string{foreign.Sources[0].ID}

		_, err := svc.GenerateAndStore(ctx, tenantA, GenerateRequest{
			SourceKind: SourceKindDossier,
			EntityID:   &entityA,
			Bundle:     bundle,
		})
		if err == nil {
			t.Fatal("expected cross-tenant source id to be rejected")
		}
	})
}

func seededBundle(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID, entityID string) *assembler.Bundle {
	t.Helper()

	propertyID := uuid.NewString()
	statementID := uuid.NewString()
	sourceID := uuid.NewString()
	propertySlug := "role-" + propertyID[:8]
	sourceURL := "https://example.com/brief/" + sourceID
	contentHash := "hash-" + sourceID
	entityLabel := "Entity " + entityID[:8]

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO entities (id, tenant_id, label, type_uri)
		VALUES ($1, $2, $3, 'https://schema.org/Organization')
	`, entityID, tenantID, entityLabel); err != nil {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			t.Logf("rollback: %v", rbErr)
		}
		t.Fatalf("insert entity: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO properties (id, tenant_id, slug, label, value_type)
		VALUES ($1, $2, $3, 'Role', 'string')
	`, propertyID, tenantID, propertySlug); err != nil {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			t.Logf("rollback: %v", rbErr)
		}
		t.Fatalf("insert property: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO statements (id, tenant_id, subject_id, property_id, val_text, confidence)
		VALUES ($1, $2, $3, $4, 'CEO', 0.9)
	`, statementID, tenantID, entityID, propertyID); err != nil {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			t.Logf("rollback: %v", rbErr)
		}
		t.Fatalf("insert statement: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO sources (id, tenant_id, url, content_hash, raw_text, status, title)
		VALUES ($1, $2, $3, $4, 'brief excerpt', 'verified', 'Brief Source')
	`, sourceID, tenantID, sourceURL, contentHash); err != nil {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			t.Logf("rollback: %v", rbErr)
		}
		t.Fatalf("insert source: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO statement_sources (
			statement_id, source_id, excerpt, excerpt_offset_start, excerpt_offset_end,
			extraction_method, tenant_id
		)
		VALUES ($1, $2, 'brief excerpt', 0, 13, 'test', $3)
	`, statementID, sourceID, tenantID); err != nil {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			t.Logf("rollback: %v", rbErr)
		}
		t.Fatalf("insert statement source: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	tx, err = pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin assemble tx: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Logf("rollback assemble tx: %v", err)
		}
	}()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		t.Fatalf("set tenant: %v", err)
	}

	bundle, err := assembler.Assemble(ctx, tx, []string{entityID}, 0, tenantID)
	if err != nil {
		t.Fatalf("assemble bundle: %v", err)
	}
	return bundle
}

func cloneBundle(src *assembler.Bundle) *assembler.Bundle {
	if src == nil {
		return nil
	}

	dst := *src
	dst.Entities = append([]assembler.BundleEntity(nil), src.Entities...)
	dst.Statements = make([]assembler.BundleStatement, len(src.Statements))
	for i := range src.Statements {
		dst.Statements[i] = src.Statements[i]
		dst.Statements[i].SourceIDs = append([]string(nil), src.Statements[i].SourceIDs...)
		dst.Statements[i].QualifierIDs = append([]string(nil), src.Statements[i].QualifierIDs...)
	}
	dst.Sources = append([]assembler.BundleSource(nil), src.Sources...)
	dst.Qualifiers = append([]assembler.BundleQualifier(nil), src.Qualifiers...)
	dst.Relations = append([]assembler.BundleRelation(nil), src.Relations...)
	return &dst
}
