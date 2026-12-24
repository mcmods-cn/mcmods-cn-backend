package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/activity"
)

const currentContentSchemaVersion = 1

const (
	maximumStoredContentChangeItems      = 128
	maximumStoredContentChangeDepth      = 64
	maximumStoredContentChangePathBytes  = 512
	maximumStoredContentChangeValueBytes = 512
)

const contentChangeBatchInsertSQL = `insert into content_change_items(revision_id,path,operation,before_value,after_value)
	select $1,batch.path,batch.operation,batch.before_value::jsonb,batch.after_value::jsonb
	from unnest($2::text[],$3::text[],$4::text[],$5::text[]) batch(path,operation,before_value,after_value)`

var errReviewInProgress = errors.New("this project already has a pending review")
var errProjectRevisionBaseChanged = errors.New("published project revision changed; reload the editor")

type createContentRevisionParams struct {
	EntityType    string
	EntityID      int64
	AggregateType string
	AggregateKey  string
	BaseRevision  *int64
	Snapshot      []byte
	Reason        string
	ActorID       int64
	Source        string
	Status        string
	Metadata      map[string]any
	Request       *http.Request
}

type createdContentRevision struct {
	RevisionID            int64
	RevisionPublicID      string
	RevisionNo            int64
	ChangeRequestID       int64
	ChangeRequestPublicID string
	SnapshotHash          string
}

type contentChange struct {
	Path      string
	Operation string
	Before    any
	After     any
}

func createContentRevisionTx(ctx context.Context, tx pgx.Tx, params createContentRevisionParams) (createdContentRevision, error) {
	if err := lockContentRevisionTx(ctx, tx, &params); err != nil {
		return createdContentRevision{}, err
	}
	return insertLockedContentRevisionTx(ctx, tx, params)
}

func lockContentRevisionTx(ctx context.Context, tx pgx.Tx, params *createContentRevisionParams) error {
	params.AggregateType = strings.TrimSpace(params.AggregateType)
	params.AggregateKey = strings.TrimSpace(params.AggregateKey)
	params.EntityType = strings.TrimSpace(params.EntityType)
	if params.AggregateType == "" || params.AggregateKey == "" || len(params.Snapshot) == 0 {
		return fmt.Errorf("invalid content revision")
	}
	if (params.EntityID > 0) != (params.EntityType != "") {
		return fmt.Errorf("content revision entity type and id must be provided together")
	}
	if params.Source == "" {
		params.Source = "user"
	}
	if params.Status == "" {
		params.Status = "pending"
	}

	// Project creation and scheduled maintenance already own the project's row
	// before they allocate a revision. Manual edits follow the same lock order.
	switch params.AggregateType {
	case "mod", modpackAggregate, simpleProjectAggregate:
		target, err := lockProjectRevisionTargetTx(ctx, tx, params.AggregateType, params.EntityID)
		if err != nil {
			return fmt.Errorf("load project revision base: %w", err)
		}
		if target.publicID != params.AggregateKey || target.projectType != params.EntityType ||
			!sameRevision(params.BaseRevision, target.publishedRevisionID) {
			return errProjectRevisionBaseChanged
		}
	}

	if err := lockContentAggregateTx(ctx, tx, params.AggregateType, params.AggregateKey); err != nil {
		return fmt.Errorf("lock content aggregate: %w", err)
	}
	// The handler's initial read is only an early error check. Recheck the
	// published pointer after acquiring the aggregate lock, before writing any
	// revision, audit event or publication. This also protects automatic approval.
	if err := checkContentRevisionBaseTx(ctx, tx, *params); err != nil {
		return err
	}
	return nil
}

