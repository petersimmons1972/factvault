// Package api exposes the HTTP endpoints for factvault service operations.
package api

import (
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/petersimmons1972/factvault/internal/assembler"
	"github.com/petersimmons1972/factvault/internal/auth"
	"github.com/petersimmons1972/factvault/internal/briefs"
	"github.com/petersimmons1972/factvault/internal/config"
	"github.com/petersimmons1972/factvault/internal/embed"
	"github.com/petersimmons1972/factvault/internal/retrieval"
	"github.com/petersimmons1972/factvault/internal/store"
	pgstore "github.com/petersimmons1972/factvault/internal/store/postgres"
)

// Server hosts HTTP handlers for retrieval, briefs, and liveness endpoints.
type Server struct {
	Service  retrieval.Service
	Verifier auth.Verifier
}

// HealthResponse is the JSON payload for /healthz.
type HealthResponse struct {
	Status string `json:"status"`
}

// ReadyResponse is the JSON payload for /readyz.
type ReadyResponse struct {
	Ready  bool     `json:"ready"`
	Errors []string `json:"errors,omitempty"`
}

// Problem follows RFC 7807-compatible error response structure.
type Problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
}

const defaultMaxBriefLimit = 1000

// maxRequestBodyBytes caps request bodies at 1 MiB to prevent heap-exhaustion DoS.
const maxRequestBodyBytes = 1 << 20

// New constructs a Server with retrieval service and verifier dependencies.
// embedderURL is the base URL for the embedder service (e.g. FACTVAULT_EMBEDDER_URL).
// If empty, the cosine seed-search path is disabled and all queries fall back to ILIKE.
func New(pool *pgxpool.Pool, publicKey *rsa.PublicKey, embedderURL string) *Server {
	var embedder retrieval.Embedder
	if embedderURL != "" {
		embedder = embed.NewClient(embedderURL, nil)
	}
	var vs store.VectorStore
	if pool != nil {
		vs = pgstore.New(pool)
	}
	return &Server{
		Service:  retrieval.NewService(pool, embedder, vs),
		Verifier: auth.Verifier{PublicKey: publicKey},
	}
}

// Router wires API routes and middleware.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, HealthResponse{Status: "ok"})
	})
	r.Get("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		ready := s.Service.Pool != nil
		resp := ReadyResponse{Ready: ready}
		status := http.StatusOK
		if !ready {
			resp.Errors = []string{"database pool is not configured"}
			status = http.StatusServiceUnavailable // X7: 503 when not ready
		}
		writeJSON(w, status, resp)
	})
	r.Group(func(r chi.Router) {
		r.Use(s.jwtMiddleware)
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				req.Body = http.MaxBytesReader(w, req.Body, maxRequestBodyBytes)
				next.ServeHTTP(w, req)
			})
		})
		r.Get("/entities/{id}/dossier", s.getDossier)
		r.Post("/briefs/generate", s.postBriefGenerate)
		r.Get("/briefs", s.getBriefs)
		r.Get("/briefs/{id}", s.getBrief)
		r.Post("/stories", s.postStory)
		r.Post("/facts/query", s.postFactsQuery)
	})
	return r
}

