package httpapi

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgconn"
)

type ossWriteFailureMetrics struct {
	ReadBytes               [3]uint64 `json:"completionReadBytes"`
	ReadFailures            [3]uint64 `json:"completionReadFailures"`
	ByteCleanupFailures     uint64    `json:"byteBindingCleanupFailures"`
	UnissuedCleanupFailures uint64    `json:"unissuedMultipartCleanupFailures"`
	UploadLogFailures       uint64    `json:"uploadLogFailures"`
	ScanLogFailures         uint64    `json:"scanLogFailures"`
	DownloadStatFailures    uint64    `json:"downloadStatFailures"`
	DeletionEnqueueFailures uint64    `json:"deletionEnqueueFailures"`
}

type ossWriteFailureCounters struct {
	readBytes, readFailures      [3]atomic.Uint64
	byteCleanup, unissuedCleanup atomic.Uint64
	uploadLog                    atomic.Uint64
	scanLog                      atomic.Uint64
	downloadStat                 atomic.Uint64
	deletionEnqueue              atomic.Uint64
}

func (c *ossWriteFailureCounters) snapshot() ossWriteFailureMetrics {
	m := ossWriteFailureMetrics{ByteCleanupFailures: c.byteCleanup.Load(), UnissuedCleanupFailures: c.unissuedCleanup.Load(),
		UploadLogFailures:       c.uploadLog.Load(),
		ScanLogFailures:         c.scanLog.Load(),
		DownloadStatFailures:    c.downloadStat.Load(),
		DeletionEnqueueFailures: c.deletionEnqueue.Load(),
	}
	for i := range m.ReadBytes {
		m.ReadBytes[i] = c.readBytes[i].Load()
		m.ReadFailures[i] = c.readFailures[i].Load()
	}
	return m
}

type ossReadMetricsKey struct{}

func recordOSSRead(ctx context.Context, size, n int64, failed bool) {
	c, ok := ctx.Value(ossReadMetricsKey{}).(*ossWriteFailureCounters)
	if !ok {
		return
	}
	bucket := 0
	if size > 16<<20 {
		bucket++
	}
	if size >= 512<<20 {
		bucket++
	}
	c.readBytes[bucket].Add(uint64(max(n, 0)))
	if failed {
		c.readFailures[bucket].Add(1)
	}
}

func (s *Server) observeOSSWriteFailure(kind, objectKey string, err error) {
	if err == nil {
		return
	}
	switch kind {
	case "byte_binding_cleanup":
		s.ossWrites.byteCleanup.Add(1)
	case "unissued_multipart_cleanup":
		s.ossWrites.unissuedCleanup.Add(1)
	case "upload_log":
		s.ossWrites.uploadLog.Add(1)
	case "scan_log":
		s.ossWrites.scanLog.Add(1)
	case "download_stat":
		s.ossWrites.downloadStat.Add(1)
	case "deletion_enqueue":
		s.ossWrites.deletionEnqueue.Add(1)
	}
	slog.Error("persist OSS operational fact", "module", "oss", "kind", kind, "object_ref", sha256Hex([]byte(ossLogSalt + objectKey))[:16], "class", classifyOSSDeletionFailure(err).class)
}

func (s *Server) recordOSSScanLog(ctx context.Context, fileID int64, objectKey, result, message string) {
	_, err := s.db.Exec(ctx, `insert into oss_scan_logs (file_id, object_key, engine, result, message)
		values ($1, $2, 'manual', $3, $4)`, fileID, objectKey, result, message)
	if err != nil {
		s.observeOSSWriteFailure("scan_log", objectKey, err)
	}
}

func (s *Server) recordOSSDownloadStat(ctx context.Context, objectKey string) {
	if err := persistOSSDownloadStat(ctx, s.db, objectKey); err != nil {
		s.observeOSSWriteFailure("download_stat", objectKey, err)
	}
}

type ossDownloadStatWriter interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func persistOSSDownloadStat(ctx context.Context, writer ossDownloadStatWriter, objectKey string) error {
	_, err := writer.Exec(ctx, `insert into oss_download_stats (object_key, downloads, last_download_at)
		values ($1, 1, now())
		on conflict (object_key) do update
		set downloads = oss_download_stats.downloads + 1, last_download_at = now()`, objectKey)
	return err
}

var ossLogSalt = newExportID()
