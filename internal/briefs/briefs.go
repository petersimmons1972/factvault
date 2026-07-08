// Package briefs generates and persists evidence briefs from assembled bundles.
// A brief is a structured JSON document derived from a Bundle that surfaces
// key claims, citation metadata, detected conflicts, source health, evidence gaps,
// and writer prompts. Briefs are tenant-scoped via RLS on evidence_briefs.
package briefs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/petersimmons1972/factvault/internal/assembler"
	"github.com/petersimmons1972/factvault/internal/retrieval"
)

// SourceKind classifies what produced the brief.
type SourceKind string

const (
	// SourceKindDossier indicates a brief derived from an entity dossier.
	SourceKindDossier SourceKind = "dossier"
	// SourceKindStory indicates a brief derived from a story query.
	SourceKindStory SourceKind = "story"
)

var (
	ErrInvalidSourceKind      = errors.New("briefs: invalid source_kind")
	ErrMissingEntityID        = errors.New("briefs: entity_id is required for dossier briefs")
	ErrMissingQuery           = errors.New("briefs: query is required for story briefs")
	ErrBundleRequired         = errors.New("briefs: bundle is required")
	ErrBundleTenantMismatch   = errors.New("briefs: bundle tenant mismatch")
	ErrBundleReferenceInvalid = errors.New("briefs: bundle references unknown or cross-tenant data")
)

// GenerateRequest carries all inputs needed to generate and store a brief.
type GenerateRequest struct {
	SourceKind SourceKind `json:"source_kind"`
	EntityID   *string    `json:"entity_id,omitempty"`
	Query      *string    `json:"query,omitempty"`
}

// GenerateBundleRequest is the internal-only request shape for storing a brief
// from a pre-assembled bundle.
type GenerateBundleRequest struct {
	SourceKind SourceKind        `json:"source_kind"`
	EntityID   *string           `json:"entity_id,omitempty"`
	Query      *string           `json:"query,omitempty"`
	Bundle     *assembler.Bundle `json:"bundle"`
}

// ListOptions controls which briefs are returned from List.
type ListOptions struct {
	Limit         int
	SourceKind    *SourceKind
	EntityID      *string
	CreatedAfter  *time.Time
	CreatedBefore *time.Time
}

// Brief is the stored record returned by GenerateAndStore, List, and Get.
type Brief struct {
	ID         string
	SourceKind SourceKind
	EntityID   *string
	Payload    []byte // raw brief JSON
	// BundleHash is an optional content-addressed hash of the assembled bundle.
	// Populated when the brief is derived from a deduplicated bundle run.
	// NULL means the brief was stored before bundle dedup was introduced (migration 00004).
	BundleHash *string
}

// BriefGenerator derives a deterministic JSON brief from a Bundle.
type BriefGenerator struct{}

// briefDoc is the fixed-field struct that becomes the JSON payload.
// Using a named struct guarantees stable key ordering in encoding/json output.
type briefDoc struct {
	KeyClaims     []keyClaim    `json:"key_claims"`
	Citations     []citation    `json:"citations"`
	Conflicts     []conflict    `json:"conflicts"`
	SourceHealth  []sourceEntry `json:"source_health"`
	EvidenceGaps  []evidenceGap `json:"evidence_gaps"`
	WriterPrompts []string      `json:"writer_prompts"`
}

type keyClaim struct {
	StatementID  string  `json:"statement_id"`
	EntityID     string  `json:"entity_id"`
	PropertySlug string  `json:"property_slug"`
	Value        string  `json:"value"`
	Confidence   float64 `json:"confidence"`
}

type citation struct {
	SourceID           string `json:"source_id"`
	URL                string `json:"url"`
	VerificationStatus string `json:"verification_status"`
}

type conflict struct {
	EntityID     string `json:"entity_id"`
	PropertySlug string `json:"property_slug"`
	ValueA       string `json:"value_a"`
	ValueB       string `json:"value_b"`
}

type sourceEntry struct {
	SourceID string `json:"source_id"`
	Status   string `json:"status"`
}

