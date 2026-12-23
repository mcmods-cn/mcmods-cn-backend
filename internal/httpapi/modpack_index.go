package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Bound individual tokens even for unknown fields skipped by the decoder.
type packIndexReader struct {
	io.Reader
	quoted, escaped bool
	length          int
}

func (r *packIndexReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	for i, c := range p[:n] {
		if !r.quoted {
			if c == '"' {
				r.quoted = true
				r.length = 0
			}
			continue
		}
		if !r.escaped && c == '"' {
			r.quoted = false
			continue
		}
		r.length++
		if r.length > 8192 {
			return i, errors.New("modpack index string too long")
		}
		r.escaped = !r.escaped && c == '\\'
	}
	return n, err
}

type packDecoder struct{ *json.Decoder }

func (d packDecoder) skip(depth int) error {
	if depth > 32 {
		return errors.New("modpack metadata is too deeply nested")
	}
	tok, err := d.Token()
	if err != nil {
		return err
	}
	if tok == json.Delim('[') || tok == json.Delim('{') {
		for d.More() {
			if err = d.skip(depth + 1); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}
func (d packDecoder) object(fields map[string]any) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return errors.New("expected modpack index object")
	}
	seen := map[string]bool{}
	for d.More() {
		name, err := d.Token()
		if err != nil {
			return err
		}
		key := strings.ToLower(name.(string))
		if seen[key] || len(seen) >= 128 {
			return errors.New("duplicate or excessive modpack metadata fields")
		}
		seen[key] = true
		switch v := fields[key].(type) {
		case func() error:
			err = v()
		case nil:
			err = d.skip(0)
		default:
			err = d.Decode(v)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	_, err = d.Token()
	return err
}
func (d packDecoder) array(limit int, next func() error) func() error {
	return func() error {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		if tok != json.Delim('[') {
			return errors.New("expected an array")
		}
		for i := 0; d.More(); i++ {
			if i == limit {
				if limit == maxModpackIndexFiles {
					return fmt.Errorf("contains more than %d files", limit)
				}
				return fmt.Errorf("contains more than %d entries", limit)
			}
			if err = next(); err != nil {
				return fmt.Errorf("entry %d: %w", i+1, err)
			}
		}
		_, err = d.Token()
		return err
	}
}
func decodePackIndex(r io.Reader, target any) error {
	d := packDecoder{json.NewDecoder(&packIndexReader{Reader: r})}
	d.UseNumber()
	var fields map[string]any
	switch x := target.(type) {
	case *modrinthPackIndex:
		fields = map[string]any{"formatversion": &x.FormatVersion, "game": &x.Game, "versionid": &x.VersionID, "name": &x.Name,
			"dependencies": func() error {
				x.Dependencies = make(map[string]string)
				start, err := d.Token()
				if err != nil || start != json.Delim('{') {
					return errors.New("invalid dependencies")
				}
				for d.More() {
					k, err := d.Token()
					if err != nil {
						return err
					}
					key := k.(string)
					if _, ok := x.Dependencies[key]; ok || len(x.Dependencies) >= 128 {
						return errors.New("invalid or excessive dependencies")
					}
					var value string
					if err = d.Decode(&value); err != nil {
						return err
					}
					x.Dependencies[key] = value
				}
				_, err = d.Token()
				return err
			},
			"files": d.array(maxModpackIndexFiles, func() error {
				var file modrinthPackFile
				err := d.object(map[string]any{"path": &file.Path, "env": &file.Env, "downloads": d.array(16, func() error {
					var url string
					if err := d.Decode(&url); err != nil {
						return err
					}
					if len(url) > 2048 {
						return errors.New("download URL too long")
					}
					file.Downloads = append(file.Downloads, url)
					return nil
				})})
				if err != nil {
					return err
				}
				if len(file.Path) > 1024 {
					return errors.New("modpack file path too long")
				}
				x.Files = append(x.Files, file)
				return nil
			})}
	case *curseForgePackManifest:
		fields = map[string]any{"manifesttype": &x.ManifestType, "manifestversion": &x.ManifestVersion, "name": &x.Name, "version": &x.Version,
			"minecraft": func() error {
				return d.object(map[string]any{"version": &x.Minecraft.Version, "modloaders": d.array(32, func() error {
					var l struct {
						ID      string `json:"id"`
						Primary bool   `json:"primary"`
					}
					if err := d.Decode(&l); err != nil {
						return err
					}
					x.Minecraft.ModLoaders = append(x.Minecraft.ModLoaders, l)
					return nil
				})})
			},
			"files": d.array(maxModpackIndexFiles, func() error {
				var file curseForgePackEntry
				if err := d.object(map[string]any{"projectid": &file.ProjectID, "fileid": &file.FileID, "required": &file.Required}); err != nil {
					return err
				}
				x.Files = append(x.Files, file)
				return nil
			})}
	default:
		return errors.New("unsupported modpack index type")
	}
	if err := d.object(fields); err != nil {
		return err
	}
	return ensureJSONEOF(d.Decoder)
}
