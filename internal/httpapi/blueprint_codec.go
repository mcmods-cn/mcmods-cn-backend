package httpapi

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Tnze/go-mc/nbt"
)

const (
	blueprintSchemaVersion       = "mcmods-blueprint/v1"
	maxBlueprintDecodedNBTBytes  = int64(32 << 20)
	maxBlueprintDimension        = 4096
	maxBlueprintVolume           = 2 << 20
	maxBlueprintNonAirBlockCount = 250_000
	maxBlueprintMaterialCount    = 8_192
	maxBlueprintNormalizedBytes  = 64 << 20
)

var errBlueprintEntityDataWouldBeLost = errors.New("blueprint entity data cannot be represented without loss")
var errBlueprintCoordinateConflict = errors.New("overlapping blueprint blocks have different states")

type blueprintPaletteBlock struct {
	Position [3]int `json:"position"`
	Index    int    `json:"index"`
}

type blueprintDocument struct {
	Palettes      [][]blueprintBlockState `json:"palettes,omitempty"`
	PaletteBlocks []blueprintPaletteBlock `json:"paletteBlocks,omitempty"`
	SchemaVersion string                  `json:"schemaVersion"`
	Name          string                  `json:"name"`
	SourceFormat  string                  `json:"sourceFormat"`
	DataVersion   int                     `json:"dataVersion,omitempty"`
	Size          [3]int                  `json:"size"`
	Blocks        []blueprintBlock        `json:"blocks"`
	BlockEntities []map[string]any        `json:"blockEntities,omitempty"`
	Entities      []map[string]any        `json:"entities,omitempty"`
	Warnings      []string                `json:"warnings,omitempty"`
}

type blueprintBlock struct {
	Position [3]int              `json:"position"`
	State    blueprintBlockState `json:"state"`
}

type blueprintBlockState struct {
	ID         string            `json:"id"`
	Properties map[string]string `json:"properties,omitempty"`
}

type blueprintMaterial struct {
	State      string
	BlockID    string
	Properties map[string]string
	Count      int64
}

func decodeBlueprint(data []byte, format, name string) (blueprintDocument, error) {
	format = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(format)), ".")
	if format == "json" {
		var document blueprintDocument
		if err := json.Unmarshal(data, &document); err != nil {
			return blueprintDocument{}, err
		}
		if document.SchemaVersion != blueprintSchemaVersion {
			return blueprintDocument{}, fmt.Errorf("unsupported normalized blueprint schema %q", document.SchemaVersion)
		}
		document = finalizeBlueprint(document, name, format)
		return normalizeBlueprintCoordinates(document)
	}
	root, err := decodeNBTMap(data)
	if err != nil {
		return blueprintDocument{}, err
	}
	var document blueprintDocument
	switch format {
	case "schem":
		document, err = decodeSpongeSchematic(root)
	case "litematic":
		document, err = decodeLitematic(root)
	case "schematic":
		document, err = decodeLegacySchematic(root)
	case "nbt":
		document, err = decodeVanillaStructure(root)
	default:
		return blueprintDocument{}, fmt.Errorf("unsupported blueprint format %q", format)
	}
	if err != nil {
		return blueprintDocument{}, err
	}
	document.SourceFormat = format
	document = finalizeBlueprint(document, name, format)
	return normalizeBlueprintCoordinates(document)
}

func finalizeBlueprint(document blueprintDocument, name, format string) blueprintDocument {
	document.SchemaVersion = blueprintSchemaVersion
	if strings.TrimSpace(document.Name) == "" {
		document.Name = strings.TrimSpace(name)
	}
	if document.SourceFormat == "" {
		document.SourceFormat = format
	}
	// Both decoders transfer ownership of their block slice here.
	document.Blocks = slices.DeleteFunc(document.Blocks, func(block blueprintBlock) bool {
		return block.State.ID == "" || block.State.ID == "minecraft:air" || block.State.ID == "air"
	})
	if document.Blocks == nil {
		document.Blocks = []blueprintBlock{}
	}
	return document
}

func decodeNBTMap(data []byte) (map[string]any, error) {
	reader := io.Reader(bytes.NewReader(data))
	var closer io.Closer
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		compressed, err := gzip.NewReader(reader)
		if err != nil {
			return nil, err
		}
		reader, closer = compressed, compressed
	} else if len(data) >= 2 && data[0] == 0x78 {
		compressed, err := zlib.NewReader(reader)
		if err != nil {
			return nil, err
		}
		reader, closer = compressed, compressed
	}
	if closer != nil {
		defer closer.Close()
	}
	decoded, err := io.ReadAll(io.LimitReader(reader, maxBlueprintDecodedNBTBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(decoded)) > maxBlueprintDecodedNBTBytes {
		return nil, errors.New("decoded blueprint NBT exceeds processing limit")
	}
	// The generic NBT decoder allocates arrays and lists from their declared
	// lengths before reading their payload. Validate the complete bounded wire
	// document first, so a tiny malformed upload cannot request a huge allocation.
	if err := validateBlueprintNBT(decoded); err != nil {
		return nil, err
	}
	result := map[string]any{}
	if _, err := nbt.NewDecoder(bytes.NewReader(decoded)).Decode(&result); err != nil {
		return nil, err
	}
	return result, nil
}