type evidenceGap struct {
	StatementID  string `json:"statement_id"`
	PropertySlug string `json:"property_slug"`
}

// Generate builds a deterministic JSON brief from b.
// The output is stable across repeated calls for the same input.
func (g BriefGenerator) Generate(b *assembler.Bundle) ([]byte, error) {
	doc := briefDoc{
		KeyClaims:     extractKeyClaims(b),
		Citations:     extractCitations(b),
		Conflicts:     detectConflicts(b),
		SourceHealth:  buildSourceHealth(b),
		EvidenceGaps:  findEvidenceGaps(b),
		WriterPrompts: deriveWriterPrompts(b),
	}
	return json.Marshal(doc)
}

// extractKeyClaims returns statements with confidence >= 0.7, sorted deterministically.
func extractKeyClaims(b *assembler.Bundle) []keyClaim {
	var claims []keyClaim
	for _, s := range b.Statements {
		if s.Confidence >= 0.7 {
			claims = append(claims, keyClaim{
				StatementID:  s.ID,
				EntityID:     s.EntityID,
				PropertySlug: s.PropertySlug,
				Value:        s.Value,
				Confidence:   s.Confidence,
			})
		}
	}
	sort.Slice(claims, func(i, j int) bool {
		if claims[i].StatementID != claims[j].StatementID {
			return claims[i].StatementID < claims[j].StatementID
		}
		return claims[i].PropertySlug < claims[j].PropertySlug
	})
	return claims
}

// extractCitations deduplicates and sorts sources from the bundle.
func extractCitations(b *assembler.Bundle) []citation {
	var cites []citation
	seen := make(map[string]bool)
	for _, src := range b.Sources {
		if seen[src.ID] {
			continue
		}
		seen[src.ID] = true
		cites = append(cites, citation{
			SourceID:           src.ID,
			URL:                src.URL,
			VerificationStatus: src.VerificationStatus,
		})
	}
	sort.Slice(cites, func(i, j int) bool {
		return cites[i].SourceID < cites[j].SourceID
	})
	return cites
}

// detectConflicts finds pairs of statements on the same entity+property with differing values.
func detectConflicts(b *assembler.Bundle) []conflict {
	type key struct{ EntityID, PropertySlug string }
	byKey := make(map[key][]assembler.BundleStatement)
	for _, s := range b.Statements {
		k := key{s.EntityID, s.PropertySlug}
		byKey[k] = append(byKey[k], s)
	}

	var conflicts []conflict
	for _, stmts := range byKey {
		if len(stmts) < 2 {
			continue
		}
		// Sort so comparison is order-independent and deterministic.
		sort.Slice(stmts, func(i, j int) bool {
			return stmts[i].ID < stmts[j].ID
		})
		for i := 0; i < len(stmts)-1; i++ {
			for j := i + 1; j < len(stmts); j++ {
				if stmts[i].Value != stmts[j].Value {
					conflicts = append(conflicts, conflict{
						EntityID:     stmts[i].EntityID,
						PropertySlug: stmts[i].PropertySlug,
						ValueA:       stmts[i].Value,
						ValueB:       stmts[j].Value,
					})
				}
			}
		}
	}
	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].EntityID != conflicts[j].EntityID {
			return conflicts[i].EntityID < conflicts[j].EntityID
		}
		if conflicts[i].PropertySlug != conflicts[j].PropertySlug {
			return conflicts[i].PropertySlug < conflicts[j].PropertySlug
		}
		return conflicts[i].ValueA < conflicts[j].ValueA
	})
	return conflicts
}

// buildSourceHealth returns a sorted status summary for each source.
func buildSourceHealth(b *assembler.Bundle) []sourceEntry {
	var entries []sourceEntry
	seen := make(map[string]bool)
	for _, src := range b.Sources {
		if seen[src.ID] {
			continue
		}
		seen[src.ID] = true
		entries = append(entries, sourceEntry{
			SourceID: src.ID,
			Status:   src.VerificationStatus,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].SourceID < entries[j].SourceID
	})
	return entries
}