func (s *Server) getDossier(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	resp, err := s.Service.Dossier(r.Context(), claims.TenantID, chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) postStory(w http.ResponseWriter, r *http.Request) {
	var req retrieval.StoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid request body", err.Error())
		return
	}
	claims := ClaimsFromContext(r.Context())
	resp, err := s.Service.Story(r.Context(), claims.TenantID, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) postFactsQuery(w http.ResponseWriter, r *http.Request) {
	var req retrieval.FactsQueryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid request body", err.Error())
		return
	}
	claims := ClaimsFromContext(r.Context())
	resp, err := s.Service.FactsQuery(r.Context(), claims.TenantID, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) postBriefGenerate(w http.ResponseWriter, r *http.Request) {
	type generateBriefAPIRequest struct {
		SourceKind briefs.SourceKind `json:"source_kind"`
		EntityID   *string           `json:"entity_id,omitempty"`
		Query      *string           `json:"query,omitempty"`
	}

	var req generateBriefAPIRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid request body", err.Error())
		return
	}
	claims := ClaimsFromContext(r.Context())
	if req.SourceKind != briefs.SourceKindDossier && req.SourceKind != briefs.SourceKindStory {
		writeProblem(w, http.StatusBadRequest, "invalid request body", "source_kind must be dossier or story")
		return
	}

	var bundle *assembler.Bundle
	switch req.SourceKind {
	case briefs.SourceKindDossier:
		if req.EntityID == nil || strings.TrimSpace(*req.EntityID) == "" {
			writeProblem(w, http.StatusBadRequest, "invalid request body", "entity_id is required for dossier briefs")
			return
		}
		if req.Query != nil && strings.TrimSpace(*req.Query) != "" {
			writeProblem(w, http.StatusBadRequest, "invalid request body", "query is not allowed for dossier briefs")
			return
		}

		// A-10: validate that entity_id, if provided, belongs to the calling tenant.
		var exists bool
		err := s.Service.Pool.QueryRow(r.Context(),
			"SELECT EXISTS(SELECT 1 FROM entities WHERE id=$1::uuid AND tenant_id=$2::uuid)",
			*req.EntityID, claims.TenantID,
		).Scan(&exists)
		if err != nil {
			writeError(w, err)
			return
		}
		if !exists {
			writeProblem(w, http.StatusForbidden, "entity_id does not belong to tenant", "")
			return
		}
		resp, err := s.Service.Dossier(r.Context(), claims.TenantID, *req.EntityID)
		if err != nil {
			writeError(w, err)
			return
		}
		bundle = resp.Bundle
	case briefs.SourceKindStory:
		if req.Query == nil || strings.TrimSpace(*req.Query) == "" {
			writeProblem(w, http.StatusBadRequest, "invalid request body", "query is required for story briefs")
			return
		}
		if req.EntityID != nil && strings.TrimSpace(*req.EntityID) != "" {
			writeProblem(w, http.StatusBadRequest, "invalid request body", "entity_id is not allowed for story briefs")
			return
		}
		resp, err := s.Service.Story(r.Context(), claims.TenantID, retrieval.StoryRequest{Query: *req.Query})
		if err != nil {
			writeError(w, err)
			return
		}
		bundle = resp.Bundle
	}

	serviceReq := briefs.GenerateRequest{
		SourceKind: req.SourceKind,
		EntityID:   req.EntityID,
		Query:      req.Query,
		Bundle:     bundle,
	}
	rec, err := (briefs.Service{Pool: s.Service.Pool}).GenerateAndStore(r.Context(), claims.TenantID, serviceReq)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) getBriefs(w http.ResponseWriter, r *http.Request) {
	opts := briefs.ListOptions{Limit: 100}
	if q := r.URL.Query().Get("limit"); q != "" {
		if parsed, err := strconv.Atoi(q); err == nil {
			opts.Limit = min(parsed, maxBriefLimit())
		}
	}
	if sourceKind := r.URL.Query().Get("source_kind"); sourceKind != "" {
		s := briefs.SourceKind(sourceKind)
		opts.SourceKind = &s
	}
	if entityID := r.URL.Query().Get("entity_id"); entityID != "" {
		opts.EntityID = &entityID
	}
	if createdAfter := r.URL.Query().Get("created_after"); createdAfter != "" {
		if parsed, err := time.Parse(time.RFC3339, createdAfter); err == nil {
			opts.CreatedAfter = &parsed
		}
	}
	if createdBefore := r.URL.Query().Get("created_before"); createdBefore != "" {
		if parsed, err := time.Parse(time.RFC3339, createdBefore); err == nil {
			opts.CreatedBefore = &parsed
		}
	}
	claims := ClaimsFromContext(r.Context())
	records, err := (briefs.Service{Pool: s.Service.Pool}).List(r.Context(), claims.TenantID, opts)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, records)
}

func maxBriefLimit() int {
	limit, err := config.ResolveInt(nil, "FACTVAULT_MAX_BRIEFS_LIMIT", defaultMaxBriefLimit, false)
	if err != nil || limit <= 0 {
		return defaultMaxBriefLimit
	}
	return limit
}

func (s *Server) getBrief(w http.ResponseWriter, r *http.Request) {
	claims := ClaimsFromContext(r.Context())
	rec, err := (briefs.Service{Pool: s.Service.Pool}).Get(r.Context(), claims.TenantID, chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// writeError maps known errors to 4xx responses and unknown errors to a 500
// with a correlation ID. Internal error detail is never sent to the client (X8):
//   - 4xx: static detail string; no err.Error() in the response body
//   - 5xx: generate a correlation ref, log the full error to stderr, send only the ref
func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, assembler.ErrEntityNotFound), errors.Is(err, pgx.ErrNoRows):
		writeProblem(w, http.StatusNotFound, "not found", "")
	case errors.Is(err, assembler.ErrInvalidDepth), errors.Is(err, assembler.ErrInvalidEntityCount):
		writeProblem(w, http.StatusBadRequest, "bad request", err.Error())
	case errors.Is(err, briefs.ErrInvalidGenerateRequest), errors.Is(err, briefs.ErrBundleTenantMismatch), errors.Is(err, briefs.ErrBundleReferenceInvalid):
		writeProblem(w, http.StatusBadRequest, "bad request", err.Error())
	default:
		corrID := uuid.NewString()
		fmt.Fprintf(os.Stderr, "error [%s]: %v\n", corrID, err)
		writeProblem(w, http.StatusInternalServerError, "internal server error", "ref: "+corrID)
	}
}

func writeProblem(w http.ResponseWriter, status int, title, detail string) {
	writeJSONStatus(w, status, Problem{Type: "about:blank", Title: title, Status: status, Detail: detail})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	writeJSONStatus(w, status, value)
}

func writeJSONStatus(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		// Client disconnected before we could finish writing; nothing to do.
		_ = err
	}
}
