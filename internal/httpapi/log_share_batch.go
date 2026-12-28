package httpapi

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type stagedFileLogShare struct {
	preparedFileLogShare
	Index        int
	PublicFileID string
}

// Every existing per-file bound is retained. Stage only already-redacted text
// privately, so ten accepted ZIPs do not multiply the live in-memory payload.
// Provider reads/redaction finish before the single business transaction begins.
func (s *Server) createFileLogShareBatch(r *http.Request, publicIDs []string, expiresAt time.Time, preview ...bool) ([]map[string]any, error) {
	owner := currentClaims(r).Subject
	items := make([]map[string]any, len(publicIDs))
	permit, e := reserveMedia(r.Context(), 384<<20)
	if e != nil {
		return nil, e
	}
	defer permit()
	prepared := make([]stagedFileLogShare, 0, len(publicIDs))
	var directory string
	var directoryInfo os.FileInfo
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	defer func() {
		if directory == "" {
			return
		}
		if directoryInfo == nil {
			slog.Error("sanitized log stage ownership was not established; cleanup refused")
			return
		}
		current, err := os.Lstat(directory)
		if err != nil && !os.IsNotExist(err) {
			slog.Error("sanitized log stage ownership check failed")
			return
		}
		if os.IsNotExist(err) {
			return
		}
		if !current.IsDir() || !privateLogStage(directory, current) || !os.SameFile(directoryInfo, current) {
			slog.Error("sanitized log stage ownership changed; cleanup refused")
			return
		}
		if err = os.RemoveAll(directory); err != nil {
			slog.Error("sanitized log stage cleanup failed")
		}
	}()
	budget := logExpansionBudget{preview: len(preview) > 0 && preview[0]}
	reader := s.batchLogReader()
	unique := map[string]int{}
	copyReceipts := func() []map[string]any {
		for i, id := range publicIDs {
			first := unique[strings.ToLower(strings.TrimSpace(id))]
			if first != i {
				items[i] = maps.Clone(items[first])
				items[i]["fileId"] = id
				items[i]["duplicateOf"] = first
				if items[i]["status"] == "ready" {
					items[i]["reused"] = true
				}
			}
		}
		return items
	}

	for index, publicID := range publicIDs {
		key := strings.ToLower(strings.TrimSpace(publicID))
		if _, ok := unique[key]; ok {
			continue
		}
		unique[key] = index
		items[index] = map[string]any{"fileId": publicID, "status": "failed"}
		p, err := budget.prepareFileLogShare(r.Context(), s.db, reader, owner, publicID, nil)
		if err != nil {
			items[index]["error"] = err.Error()
			continue
		}
		if budget.preview {
			if p.AlreadyReady {
				share, readErr := readyLogShareForSource(r.Context(), s.db, owner, p.FileID, nil)
				if readErr != nil {
					items[index]["error"] = "分享状态已变化"
					continue
				}
				meta, _, readErr := s.loadLogShareMetadata(r.Context(), share.response["publicCode"].(string), currentClaims(r))
				if readErr != nil {
					items[index]["error"] = "分享状态已变化"
					continue
				}
				items[index] = share.response
				items[index]["metadata"] = meta
				items[index]["preview"] = true
			} else {
				items[index] = logMetadataPreview(p.Name, p.Name, p.Counts, p.Entries, p.Skipped)
			}
			items[index]["fileId"] = publicID
			continue
		}
		staged := stagedFileLogShare{preparedFileLogShare: p, Index: index, PublicFileID: publicID}
		if !p.AlreadyReady {
			if directory == "" {
				root, release, err := reserveTemp(4096)
				if err != nil {
					return nil, err
				}
				releases = append(releases, release)
				directory, err = newLogStage(root)
				if err != nil {
					return nil, err
				}
				directoryInfo, err = os.Lstat(directory)
				if err != nil {
					return nil, err
				}
				if !directoryInfo.IsDir() || !privateLogStage(directory, directoryInfo) {
					return nil, fmt.Errorf("log staging directory is not private")
				}
			}
			for entryIndex := range staged.Entries {
				name := filepath.Join(directory, fmt.Sprintf("%d-%d.txt", index, entryIndex))
				_, release, err := reserveTemp(int64(len(staged.Entries[entryIndex].Text)) + 4096)
				if err != nil {
					return nil, err
				}
				releases = append(releases, release)
				file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				if err != nil {
					return nil, err
				}
				_, writeErr := file.WriteString(staged.Entries[entryIndex].Text)
				closeErr := file.Close()
				if writeErr != nil {
					return nil, writeErr
				}
				if closeErr != nil {
					return nil, closeErr
				}
				staged.TextPaths = append(staged.TextPaths, name)
				staged.Entries[entryIndex].Text = ""
			}
		}
		prepared = append(prepared, staged)
	}
	if len(prepared) == 0 {
		skipRequestActivity(r)
		return copyReceipts(), nil
	}
	// All batches acquire source/unique-share locks in the same order, independent
	// of input order. Result slots retain the caller's original order and aliases.
	sort.SliceStable(prepared, func(i, j int) bool { return prepared[i].FileID < prepared[j].FileID })
	// Retain only metadata. Verify one bounded entry immediately before insertion.
	for i := range prepared {
		p := &prepared[i]
		for j, path := range p.TextPaths {
			p.Entries[j].stagePath = path
		}
		p.TextPaths = nil
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(r.Context())
	created := 0
	for _, p := range prepared {
		share, saveErr := publishFileLogShareTx(r.Context(), tx, owner, p.preparedFileLogShare, expiresAt)
		var itemErr fileLogShareConflict
		if errors.As(saveErr, &itemErr) {
			items[p.Index]["error"] = itemErr.Error()
			continue
		}
		if saveErr != nil {
			return nil, saveErr
		}
		if share.created {
			created++
		}
		items[p.Index] = share.response
		items[p.Index]["fileId"] = p.PublicFileID
	}
	if created == 0 {
		skipRequestActivity(r)
	} else if err = enqueueRequestActivityTx(r, tx); err != nil {
		return nil, err
	}
	if err = tx.Commit(r.Context()); err != nil {
		return nil, err
	}
	return copyReceipts(), nil
}