func insertLockedContentRevisionTx(ctx context.Context, tx pgx.Tx, params createContentRevisionParams) (createdContentRevision, error) {
	var result createdContentRevision
	var pending bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from change_requests
		where aggregate_type=$1 and aggregate_key=$2 and status='pending')`,
		params.AggregateType, params.AggregateKey).Scan(&pending); err != nil {
		return result, fmt.Errorf("inspect pending review: %w", err)
	}
	// Observed compatibility changes advance the live baseline while the
	// manual draft stays pending. Its approval must pass the new base check.
	compatibility := params.Status == "approved" && params.Source == "auto_update" && params.Metadata["automation"] == "project_compatibility" && (params.AggregateType == "mod" || params.AggregateType == simpleProjectAggregate)
	if pending && !compatibility {
		return result, errReviewInProgress
	}
	if err := tx.QueryRow(ctx,
		`select coalesce(max(revision_no),0)+1 from content_revisions where aggregate_type=$1 and aggregate_key=$2`,
		params.AggregateType, params.AggregateKey,
	).Scan(&result.RevisionNo); err != nil {
		return result, fmt.Errorf("allocate revision number: %w", err)
	}

	actorSnapshot, err := actorSnapshotTx(ctx, tx, params.ActorID)
	if err != nil {
		return result, err
	}
	hash := sha256.Sum256(params.Snapshot)
	result.SnapshotHash = hex.EncodeToString(hash[:])
	if err = tx.QueryRow(ctx, `
		insert into content_revisions(
			entity_type,entity_id,aggregate_type,aggregate_key,revision_no,base_revision_id,schema_version,snapshot,snapshot_hash,
			created_by,created_by_snapshot,source
		) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) returning id,public_id`,
		nullableEntityType(params.EntityType), nullableEntityID(params.EntityID), params.AggregateType, params.AggregateKey, result.RevisionNo, params.BaseRevision,
		currentContentSchemaVersion, params.Snapshot, result.SnapshotHash, nullableActorID(params.ActorID), actorSnapshot, params.Source,
	).Scan(&result.RevisionID, &result.RevisionPublicID); err != nil {
		return result, fmt.Errorf("insert content revision: %w", err)
	}

	metadata, err := json.Marshal(nonNilJSONObject(params.Metadata))
	if err != nil {
		return result, fmt.Errorf("encode change request metadata: %w", err)
	}
	resolvedAt := any(nil)
	if params.Status != "pending" {
		resolvedAt = time.Now().UTC()
	}
	if err = tx.QueryRow(ctx, `
		insert into change_requests(
			entity_type,entity_id,aggregate_type,aggregate_key,base_revision_id,proposed_revision_id,status,reason,
			submitted_by,submitted_by_snapshot,metadata,resolved_at
		) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) returning id,public_id`,
		nullableEntityType(params.EntityType), nullableEntityID(params.EntityID), params.AggregateType, params.AggregateKey, params.BaseRevision, result.RevisionID, params.Status,
		params.Reason, nullableActorID(params.ActorID), actorSnapshot, metadata, resolvedAt,
	).Scan(&result.ChangeRequestID, &result.ChangeRequestPublicID); err != nil {
		return result, fmt.Errorf("insert change request: %w", err)
	}

	ip, userAgent, traceID := auditRequestValues(params.Request)
	if _, err = tx.Exec(ctx, `
		insert into review_events(change_request_id,event_type,actor_id,actor_snapshot,ip,user_agent,metadata)
		values($1,'submitted',$2,$3,$4,$5,$6)`,
		result.ChangeRequestID, nullableActorID(params.ActorID), actorSnapshot, ip, userAgent, metadata,
	); err != nil {
		return result, fmt.Errorf("insert submit review event: %w", err)
	}

	if err = storeContentChangesTx(ctx, tx, result.RevisionID, params.BaseRevision, params.Snapshot); err != nil {
		return result, err
	}
	if err = appendAuditEventTx(ctx, tx, auditEventParams{
		EntityType:    params.EntityType,
		EntityID:      params.EntityID,
		AggregateType: params.AggregateType,
		AggregateKey:  params.AggregateKey,
		ActorID:       params.ActorID,
		ActorSnapshot: actorSnapshot,
		Action:        "content.revision.submitted",
		AfterHash:     result.SnapshotHash,
		TraceID:       traceID,
		IP:            ip,
		UserAgent:     userAgent,
		Metadata:      params.Metadata,
	}); err != nil {
		return result, err
	}
	if params.Request != nil && params.EntityID > 0 {
		actionID := activity.ActionEdit
		if params.BaseRevision == nil {
			actionID = activity.ActionCreate
		}
		annotateActivityID(params.Request, actionID, activityObjectTypeForEntityType(params.EntityType), params.EntityType, params.EntityID, 0)
	}
	return result, nil
}

func lockContentAggregateTx(ctx context.Context, tx pgx.Tx, aggregateType, aggregateKey string) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext($1))`, aggregateType+":"+aggregateKey)
	return err
}