func validateBlueprintDocument(document blueprintDocument) error {
	_, err := normalizeBlueprintCoordinates(document)
	return err
}

func normalizeBlueprintCoordinates(document blueprintDocument) (blueprintDocument, error) {
	if _, err := checkedBlueprintVolume(document.Size); err != nil {
		return blueprintDocument{}, err
	}
	if document.DataVersion < 0 || int64(document.DataVersion) > math.MaxInt32 {
		return blueprintDocument{}, errors.New("blueprint data version is out of range")
	}
	if len(document.Blocks) > maxBlueprintNonAirBlockCount {
		return blueprintDocument{}, errors.New("blueprint contains too many non-air blocks")
	}
	positions := make(map[[3]int]int, len(document.Blocks))
	var unique []blueprintBlock
	for index, block := range document.Blocks {
		for axis, coordinate := range block.Position {
			if coordinate < 0 || coordinate >= document.Size[axis] {
				return blueprintDocument{}, errors.New("blueprint contains a block outside its declared dimensions")
			}
		}
		if previous, exists := positions[block.Position]; exists {
			state := document.Blocks[previous].State
			if state.ID != block.State.ID || !maps.Equal(state.Properties, block.State.Properties) {
				return blueprintDocument{}, fmt.Errorf("%w at %v; conversion would lose data", errBlueprintCoordinateConflict, block.Position)
			}
			if unique == nil {
				unique = append(make([]blueprintBlock, 0, len(document.Blocks)), document.Blocks[:index]...)
			}
			continue
		}
		positions[block.Position] = index
		if unique != nil {
			unique = append(unique, block)
		}
	}
	if unique != nil {
		document.Blocks = unique
	}
	return document, nil
}

func checkedBlueprintVolume(size [3]int) (int, error) {
	volume := 1
	for _, dimension := range size {
		if dimension <= 0 || dimension > maxBlueprintDimension {
			return 0, errors.New("blueprint dimensions exceed the processing limit")
		}
		if volume > maxBlueprintVolume/dimension {
			return 0, errors.New("blueprint volume exceeds the processing limit")
		}
		volume *= dimension
	}
	return volume, nil
}

func decodeVanillaStructure(root map[string]any) (blueprintDocument, error) {
	size, err := exactTriplet(root["size"])
	if err != nil {
		return blueprintDocument{}, fmt.Errorf("structure size: %w", err)
	}
	if _, err = checkedBlueprintVolume(size); err != nil {
		return blueprintDocument{}, err
	}
	document := blueprintDocument{Size: size, DataVersion: intValue(root["DataVersion"])}
	groups := anySlice(root["palettes"])
	if _, exists := root["palettes"]; exists {
		if len(groups) == 0 || root["palette"] != nil {
			return blueprintDocument{}, errors.New("empty or ambiguous structure palettes")
		}
	} else {
		groups = []any{root["palette"]}
	}
	var palette []blueprintBlockState
	for i, group := range groups {
		entries := anySlice(group)
		if len(entries) == 0 || (i > 0 && len(entries) != len(palette)) {
			return blueprintDocument{}, fmt.Errorf("structure palette %d has invalid length", i)
		}
		states := make([]blueprintBlockState, len(entries))
		for j, raw := range entries {
			states[j], err = decodeNamedBlueprintBlockState(anyMap(raw))
			if err != nil {
				return blueprintDocument{}, fmt.Errorf("palette %d state %d: %w", i, j, err)
			}
		}
		if i == 0 {
			palette = states
		}
		if len(groups) > 1 {
			document.Palettes = append(document.Palettes, states)
		}
	}
	if len(groups) > 1 {
		document.Warnings = append(document.Warnings, "Multiple palettes: preview and material counts use palette 0. Use the original or JSON to retain all alternatives.")
	}
	blocks, ok := root["blocks"].([]any)
	if !ok {
		return blueprintDocument{}, errors.New("structure blocks must be a list")
	}
	for i, raw := range blocks {
		block := anyMap(raw)
		stateIndex, valid := spongePaletteIndex(block["state"])
		if !valid || stateIndex < 0 || stateIndex >= len(palette) {
			return blueprintDocument{}, errors.New("structure block references an invalid palette index")
		}
		pos, err := exactTriplet(block["pos"])
		if err != nil {
			return blueprintDocument{}, fmt.Errorf("structure block %d position: %w", i, err)
		}
		for axis, v := range pos {
			if v < 0 || v >= size[axis] {
				return blueprintDocument{}, fmt.Errorf("structure block %d outside dimensions", i)
			}
		}
		if len(document.Palettes) > 1 {
			if len(document.PaletteBlocks) >= maxBlueprintVolume {
				return blueprintDocument{}, errors.New("palette placement limit exceeded")
			}
			document.PaletteBlocks = append(document.PaletteBlocks, blueprintPaletteBlock{pos, stateIndex})
		}
		if payload, ok := block["nbt"]; ok {
			entity, valid := payload.(map[string]any)
			if !valid || len(entity) == 0 {
				return blueprintDocument{}, fmt.Errorf("structure block %d invalid NBT", i)
			}
			document.BlockEntities = append(document.BlockEntities, map[string]any{"position": pos, "nbt": entity})
		}
		state := palette[stateIndex]
		if state.ID == "" || state.ID == "minecraft:air" || state.ID == "air" {
			continue
		}
		if len(document.Blocks) >= maxBlueprintNonAirBlockCount {
			return blueprintDocument{}, errors.New("blueprint contains too many non-air blocks")
		}
		document.Blocks = append(document.Blocks, blueprintBlock{Position: pos, State: state})
	}
	if value, present := root["entities"]; present {
		entities, ok := value.([]any)
		if !ok {
			return blueprintDocument{}, errors.New("structure entities must be a list")
		}
		for i, raw := range entities {
			entity := anyMap(raw)
			data := anyMap(entity["nbt"])
			id, _ := data["id"].(string)
			_, err := exactTriplet(entity["blockPos"])
			if err != nil || strings.TrimSpace(id) == "" || !validEntityPosition(entity["pos"]) {
				return blueprintDocument{}, fmt.Errorf("invalid structure entity %d", i)
			}
			document.Entities = append(document.Entities, entity)
		}
	}
	return document, nil
}

