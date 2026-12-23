package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"time"
)

var logShareRedactionUpgradeSlots = make(chan struct{}, 2)
var errRedactionPending = errors.New("redaction upgrade pending")

// Workers lease one share at a time. A crash leaves completed entries marked,
// and a failed or oversized share cannot permanently starve the queue.
func (worker *MaintenanceWorker) upgradeLogShares(ctx context.Context) {
	for range 16 {
		var id int64
		err := worker.server.db.QueryRow(ctx, `update log_shares set upgrade_after=now()+interval '2 minutes'
 where id=(select id from log_shares where status='ready' and deleted_at is null and expires_at>now()
 and greatest(redaction_version,redaction_applied_version)<$1 and upgrade_after<=now()
 order by upgrade_after,id for update skip locked limit 1) returning id`, logRedactionVersion).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		if err != nil {
			slog.Warn("redaction queue unavailable")
			return
		}
		for ctx.Err() == nil {
			err = worker.server.upgradeLogBatch(ctx, id, false)
			if errors.Is(err, errRedactionPending) {
				continue
			}
			if err != nil {
				slog.Warn("log redaction upgrade deferred", "share_id", id)
			}
			break
		}
	}
}

// Public reads can finish one small entry. Larger work belongs to maintenance.
// No unredacted response is sent until the entire share has advanced.
func (s *Server) upgradeLogShareRedaction(ctx context.Context, id int64) error {
	return s.upgradeLogBatch(ctx, id, true)
}

type upgradeLogEntry struct {
	index             int
	name, oldChecksum string
	entry             logShareEntryWrite
	changed           bool
	extra             map[string]int
}

func (s *Server) upgradeLogBatch(ctx context.Context, id int64, inline bool) error {
	select {
	case logShareRedactionUpgradeSlots <- struct{}{}:
		defer func() { <-logShareRedactionUpgradeSlots }()
	default:
		return errors.New("redaction busy")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var total, largest int64
	var count int
	var valid bool
	err := s.db.QueryRow(ctx, `select count(*),coalesce(sum(octet_length(sanitized_text)),0),coalesce(max(octet_length(sanitized_text)),0),coalesce(bool_and(sanitized_text is not null),false)
 from log_share_entries where log_share_id=$1 and status='ready'`, id).Scan(&count, &total, &largest, &valid)
	if err != nil {
		return err
	}
	if !valid || count > maxLogArchiveFiles || count == 0 || largest > maxLogSanitizedBytes || total > maxLogSanitizedBatch {
		return errors.New("invalid sanitized size")
	}
	if inline && (count > 1 || total > 128<<10) {
		return errRedactionPending
	}
	rows, err := s.db.Query(ctx, `with batch as (
 select entry_index,sum(octet_length(sanitized_text)) over(order by entry_index) as size
 from log_share_entries where log_share_id=$1 and status='ready' and applied_version<$2 order by entry_index limit 16)
 select e.entry_index,e.checksum,e.safe_display_name,e.sanitized_text from batch b join log_share_entries e using(entry_index)
 where e.log_share_id=$1 and b.size<=$3 order by e.entry_index`, id, logRedactionVersion, maxLogSanitizedBytes)
	if err != nil {
		return err
	}
	batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (upgradeLogEntry, error) {
		var e upgradeLogEntry
		err := row.Scan(&e.index, &e.oldChecksum, &e.name, &e.entry.Text)
		return e, err
	})
	if err != nil {
		return err
	}
	if len(batch) == 0 {
		return errors.New("empty upgrade batch")
	}
	for i := range batch {
		e := &batch[i]
		if e.oldChecksum != "" && sha256Hex([]byte(e.entry.Text)) != e.oldChecksum {
			return errors.New("legacy checksum mismatch")
		}
		text, extra := redactLogText(e.entry.Text)
		e.extra = extra
		e.changed = text != e.entry.Text
		total += int64(len(text) - len(e.entry.Text))
		if int64(len(text)) > maxLogSanitizedBytes || total > maxLogSanitizedBatch {
			return errors.New("upgrade exceeds sanitized budget")
		}
		e.entry = makeLogShareEntry("", "", text)
		e.name = safeLogEntryName(e.name, e.index, count > 1)
	}
	var pending bool
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var countsJSON []byte
		var title, name string
		var record logShareRecord
		if err := tx.QueryRow(ctx, `select redaction_counts,title,original_name,public_code,source_type,created_at,expires_at from log_shares where id=$1 and status='ready' and deleted_at is null and expires_at>now()
 and greatest(redaction_version,redaction_applied_version)<$2 for update nowait`, id, logRedactionVersion).Scan(&countsJSON, &title, &name, &record.PublicCode, &record.SourceType, &record.CreatedAt, &record.ExpiresAt); err != nil {
			return err
		}
		counts := map[string]int{}
		if len(countsJSON) > 16<<10 || json.Unmarshal(countsJSON, &counts) != nil || counts == nil {
			return errors.New("invalid redaction counts")
		}
		writes := new(pgx.Batch)
		for _, e := range batch {
			for k, n := range e.extra {
				counts[k] += n
			}
			sql := `update log_share_entries set byte_size=$4,line_count=$5,checksum=$6,safe_display_name=$7,original_name=$7,applied_version=$8,content_type='text/plain; charset=utf-8' `
			args := []any{id, e.index, e.oldChecksum, e.entry.Size, e.entry.Lines, e.entry.Checksum, e.name, logRedactionVersion}
			if e.changed {
				sql += ",sanitized_text=$9"
				args = append(args, e.entry.Text)
			}
			writes.Queue(sql+` where log_share_id=$1 and entry_index=$2 and checksum=$3 and status='ready' and applied_version<$8`, args...)
			writes.Queue(`delete from log_share_chunks where log_share_id=$1 and entry_index=$2`, id, e.index)
		}
		result := tx.SendBatch(ctx, writes)
		for i := 0; i < writes.Len(); i++ {
			tag, err := result.Exec()
			if err != nil || i%2 == 0 && tag.RowsAffected() != 1 {
				result.Close()
				return fmt.Errorf("redaction entry changed: %w", errors.Join(err, errors.New("upgrade conflict")))
			}
		}
		if err := result.Close(); err != nil {
			return err
		}
		for _, e := range batch {
			if err := copyLogChunks(ctx, tx, id, e.index, []logShareEntryWrite{e.entry}); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `select exists(select from log_share_entries where log_share_id=$1 and status='ready' and applied_version<$2)`, id, logRedactionVersion).Scan(&pending); err != nil {
			return err
		}
		raw, err := json.Marshal(counts)
		if err != nil || len(raw) > 16<<10 {
			return errors.New("redaction counts exceed limit")
		}
		title, name, _ = publicLogNames(title, name, nil)
		if !pending {
			record.ID, record.RedactionCounts, record.RedactionVersion = id, counts, logRedactionVersion
			record.Status, record.Title, record.OriginalName = "ready", title, name
			dto, _, e := queryLogShareMetadata(ctx, tx, record)
			if e != nil {
				return e
			}
			if _, e = encodeLogMetadata(dto); e != nil {
				return e
			}
		}
		_, err = tx.Exec(ctx, `update log_shares set redaction_counts=$2,title=$3,original_name=$4,redaction_applied_version=case when $5 then redaction_applied_version else $6 end where id=$1`, id, raw, title, name, pending, logRedactionVersion)
		return err
	})
	if err == nil && pending {
		return errRedactionPending
	}
	return err
}
