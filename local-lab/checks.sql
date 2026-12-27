-- PostgreSQL generation from lab.py. Run after recovery in the isolated lab with psql -v ON_ERROR_STOP=1.
-- A failure aborts the check. Backlog samples below require scenario-specific deadlines.
BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL statement_timeout = '20s';
SET LOCAL lock_timeout = '2s';
SET LOCAL search_path = public, pg_catalog;

SELECT generation, count(*) AS metadata_rows,
       bool_and(length(definition_fingerprint)>0 AND length(catalog_fingerprint)>0) AS fingerprints_present
FROM schema_metadata GROUP BY generation;

SELECT status, count(*) AS rows, min(created_at) AS oldest FROM nats_outbox GROUP BY status;
SELECT pg_total_relation_size('outbox_archive') AS archive_bytes,
       (SELECT min(archived_at) FROM outbox_archive WHERE payload_digest IS NULL) AS oldest_payload;
SELECT failure_stage, count(*) AS unresolved FROM dead_letter_events
WHERE replayed_at IS NULL GROUP BY failure_stage;
SELECT event_type, count(*) AS emails FROM processed_events
WHERE consumer='notification.email' GROUP BY event_type;
SELECT application_name, state, count(*) AS sessions FROM pg_stat_activity
WHERE datname=current_database() GROUP BY application_name,state;
SELECT count(*) AS active_sse_leases FROM realtime_connection_leases WHERE expires_at>now();
SELECT count(*) AS activity_pending, min(created_at) AS oldest FROM activity_event_outbox;
SELECT count(*) AS search_pending, min(created_at) AS oldest FROM search_index_queue;
SELECT collection_kind,status,indexed_document_count FROM search_index_rebuild_progress;
SELECT status,count(*) AS imports FROM catalog_import_jobs GROUP BY status;
SELECT status,count(*) AS exports FROM favorite_modpack_export_tasks GROUP BY status;
SELECT status,count(*) AS multipart FROM oss_multipart_sessions GROUP BY status;
SELECT status,count(*) AS bindings FROM oss_upload_byte_bindings GROUP BY status;
SELECT status,count(*) AS deletion_jobs FROM oss_object_deletion_outbox GROUP BY status;
SELECT status,count(*) AS rehome_jobs FROM oss_rehome_jobs GROUP BY status;

SELECT role,state,count(*) FROM nats_instances
 WHERE heartbeat_at>now()-interval '30 seconds' GROUP BY role,state;