func decodeSpongeSchematic(root map[string]any) (blueprintDocument, error) {
	if schematic := anyMap(root["Schematic"]); len(schematic) > 0 {
		root = schematic
	}
	size, err := exactTriplet([]any{root["Width"], root["Height"], root["Length"]})
	if err != nil {
		return blueprintDocument{}, fmt.Errorf("schematic size: %w", err)
	}
	blocksRoot := anyMap(root["Blocks"])
	if err := rejectUnmappedBlueprintEntityData("Sponge schematic",
		root["BlockEntities"], root["TileEntities"], root["Entities"],
		blocksRoot["BlockEntities"], blocksRoot["TileEntities"]); err != nil {
		return blueprintDocument{}, err
	}
	paletteRaw := anyMap(root["Palette"])
	dataRaw := root["BlockData"]
	if len(blocksRoot) > 0 {
		paletteRaw = anyMap(blocksRoot["Palette"])
		dataRaw = blocksRoot["Data"]
	}
	if size[0] <= 0 || size[1] <= 0 || size[2] <= 0 || len(paletteRaw) == 0 {
		return blueprintDocument{}, errors.New("schematic dimensions or palette are missing")
	}
	volume, err := checkedBlueprintVolume(size)
	if err != nil {
		return blueprintDocument{}, err
	}
	palette, err := decodeSpongePalette(paletteRaw)
	if err != nil {
		return blueprintDocument{}, err
	}
	indices, err := decodeVarInts(byteSlice(dataRaw), volume)
	if err != nil {
		return blueprintDocument{}, err
	}
	document := blueprintDocument{Size: size, DataVersion: intValue(root["DataVersion"])}
	for linear, paletteIndex := range indices {
		if paletteIndex < 0 || paletteIndex >= len(palette) {
			return blueprintDocument{}, errors.New("schematic block data references an unknown palette index")
		}
		state := palette[paletteIndex]
		if state.ID == "" || state.ID == "minecraft:air" || state.ID == "air" {
			continue
		}
		if len(document.Blocks) >= maxBlueprintNonAirBlockCount {
			return blueprintDocument{}, errors.New("blueprint contains too many non-air blocks")
		}
		x := linear % size[0]
		z := (linear / size[0]) % size[2]
		y := linear / (size[0] * size[2])
		document.Blocks = append(document.Blocks, blueprintBlock{Position: [3]int{x, y, z}, State: state})
	}
	return document, nil
}

func decodeSpongePalette(raw map[string]any) ([]blueprintBlockState, error) {
	if len(raw) == 0 {
		return nil, errors.New("schematic palette is empty")
	}
	if len(raw) > maxBlueprintMaterialCount+1 || (len(raw) > maxBlueprintMaterialCount && raw["minecraft:air"] == nil && raw["air"] == nil) {
		return nil, errors.New("schematic palette exceeds the processing limit")
	}
	// Allocate from the bounded number of entries, never from an attacker-
	// supplied index. Requiring a bijection over [0,len) also rejects sparse and
	// duplicate indices before BlockData is decoded.
	palette := make([]blueprintBlockState, len(raw))
	occupied := make([]bool, len(raw))
	for state, value := range raw {
		parsedState := parseBlockState(state)
		if err := validateBlueprintState(parsedState); err != nil {
			return nil, err
		}
		if i := strings.IndexByte(state, '['); i >= 0 && (!strings.HasSuffix(state, "]") || strings.Count(state, ",")+1 != len(parsedState.Properties)) {
			return nil, errors.New("malformed schematic properties")
		}
		if strings.TrimSpace(parsedState.ID) == "" {
			return nil, errors.New("schematic palette contains an empty block state")
		}
		index, ok := spongePaletteIndex(value)
		if !ok || index < 0 || index >= len(palette) {
			return nil, errors.New("schematic palette indices must be dense non-negative integers")
		}
		if occupied[index] {
			return nil, errors.New("schematic palette contains a duplicate index")
		}
		occupied[index] = true
		palette[index] = parsedState
	}
	for _, exists := range occupied {
		if !exists {
			return nil, errors.New("schematic palette indices must be contiguous")
		}
	}
	return palette, nil
}

func spongePaletteIndex(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int8:
		return int(typed), true
	case int16:
		return int(typed), true
	case int32:
		return int(typed), true
	case int64:
		if typed > int64(math.MaxInt) || typed < int64(math.MinInt) {
			return 0, false
		}
		return int(typed), true
	default:
		return 0, false
	}
}

