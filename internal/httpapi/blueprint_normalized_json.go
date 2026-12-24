package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
)

var errBlueprintNormalizedSizeLimit = errors.New("normalized blueprint exceeds processing size limit")

type blueprintJSONBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (writer *blueprintJSONBuffer) Write(payload []byte) (int, error) {
	if len(payload) > writer.limit-writer.buffer.Len() {
		return 0, errBlueprintNormalizedSizeLimit
	}
	return writer.buffer.Write(payload)
}

func (writer *blueprintJSONBuffer) writeLiteral(value string) error {
	_, err := writer.Write([]byte(value))
	return err
}

func (writer *blueprintJSONBuffer) writeValue(value any) error {
	return writer.writeNested(value, 0)
}

// Never marshal a whole entity or nested array. NBT strings fit in 65535
// bytes, and map sorting is bounded independently of the output budget.
func (writer *blueprintJSONBuffer) writeNested(value any, depth int) error {
	if depth > 64 {
		return errBlueprintNormalizedSizeLimit
	}
	switch v := value.(type) {
	case map[string]any:
		if len(v) > 4096 {
			return errBlueprintNormalizedSizeLimit
		}
		if err := writer.writeLiteral("{"); err != nil {
			return err
		}
		for i, k := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				if err := writer.writeLiteral(","); err != nil {
					return err
				}
			}
			if err := writer.writeNested(k, depth+1); err != nil {
				return err
			}
			if err := writer.writeLiteral(":"); err != nil {
				return err
			}
			if err := writer.writeNested(v[k], depth+1); err != nil {
				return err
			}
		}
		return writer.writeLiteral("}")
	case []byte:
		if base64.StdEncoding.EncodedLen(len(v))+2 > writer.limit-writer.buffer.Len() {
			return errBlueprintNormalizedSizeLimit
		}
		if err := writer.writeLiteral("\""); err != nil {
			return err
		}
		enc := base64.NewEncoder(base64.StdEncoding, writer)
		if _, err := enc.Write(v); err != nil {
			return err
		}
		if err := enc.Close(); err != nil {
			return err
		}
		return writer.writeLiteral("\"")
	case string:
		if len(v) > 65535 || len(v) > writer.limit-writer.buffer.Len() {
			return errBlueprintNormalizedSizeLimit
		}
	default:
		rv := reflect.ValueOf(value)
		if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
			if rv.Len() > maxBlueprintVolume || rv.Len() > writer.limit-writer.buffer.Len() {
				return errBlueprintNormalizedSizeLimit
			}
			if err := writer.writeLiteral("["); err != nil {
				return err
			}
			for i := 0; i < rv.Len(); i++ {
				if i > 0 {
					if err := writer.writeLiteral(","); err != nil {
						return err
					}
				}
				if err := writer.writeNested(rv.Index(i).Interface(), depth+1); err != nil {
					return err
				}
			}
			return writer.writeLiteral("]")
		}
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = writer.Write(payload)
	return err
}

func encodeNormalizedBlueprintJSON(document blueprintDocument) ([]byte, error) {
	writer := &blueprintJSONBuffer{limit: maxBlueprintNormalizedBytes}
	if err := writer.writeLiteral(`{"schemaVersion":`); err != nil {
		return nil, err
	}
	if err := writer.writeValue(document.SchemaVersion); err != nil {
		return nil, err
	}
	fields := []struct {
		name    string
		value   any
		include bool
	}{
		{name: "name", value: document.Name, include: true},
		{name: "sourceFormat", value: document.SourceFormat, include: true},
		{name: "dataVersion", value: document.DataVersion, include: document.DataVersion != 0},
		{name: "size", value: document.Size, include: true},
	}
	for _, field := range fields {
		if !field.include {
			continue
		}
		if err := writer.writeLiteral(`,"` + field.name + `":`); err != nil {
			return nil, err
		}
		if err := writer.writeValue(field.value); err != nil {
			return nil, err
		}
	}
	// Keep the v1 wire representation while serializing each state only once.
	palette, indices := buildPalette(document, false)
	if len(palette) > maxBlueprintMaterialCount {
		return nil, errors.New("too many blueprint materials")
	}
	states := make([][]byte, len(palette))
	stateBudget := writer.limit - writer.buffer.Len()
	for i, state := range palette {
		if err := validateBlueprintState(state); err != nil {
			return nil, err
		}
		var err error
		states[i], err = json.Marshal(state)
		if err != nil {
			return nil, err
		}
		stateBudget -= len(states[i])
		if stateBudget < 0 {
			return nil, errBlueprintNormalizedSizeLimit
		}
	}
	if err := writer.writeLiteral(`,"blocks":[`); err != nil {
		return nil, err
	}
	var scratch [96]byte
	for i, block := range document.Blocks {
		prefix := scratch[:0]
		if i > 0 {
			prefix = append(prefix, ',')
		}
		prefix = append(prefix, `{"position":[`...)
		for axis, v := range block.Position {
			if axis > 0 {
				prefix = append(prefix, ',')
			}
			prefix = strconv.AppendInt(prefix, int64(v), 10)
		}
		prefix = append(prefix, `],"state":`...)
		if _, err := writer.Write(prefix); err != nil {
			return nil, err
		}
		if _, err := writer.Write(states[indices[i]]); err != nil {
			return nil, err
		}
		if err := writer.writeLiteral("}"); err != nil {
			return nil, err
		}
	}
	if err := writer.writeLiteral("]"); err != nil {
		return nil, err
	}
	if len(document.Palettes) > 0 {
		if err := writer.writeLiteral(`,"palettes":`); err != nil {
			return nil, err
		}
		if err := writer.writeValue(document.Palettes); err != nil {
			return nil, err
		}
		if err := writer.writeLiteral(`,"paletteBlocks":`); err != nil {
			return nil, err
		}
		if err := writer.writeValue(document.PaletteBlocks); err != nil {
			return nil, err
		}
	}
	if len(document.BlockEntities) != 0 {
		if err := writeBlueprintJSONArray(writer, "blockEntities", len(document.BlockEntities), func(index int) any { return document.BlockEntities[index] }); err != nil {
			return nil, err
		}
	}
	if len(document.Entities) != 0 {
		if err := writeBlueprintJSONArray(writer, "entities", len(document.Entities), func(index int) any { return document.Entities[index] }); err != nil {
			return nil, err
		}
	}
	if len(document.Warnings) != 0 {
		if err := writeBlueprintJSONArray(writer, "warnings", len(document.Warnings), func(index int) any { return document.Warnings[index] }); err != nil {
			return nil, err
		}
	}
	if err := writer.writeLiteral("}"); err != nil {
		return nil, err
	}
	return writer.buffer.Bytes(), nil
}

func writeBlueprintJSONArray(writer *blueprintJSONBuffer, name string, length int, value func(int) any) error {
	if err := writer.writeLiteral(`,"` + name + `":[`); err != nil {
		return err
	}
	for index := 0; index < length; index++ {
		if index != 0 {
			if err := writer.writeLiteral(","); err != nil {
				return err
			}
		}
		if err := writer.writeValue(value(index)); err != nil {
			return err
		}
	}
	return writer.writeLiteral("]")
}