SELECT collection_kind,schema_version FROM search_index_state;
DO $verify$
BEGIN
  IF EXISTS (SELECT FROM dead_letter_events d WHERE d.replayed_at IS NOT NULL
      AND NOT EXISTS(SELECT FROM nats_outbox o WHERE o.event_id=d.event_id AND o.subject=d.subject AND o.operation_id=d.operation_id))
  THEN RAISE EXCEPTION 'replayed event lacks its original outbox operation'; END IF;
  IF (SELECT count(*) FROM schema_metadata)<>1 OR NOT EXISTS
    (SELECT 1 FROM schema_metadata WHERE singleton AND generation=__GENERATION__
     AND length(definition_fingerprint)>0 AND length(catalog_fingerprint)>0) THEN
    RAISE EXCEPTION 'schema metadata mismatch';
  END IF;
  IF EXISTS (
    SELECT 1 FROM nats_outbox o
    WHERE (o.status='published')<>(o.published_at IS NOT NULL)
       OR (o.status='publishing' AND (o.locked_by='' OR o.locked_at IS NULL
           OR o.locked_at<now()-interval '6 minutes'))
       OR (o.status='dead' AND NOT EXISTS (
           SELECT 1 FROM dead_letter_events d WHERE d.event_id=o.event_id AND d.replayed_at IS NULL))
  ) THEN RAISE EXCEPTION 'inconsistent outbox state, stale lease or unaccounted dead event'; END IF;
  IF EXISTS (SELECT 1 FROM processed_events GROUP BY consumer,event_id HAVING count(*)>1)
    OR EXISTS (SELECT 1 FROM notifications WHERE source_event_id IS NOT NULL GROUP BY source_event_id HAVING count(*)>1)
    OR EXISTS (SELECT 1 FROM notifications WHERE project_update_event_id IS NOT NULL
        GROUP BY recipient_id,project_update_event_id HAVING count(*)>1)
    OR EXISTS (SELECT 1 FROM comments WHERE idempotency_key<>'' GROUP BY author_id,idempotency_key HAVING count(*)>1)
    THEN RAISE EXCEPTION 'duplicate business effect'; END IF;
  IF EXISTS (
    SELECT 1 FROM catalog_import_revisions WHERE is_active
    GROUP BY mod_id,target_version_id,source_kind,source_namespace HAVING count(*)>1
  ) OR EXISTS (
    SELECT 1 FROM catalog_import_revisions WHERE is_active AND status IN ('staging','rejected','superseded')
  ) OR EXISTS (
    SELECT 1 FROM catalog_import_jobs WHERE status IN ('validating','importing')
      AND (run_token='' OR coalesce(heartbeat_at,updated_at)<now()-interval '7 minutes')
  ) THEN RAISE EXCEPTION 'invalid active revision or abandoned import'; END IF;
  IF EXISTS (
    SELECT 1 FROM favorite_modpack_export_tasks t LEFT JOIN oss_files f ON f.id=t.result_file_id
    WHERE t.status='ready' AND (f.id IS NULL OR f.status<>'active' OR f.size_bytes<>t.result_file_size
       OR t.result_sha256 !~ '^[a-f0-9]{64}$'
       OR t.result_sha256 IS DISTINCT FROM coalesce(nullif(f.stored_sha256,''),f.sha256))
  ) THEN RAISE EXCEPTION 'export and object metadata disagree'; END IF;
  IF EXISTS (
    SELECT 1 FROM oss_upload_byte_bindings b LEFT JOIN oss_files f ON f.id=b.file_id
    WHERE b.status='committed' AND (f.id IS NULL OR b.declared_sha256<>b.source_verified_sha256
       OR b.declared_size_bytes<>b.source_verified_size_bytes OR b.stored_verified_size_bytes<=0
       OR b.stored_verified_sha256 !~ '^[a-f0-9]{64}$'
       OR (f.status='active' AND f.object_key=b.stored_object_key
       AND (f.size_bytes<>b.stored_verified_size_bytes OR
            coalesce(nullif(f.stored_sha256,''),f.sha256)<>b.stored_verified_sha256)))
  ) THEN RAISE EXCEPTION 'committed byte binding is incomplete or inconsistent'; END IF;
  IF EXISTS (SELECT 1 FROM realtime_connection_leases WHERE expires_at>now() GROUP BY user_id HAVING count(*)>4)
     OR EXISTS (SELECT 1 FROM realtime_connection_leases WHERE expires_at>now() GROUP BY session_hash HAVING count(*)>2)
     OR (SELECT count(*) FROM realtime_connection_leases WHERE expires_at>now())>2048
     THEN RAISE EXCEPTION 'SSE admission quota exceeded'; END IF;
  -- For synthetic notifications, a fresh event ID is also the expected business key.
  IF EXISTS (
    SELECT 1 FROM nats_outbox o
    WHERE o.aggregate_type='lab_notice' AND o.created_at<now()-interval '10 minutes'
      AND (o.status<>'published' OR
        (SELECT count(*) FROM processed_events p WHERE p.consumer='notifications.system' AND p.event_id=o.event_id)<>1 OR
        (SELECT count(*) FROM notifications n WHERE n.source_event_id=o.event_id AND n.title=o.event_id)<>1)
  ) THEN RAISE EXCEPTION 'synthetic accepted notification failed to converge'; END IF;
END;
$verify$;
COMMIT;