func decodeLitematic(root map[string]any) (blueprintDocument, error) {
	regions := anyMap(root["Regions"])
	if len(regions) == 0 {
		return blueprintDocument{}, errors.New("litematic contains no regions")
	}
	document := blueprintDocument{DataVersion: intValue(root["MinecraftDataVersion"])}
	min := [3]int{math.MaxInt, math.MaxInt, math.MaxInt}
	max := [3]int{math.MinInt, math.MinInt, math.MinInt}
	type regionData struct {
		name   string
		origin [3]int
		size   [3]int
		step   [3]int
		states []blueprintBlockState
		packed []int64
	}
	parsed := make([]regionData, 0, len(regions))
	for _, name := range slices.Sorted(maps.Keys(regions)) {
		region := anyMap(regions[name])
		label := fmt.Sprintf("Litematic region %q", name)
		if err := rejectUnmappedBlueprintEntityData(label, region["TileEntities"], region["BlockEntities"], region["Entities"]); err != nil {
			return blueprintDocument{}, err
		}
		for _, field := range []string{"PendingBlockTicks", "PendingFluidTicks"} {
			if err := rejectUnmappedBlueprintEntityData(label+" "+field, region[field]); err != nil {
				return blueprintDocument{}, err
			}
		}
		origin, err := exactTriplet(region["Position"])
		if err != nil {
			return blueprintDocument{}, fmt.Errorf("%s Position: %w", label, err)
		}
		rawSize, err := exactTriplet(region["Size"])
		if err != nil {
			return blueprintDocument{}, fmt.Errorf("%s Size: %w", label, err)
		}
		size := [3]int{absInt(rawSize[0]), absInt(rawSize[1]), absInt(rawSize[2])}
		step := [3]int{signInt(rawSize[0]), signInt(rawSize[1]), signInt(rawSize[2])}
		if _, err := checkedBlueprintVolume(size); err != nil {
			return blueprintDocument{}, fmt.Errorf("%s: %w", label, err)
		}
		states := make([]blueprintBlockState, 0)
		for _, state := range anySlice(region["BlockStatePalette"]) {
			parsedState, err := decodeNamedBlueprintBlockState(anyMap(state))
			if err != nil {
				return blueprintDocument{}, fmt.Errorf("%s: %w", label, err)
			}
			states = append(states, parsedState)
		}
		if len(states) == 0 {
			return blueprintDocument{}, fmt.Errorf("%s missing block palette", label)
		}
		parsed = append(parsed, regionData{name: name, origin: origin, size: size, step: step, states: states, packed: longSlice(region["BlockStates"])})
		for axis := 0; axis < 3; axis++ {
			end := origin[axis] + step[axis]*(size[axis]-1)
			if minInt(origin[axis], end) < min[axis] {
				min[axis] = minInt(origin[axis], end)
			}
			if maxInt(origin[axis], end) > max[axis] {
				max[axis] = maxInt(origin[axis], end)
			}
		}
	}
	if len(parsed) == 0 {
		return blueprintDocument{}, errors.New("litematic regions contain no palette data")
	}
	document.Size = [3]int{max[0] - min[0] + 1, max[1] - min[1] + 1, max[2] - min[2] + 1}
	if _, err := checkedBlueprintVolume(document.Size); err != nil {
		return blueprintDocument{}, err
	}
	for _, region := range parsed {
		bits := maxInt(2, int(math.Ceil(math.Log2(float64(len(region.states))))))
		total, err := checkedBlueprintVolume(region.size)
		if err != nil {
			return blueprintDocument{}, err
		}
		if len(region.packed) < (total*bits+63)/64 {
			return blueprintDocument{}, fmt.Errorf("region %q: litematic packed block data is truncated", region.name)
		}
		for linear := 0; linear < total; linear++ {
			paletteIndex := packedValue(region.packed, linear, bits)
			if paletteIndex < 0 || paletteIndex >= len(region.states) {
				return blueprintDocument{}, fmt.Errorf("region %q: litematic block references an unknown palette index", region.name)
			}
			state := region.states[paletteIndex]
			if state.ID == "" || state.ID == "minecraft:air" || state.ID == "air" {
				continue
			}
			if len(document.Blocks) >= maxBlueprintNonAirBlockCount {
				return blueprintDocument{}, errors.New("blueprint contains too many non-air blocks")
			}
			x := linear % region.size[0]
			z := (linear / region.size[0]) % region.size[2]
			y := linear / (region.size[0] * region.size[2])
			document.Blocks = append(document.Blocks, blueprintBlock{
				Position: [3]int{region.origin[0] + x*region.step[0] - min[0], region.origin[1] + y*region.step[1] - min[1], region.origin[2] + z*region.step[2] - min[2]},
				State:    state,
			})
		}
	}
	return document, nil
}

