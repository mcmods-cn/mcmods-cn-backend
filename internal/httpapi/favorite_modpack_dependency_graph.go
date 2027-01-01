package httpapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxFavoriteExportDependencyNodes = 1000
	maxFavoriteExportDependencyEdges = 4000
	maxFavoriteExportFileConcurrency = 8
	maxFavoriteExportGraphDuration   = 5 * time.Second
)

var errFavoriteExportDependencyLimit = errors.New("favorite export dependency graph exceeds its resource limit")

// Carry visited IDs and a frontier so each source expands only once. A bounded
// batch records the first overflow witness; sorting happens after completion.
// The lateral OFFSET barrier keeps source lookups parameterized rather than
// building an unrestricted relationship join before the batch limit.
const favoriteExportDependencyGraphSQL = `with recursive reachable(node_ids,frontier,edge_ids,over_limit) as (
	select seeds.node_ids,seeds.node_ids,array[]::bigint[],cardinality(seeds.node_ids)>=$4
	from (select array_agg(distinct route_id) node_ids from unnest($1::bigint[]) seed(route_id)) seeds
	union all
	select current.node_ids || discovered.node_ids,discovered.node_ids,
		current.edge_ids || batch.edge_ids,
		cardinality(current.node_ids)+cardinality(discovered.node_ids)>=$4
		or cardinality(current.edge_ids)+cardinality(batch.edge_ids)>=$5
	from reachable current
	cross join lateral (
		select coalesce(array_agg(candidate.relationship_id),array[]::bigint[]) edge_ids,
			coalesce(array_agg(candidate.target_route_id),array[]::bigint[]) target_route_ids
		from (
			select relationship.id relationship_id,dependent_route.id target_route_id
			from unnest(current.frontier) frontier(route_id)
			join public_routes source_route on source_route.id=frontier.route_id and source_route.entity_type='mod'
			join lateral (
				select id,related_mod_id,group_id from mod_relationships
				where mod_id=source_route.internal_id and relation_type='dependency' offset 0
			) relationship on true
			left join mods dependent on dependent.id=relationship.related_mod_id and dependent.review_status='approved'
			left join public_routes dependent_route on dependent_route.entity_type='mod' and dependent_route.internal_id=dependent.id
			left join mod_relationship_groups relation_group on relation_group.id=relationship.group_id
			where (relation_group.id is null or cardinality(relation_group.minecraft_versions)=0 or $2=any(relation_group.minecraft_versions))
			and ((coalesce(btrim(relation_group.mod_version),'')='' and not source_route.id=any($7::bigint[]))
 or (nullif(btrim(relation_group.mod_version),'')=($6::jsonb->>source_route.id::text)))
 and (relation_group.id is null or relation_group.loader='' or lower(relation_group.loader)=lower($3))
			limit greatest($5-cardinality(current.edge_ids),1)
		) candidate
	) batch
	cross join lateral (
		select coalesce(array_agg(distinct target_route_id),array[]::bigint[]) node_ids
		from unnest(batch.target_route_ids) candidate(target_route_id)
		where target_route_id is not null and not target_route_id=any(current.node_ids) and not target_route_id=any($7::bigint[])
	) discovered
	where not current.over_limit and cardinality(current.frontier)>0
), completed as materialized (
	select node_ids,edge_ids,over_limit from reachable
	where over_limit or cardinality(frontier)=0
), graph_nodes as (
	select route.id route_id,route.public_id,mod.primary_name,mod.environment,
		coalesce(nullif(btrim(mod.modrinth_project_id),''),btrim(external.external_project_id),'') modrinth_project_id,
 exists(select from mod_relationships r join mod_relationship_groups g on g.id=r.group_id
 where r.mod_id=mod.id and r.relation_type='dependency' and btrim(g.mod_version)<>'') versioned
	from completed
	cross join lateral unnest(completed.node_ids) bounded(route_id)
	join public_routes route on route.id=bounded.route_id and route.entity_type='mod'
	join mods mod on mod.id=route.internal_id
	left join project_external_sources external on external.project_route_id=route.id and external.source_type='modrinth'
	where not completed.over_limit
), graph_edges as (
	select source_route.id source_route_id,coalesce(dependent_route.id,0) target_route_id,coalesce(relation_group.mod_version,'') mod_version,
		relationship.display_order,relationship.id relationship_id
	from completed
	cross join lateral unnest(completed.edge_ids) bounded(relationship_id)
	join mod_relationships relationship on relationship.id=bounded.relationship_id
	join public_routes source_route on source_route.entity_type='mod' and source_route.internal_id=relationship.mod_id
	left join mod_relationship_groups relation_group on relation_group.id=relationship.group_id
    left join mods dependent on dependent.id=relationship.related_mod_id and dependent.review_status='approved'
    left join public_routes dependent_route on dependent_route.entity_type='mod' and dependent_route.internal_id=dependent.id
	where not completed.over_limit
)
select 0::smallint kind,route_id,public_id,primary_name,modrinth_project_id,
	0::bigint source_route_id,0::bigint target_route_id,0::integer display_order,0::bigint relationship_id,environment,''::text mod_version,versioned
from graph_nodes
union all
select 1::smallint,0::bigint,''::text,''::text,''::text,
	source_route_id,target_route_id,display_order,relationship_id,''::text,mod_version,false
from graph_edges
union all
select 2::smallint,0::bigint,''::text,''::text,''::text,0::bigint,0::bigint,0::integer,0::bigint,''::text,''::text,false
from completed where over_limit
order by 1,2,6,8,9`