// findEvidenceGaps returns statements that have no supporting sources.
func findEvidenceGaps(b *assembler.Bundle) []evidenceGap {
	var gaps []evidenceGap
	for _, s := range b.Statements {
		if len(s.SourceIDs) == 0 {
			gaps = append(gaps, evidenceGap{
				StatementID:  s.ID,
				PropertySlug: s.PropertySlug,
			})
		}
	}
	sort.Slice(gaps, func(i, j int) bool {
		return gaps[i].StatementID < gaps[j].StatementID
	})
	return gaps
}

// deriveWriterPrompts builds a small deterministic set of narrative prompts.
func deriveWriterPrompts(b *assembler.Bundle) []string {
	prompts := []string{
		fmt.Sprintf("Summarize the evidence for entity %s based on the assembled claims.", b.EntityID),
	}

	// Add conflict-driven prompt if conflicts exist.
	conflicts := detectConflicts(b)
	if len(conflicts) > 0 {
		c := conflicts[0]
		prompts = append(prompts,
			fmt.Sprintf("Investigate the conflicting values for %q on entity %s: %q vs %q.",
				c.PropertySlug, c.EntityID, c.ValueA, c.ValueB),
		)
	}

	// Add gap-driven prompt if evidence gaps exist.
	gaps := findEvidenceGaps(b)
	if len(gaps) > 0 {
		prompts = append(prompts,
			fmt.Sprintf("Find sources to fill the evidence gap for property %q on statement %s.",
				gaps[0].PropertySlug, gaps[0].StatementID),
		)
	}

	sort.Strings(prompts)
	return prompts
}

// Service provides tenant-scoped operations on evidence_briefs.
type Service struct {
	Pool *pgxpool.Pool
}

// tenantTx begins a transaction with the app.tenant_id session variable set
// so that RLS policies on evidence_briefs allow access only to the given tenant.
func (s Service) tenantTx(ctx context.Context, tenantID string) (pgx.Tx, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("briefs: begin tx: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
			return nil, errors.Join(fmt.Errorf("briefs: set tenant_id: %w", err), fmt.Errorf("briefs: rollback: %w", rollbackErr))
		}
		return nil, fmt.Errorf("briefs: set tenant_id: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE app_user"); err != nil {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
			return nil, errors.Join(fmt.Errorf("briefs: set role: %w", err), fmt.Errorf("briefs: rollback: %w", rollbackErr))
		}
		return nil, fmt.Errorf("briefs: set role: %w", err)
	}
	return tx, nil
}

// GenerateAndStore assembles a tenant-scoped bundle server-side, generates a
// brief from it, and inserts it into evidence_briefs.
func (s Service) GenerateAndStore(ctx context.Context, tenantID string, req GenerateRequest) (Brief, error) {
	bundle, err := s.assembleBundle(ctx, tenantID, req)
	if err != nil {
		return Brief{}, err
	}
	return s.GenerateAndStoreBundle(ctx, tenantID, GenerateBundleRequest{
		SourceKind: req.SourceKind,
		EntityID:   req.EntityID,
		Query:      req.Query,
		Bundle:     bundle,
	})
}

