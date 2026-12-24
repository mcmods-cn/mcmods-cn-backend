package httpapi

import (
	"bytes"
	"context"
)

func decodeEmbeddedIconCatalogForSource(raw []byte, source string) ([]embeddedIconCatalogEntry, error) {
	r := bytes.NewReader(raw)
	index, err := indexEmbeddedCatalog(context.Background(), r, source)
	if err != nil {
		return nil, err
	}
	var out []embeddedIconCatalogEntry
	for len(out) < len(index.entries) {
		batch, err := index.batch(r, len(out))
		if err != nil {
			return nil, err
		}
		out = append(out, batch...)
	}
	return out, nil
}