type favoriteExportDependencyNode struct {
	Versioned         bool
	RouteID           int64
	PublicID          string
	Name              string
	ModrinthProjectID string
	Environment       string
}

type favoriteExportDependencyEdge struct {
	SourceRouteID  int64
	TargetRouteID  int64
	DisplayOrder   int
	RelationshipID int64
	ModVersion     string
}

type favoriteExportDependencyGraph struct {
	Nodes map[int64]favoriteExportDependencyNode
	Edges map[int64][]favoriteExportDependencyEdge
}

type dependencyBatch struct {
	selected map[int64]string
	visited  []int64
	edges    int
}

func (s *Server) loadFavoriteExportDependencyGraph(ctx context.Context, seedRouteIDs []int64, request favoriteModpackExportRequest, batch dependencyBatch) (favoriteExportDependencyGraph, error) {
	graph := favoriteExportDependencyGraph{
		Nodes: make(map[int64]favoriteExportDependencyNode),
		Edges: make(map[int64][]favoriteExportDependencyEdge),
	}
	if len(seedRouteIDs) == 0 {
		return graph, nil
	}
	if batch.visited == nil {
		batch.visited = []int64{}
	}
	nodeLimit := maxFavoriteExportDependencyNodes - len(batch.visited)
	if len(batch.visited) > 0 {
		nodeLimit += len(seedRouteIDs)
	}
	queryContext, cancel := context.WithTimeout(ctx, maxFavoriteExportGraphDuration)
	defer cancel()
	rows, err := s.db.Query(queryContext, favoriteExportDependencyGraphSQL, seedRouteIDs, request.MinecraftVersion, request.Loader,
		nodeLimit+1, maxFavoriteExportDependencyEdges-batch.edges+1, batch.selected, batch.visited)
	if err != nil {
		return graph, fmt.Errorf("query favorite export dependency graph: %w", err)
	}
	defer rows.Close()
	nodeCount, edgeCount := 0, 0
	for rows.Next() {
		var kind int16
		var node favoriteExportDependencyNode
		var edge favoriteExportDependencyEdge
		if err = rows.Scan(&kind, &node.RouteID, &node.PublicID, &node.Name, &node.ModrinthProjectID,
			&edge.SourceRouteID, &edge.TargetRouteID, &edge.DisplayOrder, &edge.RelationshipID, &node.Environment, &edge.ModVersion, &node.Versioned); err != nil {
			return graph, fmt.Errorf("scan favorite export dependency graph: %w", err)
		}
		switch kind {
		case 0:
			nodeCount++
			if nodeCount > maxFavoriteExportDependencyNodes {
				return graph, fmt.Errorf("%w: more than %d nodes", errFavoriteExportDependencyLimit, maxFavoriteExportDependencyNodes)
			}
			if slices.Contains(s.cfg.LinkOnlyProjectIDs, node.PublicID) {
				node.ModrinthProjectID = ""
			}
			graph.Nodes[node.RouteID] = node
		case 1:
			edgeCount++
			if edgeCount > maxFavoriteExportDependencyEdges {
				return graph, fmt.Errorf("%w: more than %d edges", errFavoriteExportDependencyLimit, maxFavoriteExportDependencyEdges)
			}
			graph.Edges[edge.SourceRouteID] = append(graph.Edges[edge.SourceRouteID], edge)
		case 2:
			return graph, errFavoriteExportDependencyLimit
		default:
			return graph, errors.New("favorite export dependency graph returned an unknown row kind")
		}
	}
	if err = rows.Err(); err != nil {
		return graph, fmt.Errorf("iterate favorite export dependency graph: %w", err)
	}
	for _, seedRouteID := range seedRouteIDs {
		if _, exists := graph.Nodes[seedRouteID]; !exists {
			return graph, errors.New("favorite export dependency seed disappeared during preflight")
		}
	}

	return graph, nil
}

