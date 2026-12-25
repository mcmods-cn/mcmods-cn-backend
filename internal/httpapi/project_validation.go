package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type projectFieldError struct{ Path, Message string }

func (e *projectFieldError) Error() string { return e.Path + ": " + e.Message }
func fieldError(path, msg string) error    { return &projectFieldError{path, msg} }
func writeModpackValidation(w http.ResponseWriter, err error) {
	if writeProjectIconFailure(w, err) {
		return
	}
	path := "snapshot"
	var field *projectFieldError
	if errors.As(err, &field) {
		path = field.Path
	}
	writeAPIError(w, 400, "INVALID_MODPACK", err.Error(), 0, map[string]string{"field": path})
}

func normalizeProjectLinks(links []modLinkPayload) ([]modLinkPayload, error) {
	result := make([]modLinkPayload, 0, len(links))
	seen := map[[2]string]string{}
	for i, v := range links {
		v.Type = strings.TrimSpace(v.Type)
		if !allowedModLinkTypes[v.Type] {
			for kind := range allowedModLinkTypes {
				if strings.EqualFold(kind, v.Type) {
					v.Type = kind
					break
				}
			}
		}
		v.URL = strings.TrimSpace(v.URL)
		v.Note = strings.TrimSpace(v.Note)
		if v.Type == "" && v.URL == "" && v.Note == "" {
			continue
		}
		path := fmt.Sprintf("links[%d]", i)
		if !allowedModLinkTypes[v.Type] || !validHTTPURL(v.URL) || len(v.Note) > 240 {
			return nil, fieldError(path, "invalid project link")
		}
		u, err := url.Parse(v.URL)
		if err != nil {
			return nil, fieldError(path+".url", "invalid URL")
		}
		u.Host = strings.ToLower(u.Host)
		u.Scheme = strings.ToLower(u.Scheme)
		v.URL = u.String()
		key := [2]string{v.Type, v.URL}
		if note, ok := seen[key]; ok {
			if note != v.Note {
				return nil, fieldError(path+".note", "duplicate link has conflicting notes")
			}
			continue
		}
		seen[key] = v.Note
		result = append(result, v)
	}
	return result, nil
}

func normalizeProjectCompatibility(rows []modLoaderCompatibilityPayload) ([]modLoaderCompatibilityPayload, error) {
	out := make([]modLoaderCompatibilityPayload, 0, len(rows))
	index := map[string]int{}
	pairs := map[[2]string]bool{}
	for i, row := range rows {
		loader := strings.TrimSpace(row.Loader)
		for j, raw := range row.Versions {
			v := strings.TrimSpace(raw)
			if v == "" {
				continue
			}
			if loader == "" || len(loader) > 80 {
				return nil, fieldError(fmt.Sprintf("compatibilities[%d].loader", i), "missing or invalid loader")
			}
			k := strings.ToLower(loader)
			pair := [2]string{k, v}
			if pairs[pair] {
				continue
			}
			if len(v) > 80 || len(pairs) >= 500 {
				return nil, fieldError(fmt.Sprintf("compatibilities[%d].versions[%d]", i, j), "version exceeds 80 bytes or more than 500 loader/version pairs")
			}
			pairs[pair] = true
			n, ok := index[k]
			if !ok {
				n = len(out)
				index[k] = n
				out = append(out, modLoaderCompatibilityPayload{Loader: loader})
			}
			out[n].Versions = append(out[n].Versions, v)
		}
	}
	return out, nil
}