// GenerateAndStoreBundle validates a pre-assembled bundle, generates a brief,
// and inserts it into evidence_briefs.
func (s Service) GenerateAndStoreBundle(ctx context.Context, tenantID string, req GenerateBundleRequest) (Brief, error) {
	if err := validateGenerateRequest(req.SourceKind, req.EntityID, req.Query); err != nil {
		return Brief{}, err
	}
	if req.Bundle == nil {
		return Brief{}, ErrBundleRequired
	}

	tx, err := s.tenantTx(ctx, tenantID)
	if err != nil {
		return Brief{}, err
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "rollback after commit: %v\n", err)
		}
	}()
	if err := validateBundle(ctx, tx, tenantID, req); err != nil {
		return Brief{}, err
	}

	g := BriefGenerator{}
	payload, err := g.Generate(req.Bundle)
	if err != nil {
		return Brief{}, fmt.Errorf("briefs: generate: %w", err)
	}

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO evidence_briefs (tenant_id, source_kind, entity_id, query, payload)
		VALUES ($1::uuid, $2, $3::uuid, $4, $5)
		RETURNING id::text
	`, tenantID, string(req.SourceKind), req.EntityID, req.Query, payload).Scan(&id)
	if err != nil {
		return Brief{}, fmt.Errorf("briefs: insert: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Brief{}, fmt.Errorf("briefs: commit: %w", err)
	}

	return Brief{
		ID:         id,
		SourceKind: req.SourceKind,
		EntityID:   req.EntityID,
		Payload:    payload,
	}, nil
}

func (s Service) assembleBundle(ctx context.Context, tenantID string, req GenerateRequest) (*assembler.Bundle, error) {
	if err := validateGenerateRequest(req.SourceKind, req.EntityID, req.Query); err != nil {
		return nil, err
	}

	svc := retrieval.NewService(s.Pool, nil, nil)
	switch req.SourceKind {
	case SourceKindDossier:
		resp, err := svc.Dossier(ctx, tenantID, *req.EntityID)
		if err != nil {
			return nil, err
		}
		return resp.Bundle, nil
	case SourceKindStory:
		resp, err := svc.Story(ctx, tenantID, retrieval.StoryRequest{Query: strings.TrimSpace(*req.Query)})
		if err != nil {
			return nil, err
		}
		return resp.Bundle, nil
	default:
		return nil, ErrInvalidSourceKind
	}
}

func validateGenerateRequest(sourceKind SourceKind, entityID, query *string) error {
	switch sourceKind {
	case SourceKindDossier:
		if entityID == nil || strings.TrimSpace(*entityID) == "" {
			return ErrMissingEntityID
		}
	case SourceKindStory:
		if query == nil || strings.TrimSpace(*query) == "" {
			return ErrMissingQuery
		}
	default:
		return ErrInvalidSourceKind
	}
	return nil
}

func validateBundle(ctx context.Context, tx pgx.Tx, tenantID string, req GenerateBundleRequest) error {
	if req.Bundle.TenantID != tenantID {
		return ErrBundleTenantMismatch
	}
	if req.EntityID != nil && req.Bundle.EntityID != *req.EntityID {
		return ErrBundleReferenceInvalid
	}

	entityIDs := uniqueStrings(append([]string{req.Bundle.EntityID}, collectEntityIDs(req.Bundle)...))
	if err := validateUUIDMembership(ctx, tx, tenantID, "entities", "id", entityIDs, false); err != nil {
		return err
	}
	if err := validateUUIDMembership(ctx, tx, tenantID, "statements", "id", collectStatementIDs(req.Bundle), false); err != nil {
		return err
	}
	if err := validateUUIDMembership(ctx, tx, tenantID, "sources", "id", collectSourceIDs(req.Bundle), false); err != nil {
		return err
	}
	if err := validateUUIDMembership(ctx, tx, tenantID, "qualifiers", "id", collectQualifierIDs(req.Bundle), true); err != nil {
		return err
	}
	if err := validateUUIDMembership(ctx, tx, tenantID, "relations", "id", collectRelationIDs(req.Bundle), false); err != nil {
		return err
	}
	if err := validatePropertyMembership(ctx, tx, tenantID, collectPropertySlugs(req.Bundle)); err != nil {
		return err
	}
	if err := validateBundleReferences(req.Bundle); err != nil {
		return err
	}
	return nil
}

func validateUUIDMembership(ctx context.Context, tx pgx.Tx, tenantID, table, column string, ids []string, viaStatement bool) error {
	ids = uniqueStrings(ids)
	if len(ids) == 0 {
		return nil
	}

	var query string
	if viaStatement {
		query = fmt.Sprintf(`
			SELECT COUNT(DISTINCT t.%s::text)
			FROM %s t
			JOIN statements s ON s.id = t.statement_id
			WHERE s.tenant_id = $1::uuid AND t.%s = ANY($2::uuid[])
		`, column, table, column)
	} else {
		query = fmt.Sprintf(`
			SELECT COUNT(DISTINCT %s::text)
			FROM %s
			WHERE tenant_id = $1::uuid AND %s = ANY($2::uuid[])
		`, column, table, column)
	}

	var count int
	if err := tx.QueryRow(ctx, query, tenantID, ids).Scan(&count); err != nil {
		return fmt.Errorf("briefs: validate %s: %w", table, err)
	}
	if count != len(ids) {
		return ErrBundleReferenceInvalid
	}
	return nil
}

func validatePropertyMembership(ctx context.Context, tx pgx.Tx, tenantID string, slugs []string) error {
	slugs = uniqueStrings(slugs)
	if len(slugs) == 0 {
		return nil
	}

	var count int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(DISTINCT slug)
		FROM properties
		WHERE slug = ANY($1::text[]) AND (tenant_id = $2::uuid OR tenant_id IS NULL)
	`, slugs, tenantID).Scan(&count); err != nil {
		return fmt.Errorf("briefs: validate properties: %w", err)
	}
	if count != len(slugs) {
		return ErrBundleReferenceInvalid
	}
	return nil
}