type favoriteExportFileCandidate struct {
	ItemIndex   int
	RouteID     int64
	ProjectID   string
	Environment string
}

type favoriteExportFileResolution struct {
	File   providerProjectFile
	Reason string
	Detail string
}

type favoriteExportFileResolver func(context.Context, favoriteExportFileCandidate) favoriteExportFileResolution

func resolveFavoriteExportFileCandidates(ctx context.Context, candidates []favoriteExportFileCandidate, resolver favoriteExportFileResolver) ([]favoriteExportFileResolution, error) {
	results := make([]favoriteExportFileResolution, len(candidates))
	if len(candidates) == 0 {
		return results, nil
	}
	workerCount := min(len(candidates), maxFavoriteExportFileConcurrency)
	jobs := make(chan int)
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				results[index] = resolver(ctx, candidates[index])
			}
		}()
	}
	feedComplete := true
sendJobs:
	for index := range candidates {
		select {
		case jobs <- index:
		case <-ctx.Done():
			feedComplete = false
			break sendJobs
		}
	}
	close(jobs)
	workers.Wait()
	if !feedComplete || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return results, nil
}

func (s *Server) appendFavoriteExportDependencies(ctx context.Context, items []favoriteModpackExportItem, request favoriteModpackExportRequest, cfg modImportConfig) ([]favoriteModpackExportItem, error) {
	knownRoutes := make(map[int64]int)
	seedRouteIDs := make([]int64, 0)
	for index := range items {
		if items[index].SourceProjectRouteID == nil || items[index].ResultType != "exported" {
			continue
		}
		routeID := *items[index].SourceProjectRouteID
		if _, exists := knownRoutes[routeID]; exists {
			continue
		}
		knownRoutes[routeID] = index
		seedRouteIDs = append(seedRouteIDs, routeID)
	}
	ctx, cancel := context.WithTimeout(ctx, maxFavoriteExportGraphDuration)
	defer cancel()
	graph := favoriteExportDependencyGraph{Nodes: map[int64]favoriteExportDependencyNode{}, Edges: map[int64][]favoriteExportDependencyEdge{}}
	resolved := make(map[int64]favoriteExportFileResolution)
	batch := dependencyBatch{selected: map[int64]string{}}
	frontier := seedRouteIDs
	for id, i := range knownRoutes {
		batch.selected[id] = strings.TrimSpace(items[i].SelectedVersionName)
	}
	// Neutral chains can be expanded in the same recursive statement. Only
	// re-open a node with release-specific edges after selecting its file.
	for len(frontier) > 0 {
		part, err := s.loadFavoriteExportDependencyGraph(ctx, frontier, request, batch)
		if err != nil {
			return items, err
		}
		for id, edges := range part.Edges {
			batch.edges += len(edges)
			graph.Edges[id] = append(graph.Edges[id], edges...)
		}
		candidates := make([]favoriteExportFileCandidate, 0, len(part.Nodes))
		for route, node := range part.Nodes {
			if _, seen := graph.Nodes[route]; seen {
				continue
			}
			graph.Nodes[route] = node
			batch.visited = append(batch.visited, route)
			if _, seed := knownRoutes[route]; !seed {
				candidates = append(candidates, favoriteExportFileCandidate{RouteID: route, ProjectID: node.ModrinthProjectID})
			}
		}
		if batch.edges > maxFavoriteExportDependencyEdges || len(graph.Nodes) > maxFavoriteExportDependencyNodes {
			return items, errFavoriteExportDependencyLimit
		}
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].RouteID < candidates[j].RouteID })
		results, err := resolveFavoriteExportFileCandidates(ctx, candidates, func(ctx context.Context, c favoriteExportFileCandidate) favoriteExportFileResolution {
			if c.ProjectID == "" {
				return favoriteExportFileResolution{Reason: exportReasonNoModrinthSource}
			}
			file, reason, detail := s.resolveFavoriteModrinthProjectFile(ctx, c.ProjectID, request.MinecraftVersion, request.Loader, cfg)
			return favoriteExportFileResolution{File: file, Reason: reason, Detail: detail}
		})
		if err != nil {
			return items, err
		}
		frontier = nil
		batch.selected = map[int64]string{}
		for i, c := range candidates {
			resolved[c.RouteID] = results[i]
			if version := strings.TrimSpace(results[i].File.VersionName); version != "" && results[i].Reason == "" && graph.Nodes[c.RouteID].Versioned {
				frontier = append(frontier, c.RouteID)
				batch.selected[c.RouteID] = version
			}
		}
	}
	for _, edges := range graph.Edges {
		sort.SliceStable(edges, func(i, j int) bool {
			if edges[i].DisplayOrder != edges[j].DisplayOrder {
				return edges[i].DisplayOrder < edges[j].DisplayOrder
			}
			return edges[i].RelationshipID < edges[j].RelationshipID
		})
	}
	return assembleFavoriteDependencies(items, request, graph, knownRoutes, seedRouteIDs, resolved)
}