func decodeLegacySchematic(root map[string]any) (blueprintDocument, error) {
	if err := rejectUnmappedBlueprintEntityData("legacy schematic", root["TileEntities"], root["BlockEntities"], root["Entities"]); err != nil {
		return blueprintDocument{}, err
	}
	size, err := exactTriplet([]any{root["Width"], root["Height"], root["Length"]})
	if err != nil {
		return blueprintDocument{}, fmt.Errorf("schematic size: %w", err)
	}
	blocks := byteSlice(root["Blocks"])
	metadata := byteSlice(root["Data"])
	if size[0] <= 0 || size[1] <= 0 || size[2] <= 0 || len(blocks) == 0 {
		return blueprintDocument{}, errors.New("legacy schematic dimensions or block data are missing")
	}
	volume, err := checkedBlueprintVolume(size)
	if err != nil {
		return blueprintDocument{}, err
	}
	if len(blocks) != volume || len(metadata) != volume {
		return blueprintDocument{}, errors.New("legacy schematic block and metadata lengths do not match its dimensions")
	}
	additional, hasAdditional := root["AddBlocks"]
	additionalIDs := byteSlice(additional)
	if hasAdditional && len(additionalIDs) != (volume+1)/2 {
		return blueprintDocument{}, errors.New("legacy schematic extended ID length does not match its dimensions")
	}
	document := blueprintDocument{Size: size}
	for linear := 0; linear < volume; linear++ {
		id := int(blocks[linear])
		if hasAdditional {
			shift := uint((linear % 2) * 4)
			id |= int((additionalIDs[linear/2]>>shift)&0x0f) << 8
		}
		if id == 0 {
			continue
		}
		if len(document.Blocks) >= maxBlueprintNonAirBlockCount {
			return blueprintDocument{}, errors.New("blueprint contains too many non-air blocks")
		}
		data := int(metadata[linear])
		x := linear % size[0]
		z := (linear / size[0]) % size[2]
		y := linear / (size[0] * size[2])
		document.Blocks = append(document.Blocks, blueprintBlock{
			Position: [3]int{x, y, z},
			State:    blueprintBlockState{ID: fmt.Sprintf("legacy:%d", id), Properties: map[string]string{"data": strconv.Itoa(data)}},
		})
	}
	document.Warnings = append(document.Warnings, "Legacy numeric block IDs cannot always be mapped to modern resource locations.")
	return document, nil
}

func encodeBlueprint(document blueprintDocument, format string) ([]byte, string, error) {
	document, err := normalizeBlueprintCoordinates(document)
	if err != nil {
		return nil, "", err
	}
	format = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(format)), ".")
	if format != "json" {
		for _, b := range document.Blocks {
			if strings.HasPrefix(b.State.ID, "legacy:") {
				return nil, "", fmt.Errorf("%w: legacy numeric block states require a verified mapping", errBlueprintEntityDataWouldBeLost)
			}
		}
	}
	if format != "json" && len(document.Palettes) > 1 {
		return nil, "", fmt.Errorf("%w: multiple palettes require original or JSON", errBlueprintEntityDataWouldBeLost)
	}
	if format != "json" && (len(document.BlockEntities) > 0 || len(document.Entities) > 0) {
		return nil, "", fmt.Errorf("%w: target format %q has no verified mapping for %d block entities and %d entities",
			errBlueprintEntityDataWouldBeLost, format, len(document.BlockEntities), len(document.Entities))
	}
	switch format {
	case "json":
		raw, err := encodeNormalizedBlueprintJSON(document)
		return raw, "application/json", err
	case "nbt":
		return encodeVanillaStructure(document)
	case "schem":
		return encodeSpongeSchematic(document)
	case "litematic":
		return encodeLitematic(document)
	default:
		return nil, "", fmt.Errorf("unsupported target format %q", format)
	}
}

func rejectUnmappedBlueprintEntityData(source string, values ...any) error {
	for _, value := range values {
		if value == nil {
			continue
		}
		entries, ok := value.([]any)
		if !ok {
			return fmt.Errorf("%w: %s has a malformed entity container", errBlueprintEntityDataWouldBeLost, source)
		}
		if len(entries) > 0 {
			return fmt.Errorf("%w: %s contains entity payloads that this decoder does not map", errBlueprintEntityDataWouldBeLost, source)
		}
	}
	return nil
}

func encodeLitematic(document blueprintDocument) ([]byte, string, error) {
	volume, err := checkedBlueprintVolume(document.Size)
	if err != nil {
		return nil, "", err
	}
	palette, refs := buildPalette(document, true)
	indices := make([]int, volume)
	for i, b := range document.Blocks {
		x, y, z := b.Position[0], b.Position[1], b.Position[2]
		indices[x+z*document.Size[0]+y*document.Size[0]*document.Size[2]] = refs[i]
	}
	paletteNBT := make([]map[string]any, 0, len(palette))
	for _, state := range palette {
		entry := map[string]any{"Name": state.ID}
		if len(state.Properties) > 0 {
			entry["Properties"] = state.Properties
		}
		paletteNBT = append(paletteNBT, entry)
	}
	bits := maxInt(2, int(math.Ceil(math.Log2(float64(len(palette))))))
	packed := packLitematicValues(indices, bits)
	regionSize := map[string]any{"x": blueprintInt32(document.Size[0]), "y": blueprintInt32(document.Size[1]), "z": blueprintInt32(document.Size[2])}
	region := map[string]any{
		"BlockStatePalette": paletteNBT,
		"BlockStates":       packed,
		"Entities":          []map[string]any{},
		"PendingBlockTicks": []map[string]any{},
		"PendingFluidTicks": []map[string]any{},
		"Position":          map[string]any{"x": int32(0), "y": int32(0), "z": int32(0)},
		"Size":              regionSize,
		"TileEntities":      []map[string]any{},
	}
	now := time.Now().UnixMilli()
	name := strings.TrimSpace(document.Name)
	if name == "" {
		name = "Mcmods blueprint"
	}
	root := map[string]any{
		"Version":              int32(6),
		"SubVersion":           int32(1),
		"MinecraftDataVersion": blueprintInt32(document.DataVersion),
		"Metadata": map[string]any{
			"Author":        "mcmods.cn",
			"Description":   "Converted by mcmods.cn",
			"EnclosingSize": regionSize,
			"Name":          name,
			"RegionCount":   int32(1),
			"TimeCreated":   now,
			"TimeModified":  now,
			"TotalBlocks":   blueprintInt32(len(document.Blocks)),
			"TotalVolume":   blueprintInt32(volume),
		},
		"Regions": map[string]any{"Main": region},
	}
	return encodeGzipNBT(root, "Litematic")
}

