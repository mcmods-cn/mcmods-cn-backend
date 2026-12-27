package httpapi

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"os"
	"sync"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
)

type catalogSource struct {
	file    *os.File
	size    int64
	key     string
	release func()
	timer   *time.Timer
	checked *exportInventory
}

var waitingSources = struct {
	sync.Mutex
	files map[string]*catalogSource
}{files: map[string]*catalogSource{}}

func (a *catalogSource) close() {
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	if a.file != nil {
		name := a.file.Name()
		if err := a.file.Close(); err != nil {
			log.Printf("catalog source close: %T", err)
		}
		removeCatalogTemp(name, a.release, time.Second)
		a.file = nil
	}
}

// Transfer ownership of a private, verified descriptor to the confirmation
// cache. A different worker can always recover from the immutable OSS source.
func (a *catalogSource) hold(job string) {
	waitingSources.Lock()
	defer waitingSources.Unlock()
	if old := waitingSources.files[job]; old != nil {
		old.close()
		delete(waitingSources.files, job)
	}
	weight := a.size
	for _, f := range waitingSources.files {
		weight += f.size
	}
	if weight > maxWaitingSourceBytes || len(waitingSources.files) >= 4 {
		return
	}
	held := *a
	held.checked = nil
	a.file = nil
	waitingSources.files[job] = &held
	held.timer = time.AfterFunc(2*time.Minute, func() {
		waitingSources.Lock()
		defer waitingSources.Unlock()
		if waitingSources.files[job] == &held {
			delete(waitingSources.files, job)
			held.close()
		}
	})
}
func takeCatalogSource(job string) *catalogSource {
	waitingSources.Lock()
	defer waitingSources.Unlock()
	a := waitingSources.files[job]
	if a != nil && a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	delete(waitingSources.files, job)
	return a
}
func (s *Server) openCatalogSource(ctx context.Context, job string, client *aliyunoss.Client, bucket, key, pkg string, fileID int64, digest string, size, limit int64) (*catalogSource, error) {
	if size < 1 || size > limit {
		return nil, catalogImportInputMessage("invalid import source size")
	}
	identity := pkg + ":" + digest + ":" + modExportImporterVersion
	if a := takeCatalogSource(job); a != nil {
		if a.key == identity && a.size == size {
			h := sha256.New()
			if n, err := io.Copy(h, io.NewSectionReader(a.file, 0, size+1)); err == nil && n == size && hex.EncodeToString(h.Sum(nil)) == digest {
				return a, nil
			}
		}
		a.close()
	}
	root, release, err := reserveTemp(size + 1)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(root, "mcmods-import-*")
	if err != nil {
		release()
		return nil, err
	}
	a := &catalogSource{file: f, size: size, key: identity, release: release}
	ok := false
	defer func() {
		if !ok {
			a.close()
		}
	}()
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{Bucket: &bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(result.Body, size+1))
	if err = errors.Join(err, result.Body.Close()); err != nil {
		return nil, err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return nil, catalogImportInputMessage("import source length or SHA-256 mismatch")
	}
	if err = markCatalogImportPackageContentVerified(ctx, s.db, pkg, fileID, digest); err != nil {
		return nil, err
	}
	ok = true
	return a, nil
}

func (a *catalogSource) inventory(ctx context.Context, m modExportManifest, files map[string]*zip.File) (*exportInventory, error) {
	if a.checked == nil {
		v, err := inspectExportInventory(ctx, m, files)
		if err != nil {
			return nil, err
		}
		a.checked = v
	}
	return a.checked, nil
}

const maxWaitingSourceBytes = 128 << 20

func removeCatalogTemp(name string, release func(), delay time.Duration) {
	err := os.Remove(name)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		release()
		return
	}
	log.Printf("catalog source removal deferred, reservation retained: %T", err)
	time.AfterFunc(delay, func() { removeCatalogTemp(name, release, min(2*delay, time.Minute)) })
}

func evictWaitingSource() bool {
	waitingSources.Lock()
	var victim *catalogSource
	var key string
	for k, v := range waitingSources.files {
		if victim == nil || v.size > victim.size {
			victim, key = v, k
		}
	}
	delete(waitingSources.files, key)
	waitingSources.Unlock()
	if victim == nil {
		return false
	}
	victim.close()
	return true
}
