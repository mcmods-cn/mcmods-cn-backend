package httpapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/database"
)

type OSSRawRetirementDiagnostic struct {
	Database              string                           `json:"database"`
	ReadOnly              bool                             `json:"readOnly"`
	ProviderBytesObserved bool                             `json:"providerBytesObserved"`
	Counts                map[string]int                   `json:"counts"`
	Files                 []OSSRawRetirementFileDiagnostic `json:"files"`
}

type OSSRawRetirementFileDiagnostic struct {
	Role           string     `json:"role"`
	KeyFingerprint string     `json:"keyFingerprint"`
	Outcome        string     `json:"outcome"`
	PublicID       string     `json:"publicId"`
	Status         string     `json:"status"`
	ReceiptID      string     `json:"receiptId,omitempty"`
	IntentStatus   string     `json:"intentStatus,omitempty"`
	HoldReason     string     `json:"holdReason,omitempty"`
	IssuedMaximum  *time.Time `json:"issuedMaximum,omitempty"`
	NextAttempt    *time.Time `json:"nextAttempt,omitempty"`
}

// Exact public IDs bound the read scope to at most 100 files. This never infers
// historical authority, contacts the provider, enqueues/deletes anything or
// alters the seven-day active-file maintenance policy. A completed DB intent
// is reported as DB state, not a claim about physical provider bytes.
func InspectOSSRawRetirements(ctx context.Context, pool *pgxpool.Pool, publicIDs []string) (OSSRawRetirementDiagnostic, error) {
	report := OSSRawRetirementDiagnostic{Counts: map[string]int{}, Files: []OSSRawRetirementFileDiagnostic{}}
	if len(publicIDs) < 1 || len(publicIDs) > 100 {
		return report, errors.New("provide between1 and100 exact public file IDs")
	}
	seen := map[string]bool{}
	for _, id := range publicIDs {
		if id != strings.TrimSpace(id) || !validCatalogPublicID(id) || seen[id] {
			return report, errors.New("invalid or duplicate exact public file ID")
		}
		seen[id] = true
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return report, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `set local search_path=pg_catalog,public,pg_temp`); err != nil {
		return report, err
	}
	if err = tx.QueryRow(ctx, `select current_database(),current_setting('transaction_read_only')='on'`).Scan(&report.Database, &report.ReadOnly); err != nil {
		return report, err
	}
	if err = database.RequireOSSUploadByteBindingSchema(ctx, tx); err != nil {
		return report, err
	}
	rows, err := tx.Query(ctx, `with wanted as (select id,ord from unnest($1::text[]) with ordinality w(id,ord))
 select w.id,roles.role,coalesce(encode(sha256(convert_to(roles.k,'UTF8')),'hex'),''),coalesce(queue.outcome,''),coalesce(file.status,''),receipts.n,coalesce(binding.id::text,''),cap.max_expires_at,coalesce(queue.status,''),queue.next_attempt_at,coalesce(queue.raw_hold_reason,''),
 coalesce(binding.file_endpoint<>'' and binding.bucket=file.bucket and binding.file_endpoint=file.endpoint and binding.stored_object_key=file.object_key
 and binding.owner_id=file.uploader_id and binding.logical_category=file.category and binding.source=file.source
 and binding.source_verified_sha256=file.sha256 and binding.source_verified_size_bytes=file.source_size_bytes
 and binding.stored_verified_sha256=file.stored_sha256 and binding.stored_verified_size_bytes=file.size_bytes,false),file.uploader_id is null
 from wanted w left join oss_files file on file.public_id=w.id
 left join lateral(select count(*) n,min(id::text)::uuid id from oss_upload_byte_bindings where file_id=file.id and status='committed') receipts on true
 left join oss_upload_byte_bindings binding on binding.id=receipts.id and receipts.n=1 and file.status='deleted'
 cross join lateral(select coalesce(binding.raw_role,'source') role,binding.upload_object_key k,false legacy union all select 'source',a.source_key,true from oss_upload_maintenance_actions a where a.binding_id=binding.id and binding.raw_role='stored' and a.operation='promote' and a.state='promoted' and a.source_key<>a.target_key) roles
 left join oss_upload_capabilities cap on cap.bucket=binding.bucket and cap.endpoint=binding.endpoint and cap.object_key=roles.k
 left join oss_object_deletion_outbox queue on (case when roles.legacy then queue.legacy_source_binding_id else queue.raw_upload_binding_id end)=binding.id and queue.oss_file_id=file.id and queue.bucket=binding.bucket and queue.endpoint=binding.endpoint and queue.object_key=roles.k
 order by w.ord,roles.legacy`, publicIDs)
	if err != nil {
		return report, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry OSSRawRetirementFileDiagnostic
		var status string
		var count int
		var exact, missingOwner bool
		if err = rows.Scan(&entry.PublicID, &entry.Role, &entry.KeyFingerprint, &entry.Outcome, &status, &count, &entry.ReceiptID, &entry.IssuedMaximum, &entry.IntentStatus, &entry.NextAttempt, &entry.HoldReason, &exact, &missingOwner); err != nil {
			return report, err
		}
		switch {
		case status == "":
			entry.Status = "UNKNOWN_FILE"
		case status != "deleted":
			entry.Status = "LIVE_FILE_NOT_TERMINAL"
		case count == 0:
			entry.Status = "HOLD_NO_TYPED_RECEIPT"
		case count > 1:
			entry.Status = "HOLD_MULTIPLE_RECEIPTS_REVIEW_EXACT_SCOPE"
		case missingOwner:
			entry.Status = "HOLD_OWNER_MISSING"
			entry.HoldReason = "raw_owner_missing"
		case !exact:
			entry.Status = "HOLD_TERMINAL_PROOF_MISMATCH"
		case entry.IssuedMaximum == nil:
			entry.Status = "HOLD_CAPABILITY_UNKNOWN"
		case entry.IntentStatus == "":
			entry.Status = "MISSING_DURABLE_INTENT"
		default:
			entry.Status = "DB_INTENT_" + strings.ToUpper(entry.IntentStatus)
		}
		report.Files = append(report.Files, entry)
		report.Counts[entry.Status]++
	}
	if err = rows.Err(); err != nil {
		return report, err
	}
	return report, tx.Commit(ctx)
}