func validateBundleReferences(b *assembler.Bundle) error {
	entitySet := make(map[string]struct{}, len(b.Entities))
	for _, entity := range b.Entities {
		entitySet[entity.ID] = struct{}{}
	}
	if _, ok := entitySet[b.EntityID]; !ok {
		return ErrBundleReferenceInvalid
	}

	sourceSet := make(map[string]struct{}, len(b.Sources))
	for _, source := range b.Sources {
		sourceSet[source.ID] = struct{}{}
	}

	statementSet := make(map[string]struct{}, len(b.Statements))
	for _, stmt := range b.Statements {
		statementSet[stmt.ID] = struct{}{}
		if _, ok := entitySet[stmt.EntityID]; !ok {
			return ErrBundleReferenceInvalid
		}
		for _, sourceID := range stmt.SourceIDs {
			if _, ok := sourceSet[sourceID]; !ok {
				return ErrBundleReferenceInvalid
			}
		}
	}

	qualifierSet := make(map[string]struct{}, len(b.Qualifiers))
	for _, qualifier := range b.Qualifiers {
		qualifierSet[qualifier.ID] = struct{}{}
		if _, ok := statementSet[qualifier.StatementID]; !ok {
			return ErrBundleReferenceInvalid
		}
	}

	for _, stmt := range b.Statements {
		for _, qualifierID := range stmt.QualifierIDs {
			if _, ok := qualifierSet[qualifierID]; !ok {
				return ErrBundleReferenceInvalid
			}
		}
	}

	for _, relation := range b.Relations {
		if _, ok := entitySet[relation.SourceEntityID]; !ok {
			return ErrBundleReferenceInvalid
		}
		if _, ok := entitySet[relation.TargetEntityID]; !ok {
			return ErrBundleReferenceInvalid
		}
	}

	return nil
}

func collectEntityIDs(b *assembler.Bundle) []string {
	ids := make([]string, 0, len(b.Entities)+len(b.Statements)+len(b.Relations)*2)
	for _, entity := range b.Entities {
		ids = append(ids, entity.ID)
	}
	for _, stmt := range b.Statements {
		ids = append(ids, stmt.EntityID)
	}
	for _, relation := range b.Relations {
		ids = append(ids, relation.SourceEntityID, relation.TargetEntityID)
	}
	return ids
}

func collectStatementIDs(b *assembler.Bundle) []string {
	ids := make([]string, 0, len(b.Statements))
	for _, stmt := range b.Statements {
		ids = append(ids, stmt.ID)
	}
	return ids
}

func collectSourceIDs(b *assembler.Bundle) []string {
	ids := make([]string, 0, len(b.Sources))
	for _, source := range b.Sources {
		ids = append(ids, source.ID)
	}
	return ids
}

