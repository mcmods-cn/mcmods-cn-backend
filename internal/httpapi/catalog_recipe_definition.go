package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
)

func reconcileCatalogRecipeDefinition(requested, stored map[string]any, editing bool) (map[string]any, error) {
	if !editing {
		if len(requested) != 0 {
			return nil, errCatalogEditorInvalid
		}
		return map[string]any{}, nil
	}
	stored = nonNilJSONObject(stored)
	// Missing is a backwards-compatible preserve operation. If the client does
	// echo this read-only field, it must echo the complete current value so an
	// old editor cannot turn an opaque definition into an empty object.
	if requested != nil && !exactJSONEqual(requested, stored) {
		return nil, errCatalogEditorConflict
	}
	return stored, nil
}

func (s *Server) catalogRecipeDefinitionForMutation(ctx context.Context, recipeID int64, requested map[string]any) (map[string]any, error) {
	if recipeID <= 0 {
		return reconcileCatalogRecipeDefinition(requested, nil, false)
	}
	var raw []byte
	if err := s.db.QueryRow(ctx, `select coalesce((select definition from recipe_definitions where recipe_id=$1),'{}'::jsonb)`, recipeID).Scan(&raw); err != nil {
		return nil, err
	}
	stored := map[string]any{}
	if err := decodeExactJSON(raw, &stored); err != nil {
		return nil, err
	}
	return reconcileCatalogRecipeDefinition(requested, stored, true)
}

func decodeExactJSON(raw []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(target); err != nil {
		return err
	}
	return ensureJSONEOF(d)
}

// Compare decimal significands and exponents directly. Even very large
// exponents never allocate the expanded decimal or pass through float64.
func exactDecimal(v json.Number) string {
	raw := v.String()
	m, e, _ := strings.Cut(strings.ToLower(raw), "e")
	var power int64
	if e != "" {
		n, err := strconv.ParseInt(e, 10, 32)
		if err != nil {
			return raw
		}
		power = n
	}
	sign := ""
	if strings.HasPrefix(m, "-") {
		sign = "-"
		m = m[1:]
	}
	whole, frac, _ := strings.Cut(m, ".")
	digits := strings.TrimLeft(whole+frac, "0")
	if digits == "" {
		return "0"
	}
	sig := strings.TrimRight(digits, "0")
	return sign + sig + "e" + strconv.FormatInt(power+int64(len(digits)-len(sig)-len(frac)), 10)
}

func exactJSONEqual(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if z, ok := y[k]; !ok || !exactJSONEqual(v, z) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i, v := range x {
			if !exactJSONEqual(v, y[i]) {
				return false
			}
		}
		return true
	case json.Number:
		y, ok := b.(json.Number)
		return ok && exactDecimal(x) == exactDecimal(y)
	}
	return reflect.DeepEqual(a, b)
}