func checkContentRevisionBaseTx(ctx context.Context, tx pgx.Tx, params createContentRevisionParams) error {
	var published *int64
	var err error
	switch {
	case modContentAggregate(params.AggregateType):
		var snapshot modContentSnapshot
		if err = json.Unmarshal(params.Snapshot, &snapshot); err != nil {
			return errCatalogEditorInvalid
		}
		if modContentSnapshotAggregateKey(snapshot) != params.AggregateKey {
			return errCatalogEditorConflict
		}
		if err = tx.QueryRow(ctx, `select id from mods where project_code=$1`, snapshot.ModPublicID).Scan(&snapshot.ModID); err != nil {
			return fmt.Errorf("resolve content owner: %w", err)
		}
		published, err = publishedModContentRevisionTx(ctx, tx, snapshot)
	case params.AggregateType == projectChangelogAggregate:
		err = tx.QueryRow(ctx, `select published_revision_id from project_changelogs
			where public_id=$1 and status='active' for update`, params.AggregateKey).Scan(&published)
	default:
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errCatalogEditorNotFound
	}
	if err != nil {
		return fmt.Errorf("read locked content baseline: %w", err)
	}
	if !sameRevision(params.BaseRevision, published) {
		return errCatalogEditorConflict
	}
	return nil
}

func withdrawPendingContentRequestsTx(ctx context.Context, tx pgx.Tx, aggregateType, aggregateKey string, actorID int64, request *http.Request) error {
	rows, err := tx.Query(ctx, `
		update change_requests set status='withdrawn',resolved_at=now()
		where aggregate_type=$1 and aggregate_key=$2 and status='pending'
		returning id`, aggregateType, aggregateKey)
	if err != nil {
		return fmt.Errorf("withdraw pending content requests: %w", err)
	}
	defer rows.Close()
	requestIDs := make([]int64, 0)
	for rows.Next() {
		var requestID int64
		if err = rows.Scan(&requestID); err != nil {
			return fmt.Errorf("scan withdrawn content request: %w", err)
		}
		requestIDs = append(requestIDs, requestID)
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate withdrawn content requests: %w", err)
	}
	if len(requestIDs) == 0 {
		return nil
	}
	actorSnapshot, err := actorSnapshotTx(ctx, tx, actorID)
	if err != nil {
		return err
	}
	ip, userAgent, _ := auditRequestValues(request)
	for _, requestID := range requestIDs {
		if aggregateType == modContentAggregateResource {
			var snap modContentSnapshot
			var raw []byte
			if err = tx.QueryRow(ctx, `select r.snapshot from change_requests c join content_revisions r on r.id=c.proposed_revision_id where c.id=$1`, requestID).Scan(&raw); err != nil {
				return err
			}
			if err = json.Unmarshal(raw, &snap); err != nil {
				return err
			}
			if err = tx.QueryRow(ctx, `select id from mods where project_code=$1`, snap.ModPublicID).Scan(&snap.ModID); err != nil {
				return err
			}
			if err = lockModContentScope(ctx, tx, snap); err != nil {
				return err
			}
			if err = rejectPendingModContentCreateTx(ctx, tx, snap); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(ctx, `
			insert into review_events(change_request_id,event_type,actor_id,actor_snapshot,note,ip,user_agent)
			values($1,'withdrawn',$2,$3,'Superseded by a newer initial submission',$4,$5)`,
			requestID, nullableActorID(actorID), actorSnapshot, ip, userAgent); err != nil {
			return fmt.Errorf("record withdrawn content request: %w", err)
		}
		if err = createReviewCompletionNotificationsTx(ctx, tx, requestID, "withdrawn"); err != nil {
			return fmt.Errorf("notify withdrawn review subscribers: %w", err)
		}
	}
	return nil
}

type auditEventParams struct {
	EntityType    string
	EntityID      int64
	AggregateType string
	AggregateKey  string
	ActorID       int64
	ActorSnapshot string
	Action        string
	BeforeHash    string
	AfterHash     string
	TraceID       string
	IP            string
	UserAgent     string
	Metadata      map[string]any
}

func appendAuditEventTx(ctx context.Context, tx pgx.Tx, params auditEventParams) error {
	metadata, err := json.Marshal(nonNilJSONObject(params.Metadata))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		insert into audit_events(
			entity_type,entity_id,aggregate_type,aggregate_key,actor_id,actor_snapshot,action,before_hash,after_hash,
			trace_id,ip,user_agent,metadata
		) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		nullableEntityType(params.EntityType), nullableEntityID(params.EntityID), params.AggregateType, params.AggregateKey, nullableActorID(params.ActorID), params.ActorSnapshot,
		params.Action, params.BeforeHash, params.AfterHash, params.TraceID, params.IP, params.UserAgent, metadata,
	)
	return err
}