func collectQualifierIDs(b *assembler.Bundle) []string {
	ids := make([]string, 0, len(b.Qualifiers))
	for _, qualifier := range b.Qualifiers {
		ids = append(ids, qualifier.ID)
	}
	return ids
}

func collectRelationIDs(b *assembler.Bundle) []string {
	ids := make([]string, 0, len(b.Relations))
	for _, relation := range b.Relations {
		ids = append(ids, relation.ID)
	}
	return ids
}

func collectPropertySlugs(b *assembler.Bundle) []string {
	slugs := make([]string, 0, len(b.Statements)+len(b.Qualifiers))
	for _, stmt := range b.Statements {
		slugs = append(slugs, stmt.PropertySlug)
	}
	for _, qualifier := range b.Qualifiers {
		slugs = append(slugs, qualifier.PropertySlug)
	}
	return slugs
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// List returns briefs for tenantID, applying optional SourceKind and EntityID filters.
// Results are ordered by created_at DESC, limited to opts.Limit rows.
func (s Service) List(ctx context.Context, tenantID string, opts ListOptions) ([]Brief, error) {
	tx, err := s.tenantTx(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "rollback after commit: %v\n", err)
		}
	}()

	query := `
		SELECT id::text, source_kind, entity_id::text, payload
		FROM evidence_briefs
		WHERE tenant_id = $1::uuid
	`
	args := []any{tenantID}
	argIdx := 2

	if opts.SourceKind != nil {
		query += fmt.Sprintf(" AND source_kind = $%d", argIdx)
		args = append(args, string(*opts.SourceKind))
		argIdx++
	}
	if opts.EntityID != nil {
		query += fmt.Sprintf(" AND entity_id = $%d::uuid", argIdx)
		args = append(args, *opts.EntityID)
		argIdx++
	}
	if opts.CreatedAfter != nil {
		query += fmt.Sprintf(" AND created_at >= $%d::timestamptz", argIdx)
		args = append(args, *opts.CreatedAfter)
		argIdx++
	}
	if opts.CreatedBefore != nil {
		query += fmt.Sprintf(" AND created_at <= $%d::timestamptz", argIdx)
		args = append(args, *opts.CreatedBefore)
		argIdx++
	}

	query += fmt.Sprintf(" ORDER BY created_at DESC LIMIT $%d", argIdx)
	args = append(args, opts.Limit)

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("briefs: list query: %w", err)
	}
	defer rows.Close()

	var results []Brief
	for rows.Next() {
		var b Brief
		var entityID *string
		var rawPayload []byte
		if err := rows.Scan(&b.ID, &b.SourceKind, &entityID, &rawPayload); err != nil {
			return nil, fmt.Errorf("briefs: list scan: %w", err)
		}
		b.EntityID = entityID
		b.Payload = rawPayload
		results = append(results, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("briefs: list rows: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("briefs: list commit: %w", err)
	}
	return results, nil
}

// Get retrieves a single brief by ID under tenantID. Cross-tenant access returns an error
// because RLS filters the row out, resulting in pgx.ErrNoRows (wrapped).
func (s Service) Get(ctx context.Context, tenantID, id string) (Brief, error) {
	tx, err := s.tenantTx(ctx, tenantID)
	if err != nil {
		return Brief{}, err
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "rollback after commit: %v\n", err)
		}
	}()

	var b Brief
	var entityID *string
	var rawPayload []byte
	err = tx.QueryRow(ctx, `
		SELECT id::text, source_kind, entity_id::text, payload
		FROM evidence_briefs
		WHERE tenant_id = $1::uuid AND id = $2::uuid
	`, tenantID, id).Scan(&b.ID, &b.SourceKind, &entityID, &rawPayload)
	if err != nil {
		return Brief{}, fmt.Errorf("briefs: get: %w", err)
	}
	b.EntityID = entityID
	b.Payload = rawPayload

	if err := tx.Commit(ctx); err != nil {
		return Brief{}, fmt.Errorf("briefs: get commit: %w", err)
	}
	return b, nil
}
