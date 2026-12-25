package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

type dependencyGraphPayload struct {
	SchemaVersion string                 `json:"schema_version"`
	Edges         []model.DependencyEdge `json:"edges"`
}

// UpsertRepoDependencyGraphParams carries inputs for caching one graph revision.
type UpsertRepoDependencyGraphParams struct {
	RepoID    int64
	CommitSHA string
	Source    string
	Edges     []model.DependencyEdge
	ActorID   int64
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// UpsertRepoDependencyGraph stores the canonical dependency graph for a
// repository commit and records repo.dependency_graph_updated.
func (s *Store) UpsertRepoDependencyGraph(ctx context.Context, params UpsertRepoDependencyGraphParams) (model.DependencyGraph, error) {
	if params.RepoID <= 0 || strings.TrimSpace(params.CommitSHA) == "" {
		return model.DependencyGraph{}, model.NewError("invalid_request", "repository id and commit sha are required")
	}
	if params.Source != "local_checkin" && params.Source != "runner_engine" {
		return model.DependencyGraph{}, model.NewError("invalid_dependency_graph", "source must be local_checkin or runner_engine")
	}
	edges := make([]model.DependencyEdge, 0, len(params.Edges))
	for _, edge := range params.Edges {
		children := append([]string{}, edge.DependsOn...)
		sort.Strings(children)
		if children == nil {
			children = []string{}
		}
		edges = append(edges, model.DependencyEdge{Path: edge.Path, DependsOn: children})
	}
	sort.Slice(edges, func(i, j int) bool { return edges[i].Path < edges[j].Path })
	encoded, err := json.Marshal(dependencyGraphPayload{SchemaVersion: "1.0", Edges: edges})
	if err != nil {
		return model.DependencyGraph{}, fmt.Errorf("encode dependency graph: %w", err)
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	updatedAt := formatTimestamp(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.DependencyGraph{}, fmt.Errorf("begin dependency graph transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM repositories WHERE id = ?`, params.RepoID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DependencyGraph{}, model.ErrNotFound
		}
		return model.DependencyGraph{}, fmt.Errorf("check repository for dependency graph: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO repo_dependency_graph (repo_id, commit_sha, edges_json, source, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(repo_id, commit_sha) DO UPDATE SET
		   edges_json = excluded.edges_json,
		   source = excluded.source,
		   updated_at = excluded.updated_at`,
		params.RepoID, params.CommitSHA, string(encoded), params.Source, updatedAt,
	); err != nil {
		return model.DependencyGraph{}, fmt.Errorf("upsert dependency graph: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.dependency_graph_updated",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"commitSha": params.CommitSHA,
			"source":    params.Source,
			"edgeCount": len(edges),
		},
		CreatedAt: now,
	}); err != nil {
		return model.DependencyGraph{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DependencyGraph{}, fmt.Errorf("commit dependency graph: %w", err)
	}
	return model.DependencyGraph{
		RepoID:    params.RepoID,
		CommitSHA: params.CommitSHA,
		Source:    params.Source,
		Edges:     edges,
		UpdatedAt: updatedAt,
	}, nil
}

// GetLatestRepoDependencyGraph returns the most recently updated graph for a
// repository, deterministically breaking ties by commit sha.
func (s *Store) GetLatestRepoDependencyGraph(ctx context.Context, repoID int64) (model.DependencyGraph, error) {
	var commitSHA, edgesJSON, source, updatedAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT commit_sha, edges_json, source, updated_at FROM repo_dependency_graph
		 WHERE repo_id = ? ORDER BY updated_at DESC, commit_sha DESC LIMIT 1`, repoID,
	).Scan(&commitSHA, &edgesJSON, &source, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DependencyGraph{}, model.ErrDependencyGraphNotFound
		}
		return model.DependencyGraph{}, fmt.Errorf("load latest dependency graph: %w", err)
	}
	var payload dependencyGraphPayload
	if err := json.Unmarshal([]byte(edgesJSON), &payload); err != nil {
		return model.DependencyGraph{}, fmt.Errorf("decode dependency graph: %w", err)
	}
	edges := payload.Edges
	if edges == nil {
		edges = []model.DependencyEdge{}
	}
	return model.DependencyGraph{
		RepoID:    repoID,
		CommitSHA: commitSHA,
		Source:    source,
		Edges:     edges,
		UpdatedAt: updatedAt,
	}, nil
}