func storeContentChangesTx(ctx context.Context, tx pgx.Tx, revisionID int64, baseRevisionID *int64, snapshot []byte) error {
	var before any
	if baseRevisionID != nil {
		var raw []byte
		if err := tx.QueryRow(ctx, `select snapshot from content_revisions where id=$1`, *baseRevisionID).Scan(&raw); err != nil {
			return fmt.Errorf("read base revision: %w", err)
		}
		if err := json.Unmarshal(raw, &before); err != nil {
			return fmt.Errorf("decode base revision: %w", err)
		}
	}
	var after any
	if err := json.Unmarshal(snapshot, &after); err != nil {
		return fmt.Errorf("decode proposed revision: %w", err)
	}
	changes := boundedContentChanges(before, after)
	if len(changes) == 0 {
		return nil
	}
	paths := make([]string, len(changes))
	operations := make([]string, len(changes))
	beforeValues := make([]*string, len(changes))
	afterValues := make([]*string, len(changes))
	for index, change := range changes {
		beforeJSON, err := encodeStoredContentChangeValue(change.Before)
		if err != nil {
			return err
		}
		afterJSON, err := encodeStoredContentChangeValue(change.After)
		if err != nil {
			return err
		}
		paths[index] = change.Path
		operations[index] = change.Operation
		beforeValues[index] = beforeJSON
		afterValues[index] = afterJSON
	}
	if _, err := tx.Exec(ctx, contentChangeBatchInsertSQL, revisionID, paths, operations, beforeValues, afterValues); err != nil {
		return fmt.Errorf("insert content change items: %w", err)
	}
	return nil
}

func boundedContentChanges(before, after any) []contentChange {
	changes := make([]contentChange, 0, min(maximumStoredContentChangeItems, 32))
	truncated := false
	walkStoredContentChanges("", before, after, 0, &changes, &truncated)
	if truncated {
		changes = append(changes, contentChange{Path: "/", Operation: "replace", Before: before, After: after})
	}
	return changes
}