type favoriteDependencySource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (item *favoriteModpackExportItem) labelDependencies() {
	counts := map[string]int{}
	for _, source := range item.DependencySources {
		counts[source.Name]++
	}
	for _, source := range item.DependencySources {
		label := source.Name
		if counts[label] > 1 {
			label += " (" + source.ID + ")"
		}
		item.DependencyOf = append(item.DependencyOf, label)
	}
}

func assembleFavoriteDependencies(items []favoriteModpackExportItem, request favoriteModpackExportRequest, graph favoriteExportDependencyGraph, known map[int64]int, frontier []int64, resolved map[int64]favoriteExportFileResolution) ([]favoriteModpackExportItem, error) {
	for len(frontier) > 0 {
		route := frontier[0]
		frontier = frontier[1:]
		source := items[known[route]]
		parent := favoriteDependencySource{ID: graph.Nodes[route].PublicID, Name: source.SourceProjectName}
		seen := map[int64]bool{}
		for _, edge := range graph.Edges[route] {
			if version := strings.TrimSpace(edge.ModVersion); version != "" && version != strings.TrimSpace(source.SelectedVersionName) {
				continue
			}
			target := edge.TargetRouteID
			if seen[target] {
				continue
			}
			seen[target] = true
			if target == 0 {
				// Neither existence, name, nor ID of a private dependency is disclosed.
				items = append(items, favoriteModpackExportItem{SourceProjectType: "mod", ResultType: "failed", ReasonCode: exportReasonRequiredDependencyUnresolved, DependencySources: []favoriteDependencySource{parent}})
				continue
			}
			index, exists := known[target]
			if !exists {
				node, ok := graph.Nodes[target]
				resolution, found := resolved[target]
				if !ok || !found {
					return items, errors.New("incomplete dependency graph")
				}
				item := favoriteModpackExportItem{SourceProjectRouteID: int64Pointer(target), SourceProjectID: node.PublicID, SourceProjectType: "mod", SourceProjectName: node.Name}
				if resolution.Reason != "" {
					item.ResultType, item.ReasonCode, item.ReasonDetail = "failed", exportReasonRequiredDependencyUnresolved, firstNonEmpty(resolution.Detail, resolution.Reason)
				} else {
					populateFavoriteExportFile(&item, resolution.File, request, node.Environment)
					item.ResultType = "auto_dependency"
					frontier = append(frontier, target)
				}
				index = len(items)
				known[target] = index
				items = append(items, item)
			}
			items[index].DependencySources = append(items[index].DependencySources, parent)
		}
	}
	for i := range items {
		items[i].labelDependencies()
	}
	return items, nil
}

func favoriteExportHasRequiredDependencyFailure(items []favoriteModpackExportItem) bool {
	for _, item := range items {
		if item.ReasonCode == exportReasonRequiredDependencyUnresolved {
			return true
		}
	}
	return false
}