func packLitematicValues(values []int, bits int) []int64 {
	if len(values) == 0 || bits <= 0 || bits > 63 {
		return []int64{}
	}
	result := make([]int64, (len(values)*bits+63)/64)
	mask := uint64((uint64(1) << bits) - 1)
	for index, raw := range values {
		if raw < 0 {
			continue
		}
		value := uint64(raw) & mask // #nosec G115 -- non-negative palette index is deliberately packed as unsigned bits.
		bitIndex := index * bits
		word := bitIndex / 64
		offset := bitIndex % 64
		result[word] = int64(uint64(result[word]) | value<<offset) // #nosec G115 -- NBT long arrays carry packed unsigned bit patterns in signed int64 words.
		if offset+bits > 64 {
			result[word+1] = int64(uint64(result[word+1]) | value>>(64-offset)) // #nosec G115 -- intentional packed-bit reinterpretation.
		}
	}
	return result
}

func encodeVanillaStructure(document blueprintDocument) ([]byte, string, error) {
	palette, indices := buildPalette(document, false)
	paletteNBT := make([]map[string]any, 0, len(palette))
	for _, state := range palette {
		entry := map[string]any{"Name": state.ID}
		if len(state.Properties) > 0 {
			entry["Properties"] = state.Properties
		}
		paletteNBT = append(paletteNBT, entry)
	}
	blocks := make([]map[string]any, 0, len(document.Blocks))
	for index, block := range document.Blocks {
		blocks = append(blocks, map[string]any{"pos": []int32{blueprintInt32(block.Position[0]), blueprintInt32(block.Position[1]), blueprintInt32(block.Position[2])}, "state": blueprintInt32(indices[index])})
	}
	root := map[string]any{
		"DataVersion": blueprintInt32(document.DataVersion),
		"size":        []int32{blueprintInt32(document.Size[0]), blueprintInt32(document.Size[1]), blueprintInt32(document.Size[2])},
		"palette":     paletteNBT,
		"blocks":      blocks,
		"entities":    []map[string]any{},
	}
	return encodeGzipNBT(root, "")
}

func encodeSpongeSchematic(document blueprintDocument) ([]byte, string, error) {
	if document.Size[0] > math.MaxInt16 || document.Size[1] > math.MaxInt16 || document.Size[2] > math.MaxInt16 {
		return nil, "", errors.New("schematic dimensions exceed the format limit")
	}
	volume, err := checkedBlueprintVolume(document.Size)
	if err != nil {
		return nil, "", err
	}
	palette, indices := buildPalette(document, true)
	paletteNBT := make(map[string]any, len(palette))
	for index, state := range palette {
		paletteNBT[formatBlockState(state)] = int32(index)
	}
	encoded := make([]byte, 0, volume)
	dense := make([]uint16, volume)
	for i, b := range document.Blocks {
		if indices[i] > maxBlueprintMaterialCount {
			return nil, "", errors.New("too many schematic materials")
		}
		x, y, z := b.Position[0], b.Position[1], b.Position[2]
		dense[x+document.Size[0]*(z+y*document.Size[2])] = uint16(indices[i])
	}
	for _, index := range dense {
		encoded = appendVarInt(encoded, int(index))
	}
	root := map[string]any{
		"Version":     int32(3),
		"DataVersion": blueprintInt32(document.DataVersion),
		"Width":       blueprintInt16(document.Size[0]),
		"Height":      blueprintInt16(document.Size[1]),
		"Length":      blueprintInt16(document.Size[2]),
		"Blocks": map[string]any{
			"Palette": paletteNBT,
			"Data":    encoded,
		},
	}
	return encodeGzipNBT(root, "Schematic")
}

func encodeGzipNBT(root map[string]any, rootName string) ([]byte, string, error) {
	var output bytes.Buffer
	compressed := gzip.NewWriter(&output)
	if err := nbt.NewEncoder(compressed).Encode(root, rootName); err != nil {
		return nil, "", errors.Join(err, compressed.Close())
	}
	if err := compressed.Close(); err != nil {
		return nil, "", err
	}
	return output.Bytes(), "application/octet-stream", nil
}

