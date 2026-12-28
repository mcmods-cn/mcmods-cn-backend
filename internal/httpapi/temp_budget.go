package httpapi

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

var errTempBudget = errors.New("temporary storage budget exhausted")
var tempPool struct {
	sync.Mutex
	reserved int64
}

func tempLimit(key string, fallback int64) (int64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, errors.New("invalid " + key)
	}
	return v, nil
}

// Reserve the maximum bytes before opening a file. The volume must also have
// enough free space for outstanding reservations and the operator's margin.
func reserveTemp(bytes int64) (string, func(), error) {
	for {
		root, release, err := tryReserveTemp(bytes)
		if bytes <= 0 || !errors.Is(err, errTempBudget) || !evictWaitingSource() {
			return root, release, err
		}
	}
}
func tryReserveTemp(bytes int64) (string, func(), error) {
	root := os.Getenv("TMPDIR")
	if root == "" {
		root = os.TempDir()
	}
	if !filepath.IsAbs(root) {
		return "", nil, errors.New("TMPDIR must be absolute")
	}
	limit, err := tempLimit("TMP_MAX_BYTES", 8<<30)
	if err != nil {
		return "", nil, err
	}
	margin, err := tempLimit("TMP_MIN_FREE_BYTES", 256<<20)
	if err != nil {
		return "", nil, err
	}
	tempPool.Lock()
	defer tempPool.Unlock()
	if bytes <= 0 || bytes > limit-tempPool.reserved {
		return "", nil, errTempBudget
	}
	free, err := availableTempBytes(root)
	if err != nil {
		return "", nil, err
	}
	if free < uint64(margin)+uint64(tempPool.reserved+bytes) {
		return "", nil, errTempBudget
	}
	tempPool.reserved += bytes
	return root, sync.OnceFunc(func() { tempPool.Lock(); tempPool.reserved -= bytes; tempPool.Unlock() }), nil
}

func checkArchiveExpansion(files []*zip.File) error {
	limit, err := tempLimit("TMP_MAX_EXPANDED_BYTES", 8<<30)
	if err != nil {
		return err
	}
	left := uint64(limit)
	for _, f := range files {
		if f == nil || f.Name == "" || f.Flags&1 != 0 ||
			(!f.Mode().IsRegular() && (!f.Mode().IsDir() || f.UncompressedSize64 != 0)) {
			return errors.New("invalid ZIP entry")
		}
		if f.UncompressedSize64 > left {
			return errors.New("archive expansion budget exceeded")
		}
		left -= f.UncompressedSize64
	}
	return nil
}