func walkStoredContentChanges(path string, before, after any, depth int, changes *[]contentChange, truncated *bool) {
	if storedContentValuesEqual(before, after) || (depth >= maximumStoredContentChangeDepth && reflect.DeepEqual(before, after)) {
		return
	}
	if len(*changes) >= maximumStoredContentChangeItems-1 {
		*truncated = true
		return
	}
	beforeMap, beforeIsMap := before.(map[string]any)
	afterMap, afterIsMap := after.(map[string]any)
	if beforeIsMap && afterIsMap && depth < maximumStoredContentChangeDepth {
		keys := make([]string, 0, len(beforeMap)+len(afterMap))
		seen := make(map[string]struct{}, len(beforeMap)+len(afterMap))
		for key := range beforeMap {
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
		for key := range afterMap {
			if _, exists := seen[key]; !exists {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			if len(*changes) >= maximumStoredContentChangeItems-1 {
				*truncated = true
				return
			}
			childPath, pathTruncated := storedContentChangeChildPath(path, key)
			beforeValue, beforeExists := beforeMap[key]
			afterValue, afterExists := afterMap[key]
			switch {
			case !beforeExists:
				*changes = append(*changes, contentChange{Path: childPath, Operation: "add", After: afterValue})
			case !afterExists:
				*changes = append(*changes, contentChange{Path: childPath, Operation: "remove", Before: beforeValue})
			case pathTruncated:
				if reflect.DeepEqual(beforeValue, afterValue) {
					continue
				}
				*changes = append(*changes, storedContentChange(childPath, beforeValue, afterValue))
			default:
				walkStoredContentChanges(childPath, beforeValue, afterValue, depth+1, changes, truncated)
			}
		}
		return
	}
	if path == "" {
		path = "/"
	}
	*changes = append(*changes, storedContentChange(path, before, after))
}

func storedContentChange(path string, before, after any) contentChange {
	operation := "replace"
	if before == nil {
		operation = "add"
	} else if after == nil {
		operation = "remove"
	}
	return contentChange{Path: path, Operation: operation, Before: before, After: after}
}

func storedContentValuesEqual(before, after any) bool {
	if _, beforeIsMap := before.(map[string]any); beforeIsMap {
		if _, afterIsMap := after.(map[string]any); afterIsMap {
			return false
		}
	}
	return reflect.DeepEqual(before, after)
}

func storedContentChangeChildPath(parent, key string) (string, bool) {
	path := parent + "/" + escapeJSONPointer(key)
	if len(path) <= maximumStoredContentChangePathBytes {
		return path, false
	}
	digest := sha256.Sum256([]byte(path))
	suffix := "~h" + hex.EncodeToString(digest[:8])
	prefix := truncateValidUTF8(path, maximumStoredContentChangePathBytes-len(suffix))
	return prefix + suffix, true
}

func truncateValidUTF8(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	for maximum > 0 && !utf8.ValidString(value[:maximum]) {
		maximum--
	}
	return value[:maximum]
}

func encodeStoredContentChangeValue(value any) (*string, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(raw) <= maximumStoredContentChangeValueBytes {
		encoded := string(raw)
		return &encoded, nil
	}
	digest := sha256.Sum256(raw)
	summary := map[string]any{
		"$summary": storedContentValueKind(value),
		"bytes":    len(raw),
		"sha256":   hex.EncodeToString(digest[:]),
	}
	switch typed := value.(type) {
	case []any:
		summary["items"] = len(typed)
	case map[string]any:
		summary["fields"] = len(typed)
	case string:
		summary["characters"] = utf8.RuneCountInString(typed)
		// The budget is for encoded JSON, including HTML and control escapes.
		preview := []rune(truncateValidUTF8(typed, 64*utf8.UTFMax))
		preview = preview[:min(64, len(preview))]
		summary["preview"] = ""
		empty, err := json.Marshal(summary)
		if err != nil {
			return nil, err
		}
		for len(preview) > 0 {
			encoded, err := json.Marshal(string(preview))
			if err != nil {
				return nil, err
			}
			if len(empty)+len(encoded)-2 <= maximumStoredContentChangeValueBytes {
				break
			}
			preview = preview[:len(preview)-1]
		}
		if len(preview) > 0 {
			summary["preview"] = string(preview)
		} else {
			delete(summary, "preview")
		}
	}
	raw, err = json.Marshal(summary)
	if err != nil {
		return nil, err
	}
	if len(raw) > maximumStoredContentChangeValueBytes {
		raw, err = json.Marshal(map[string]any{"$summary": summary["$summary"], "bytes": summary["bytes"], "sha256": summary["sha256"]})
		if err != nil {
			return nil, err
		}
	}
	encoded := string(raw)
	return &encoded, nil
}

func storedContentValueKind(value any) string {
	switch value.(type) {
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case string:
		return "string"
	case float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return "number"
	case bool:
		return "boolean"
	default:
		return "value"
	}
}

func diffJSON(path string, before, after any) []contentChange {
	if jsonValuesEqual(before, after) {
		return nil
	}
	beforeMap, beforeIsMap := before.(map[string]any)
	afterMap, afterIsMap := after.(map[string]any)
	if beforeIsMap && afterIsMap {
		keys := make([]string, 0, len(beforeMap)+len(afterMap))
		seen := map[string]bool{}
		for key := range beforeMap {
			seen[key] = true
			keys = append(keys, key)
		}
		for key := range afterMap {
			if !seen[key] {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		changes := make([]contentChange, 0)
		for _, key := range keys {
			childPath := path + "/" + escapeJSONPointer(key)
			beforeValue, beforeExists := beforeMap[key]
			afterValue, afterExists := afterMap[key]
			switch {
			case !beforeExists:
				changes = append(changes, contentChange{Path: childPath, Operation: "add", After: afterValue})
			case !afterExists:
				changes = append(changes, contentChange{Path: childPath, Operation: "remove", Before: beforeValue})
			default:
				changes = append(changes, diffJSON(childPath, beforeValue, afterValue)...)
			}
		}
		return changes
	}
	operation := "replace"
	if before == nil {
		operation = "add"
	} else if after == nil {
		operation = "remove"
	}
	if path == "" {
		path = "/"
	}
	return []contentChange{{Path: path, Operation: operation, Before: before, After: after}}
}

func jsonValuesEqual(left, right any) bool {
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return string(leftJSON) == string(rightJSON)
}

func escapeJSONPointer(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "~", "~0"), "/", "~1")
}

func actorSnapshotTx(ctx context.Context, tx pgx.Tx, actorID int64) (string, error) {
	if actorID == 0 {
		return "system", nil
	}
	var username string
	if err := tx.QueryRow(ctx, `select username from users where id=$1`, actorID).Scan(&username); err != nil {
		return "", fmt.Errorf("read audit actor: %w", err)
	}
	return username, nil
}

func nullableActorID(actorID int64) any {
	if actorID == 0 {
		return nil
	}
	return actorID
}

func nullableEntityID(entityID int64) any {
	if entityID <= 0 {
		return nil
	}
	return entityID
}

func nullableEntityType(entityType string) any {
	entityType = strings.TrimSpace(entityType)
	if entityType == "" {
		return nil
	}
	return entityType
}

func auditRequestValues(r *http.Request) (ip, userAgent, traceID string) {
	if r == nil {
		return "", "", ""
	}
	return requestIP(r), r.UserAgent(), strings.TrimSpace(r.Header.Get("X-Request-ID"))
}