func blueprintMaterials(document blueprintDocument) ([]blueprintMaterial, error) {
	palette, indices := buildPalette(document, false)
	if len(palette) > maxBlueprintMaterialCount {
		return nil, errors.New("blueprint contains too many distinct materials")
	}
	counts := make([]int64, len(palette))
	for _, i := range indices {
		counts[i]++
	}
	result := make([]blueprintMaterial, 0, len(palette))
	for i, state := range palette {
		if counts[i] > 0 {
			result = append(result, blueprintMaterial{State: formatBlockState(state), BlockID: state.ID, Properties: state.Properties, Count: counts[i]})
		}
	}
	sort.Slice(result, func(left, right int) bool {
		if result[left].Count == result[right].Count {
			return result[left].State < result[right].State
		}
		return result[left].Count > result[right].Count
	})
	return result, nil
}

func buildPalette(document blueprintDocument, includeAir bool) ([]blueprintBlockState, []int) {
	palette := make([]blueprintBlockState, 0)
	indices := make([]int, len(document.Blocks))
	lookup := map[string]int{}
	if includeAir {
		lookup["minecraft:air"] = 0
		palette = append(palette, blueprintBlockState{ID: "minecraft:air"})
	}
	// Palette-decoded blocks share immutable property maps. Cache the canonical
	// key per map, including non-adjacent occurrences of the same state.
	type stateRef struct {
		id    string
		props uintptr
	}
	keys := make(map[stateRef]string)
	for index, block := range document.Blocks {
		key := block.State.ID
		if len(block.State.Properties) > 0 {
			ref := stateRef{key, reflect.ValueOf(block.State.Properties).Pointer()}
			var ok bool
			key, ok = keys[ref]
			if !ok {
				key = formatBlockState(block.State)
				keys[ref] = key
			}
		}
		paletteIndex, exists := lookup[key]
		if !exists {
			paletteIndex = len(palette)
			lookup[key] = paletteIndex
			palette = append(palette, block.State)
		}
		indices[index] = paletteIndex
	}
	if len(palette) == 0 {
		palette = append(palette, blueprintBlockState{ID: "minecraft:air"})
	}
	return palette, indices
}

func decodeNamedBlueprintBlockState(value map[string]any) (blueprintBlockState, error) {
	name, exists := value["Name"]
	if !exists {
		name = value["name"]
	}
	text, valid := name.(string)
	if !valid || strings.TrimSpace(text) == "" {
		return blueprintBlockState{}, errors.New("blueprint palette requires a nonempty block name")
	}
	for _, field := range []string{"Properties", "properties"} {
		if raw, ok := value[field]; ok {
			props, ok := raw.(map[string]any)
			if !ok {
				return blueprintBlockState{}, errors.New("invalid block properties")
			}
			for _, v := range props {
				if _, ok := v.(string); !ok {
					return blueprintBlockState{}, errors.New("block properties must be strings")
				}
			}
		}
	}
	state := blockStateFromMap(value)
	return state, validateBlueprintState(state)
}

func validateBlueprintState(s blueprintBlockState) error {
	invalid := func(v string) bool { return v == "" || strings.ContainsAny(v, "[],= \t\n\r\x00") }
	if invalid(s.ID) || len(s.ID) > 1024 || len(s.Properties) > 128 {
		return errors.New("invalid blueprint block state")
	}
	size := len(s.ID)
	for k, v := range s.Properties {
		if invalid(k) || invalid(v) {
			return errors.New("invalid blueprint block property")
		}
		size += len(k) + len(v) + 2
	}
	if size > 8192 {
		return errors.New("blueprint block state exceeds 8192 bytes")
	}
	return nil
}

func blockStateFromMap(value map[string]any) blueprintBlockState {
	state := blueprintBlockState{ID: stringValue(value["Name"])}
	if state.ID == "" {
		state.ID = stringValue(value["name"])
	}
	state.Properties = stringMap(value["Properties"])
	if len(state.Properties) == 0 {
		state.Properties = stringMap(value["properties"])
	}
	if state.ID == "" {
		state.ID = "minecraft:air"
	}
	return state
}

func parseBlockState(value string) blueprintBlockState {
	value = strings.TrimSpace(value)
	state := blueprintBlockState{ID: value}
	open := strings.IndexByte(value, '[')
	if open < 0 || !strings.HasSuffix(value, "]") {
		return state
	}
	state.ID = value[:open]
	state.Properties = map[string]string{}
	for _, pair := range strings.Split(value[open+1:len(value)-1], ",") {
		key, entry, ok := strings.Cut(pair, "=")
		if ok {
			state.Properties[strings.TrimSpace(key)] = strings.TrimSpace(entry)
		}
	}
	return state
}

func formatBlockState(state blueprintBlockState) string {
	if len(state.Properties) == 0 {
		return state.ID
	}
	keys := make([]string, 0, len(state.Properties))
	for key := range state.Properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		values = append(values, key+"="+state.Properties[key])
	}
	return state.ID + "[" + strings.Join(values, ",") + "]"
}

func decodeVarInts(data []byte, expected int) ([]int, error) {
	result := make([]int, 0, expected)
	offset := 0
	for offset < len(data) && len(result) < expected {
		value, shift := 0, 0
		for {
			if offset >= len(data) || shift > 35 {
				return nil, errors.New("invalid schematic varint data")
			}
			current := data[offset]
			offset++
			value |= int(current&0x7f) << shift
			if current&0x80 == 0 {
				break
			}
			shift += 7
		}
		result = append(result, value)
	}
	if len(result) < expected {
		return nil, fmt.Errorf("schematic block data contains %d entries; expected %d", len(result), expected)
	}
	if offset != len(data) {
		return nil, errors.New("schematic block data has entries beyond its declared dimensions")
	}
	return result, nil
}

