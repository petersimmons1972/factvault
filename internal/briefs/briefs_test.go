package briefs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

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
	entityID := seedBriefAssemblyFixture(ctx, t, pool, tenantA, "Acme")

	svc := Service{Pool: pool}
	rec, err := svc.GenerateAndStore(ctx, tenantA, GenerateRequest{SourceKind: SourceKindDossier, EntityID: &entityID})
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
	entityA := seedBriefAssemblyFixture(ctx, t, pool, tenantID, "Dossier A")
	entityB := seedBriefAssemblyFixture(ctx, t, pool, tenantID, "SEC Investigations")

	svc := Service{Pool: pool}
	if _, err := svc.GenerateAndStore(ctx, tenantID, GenerateRequest{SourceKind: SourceKindDossier, EntityID: &entityA}); err != nil {
		t.Fatalf("store dossier: %v", err)
	}
	q := "sec investigations"
	if _, err := svc.GenerateAndStore(ctx, tenantID, GenerateRequest{SourceKind: SourceKindStory, EntityID: &entityB, Query: &q}); err != nil {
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

func TestGenerateAndStoreBundleRejectsTenantMismatch(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Setup(ctx, t)
	defer pool.Close()

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	entityID := seedBriefAssemblyFixture(ctx, t, pool, tenantA, "Acme")

	svc := Service{Pool: pool}
	_, err := svc.GenerateAndStoreBundle(ctx, tenantA, GenerateBundleRequest{
		SourceKind: SourceKindDossier,
		EntityID:   &entityID,
		Bundle: &assembler.Bundle{
			TenantID: tenantB,
			EntityID: entityID,
			Entities: []assembler.BundleEntity{{ID: entityID, Name: "Acme", TypeURI: "https://schema.org/Organization"}},
		},
	})
	if !errors.Is(err, ErrBundleTenantMismatch) {
		t.Fatalf("expected ErrBundleTenantMismatch, got %v", err)
	}
}

func TestGenerateAndStoreBundleRejectsCrossTenantReferences(t *testing.T) {
	ctx := context.Background()
	pool := testdb.Setup(ctx, t)
	defer pool.Close()

	tenantA := uuid.NewString()
	tenantB := uuid.NewString()
	entityA := seedBriefAssemblyFixture(ctx, t, pool, tenantA, "Tenant A")
	entityB := seedBriefAssemblyFixture(ctx, t, pool, tenantB, "Tenant B")

	svc := Service{Pool: pool}
	_, err := svc.GenerateAndStoreBundle(ctx, tenantA, GenerateBundleRequest{
		SourceKind: SourceKindDossier,
		EntityID:   &entityA,
		Bundle: &assembler.Bundle{
			TenantID: tenantA,
			EntityID: entityA,
			Entities: []assembler.BundleEntity{
				{ID: entityA, Name: "Tenant A", TypeURI: "https://schema.org/Organization"},
				{ID: entityB, Name: "Tenant B", TypeURI: "https://schema.org/Organization"},
			},
		},
	})
	if !errors.Is(err, ErrBundleReferenceInvalid) {
		t.Fatalf("expected ErrBundleReferenceInvalid, got %v", err)
	}
}

func seedBriefAssemblyFixture(ctx context.Context, t *testing.T, pool interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}, tenantID, label string) string {
	t.Helper()

	entityID := uuid.NewString()
	propertyID := uuid.NewString()
	statementID := uuid.NewString()
	sourceID := uuid.NewString()

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Logf("rollback (expected after commit): %v", err)
		}
	}()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		t.Fatalf("tenant set: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO entities (id, tenant_id, label, type_uri)
		VALUES ($1, $2, $3, 'https://schema.org/Organization')
	`, entityID, tenantID, label); err != nil {
		t.Fatalf("insert entity: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO properties (id, slug, label, value_type)
		VALUES ($1, $2, 'Role', 'string')
	`, propertyID, "role_"+entityID); err != nil {
		t.Fatalf("insert property: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO statements (id, tenant_id, subject_id, property_id, val_text, confidence)
		VALUES ($1, $2, $3, $4, 'CEO', 0.900)
	`, statementID, tenantID, entityID, propertyID); err != nil {
		t.Fatalf("insert statement: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO sources (id, tenant_id, url, content_hash, raw_text, status, title)
		VALUES ($1, $2, $3, $4, 'Acme appointed a CEO.', 'verified', 'Acme leadership')
	`, sourceID, tenantID, "https://example.com/"+entityID, "hash-"+sourceID); err != nil {
		t.Fatalf("insert source: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO statement_sources (
			id, statement_id, source_id, excerpt, excerpt_offset_start, excerpt_offset_end, extraction_method, confidence, tenant_id
		)
		VALUES (gen_random_uuid(), $1, $2, 'Acme appointed', 0, 14, 'test', 0.950, $3)
	`, statementID, sourceID, tenantID); err != nil {
		t.Fatalf("insert statement source: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	return entityID
}