func appendVarInt(destination []byte, value int) []byte {
	for {
		current := byte(value & 0x7f)
		value >>= 7
		if value != 0 {
			current |= 0x80
		}
		destination = append(destination, current)
		if value == 0 {
			return destination
		}
	}
}

func packedValue(values []int64, index, bits int) int {
	if bits <= 0 || bits > 63 || len(values) == 0 || index < 0 {
		return 0
	}
	bitIndex := index * bits
	word := bitIndex / 64
	offset := bitIndex % 64
	if word >= len(values) {
		return 0
	}
	mask := uint64((uint64(1) << bits) - 1)
	value := uint64(values[word]) >> offset // #nosec G115 -- NBT signed longs are intentionally interpreted as packed unsigned bits.
	if offset+bits > 64 && word+1 < len(values) {
		value |= uint64(values[word+1]) << (64 - offset) // #nosec G115 -- intentional packed-bit reinterpretation.
	}
	value &= mask
	if value > uint64(math.MaxInt) {
		return 0
	}
	return int(value)
}

func anyMap(value any) map[string]any {
	if result, ok := value.(map[string]any); ok {
		return result
	}
	return map[string]any{}
}

func anySlice(value any) []any {
	if result, ok := value.([]any); ok {
		return result
	}
	return nil
}

func byteSlice(value any) []byte {
	switch typed := value.(type) {
	case []byte:
		return typed
	case []int8:
		result := make([]byte, len(typed))
		for index, entry := range typed {
			result[index] = byte(entry) // #nosec G115 -- NBT byte arrays use signed int8 storage for raw octets.
		}
		return result
	case []any:
		result := make([]byte, len(typed))
		for index, entry := range typed {
			number := intValue(entry)
			if number < 0 || number > math.MaxUint8 {
				return nil
			}
			result[index] = byte(number)
		}
		return result
	default:
		return nil
	}
}

func longSlice(value any) []int64 {
	switch typed := value.(type) {
	case []int64:
		return typed
	case []any:
		result := make([]int64, len(typed))
		for index, entry := range typed {
			result[index] = int64(intValue(entry))
		}
		return result
	default:
		return nil
	}
}

func exactTriplet(value any) ([3]int, error) {
	var result [3]int
	var values []any
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 3 {
			values = []any{v["x"], v["y"], v["z"]}
		}
	case []int32:
		if len(v) == 3 {
			values = []any{v[0], v[1], v[2]}
		}
	case []int64:
		if len(v) == 3 {
			values = []any{v[0], v[1], v[2]}
		}
	case []any:
		values = v
	}
	if len(values) != 3 {
		return result, errors.New("expected exactly three integers")
	}
	for axis, x := range values {
		n, ok := spongePaletteIndex(x)
		if !ok || n < math.MinInt32 || n > math.MaxInt32 {
			return result, fmt.Errorf("axis %d requires a 32-bit integer", axis)
		}
		result[axis] = n
	}
	return result, nil
}

func intValue(value any) int {
	switch typed := value.(type) {
	case int:
		return typed
	case int8:
		return int(typed)
	case int16:
		return int(typed)
	case int32:
		return int(typed)
	case int64:
		if typed > int64(math.MaxInt) || typed < int64(math.MinInt) {
			return 0
		}
		return int(typed)
	case uint8:
		return int(typed)
	case uint16:
		return int(typed)
	case uint32:
		return int(typed)
	case uint64:
		if typed > uint64(math.MaxInt) {
			return 0
		}
		return int(typed)
	case float32:
		if typed > float32(math.MaxInt) || typed < float32(math.MinInt) {
			return 0
		}
		return int(typed)
	case float64:
		if typed > float64(math.MaxInt) || typed < float64(math.MinInt) {
			return 0
		}
		return int(typed)
	default:
		return 0
	}
}

func blueprintInt32(value int) int32 {
	return int32(value) // #nosec G115 -- validateBlueprintDocument bounds every caller to int32-safe values.
}

func blueprintInt16(value int) int16 {
	return int16(value) // #nosec G115 -- encodeSpongeSchematic validates dimensions against MaxInt16.
}

func stringValue(value any) string {
	if result, ok := value.(string); ok {
		return result
	}
	return ""
}

func stringMap(value any) map[string]string {
	object := anyMap(value)
	if len(object) == 0 {
		return nil
	}
	result := make(map[string]string, len(object))
	for key, entry := range object {
		result[key] = fmt.Sprint(entry)
	}
	return result
}

func absInt(value int) int {
	if value == math.MinInt {
		return math.MaxInt
	}
	if value < 0 {
		return -value
	}
	return value
}

func signInt(value int) int {
	if value < 0 {
		return -1
	}
	return 1
}
func maxInt(left, right int) int {
	if left > right {
		return left
	}
	return right
}
func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func validEntityPosition(value any) bool {
	var coords []float64
	switch v := value.(type) {
	case []float64:
		coords = v
	case []any:
		if len(v) != 3 {
			return false
		}
		for _, x := range v {
			n, ok := x.(float64)
			if !ok {
				return false
			}
			coords = append(coords, n)
		}
	default:
		return false
	}
	for _, v := range coords {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return len(coords) == 3
}
